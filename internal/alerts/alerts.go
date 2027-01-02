// Package alerts delivers budget-threshold, spend-anomaly and
// budget-forecast webhook notifications.
//
// Delivery is asynchronous and bounded: events go through a fixed-size
// queue drained by one worker, so a slow or dead webhook endpoint can
// never block or fail a proxied request. Events that cannot be queued
// are dropped and logged. Each event is retried a few times with
// backoff; receivers should deduplicate on the event id, since a retry
// after a lost response can deliver the same event twice.
package alerts

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"time"
)

// Event is one alert for one key: a budget-threshold crossing
// (Type "budget_threshold", ThresholdPct/BudgetMicroUSD set), a
// spend anomaly (Type "spend_anomaly", Multiplier/BaselineDailyMicroUSD/
// BaselineDays set, Period "daily"), or a budget-forecast crossing
// (Type "budget_forecast", Period "monthly", ThresholdPct is the
// percent of the monthly budget the projected month-end spend
// crossed, ProjectedMonthEndMicroUSD/DailyVelocityMicroUSD/
// ForecastBasis/Confidence set).
type Event struct {
	ID             string    `json:"id"`
	Type           string    `json:"type"`
	KeyID          string    `json:"key_id"`
	KeyName        string    `json:"key_name"`
	Period         string    `json:"period"` // "monthly" or "daily"
	ThresholdPct   int       `json:"threshold_pct,omitempty"`
	BudgetMicroUSD int64     `json:"budget_micro_usd,omitempty"`
	SpentMicroUSD  int64     `json:"spent_micro_usd"`
	PeriodStart    time.Time `json:"period_start"`
	CreatedAt      time.Time `json:"created_at"`
	// Spend-anomaly fields (omitted on budget_threshold events).
	Multiplier            float64 `json:"multiplier,omitempty"`
	BaselineDailyMicroUSD int64   `json:"baseline_daily_micro_usd,omitempty"`
	BaselineDays          int     `json:"baseline_days,omitempty"`
	// Budget-forecast fields (omitted on other event types).
	// SpentMicroUSD is month-to-date settled spend;
	// ProjectedMonthEndMicroUSD is the projection that crossed
	// ThresholdPct of BudgetMicroUSD.
	ProjectedMonthEndMicroUSD int64      `json:"projected_month_end_micro_usd,omitempty"`
	DailyVelocityMicroUSD     int64      `json:"daily_velocity_micro_usd,omitempty"`
	ForecastBasis             string     `json:"forecast_basis,omitempty"`
	Confidence                string     `json:"confidence,omitempty"`
	BudgetExhaustionAt        *time.Time `json:"budget_exhaustion_at,omitempty"`
}

// Crossed returns the thresholds (percent of budget) that spending moved
// across when it went from beforeMicro to afterMicro. A threshold fires
// exactly when before < threshold <= after, so steady spending past a
// threshold does not re-fire it.
func Crossed(budgetMicro, beforeMicro, afterMicro int64, thresholds []int) []int {
	if budgetMicro <= 0 || afterMicro <= beforeMicro {
		return nil
	}
	var out []int
	for _, pct := range thresholds {
		// Compare in percent-micro to stay in integer arithmetic:
		// spent/budget >= pct/100  <=>  spent*100 >= budget*pct.
		if beforeMicro*100 < budgetMicro*int64(pct) && afterMicro*100 >= budgetMicro*int64(pct) {
			out = append(out, pct)
		}
	}
	return out
}

// AnomalyThreshold is the daily-spend level (micro-USD) at which a
// spend anomaly fires: multiplier times the trailing baseline daily
// average, floored at minMicro so trivially small baselines do not
// alert on pennies. It returns 0 when anomaly detection cannot fire
// (no baseline history, or a multiplier that is not above 1).
func AnomalyThreshold(baselineDailyMicro int64, multiplier float64, minMicro int64) int64 {
	if baselineDailyMicro <= 0 || multiplier <= 1 {
		return 0
	}
	threshold := int64(math.Ceil(multiplier * float64(baselineDailyMicro)))
	if threshold < minMicro {
		threshold = minMicro
	}
	return threshold
}

// AnomalyCrossed reports whether today's spend moved across the
// anomaly threshold with this request, mirroring Crossed: it fires
// exactly once per day, because the baseline (previous days only) is
// fixed within the day and today's spend only grows.
func AnomalyCrossed(baselineDailyMicro int64, multiplier float64, minMicro, beforeMicro, afterMicro int64) bool {
	threshold := AnomalyThreshold(baselineDailyMicro, multiplier, minMicro)
	return threshold > 0 && beforeMicro < threshold && afterMicro >= threshold
}

// ForecastCrossed reports whether the projected month-end spend
// moved across pct percent of the monthly budget with this request:
// before projected below the line, after at or above it. Unlike
// actual spend, a projection is not monotonic — it can fall back
// below the line as time passes or velocity drops, and a later
// re-crossing fires again. That is deliberate: each event means
// "at current velocity this key will pass pct% of its budget",
// which is news again after a period back under the line.
func ForecastCrossed(budgetMicro int64, pct int, beforeProjected, afterProjected int64) bool {
	if budgetMicro <= 0 || pct <= 0 {
		return false
	}
	return beforeProjected*100 < budgetMicro*int64(pct) &&
		afterProjected*100 >= budgetMicro*int64(pct)
}

// Dispatcher POSTs events as JSON to a webhook URL: the default
// URL given to New (the global ALERT_WEBHOOK_URL, possibly empty),
// or a per-event destination passed to EnqueueTo (a key's own
// alert_overrides.webhook_url).
type Dispatcher struct {
	url    string
	secret string
	client *http.Client
	log    *slog.Logger
	queue  chan delivery
	done   chan struct{}
	// retryDelays is a field so tests can shrink it.
	retryDelays []time.Duration
}

func New(url, secret string, log *slog.Logger) *Dispatcher {
	d := &Dispatcher{
		url: url, secret: secret, log: log,
		client:      &http.Client{Timeout: 5 * time.Second},
		queue:       make(chan delivery, 64),
		done:        make(chan struct{}),
		retryDelays: []time.Duration{time.Second, 5 * time.Second, 25 * time.Second},
	}
	go d.run()
	return d
}

// delivery is one queued event plus where it goes.
type delivery struct {
	url   string
	event Event
}

// Enqueue queues an event for the default URL without blocking; a
// full queue drops it.
func (d *Dispatcher) Enqueue(e Event) { d.EnqueueTo(d.url, e) }

// EnqueueTo queues an event for a specific destination URL (a
// key's own webhook, replacing the default for that key) without
// blocking; a full queue drops it. An empty URL drops the event:
// it means alerts are muted for that key, or no webhook is
// configured at all.
func (d *Dispatcher) EnqueueTo(url string, e Event) {
	if url == "" {
		return
	}
	select {
	case d.queue <- delivery{url: url, event: e}:
	default:
		d.log.Warn("alert webhook queue full, dropping event",
			"event_id", e.ID, "key", e.KeyName, "type", e.Type)
	}
}

// Close stops the worker after the queue drains or ctx expires.
func (d *Dispatcher) Close(ctx context.Context) {
	close(d.queue)
	select {
	case <-d.done:
	case <-ctx.Done():
		d.log.Warn("alert webhook shutdown timed out with events undelivered")
	}
}

func (d *Dispatcher) run() {
	defer close(d.done)
	for dl := range d.queue {
		d.deliver(dl)
	}
}

func (d *Dispatcher) deliver(dl delivery) {
	e := dl.event
	body, err := json.Marshal(e)
	if err != nil {
		d.log.Error("alert webhook marshal", "err", err, "event_id", e.ID)
		return
	}
	for attempt := 0; ; attempt++ {
		err = d.post(dl.url, body, e.ID)
		if err == nil {
			return
		}
		if attempt >= len(d.retryDelays) {
			d.log.Error("alert webhook delivery failed, giving up",
				"err", err, "event_id", e.ID, "key", e.KeyName)
			return
		}
		d.log.Warn("alert webhook delivery failed, retrying",
			"err", err, "event_id", e.ID, "attempt", attempt+1)
		time.Sleep(d.retryDelays[attempt])
	}
}

func (d *Dispatcher) post(url string, body []byte, eventID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Spendgate-Event-Id", eventID)
	if d.secret != "" {
		mac := hmac.New(sha256.New, []byte(d.secret))
		mac.Write(body)
		req.Header.Set("X-Spendgate-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned %s", resp.Status)
	}
	return nil
}

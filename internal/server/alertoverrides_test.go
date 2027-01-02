package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/alerts"
	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// collectEvents returns a webhook server recording alert events and
// a wait helper: wait(n) blocks until at least n events arrived (or
// a deadline), then settles briefly so erroneous extra events would
// also land before assertions.
func collectEvents(t *testing.T) (*httptest.Server, func(n int) []alerts.Event) {
	t.Helper()
	var mu sync.Mutex
	var events []alerts.Event
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e alerts.Event
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			t.Errorf("decode webhook: %v", err)
		}
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	wait := func(n int) []alerts.Event {
		deadline := time.Now().Add(5 * time.Second)
		for {
			mu.Lock()
			got := len(events)
			mu.Unlock()
			if got >= n || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return append([]alerts.Event(nil), events...)
	}
	return hook, wait
}

func alertOverrideServer(t *testing.T, cfg config.Config, st store.Store) *httptest.Server {
	t.Helper()
	up := fakeUpstream(t)
	t.Cleanup(up.Close)
	cfg.UpstreamBaseURL = up.URL
	cfg.UpstreamAPIKey = "upstream-secret"
	cfg.AdminToken = "admin-token"
	cfg.MaxBodyBytes = 1 << 20
	cfg.UpstreamTimeout = 10 * time.Second
	cfg.InjectStreamUsage = true
	cfg.ReserveOutputTokens = 1024
	s := New(cfg, st, pricing.Default(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.now = func() time.Time {
		return time.Date(2027, 1, 16, 0, 0, 0, 0, time.UTC)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	t.Cleanup(func() { s.Close(context.Background()) })
	return srv
}

// Global forecast threshold 100% (pinned Jan 16, budget 10000
// micro-USD, each request 450, projections 7650 then 15300 — see
// TestBudgetForecastAlertFiresOncePerCrossing). A key overriding the
// threshold to 50 fires on its first request; a key overriding to 0
// never fires; a plain key still fires at the global 100.
func TestForecastAlertPerKeyOverride(t *testing.T) {
	hook, wait := collectEvents(t)
	defer hook.Close()
	srv := alertOverrideServer(t, config.Config{
		AlertWebhookURL: hook.URL, AlertThresholds: []int{50, 80, 100},
		ForecastAlertPct: 100,
	}, store.NewMemory())

	early, _ := createKey(t, srv.URL,
		`{"name":"early","monthly_budget_usd":0.01,"alert_overrides":{"forecast_alert_pct":50}}`)
	muted, _ := createKey(t, srv.URL,
		`{"name":"muted","monthly_budget_usd":0.01,"alert_overrides":{"forecast_alert_pct":0}}`)
	plain, _ := createKey(t, srv.URL, `{"name":"plain","monthly_budget_usd":0.01}`)
	for _, secret := range []string{early, muted, plain, muted, plain, muted} {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("chat: %d %s", status, body)
		}
	}
	events := wait(2)
	if len(events) != 2 {
		t.Fatalf("events = %+v, want exactly 2 budget_forecast events", events)
	}
	byKey := map[string]alerts.Event{}
	for _, e := range events {
		if e.Type != "budget_forecast" {
			t.Fatalf("event = %+v, want budget_forecast", e)
		}
		byKey[e.KeyName] = e
	}
	if e := byKey["early"]; e.ThresholdPct != 50 || e.SpentMicroUSD != 450 {
		t.Fatalf("early event = %+v, want threshold 50 after first request", e)
	}
	if e := byKey["plain"]; e.ThresholdPct != 100 || e.SpentMicroUSD != 900 {
		t.Fatalf("plain event = %+v, want global threshold 100", e)
	}
}

// Anomaly alerts disabled globally (multiplier 0). A key that sets
// its own multiplier, baseline window and floor gets anomaly alerts
// anyway: its only history is 3000 micro-USD 14 days ago, outside
// the global 7-day window but inside its 30-day override (baseline
// 100/day, multiplier 2, floor $0 — the global $1 floor would also
// have blocked the 450 micro-USD first request). A plain key with
// the same history never fires.
func TestAnomalyAlertPerKeyOverrideEnablesWhenGloballyDisabled(t *testing.T) {
	hook, wait := collectEvents(t)
	defer hook.Close()
	st := store.NewMemory()
	srv := alertOverrideServer(t, config.Config{
		AlertWebhookURL: hook.URL, AlertThresholds: []int{50, 80, 100},
		AnomalyMultiplier: 0, AnomalyMinMicroUSD: 1_000_000,
		AnomalyBaselineDays: 7,
	}, st)

	loud, loudID := createKey(t, srv.URL,
		`{"name":"loud","alert_overrides":{"anomaly_multiplier":2,"anomaly_min_usd":0,"anomaly_baseline_days":30}}`)
	plain, plainID := createKey(t, srv.URL, `{"name":"plain"}`)
	for _, id := range []string{loudID, plainID} {
		if err := st.RecordUsage(context.Background(), store.Usage{
			ID: store.NewID("use_"), KeyID: id, Model: "gpt-4o-mini",
			CostMicro: 3000, Status: 200,
			CreatedAt: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, secret := range []string{loud, plain, loud, plain} {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("chat: %d %s", status, body)
		}
	}
	events := wait(1)
	if len(events) != 1 {
		t.Fatalf("events = %+v, want exactly 1 spend_anomaly event", events)
	}
	e := events[0]
	if e.Type != "spend_anomaly" || e.KeyName != "loud" ||
		e.Multiplier != 2 || e.BaselineDays != 30 ||
		e.BaselineDailyMicroUSD != 100 || e.SpentMicroUSD != 450 {
		t.Fatalf("event = %+v", e)
	}
}

// Global anomaly alerts on (multiplier 3, no floor, 7-day window;
// baseline 100/day, threshold 300 — see
// TestSpendAnomalyAlertFiresOncePerDay). A key overriding the
// multiplier to 0 is muted; a plain key still fires.
func TestAnomalyAlertPerKeyOverrideDisables(t *testing.T) {
	hook, wait := collectEvents(t)
	defer hook.Close()
	st := store.NewMemory()
	srv := alertOverrideServer(t, config.Config{
		AlertWebhookURL: hook.URL, AlertThresholds: []int{50, 80, 100},
		AnomalyMultiplier: 3, AnomalyMinMicroUSD: 0, AnomalyBaselineDays: 7,
	}, st)

	muted, mutedID := createKey(t, srv.URL,
		`{"name":"muted","alert_overrides":{"anomaly_multiplier":0}}`)
	plain, plainID := createKey(t, srv.URL, `{"name":"plain"}`)
	for _, id := range []string{mutedID, plainID} {
		if err := st.RecordUsage(context.Background(), store.Usage{
			ID: store.NewID("use_"), KeyID: id, Model: "gpt-4o-mini",
			CostMicro: 700, Status: 200,
			CreatedAt: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, secret := range []string{muted, plain, muted, plain} {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("chat: %d %s", status, body)
		}
	}
	events := wait(1)
	if len(events) != 1 || events[0].KeyName != "plain" ||
		events[0].Type != "spend_anomaly" {
		t.Fatalf("events = %+v, want exactly 1 anomaly event for plain", events)
	}
}

func TestAlertOverridesCreatePatchValidation(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()

	create := func(payload string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/keys",
			strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer admin-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, payload := range []string{
		`{"name":"x","alert_overrides":{"forecast_alert_pct":1001}}`,
		`{"name":"x","alert_overrides":{"forecast_alert_pct":-1}}`,
		`{"name":"x","alert_overrides":{"anomaly_multiplier":1}}`,
		`{"name":"x","alert_overrides":{"anomaly_min_usd":-1}}`,
		`{"name":"x","alert_overrides":{"anomaly_baseline_days":0}}`,
		`{"name":"x","alert_overrides":{"anomaly_baseline_days":91}}`,
		`{"name":"x","alert_overrides":{"budget_thresholds":[0]}}`,
		`{"name":"x","alert_overrides":{"budget_thresholds":[101]}}`,
		`{"name":"x","alert_overrides":{"webhook_url":"ftp://example.com/hook"}}`,
		`{"name":"x","alert_overrides":{"webhook_url":"not a url"}}`,
		`{"name":"x","alert_overrides":{"webhook_url":"https:///no-host"}}`,
	} {
		if status, body := create(payload); status != 400 ||
			!strings.Contains(body, "alert_overrides") {
			t.Fatalf("create %s: %d %s, want 400 naming alert_overrides",
				payload, status, body)
		}
	}

	// An empty object means no overrides.
	_, emptyID := createKey(t, srv.URL, `{"name":"empty","alert_overrides":{}}`)
	if k, err := st.GetKey(context.Background(), emptyID); err != nil ||
		k.AlertOverrides != nil {
		t.Fatalf("empty overrides stored as %+v, err=%v", k.AlertOverrides, err)
	}

	_, id := createKey(t, srv.URL,
		`{"name":"tuned","alert_overrides":{"forecast_alert_pct":80}}`)
	k, err := st.GetKey(context.Background(), id)
	if err != nil || k.AlertOverrides == nil ||
		k.AlertOverrides.ForecastAlertPct == nil ||
		*k.AlertOverrides.ForecastAlertPct != 80 {
		t.Fatalf("created overrides = %+v, err=%v", k.AlertOverrides, err)
	}

	// PATCH replaces the whole object; {} and null clear it.
	if status, body := patchKeyReq(t, srv.URL, id,
		`{"alert_overrides":{"anomaly_multiplier":5}}`, "admin-token"); status != 200 {
		t.Fatalf("patch replace: %d %s", status, body)
	}
	k, _ = st.GetKey(context.Background(), id)
	if k.AlertOverrides == nil || k.AlertOverrides.ForecastAlertPct != nil ||
		k.AlertOverrides.AnomalyMultiplier == nil ||
		*k.AlertOverrides.AnomalyMultiplier != 5 {
		t.Fatalf("patched overrides = %+v", k.AlertOverrides)
	}
	if status, body := patchKeyReq(t, srv.URL, id,
		`{"alert_overrides":{"forecast_alert_pct":1001}}`, "admin-token"); status != 400 {
		t.Fatalf("patch invalid: %d %s, want 400", status, body)
	}
	if status, body := patchKeyReq(t, srv.URL, id,
		`{"alert_overrides":{}}`, "admin-token"); status != 200 {
		t.Fatalf("patch clear {}: %d %s", status, body)
	}
	if k, _ = st.GetKey(context.Background(), id); k.AlertOverrides != nil {
		t.Fatalf("overrides after clear = %+v, want nil", k.AlertOverrides)
	}
	if status, body := patchKeyReq(t, srv.URL, id,
		`{"alert_overrides":null}`, "admin-token"); status != 200 {
		t.Fatalf("patch clear null: %d %s", status, body)
	}
}

// Global budget thresholds 50/80/100, monthly budget 2000 micro-USD,
// each request 450. A key overriding thresholds to [20] fires on its
// first request (450 >= 400) and not at the global 50; a key with an
// explicit empty list never fires even crossing 50; a plain key
// fires at the global 50 on its third request (1350 >= 1000).
func TestBudgetThresholdPerKeyOverride(t *testing.T) {
	hook, wait := collectEvents(t)
	defer hook.Close()
	srv := alertOverrideServer(t, config.Config{
		AlertWebhookURL: hook.URL, AlertThresholds: []int{50, 80, 100},
	}, store.NewMemory())

	early, _ := createKey(t, srv.URL,
		`{"name":"early","monthly_budget_usd":0.002,"alert_overrides":{"budget_thresholds":[20]}}`)
	muted, _ := createKey(t, srv.URL,
		`{"name":"muted","monthly_budget_usd":0.002,"alert_overrides":{"budget_thresholds":[]}}`)
	plain, _ := createKey(t, srv.URL, `{"name":"plain","monthly_budget_usd":0.002}`)
	for _, secret := range []string{early, muted, plain, early, muted, plain, early, muted, plain} {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("chat: %d %s", status, body)
		}
	}
	events := wait(2)
	if len(events) != 2 {
		t.Fatalf("events = %+v, want exactly 2 budget_threshold events", events)
	}
	byKey := map[string]alerts.Event{}
	for _, e := range events {
		if e.Type != "budget_threshold" || e.Period != "monthly" {
			t.Fatalf("event = %+v, want monthly budget_threshold", e)
		}
		byKey[e.KeyName] = e
	}
	if e := byKey["early"]; e.ThresholdPct != 20 || e.SpentMicroUSD != 450 {
		t.Fatalf("early event = %+v, want threshold 20 after first request", e)
	}
	if e := byKey["plain"]; e.ThresholdPct != 50 || e.SpentMicroUSD != 1350 {
		t.Fatalf("plain event = %+v, want global threshold 50", e)
	}
}

// A key with alert_overrides.webhook_url sends its alerts to its
// own endpoint instead of the global ALERT_WEBHOOK_URL; a key with
// webhook_url "" sends nowhere; a plain key still uses the global
// endpoint. Budget threshold 1% of a $0.01 monthly budget crosses
// on the first 450-micro-USD request.
func TestPerKeyWebhookURLRouting(t *testing.T) {
	globalHook, waitGlobal := collectEvents(t)
	defer globalHook.Close()
	ownHook, waitOwn := collectEvents(t)
	defer ownHook.Close()
	srv := alertOverrideServer(t, config.Config{
		AlertWebhookURL: globalHook.URL, AlertThresholds: []int{50, 80, 100},
		ForecastAlertPct: 0,
	}, store.NewMemory())

	own, _ := createKey(t, srv.URL,
		`{"name":"own","monthly_budget_usd":0.01,"alert_overrides":{"budget_thresholds":[1],"webhook_url":"`+ownHook.URL+`"}}`)
	muted, _ := createKey(t, srv.URL,
		`{"name":"muted","monthly_budget_usd":0.01,"alert_overrides":{"budget_thresholds":[1],"webhook_url":""}}`)
	plain, _ := createKey(t, srv.URL,
		`{"name":"plain","monthly_budget_usd":0.01,"alert_overrides":{"budget_thresholds":[1]}}`)
	for _, secret := range []string{own, muted, plain} {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("chat: %d %s", status, body)
		}
	}
	ownEvents := waitOwn(1)
	if len(ownEvents) != 1 || ownEvents[0].KeyName != "own" ||
		ownEvents[0].Type != "budget_threshold" {
		t.Fatalf("own webhook events = %+v, want 1 budget_threshold for own", ownEvents)
	}
	globalEvents := waitGlobal(1)
	if len(globalEvents) != 1 || globalEvents[0].KeyName != "plain" {
		t.Fatalf("global webhook events = %+v, want only plain (own rerouted, muted silent)", globalEvents)
	}
}

// Per-key webhook_url works with no global ALERT_WEBHOOK_URL at
// all: the key's own endpoint is the only destination.
func TestPerKeyWebhookURLWithoutGlobal(t *testing.T) {
	ownHook, waitOwn := collectEvents(t)
	defer ownHook.Close()
	srv := alertOverrideServer(t, config.Config{
		AlertThresholds: []int{50, 80, 100}, ForecastAlertPct: 0,
	}, store.NewMemory())

	own, _ := createKey(t, srv.URL,
		`{"name":"own","monthly_budget_usd":0.01,"alert_overrides":{"budget_thresholds":[1],"webhook_url":"`+ownHook.URL+`"}}`)
	if status, body := chat(t, srv.URL, own, chatBody); status != 200 {
		t.Fatalf("chat: %d %s", status, body)
	}
	events := waitOwn(1)
	if len(events) != 1 || events[0].KeyName != "own" ||
		events[0].Type != "budget_threshold" {
		t.Fatalf("events = %+v, want 1 budget_threshold for own", events)
	}
}

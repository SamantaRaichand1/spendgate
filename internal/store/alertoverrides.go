package store

import (
	"errors"
	"math"
	"net/url"
	"sort"
	"strings"
)

// AlertOverrides replaces individual global alert settings for one
// key. Every field is a pointer: nil inherits the global
// configuration (ALERT_THRESHOLDS / FORECAST_ALERT_PCT / ANOMALY_*),
// while a set value wins for this key only — including 0 (or an
// empty budget_thresholds list), which disables that alert
// for the key even when it is enabled globally. Conversely, a key
// can enable an alert the operator disabled globally by setting a
// non-zero value here (the remaining settings still inherit the
// global defaults).
type AlertOverrides struct {
	// ForecastAlertPct is the percent of the monthly budget the
	// projected month-end spend must cross to fire a
	// budget_forecast event. 0 disables forecast alerts for the
	// key; valid range 0..1000, mirroring FORECAST_ALERT_PCT.
	ForecastAlertPct *int `json:"forecast_alert_pct,omitempty"`
	// AnomalyMultiplier is how many times the average daily spend
	// over the baseline window today's spend must cross to fire a
	// spend_anomaly event. 0 disables anomaly alerts for the key;
	// any other value must be greater than 1, mirroring
	// ANOMALY_ALERT_MULTIPLIER.
	AnomalyMultiplier *float64 `json:"anomaly_multiplier,omitempty"`
	// AnomalyMinUSD is the floor today's spend must also reach
	// before an anomaly event fires, in USD. Mirrors
	// ANOMALY_MIN_USD; must be non-negative.
	AnomalyMinUSD *float64 `json:"anomaly_min_usd,omitempty"`
	// AnomalyBaselineDays is the number of previous UTC days the
	// anomaly baseline averages over. Valid range 1..90,
	// mirroring ANOMALY_BASELINE_DAYS.
	AnomalyBaselineDays *int `json:"anomaly_baseline_days,omitempty"`
	// BudgetThresholds replaces the global ALERT_THRESHOLDS list
	// for this key: the percents of the daily/monthly budget whose
	// crossing fires a budget_threshold event. A pointer so an
	// explicit empty list (disable budget-threshold alerts for the
	// key) is distinct from unset (inherit the global list). Each
	// percent must be in 1..100, mirroring ALERT_THRESHOLDS;
	// duplicates are dropped and the list is sorted.
	BudgetThresholds *[]int `json:"budget_thresholds,omitempty"`
	// WebhookURL replaces the global ALERT_WEBHOOK_URL as the
	// destination for this key's alert events (all three types):
	// the key's alerts go to its own endpoint instead of the
	// global one, still HMAC-signed with ALERT_WEBHOOK_SECRET
	// when that is set. A pointer so an explicit empty string
	// (send this key's alerts nowhere, even when a global webhook
	// is configured) is distinct from unset (inherit the global
	// URL). Conversely, a key can receive alerts at its own URL
	// even when no global webhook is configured. Must be an
	// http(s) URL when non-empty.
	WebhookURL *string `json:"webhook_url,omitempty"`
}

// NormalizeAlertOverrides validates overrides and collapses an
// all-unset value to nil, so "no overrides" has one representation
// (SQL NULL / omitted JSON) however the caller spelled it.
func NormalizeAlertOverrides(o *AlertOverrides) (*AlertOverrides, error) {
	if o == nil {
		return nil, nil
	}
	if o.ForecastAlertPct != nil &&
		(*o.ForecastAlertPct < 0 || *o.ForecastAlertPct > 1000) {
		return nil, errors.New("alert_overrides.forecast_alert_pct must be an integer in 0..1000 (0 disables)")
	}
	if o.AnomalyMultiplier != nil {
		m := *o.AnomalyMultiplier
		if math.IsNaN(m) || math.IsInf(m, 0) || (m != 0 && m <= 1) {
			return nil, errors.New("alert_overrides.anomaly_multiplier must be 0 (disabled) or greater than 1")
		}
	}
	if o.AnomalyMinUSD != nil {
		m := *o.AnomalyMinUSD
		if math.IsNaN(m) || math.IsInf(m, 0) || m < 0 {
			return nil, errors.New("alert_overrides.anomaly_min_usd must be a non-negative number")
		}
	}
	if o.AnomalyBaselineDays != nil &&
		(*o.AnomalyBaselineDays < 1 || *o.AnomalyBaselineDays > 90) {
		return nil, errors.New("alert_overrides.anomaly_baseline_days must be an integer in 1..90")
	}
	if o.BudgetThresholds != nil {
		seen := map[int]bool{}
		thresholds := []int{}
		for _, pct := range *o.BudgetThresholds {
			if pct < 1 || pct > 100 {
				return nil, errors.New("alert_overrides.budget_thresholds must be percents in 1..100 (empty list disables)")
			}
			if !seen[pct] {
				seen[pct] = true
				thresholds = append(thresholds, pct)
			}
		}
		sort.Ints(thresholds)
		o.BudgetThresholds = &thresholds
	}
	if o.WebhookURL != nil {
		trimmed := strings.TrimSpace(*o.WebhookURL)
		if trimmed != "" {
			u, err := url.Parse(trimmed)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
				u.Host == "" || len(trimmed) > 2048 {
				return nil, errors.New("alert_overrides.webhook_url must be an http(s) URL (empty string disables alerts for the key)")
			}
		}
		o.WebhookURL = &trimmed
	}
	if o.ForecastAlertPct == nil && o.AnomalyMultiplier == nil &&
		o.AnomalyMinUSD == nil && o.AnomalyBaselineDays == nil &&
		o.BudgetThresholds == nil && o.WebhookURL == nil {
		return nil, nil
	}
	return o, nil
}

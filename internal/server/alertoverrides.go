package server

import (
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// alertSettings is the effective forecast/anomaly configuration for
// one key: the global config with the key's AlertOverrides applied
// field by field. A set override wins even when it disables the
// alert (0) or enables one the operator disabled globally; unset
// fields inherit the global value (including its defaults, so a key
// that only sets anomaly_multiplier still gets the global baseline
// window and floor).
type alertSettings struct {
	webhookURL          string
	budgetThresholds    []int
	forecastAlertPct    int
	anomalyMultiplier   float64
	anomalyMinMicroUSD  int64
	anomalyBaselineDays int
}

func (s *Server) alertSettingsFor(key store.Key) alertSettings {
	out := alertSettings{
		webhookURL:          s.cfg.AlertWebhookURL,
		budgetThresholds:    s.cfg.AlertThresholds,
		forecastAlertPct:    s.cfg.ForecastAlertPct,
		anomalyMultiplier:   s.cfg.AnomalyMultiplier,
		anomalyMinMicroUSD:  s.cfg.AnomalyMinMicroUSD,
		anomalyBaselineDays: s.cfg.AnomalyBaselineDays,
	}
	o := key.AlertOverrides
	if o == nil {
		return out
	}
	if o.ForecastAlertPct != nil {
		out.forecastAlertPct = *o.ForecastAlertPct
	}
	if o.AnomalyMultiplier != nil {
		out.anomalyMultiplier = *o.AnomalyMultiplier
	}
	if o.AnomalyMinUSD != nil {
		out.anomalyMinMicroUSD = pricing.USDToMicro(*o.AnomalyMinUSD)
	}
	if o.AnomalyBaselineDays != nil {
		out.anomalyBaselineDays = *o.AnomalyBaselineDays
	}
	if o.WebhookURL != nil {
		// The key's own endpoint replaces the global one for
		// this key's events; an explicit empty string mutes
		// the key's alerts entirely.
		out.webhookURL = *o.WebhookURL
	}
	if o.BudgetThresholds != nil {
		// An explicit empty list disables budget-threshold alerts
		// for the key; a non-empty list replaces the global one.
		out.budgetThresholds = *o.BudgetThresholds
	}
	return out
}

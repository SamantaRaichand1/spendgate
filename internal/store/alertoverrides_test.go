package store

import (
	"math"
	"reflect"
	"testing"
)

func TestNormalizeAlertOverrides(t *testing.T) {
	if got, err := NormalizeAlertOverrides(nil); got != nil || err != nil {
		t.Fatalf("nil = %v, %v; want nil, nil", got, err)
	}
	if got, err := NormalizeAlertOverrides(&AlertOverrides{}); got != nil || err != nil {
		t.Fatalf("empty = %v, %v; want nil, nil", got, err)
	}
	zero := 0
	zeroF := 0.0
	// Explicit zeros are meaningful (disable for this key) and must
	// survive normalisation.
	got, err := NormalizeAlertOverrides(&AlertOverrides{
		ForecastAlertPct: &zero, AnomalyMultiplier: &zeroF,
	})
	if err != nil || got == nil || *got.ForecastAlertPct != 0 ||
		*got.AnomalyMultiplier != 0 {
		t.Fatalf("explicit zeros = %+v, %v", got, err)
	}

	// Budget thresholds are sorted and deduplicated; an explicit
	// empty list (disable for this key) survives normalisation
	// instead of collapsing to nil (inherit).
	thresholds := []int{90, 25, 90}
	got, err = NormalizeAlertOverrides(&AlertOverrides{BudgetThresholds: &thresholds})
	if err != nil || got == nil || got.BudgetThresholds == nil ||
		!reflect.DeepEqual(*got.BudgetThresholds, []int{25, 90}) {
		t.Fatalf("budget thresholds = %+v, %v", got, err)
	}
	none := []int{}
	got, err = NormalizeAlertOverrides(&AlertOverrides{BudgetThresholds: &none})
	if err != nil || got == nil || got.BudgetThresholds == nil ||
		len(*got.BudgetThresholds) != 0 {
		t.Fatalf("empty budget thresholds = %+v, %v", got, err)
	}

	badPct, pct := -1, 1001
	one, neg := 1.0, -0.5
	nan, inf := math.NaN(), math.Inf(1)
	badDays, days := 0, 91
	// webhook_url: a valid URL is trimmed and kept, an explicit
	// empty string (mute this key) survives instead of collapsing
	// to nil (inherit the global URL).
	hook := "  https://example.com/hook  "
	got, err = NormalizeAlertOverrides(&AlertOverrides{WebhookURL: &hook})
	if err != nil || got == nil || got.WebhookURL == nil ||
		*got.WebhookURL != "https://example.com/hook" {
		t.Fatalf("webhook_url = %+v, %v", got, err)
	}
	empty := ""
	got, err = NormalizeAlertOverrides(&AlertOverrides{WebhookURL: &empty})
	if err != nil || got == nil || got.WebhookURL == nil ||
		*got.WebhookURL != "" {
		t.Fatalf("empty webhook_url = %+v, %v", got, err)
	}

	zeroPct, overPct := []int{0}, []int{101}
	ftp, noHost := "ftp://example.com/hook", "https:///no-host"
	for name, o := range map[string]*AlertOverrides{
		"forecast negative":  {ForecastAlertPct: &badPct},
		"forecast too large": {ForecastAlertPct: &pct},
		"multiplier one":     {AnomalyMultiplier: &one},
		"multiplier NaN":     {AnomalyMultiplier: &nan},
		"min negative":       {AnomalyMinUSD: &neg},
		"min infinite":       {AnomalyMinUSD: &inf},
		"baseline zero":      {AnomalyBaselineDays: &badDays},
		"baseline too large": {AnomalyBaselineDays: &days},
		"threshold zero":     {BudgetThresholds: &zeroPct},
		"threshold over 100": {BudgetThresholds: &overPct},
		"webhook ftp scheme": {WebhookURL: &ftp},
		"webhook no host":    {WebhookURL: &noHost},
	} {
		if _, err := NormalizeAlertOverrides(o); err == nil {
			t.Fatalf("%s: want error, got nil", name)
		}
	}
}

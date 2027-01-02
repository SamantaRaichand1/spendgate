package store

import (
	"math"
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

	badPct, pct := -1, 1001
	one, neg := 1.0, -0.5
	nan, inf := math.NaN(), math.Inf(1)
	badDays, days := 0, 91
	for name, o := range map[string]*AlertOverrides{
		"forecast negative":  {ForecastAlertPct: &badPct},
		"forecast too large": {ForecastAlertPct: &pct},
		"multiplier one":     {AnomalyMultiplier: &one},
		"multiplier NaN":     {AnomalyMultiplier: &nan},
		"min negative":       {AnomalyMinUSD: &neg},
		"min infinite":       {AnomalyMinUSD: &inf},
		"baseline zero":      {AnomalyBaselineDays: &badDays},
		"baseline too large": {AnomalyBaselineDays: &days},
	} {
		if _, err := NormalizeAlertOverrides(o); err == nil {
			t.Fatalf("%s: want error, got nil", name)
		}
	}
}

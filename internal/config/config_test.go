package config

import "testing"

func TestAlertConfigFromEnv(t *testing.T) {
	t.Setenv("UPSTREAM_API_KEY", "sk-test")
	t.Setenv("ALERT_WEBHOOK_URL", "https://hooks.example.com/spendgate")
	t.Setenv("ALERT_THRESHOLDS", "100,50,80,50")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	want := []int{50, 80, 100}
	if len(c.AlertThresholds) != len(want) {
		t.Fatalf("thresholds = %v, want %v", c.AlertThresholds, want)
	}
	for i := range want {
		if c.AlertThresholds[i] != want[i] {
			t.Fatalf("thresholds = %v, want %v", c.AlertThresholds, want)
		}
	}
}

func TestAlertConfigRejectsBadValues(t *testing.T) {
	t.Setenv("UPSTREAM_API_KEY", "sk-test")
	t.Setenv("ALERT_THRESHOLDS", "0,101")
	if _, err := FromEnv(); err == nil {
		t.Fatal("expected error for out-of-range thresholds")
	}
	t.Setenv("ALERT_THRESHOLDS", "80")
	t.Setenv("ALERT_WEBHOOK_URL", "ftp://example.com/hook")
	if _, err := FromEnv(); err == nil {
		t.Fatal("expected error for non-http webhook URL")
	}
}

func TestAnthropicOnlyConfig(t *testing.T) {
	t.Setenv("UPSTREAM_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.AnthropicBaseURL != "https://api.anthropic.com" {
		t.Fatalf("AnthropicBaseURL = %q", c.AnthropicBaseURL)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	if _, err := FromEnv(); err == nil {
		t.Fatal("expected error when no provider key is set")
	}
}

func TestAnomalyConfigFromEnv(t *testing.T) {
	t.Setenv("UPSTREAM_API_KEY", "sk-test")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.AnomalyMultiplier != 3 || c.AnomalyMinMicroUSD != 1_000_000 || c.AnomalyBaselineDays != 7 {
		t.Fatalf("defaults = %v/%d/%d, want 3/1000000/7",
			c.AnomalyMultiplier, c.AnomalyMinMicroUSD, c.AnomalyBaselineDays)
	}
	t.Setenv("ANOMALY_ALERT_MULTIPLIER", "2.5")
	t.Setenv("ANOMALY_MIN_USD", "0.25")
	t.Setenv("ANOMALY_BASELINE_DAYS", "14")
	c, err = FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.AnomalyMultiplier != 2.5 || c.AnomalyMinMicroUSD != 250_000 || c.AnomalyBaselineDays != 14 {
		t.Fatalf("parsed = %v/%d/%d, want 2.5/250000/14",
			c.AnomalyMultiplier, c.AnomalyMinMicroUSD, c.AnomalyBaselineDays)
	}
	t.Setenv("ANOMALY_ALERT_MULTIPLIER", "0") // disabled is valid
	if c, err = FromEnv(); err != nil || c.AnomalyMultiplier != 0 {
		t.Fatalf("disabled: %v %v", c.AnomalyMultiplier, err)
	}
	for _, bad := range []struct{ k, v string }{
		{"ANOMALY_ALERT_MULTIPLIER", "1"},
		{"ANOMALY_ALERT_MULTIPLIER", "-2"},
		{"ANOMALY_MIN_USD", "-1"},
		{"ANOMALY_BASELINE_DAYS", "0"},
		{"ANOMALY_BASELINE_DAYS", "91"},
	} {
		t.Setenv("ANOMALY_ALERT_MULTIPLIER", "3")
		t.Setenv("ANOMALY_MIN_USD", "1")
		t.Setenv("ANOMALY_BASELINE_DAYS", "7")
		t.Setenv(bad.k, bad.v)
		if _, err := FromEnv(); err == nil {
			t.Fatalf("expected error for %s=%s", bad.k, bad.v)
		}
	}
}

func TestForecastAlertConfigFromEnv(t *testing.T) {
	t.Setenv("UPSTREAM_API_KEY", "sk-test")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.ForecastAlertPct != 100 {
		t.Fatalf("default ForecastAlertPct = %d, want 100", c.ForecastAlertPct)
	}
	t.Setenv("FORECAST_ALERT_PCT", "80")
	if c, err = FromEnv(); err != nil || c.ForecastAlertPct != 80 {
		t.Fatalf("FORECAST_ALERT_PCT=80: %+v, %v", c.ForecastAlertPct, err)
	}
	t.Setenv("FORECAST_ALERT_PCT", "0")
	if c, err = FromEnv(); err != nil || c.ForecastAlertPct != 0 {
		t.Fatalf("FORECAST_ALERT_PCT=0: %+v, %v", c.ForecastAlertPct, err)
	}
	for _, bad := range []string{"-1", "1001", "soon"} {
		t.Setenv("FORECAST_ALERT_PCT", bad)
		if _, err := FromEnv(); err == nil {
			t.Fatalf("expected error for FORECAST_ALERT_PCT=%s", bad)
		}
	}
}

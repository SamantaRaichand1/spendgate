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

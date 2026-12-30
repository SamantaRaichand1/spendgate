// Package config loads spendgate configuration from the environment.
package config

import (
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr            string
	UpstreamBaseURL string
	UpstreamAPIKey  string
	// AnthropicBaseURL / AnthropicAPIKey configure the Anthropic-native
	// /v1/messages proxy. AnthropicAPIKey empty disables that route
	// (503); at least one of the two provider keys must be set.
	AnthropicBaseURL  string
	AnthropicAPIKey   string
	AdminToken        string
	DatabaseURL       string
	PricingFile       string
	PricingJSON       string
	BootstrapKeys     string
	MaxBodyBytes      int64
	UpstreamTimeout   time.Duration
	InjectStreamUsage bool
	// ReserveOutputTokens is the output-token estimate reserved against
	// the budget when a request sets no max_tokens.
	ReserveOutputTokens int64
	// AlertWebhookURL, when set, receives a JSON POST each time a key's
	// daily/monthly spend crosses one of AlertThresholds (percent of
	// budget). AlertWebhookSecret, when set, HMAC-signs the body.
	AlertWebhookURL    string
	AlertWebhookSecret string
	AlertThresholds    []int
	// TrustProxyHeaders makes per-key IP allowlists evaluate the
	// first X-Forwarded-For entry instead of the TCP peer. Only
	// enable behind a proxy that sets/overwrites that header;
	// otherwise clients can spoof their source IP.
	TrustProxyHeaders bool
}

func FromEnv() (Config, error) {
	c := Config{
		Addr:                envOr("ADDR", ":8080"),
		UpstreamBaseURL:     strings.TrimRight(envOr("UPSTREAM_BASE_URL", "https://api.openai.com"), "/"),
		UpstreamAPIKey:      os.Getenv("UPSTREAM_API_KEY"),
		AnthropicBaseURL:    strings.TrimRight(envOr("ANTHROPIC_BASE_URL", "https://api.anthropic.com"), "/"),
		AnthropicAPIKey:     os.Getenv("ANTHROPIC_API_KEY"),
		AdminToken:          os.Getenv("ADMIN_TOKEN"),
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		PricingFile:         os.Getenv("PRICING_FILE"),
		PricingJSON:         os.Getenv("PRICING_JSON"),
		BootstrapKeys:       os.Getenv("SPENDGATE_KEYS"),
		MaxBodyBytes:        10 << 20,
		UpstreamTimeout:     120 * time.Second,
		InjectStreamUsage:   true,
		ReserveOutputTokens: 1024,
		AlertWebhookURL:     os.Getenv("ALERT_WEBHOOK_URL"),
		AlertWebhookSecret:  os.Getenv("ALERT_WEBHOOK_SECRET"),
		AlertThresholds:     []int{50, 80, 100},
	}
	if v := os.Getenv("PORT"); v != "" {
		c.Addr = ":" + v
	}
	var err error
	if v := os.Getenv("MAX_BODY_BYTES"); v != "" {
		if c.MaxBodyBytes, err = strconv.ParseInt(v, 10, 64); err != nil || c.MaxBodyBytes <= 0 {
			return c, fmt.Errorf("MAX_BODY_BYTES must be a positive integer")
		}
	}
	if v := os.Getenv("UPSTREAM_TIMEOUT_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return c, fmt.Errorf("UPSTREAM_TIMEOUT_SECONDS must be a positive integer")
		}
		c.UpstreamTimeout = time.Duration(n) * time.Second
	}
	if v := os.Getenv("INJECT_STREAM_USAGE"); v != "" {
		if c.InjectStreamUsage, err = strconv.ParseBool(v); err != nil {
			return c, fmt.Errorf("INJECT_STREAM_USAGE must be true or false")
		}
	}
	if v := os.Getenv("RESERVE_OUTPUT_TOKENS"); v != "" {
		if c.ReserveOutputTokens, err = strconv.ParseInt(v, 10, 64); err != nil || c.ReserveOutputTokens < 0 {
			return c, fmt.Errorf("RESERVE_OUTPUT_TOKENS must be a non-negative integer")
		}
	}
	if v := os.Getenv("ALERT_THRESHOLDS"); v != "" {
		thresholds, err := parseThresholds(v)
		if err != nil {
			return c, err
		}
		c.AlertThresholds = thresholds
	}
	if v := os.Getenv("TRUST_PROXY_HEADERS"); v != "" {
		if c.TrustProxyHeaders, err = strconv.ParseBool(v); err != nil {
			return c, fmt.Errorf("TRUST_PROXY_HEADERS must be true or false")
		}
	}
	if c.AlertWebhookURL != "" {
		u, err := url.Parse(c.AlertWebhookURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return c, fmt.Errorf("ALERT_WEBHOOK_URL must be an http(s) URL")
		}
	}
	if c.UpstreamAPIKey == "" && c.AnthropicAPIKey == "" {
		return c, fmt.Errorf("UPSTREAM_API_KEY and/or ANTHROPIC_API_KEY is required")
	}
	return c, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// parseThresholds parses "50,80,100" into sorted unique percents in 1..100.
func parseThresholds(v string) ([]int, error) {
	seen := map[int]bool{}
	var out []int
	for _, part := range strings.Split(v, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > 100 {
			return nil, fmt.Errorf("ALERT_THRESHOLDS must be comma-separated percents in 1..100")
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out, nil
}

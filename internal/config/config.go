// Package config loads spendgate configuration from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr              string
	UpstreamBaseURL   string
	UpstreamAPIKey    string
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
}

func FromEnv() (Config, error) {
	c := Config{
		Addr:                envOr("ADDR", ":8080"),
		UpstreamBaseURL:     strings.TrimRight(envOr("UPSTREAM_BASE_URL", "https://api.openai.com"), "/"),
		UpstreamAPIKey:      os.Getenv("UPSTREAM_API_KEY"),
		AdminToken:          os.Getenv("ADMIN_TOKEN"),
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		PricingFile:         os.Getenv("PRICING_FILE"),
		PricingJSON:         os.Getenv("PRICING_JSON"),
		BootstrapKeys:       os.Getenv("SPENDGATE_KEYS"),
		MaxBodyBytes:        10 << 20,
		UpstreamTimeout:     120 * time.Second,
		InjectStreamUsage:   true,
		ReserveOutputTokens: 1024,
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
	if c.UpstreamAPIKey == "" {
		return c, fmt.Errorf("UPSTREAM_API_KEY is required")
	}
	return c, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

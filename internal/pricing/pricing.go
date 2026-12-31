// Package pricing converts token usage to money.
//
// All money inside spendgate is int64 micro-USD (1 USD = 1_000_000), so
// budget arithmetic never accumulates float error. A price quoted as
// USD per 1M tokens is numerically equal to micro-USD per token, which
// keeps the conversion exact up to a single rounding step.
package pricing

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

// ModelPrice is the USD price per 1M input / output tokens.
type ModelPrice struct {
	InputPer1M  float64 `json:"input_per_1m"`
	OutputPer1M float64 `json:"output_per_1m"`
}

// Table maps model names to prices. Lookup is exact first, then the
// longest configured prefix, so dated snapshots (gpt-4o-2024-08-06)
// inherit the base model's price.
type Table struct {
	models map[string]ModelPrice
}

func New(models map[string]ModelPrice) *Table {
	m := make(map[string]ModelPrice, len(models))
	for k, v := range models {
		m[strings.ToLower(k)] = v
	}
	return &Table{models: m}
}

// Default returns built-in prices for common models. Prices change;
// operators should override with PRICING_FILE / PRICING_JSON and verify
// against their provider's current price list.
func Default() *Table {
	return New(map[string]ModelPrice{
		"gpt-4o":           {InputPer1M: 2.50, OutputPer1M: 10.00},
		"gpt-4o-mini":      {InputPer1M: 0.15, OutputPer1M: 0.60},
		"gpt-4.1":          {InputPer1M: 2.00, OutputPer1M: 8.00},
		"gpt-4.1-mini":     {InputPer1M: 0.40, OutputPer1M: 1.60},
		"gpt-4.1-nano":     {InputPer1M: 0.10, OutputPer1M: 0.40},
		"o4-mini":          {InputPer1M: 1.10, OutputPer1M: 4.40},
		"claude-sonnet-4":  {InputPer1M: 3.00, OutputPer1M: 15.00},
		"claude-haiku-4-5": {InputPer1M: 1.00, OutputPer1M: 5.00},
		"claude-haiku-3-5": {InputPer1M: 0.80, OutputPer1M: 4.00},
		// Embedding models bill input tokens only; output rate unused.
		"text-embedding-3-small": {InputPer1M: 0.02},
		"text-embedding-3-large": {InputPer1M: 0.13},
		"text-embedding-ada-002": {InputPer1M: 0.10},
	})
}

// LoadFile reads {"model": {"input_per_1m": x, "output_per_1m": y}} JSON
// and merges it over the defaults.
func (t *Table) LoadFile(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return t.LoadJSON(b)
}

func (t *Table) LoadJSON(b []byte) error {
	var m map[string]ModelPrice
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("parse pricing: %w", err)
	}
	for k, v := range m {
		if v.InputPer1M < 0 || v.OutputPer1M < 0 {
			return fmt.Errorf("pricing for %q must not be negative", k)
		}
		t.models[strings.ToLower(k)] = v
	}
	return nil
}

// MaxOverrides bounds per-key price overrides so a key cannot carry an
// unbounded pricing table.
const MaxOverrides = 100

// NormalizeOverrides validates per-key price overrides and returns them
// keyed by lower-cased model name, matching Table lookup. Empty input
// returns nil. Prices must be finite and non-negative; a zero price is
// allowed (a negotiated free model) and still counts as priced.
func NormalizeOverrides(in map[string]ModelPrice) (map[string]ModelPrice, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > MaxOverrides {
		return nil, fmt.Errorf("at most %d price overrides per key", MaxOverrides)
	}
	out := make(map[string]ModelPrice, len(in))
	for model, p := range in {
		name := strings.ToLower(strings.TrimSpace(model))
		if name == "" {
			return nil, fmt.Errorf("price override model name must not be empty")
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate price override for %q", name)
		}
		for _, v := range []float64{p.InputPer1M, p.OutputPer1M} {
			if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("price override for %q must be finite and non-negative", name)
			}
		}
		out[name] = p
	}
	return out, nil
}

// WithOverrides returns a table where overrides win over this table's
// prices, including pricing models this table does not know. The
// receiver is unchanged; with no overrides it returns the receiver.
// Override keys are lower-cased; exact-then-longest-prefix lookup
// applies across the merged table, so an override for a base model
// also covers its dated snapshots unless a longer entry matches.
func (t *Table) WithOverrides(overrides map[string]ModelPrice) *Table {
	if len(overrides) == 0 {
		return t
	}
	m := make(map[string]ModelPrice, len(t.models)+len(overrides))
	for k, v := range t.models {
		m[k] = v
	}
	for k, v := range overrides {
		m[strings.ToLower(k)] = v
	}
	return &Table{models: m}
}

func (t *Table) Lookup(model string) (ModelPrice, bool) {
	m := strings.ToLower(model)
	if p, ok := t.models[m]; ok {
		return p, true
	}
	best := ""
	for k := range t.models {
		if strings.HasPrefix(m, k) && len(k) > len(best) {
			best = k
		}
	}
	if best == "" {
		return ModelPrice{}, false
	}
	return t.models[best], true
}

// CostMicro returns the cost in micro-USD. ok=false means the model is
// unpriced; cost is then 0 and callers must flag the entry estimated.
func (t *Table) CostMicro(model string, promptTokens, completionTokens int64) (int64, bool) {
	p, ok := t.Lookup(model)
	if !ok {
		return 0, false
	}
	return int64(math.Round(float64(promptTokens)*p.InputPer1M +
		float64(completionTokens)*p.OutputPer1M)), true
}

// Anthropic prompt-cache multipliers relative to the input price:
// 5-minute cache creation 1.25x, 1-hour cache creation 2x, cache
// reads 0.1x. Verify against Anthropic's current pricing page.
const (
	CacheCreate5mMultiplier = 1.25
	CacheCreate1hMultiplier = 2.0
	CacheReadMultiplier     = 0.1
)

// CostMicroWithCache is CostMicro plus Anthropic cache-token classes.
// inputTokens excludes cache tokens, matching Anthropic's usage shape.
func (t *Table) CostMicroWithCache(model string, inputTokens,
	cacheCreate5mTokens, cacheCreate1hTokens, cacheReadTokens,
	outputTokens int64) (int64, bool) {
	p, ok := t.Lookup(model)
	if !ok {
		return 0, false
	}
	return int64(math.Round(
		float64(inputTokens)*p.InputPer1M +
			float64(cacheCreate5mTokens)*p.InputPer1M*CacheCreate5mMultiplier +
			float64(cacheCreate1hTokens)*p.InputPer1M*CacheCreate1hMultiplier +
			float64(cacheReadTokens)*p.InputPer1M*CacheReadMultiplier +
			float64(outputTokens)*p.OutputPer1M)), true
}

// Models lists configured model names, sorted.
func (t *Table) Models() []string {
	out := make([]string, 0, len(t.models))
	for k := range t.models {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// USDToMicro converts a USD amount (config/admin input) to micro-USD.
func USDToMicro(usd float64) int64 { return int64(math.Round(usd * 1_000_000)) }

// MicroToUSD converts micro-USD back for display/API output.
func MicroToUSD(micro int64) float64 { return float64(micro) / 1_000_000 }

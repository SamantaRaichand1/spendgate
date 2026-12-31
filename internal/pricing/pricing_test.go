package pricing

import (
	"fmt"
	"math"
	"testing"
)

func TestCostMicro(t *testing.T) {
	tab := Default()
	// gpt-4o-mini: $0.15/1M in, $0.60/1M out.
	// 1000 in + 500 out = 150 + 300 = 450 micro-USD = $0.00045.
	cost, ok := tab.CostMicro("gpt-4o-mini", 1000, 500)
	if !ok || cost != 450 {
		t.Fatalf("cost=%d ok=%v, want 450 true", cost, ok)
	}
	// Dated snapshot inherits base price via longest prefix.
	cost, ok = tab.CostMicro("gpt-4o-mini-2024-07-18", 1000, 0)
	if !ok || cost != 150 {
		t.Fatalf("snapshot cost=%d ok=%v, want 150 true", cost, ok)
	}
	if _, ok := tab.CostMicro("unknown-model", 100, 100); ok {
		t.Fatal("unknown model must be unpriced")
	}
}

func TestLoadJSONOverrides(t *testing.T) {
	tab := Default()
	if err := tab.LoadJSON([]byte(`{"my-model":{"input_per_1m":1,"output_per_1m":2}}`)); err != nil {
		t.Fatal(err)
	}
	cost, ok := tab.CostMicro("my-model", 1_000_000, 1_000_000)
	if !ok || cost != 3_000_000 {
		t.Fatalf("cost=%d ok=%v, want 3000000 true", cost, ok)
	}
	if err := tab.LoadJSON([]byte(`{"bad":{"input_per_1m":-1,"output_per_1m":0}}`)); err == nil {
		t.Fatal("negative price must be rejected")
	}
}

func TestUSDConversion(t *testing.T) {
	if USDToMicro(19.99) != 19_990_000 {
		t.Fatal("USDToMicro")
	}
	if MicroToUSD(19_990_000) != 19.99 {
		t.Fatal("MicroToUSD")
	}
}

func TestCostMicroWithCache(t *testing.T) {
	tab := Default()
	// claude-sonnet-4: $3/$15 per 1M. 1000 in, 100 5m-create,
	// 100 1h-create, 400 cache-read, 500 out.
	cost, ok := tab.CostMicroWithCache("claude-sonnet-4-5", 1000, 100, 100, 400, 500)
	if !ok || cost != 11595 {
		t.Fatalf("cost=%d ok=%v, want 11595 true", cost, ok)
	}
	if _, ok := tab.CostMicroWithCache("unknown-model", 1, 1, 1, 1, 1); ok {
		t.Fatal("unknown model must be unpriced")
	}
}

func TestWithOverrides(t *testing.T) {
	base := Default()
	eff := base.WithOverrides(map[string]ModelPrice{
		"GPT-4o":       {InputPer1M: 1, OutputPer1M: 4},
		"internal-llm": {InputPer1M: 0, OutputPer1M: 0},
	})
	if cost, ok := eff.CostMicro("gpt-4o", 1000, 500); !ok || cost != 3000 {
		t.Fatalf("override cost = %d ok=%v, want 3000 true", cost, ok)
	}
	// Dated snapshot inherits the override via prefix lookup.
	if cost, ok := eff.CostMicro("gpt-4o-2024-08-06", 1000, 500); !ok || cost != 3000 {
		t.Fatalf("snapshot cost = %d ok=%v, want 3000 true", cost, ok)
	}
	// A zero override still counts as priced.
	if cost, ok := eff.CostMicro("internal-llm-1", 1000, 500); !ok || cost != 0 {
		t.Fatalf("zero override = %d ok=%v, want 0 true", cost, ok)
	}
	// Receiver unchanged; no overrides returns the receiver.
	if cost, _ := base.CostMicro("gpt-4o", 1000, 500); cost != 7500 {
		t.Fatalf("base cost = %d, want 7500", cost)
	}
	if base.WithOverrides(nil) != base {
		t.Fatal("WithOverrides(nil) should return the receiver")
	}
}

func TestNormalizeOverrides(t *testing.T) {
	out, err := NormalizeOverrides(map[string]ModelPrice{" GPT-4o ": {InputPer1M: 1, OutputPer1M: 2}})
	if err != nil || out["gpt-4o"].InputPer1M != 1 {
		t.Fatalf("normalize = %v %v", out, err)
	}
	if out, err := NormalizeOverrides(nil); out != nil || err != nil {
		t.Fatalf("nil = %v %v, want nil nil", out, err)
	}
	bad := []map[string]ModelPrice{
		{"gpt-4o": {InputPer1M: -1}},
		{"gpt-4o": {OutputPer1M: math.Inf(1)}},
		{"": {InputPer1M: 1}},
		{"gpt-4o": {InputPer1M: 1}, "GPT-4O": {InputPer1M: 2}},
	}
	for _, in := range bad {
		if _, err := NormalizeOverrides(in); err == nil {
			t.Fatalf("NormalizeOverrides(%v) should fail", in)
		}
	}
	many := make(map[string]ModelPrice, MaxOverrides+1)
	for i := 0; i <= MaxOverrides; i++ {
		many[fmt.Sprintf("model-%d", i)] = ModelPrice{InputPer1M: 1}
	}
	if _, err := NormalizeOverrides(many); err == nil {
		t.Fatal("over-limit overrides should fail")
	}
}

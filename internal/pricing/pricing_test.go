package pricing

import "testing"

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

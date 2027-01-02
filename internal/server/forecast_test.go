package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// Mid-month, steady spend: Jan 16 00:00 UTC, 15 days elapsed, 16
// remaining, $15 spent this month ($1/day MTD), $14 in trailing 7d
// ($2/day recent). Headline uses trailing: 15 + 2*16 = $47.
func TestComputeForecastTrailingBasis(t *testing.T) {
	now := time.Date(2027, 1, 16, 0, 0, 0, 0, time.UTC)
	f := computeForecast(now, 40_000_000, 15_000_000, 14_000_000,
		now.AddDate(0, -2, 0))
	if f.Basis != "trailing_7d" || f.DailyVelocityMicroUSD != 2_000_000 ||
		f.MonthToDateVelocityMicroUSD != 1_000_000 ||
		f.Trailing7DayVelocityMicroUSD != 2_000_000 {
		t.Fatalf("velocities = %+v", f)
	}
	if f.ProjectedMonthEndMicroUSD != 47_000_000 ||
		f.ProjectedMonthEndMonthToDate != 31_000_000 ||
		f.ProjectedMonthEndTrailing7Day != 47_000_000 {
		t.Fatalf("projections = %+v", f)
	}
	if f.DaysElapsed != 15 || f.DaysRemaining != 16 || f.Confidence != "high" {
		t.Fatalf("days/confidence = %+v", f)
	}
	if !f.WillExceedBudget || f.AlreadyExhausted {
		t.Fatalf("budget flags = %+v", f)
	}
	if f.ProjectedPctOfBudget == nil || *f.ProjectedPctOfBudget != 117.5 {
		t.Fatalf("pct = %v", f.ProjectedPctOfBudget)
	}
	// $25 of budget left at $2/day exhausts in 12.5 days: Jan 28 12:00.
	want := time.Date(2027, 1, 28, 12, 0, 0, 0, time.UTC)
	if f.BudgetExhaustionAt == nil || !f.BudgetExhaustionAt.Equal(want) {
		t.Fatalf("exhaustion = %v, want %v", f.BudgetExhaustionAt, want)
	}
}

// No trailing spend (idle key, or spend only early in the month):
// headline falls back to month-to-date velocity.
func TestComputeForecastMonthToDateFallback(t *testing.T) {
	now := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC) // 10 elapsed, 21 left
	f := computeForecast(now, 0, 10_000_000, 0, now.AddDate(0, -1, 0))
	if f.Basis != "month_to_date" || f.ProjectedMonthEndMicroUSD != 31_000_000 {
		t.Fatalf("forecast = %+v", f)
	}
	if f.ProjectedPctOfBudget != nil || f.WillExceedBudget ||
		f.BudgetExhaustionAt != nil {
		t.Fatalf("unlimited budget must omit pct/exhaustion: %+v", f)
	}
}

// A key created 2 days ago with $4 trailing spend has a $2/day
// recent velocity, not $4/7 — the denominator is its age.
func TestComputeForecastYoungKeyTrailingDenominator(t *testing.T) {
	now := time.Date(2027, 1, 16, 0, 0, 0, 0, time.UTC)
	f := computeForecast(now, 0, 4_000_000, 4_000_000, now.AddDate(0, 0, -2))
	if f.Trailing7DayVelocityMicroUSD != 2_000_000 {
		t.Fatalf("trailing velocity = %d, want 2000000", f.Trailing7DayVelocityMicroUSD)
	}
}

// First hour of the month: velocity is floored at a 1-day
// denominator (not the true minutes) and confidence is low.
func TestComputeForecastEarlyMonthFloorAndConfidence(t *testing.T) {
	now := time.Date(2027, 2, 1, 0, 10, 0, 0, time.UTC)
	f := computeForecast(now, 0, 100_000, 0, now.AddDate(0, -1, 0))
	if f.MonthToDateVelocityMicroUSD != 100_000 { // $0.10 over a floored 1 day
		t.Fatalf("mtd velocity = %d, want 100000", f.MonthToDateVelocityMicroUSD)
	}
	if f.Confidence != "low" {
		t.Fatalf("confidence = %q, want low", f.Confidence)
	}
}

// Already over budget: flags say so and no exhaustion time is
// invented. Zero velocity never exhausts.
func TestComputeForecastExhaustedAndZeroVelocity(t *testing.T) {
	now := time.Date(2027, 1, 16, 0, 0, 0, 0, time.UTC)
	f := computeForecast(now, 10_000_000, 12_000_000, 7_000_000, now.AddDate(0, -1, 0))
	if !f.AlreadyExhausted || !f.WillExceedBudget || f.BudgetExhaustionAt != nil {
		t.Fatalf("exhausted forecast = %+v", f)
	}
	f = computeForecast(now, 10_000_000, 0, 0, now.AddDate(0, -1, 0))
	if f.ProjectedMonthEndMicroUSD != 0 || f.WillExceedBudget ||
		f.BudgetExhaustionAt != nil || f.DailyVelocityMicroUSD != 0 {
		t.Fatalf("zero forecast = %+v", f)
	}
}

// Exhaustion after month-end is not reported: the budget resets
// first.
func TestComputeForecastExhaustionAfterMonthEndOmitted(t *testing.T) {
	now := time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC) // 2 days left
	f := computeForecast(now, 100_000_000, 29_000_000, 7_000_000, now.AddDate(0, -1, 0))
	if f.BudgetExhaustionAt != nil || f.WillExceedBudget {
		t.Fatalf("forecast = %+v", f)
	}
}

func TestKeyForecastEndpointAndSummary(t *testing.T) {
	now := time.Date(2027, 1, 16, 0, 0, 0, 0, time.UTC)
	st := store.NewMemory()
	cfg := config.Config{
		UpstreamBaseURL: "http://127.0.0.1:1", UpstreamAPIKey: "upstream-secret",
		AdminToken: "admin-token", MaxBodyBytes: 1 << 20,
		UpstreamTimeout: 10 * time.Second, InjectStreamUsage: true,
		ReserveOutputTokens: 1024,
	}
	s := New(cfg, st, pricing.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.now = func() time.Time { return now }
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	id := store.NewID("key_")
	if err := st.CreateKey(context.Background(), store.Key{
		ID: id, Name: "fc", Hash: store.HashSecret("sg-test"),
		Prefix: "sg-test", MonthlyBudgetMicro: 40_000_000,
		CreatedAt: now.AddDate(0, -2, 0),
	}); err != nil {
		t.Fatal(err)
	}
	// $1 on Jan 2 (month only) + $14 on Jan 15 (month + trailing).
	for _, e := range []store.Usage{
		{ID: store.NewID("use_"), KeyID: id, Model: "gpt-4o-mini",
			CostMicro: 1_000_000, Status: 200,
			CreatedAt: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)},
		{ID: store.NewID("use_"), KeyID: id, Model: "gpt-4o-mini",
			CostMicro: 14_000_000, Status: 200,
			CreatedAt: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)},
	} {
		if err := st.RecordUsage(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}

	get := func(path string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer admin-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	status, out := get("/admin/keys/" + id + "/forecast")
	if status != 200 {
		t.Fatalf("forecast status = %d (%v)", status, out)
	}
	fc, _ := out["forecast"].(map[string]any)
	if fc["projected_month_end_micro_usd"] != float64(47_000_000) ||
		fc["basis"] != "trailing_7d" || fc["will_exceed_budget"] != true {
		t.Fatalf("forecast = %v", fc)
	}

	if status, _ := get("/admin/keys/key_missing/forecast"); status != 404 {
		t.Fatalf("missing key status = %d, want 404", status)
	}

	// The same forecast rides along in the summary key views the
	// dashboard renders.
	status, out = get("/admin/summary")
	if status != 200 {
		t.Fatalf("summary status = %d", status)
	}
	keys, _ := out["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("summary keys = %v", out["keys"])
	}
	k0, _ := keys[0].(map[string]any)
	kfc, _ := k0["forecast"].(map[string]any)
	if kfc["projected_month_end_micro_usd"] != float64(47_000_000) {
		t.Fatalf("summary forecast = %v", kfc)
	}
}

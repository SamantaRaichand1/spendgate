package store

import (
	"context"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/pricing"
)

// Integration test: set TEST_DATABASE_URL to a disposable Postgres.
func TestPostgresStore(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	st, err := NewPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Idempotent schema: second construction must also succeed.
	st2, err := NewPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()

	secret, _ := NewSecret()
	expiry := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	key := Key{ID: NewID("key_"), Name: "pg-test", Hash: HashSecret(secret),
		Prefix: secret[:10], MonthlyBudgetMicro: 10_000_000, RPM: 60,
		MaxOutputTokens: 2000, DailyTokenBudget: 2000, MonthlyTokenBudget: 100_000,
		AllowedModels:  []string{"gpt-4o-mini"},
		AllowedIPs:     []string{"203.0.113.0/24"},
		ExpiresAt:      &expiry,
		PriceOverrides: map[string]pricing.ModelPrice{"gpt-4o-mini": {InputPer1M: 0.1, OutputPer1M: 0.4}},
		AlertOverrides: &AlertOverrides{
			ForecastAlertPct: intPtr(80), AnomalyMultiplier: floatPtr(0),
			BudgetThresholds: &[]int{25, 90},
			WebhookURL:       strPtr("https://example.com/hook"),
		},
		CreatedAt: time.Now()}
	if err := st.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetKeyByHash(ctx, key.Hash)
	if err != nil || got.Name != "pg-test" || len(got.AllowedModels) != 1 ||
		got.MaxOutputTokens != 2000 || got.DailyTokenBudget != 2000 ||
		got.MonthlyTokenBudget != 100_000 || len(got.AllowedIPs) != 1 ||
		got.AllowedIPs[0] != "203.0.113.0/24" ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(expiry) ||
		!reflect.DeepEqual(got.PriceOverrides, key.PriceOverrides) ||
		!reflect.DeepEqual(got.AlertOverrides, key.AlertOverrides) {
		t.Fatalf("get key: %+v %v", got, err)
	}
	// Upsert updates budget without changing identity, and a
	// bootstrap upsert carrying no expiry preserves the stored one.
	key.MonthlyBudgetMicro = 20_000_000
	key.ID = NewID("key_")
	key.ExpiresAt = nil
	key.PriceOverrides = nil
	key.AlertOverrides = nil
	key.DailyTokenBudget = 0
	key.MonthlyTokenBudget = 0
	if err := st.UpsertKeyByHash(ctx, key); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetKeyByHash(ctx, key.Hash)
	if got.MonthlyBudgetMicro != 20_000_000 {
		t.Fatalf("upsert budget = %d", got.MonthlyBudgetMicro)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(expiry) {
		t.Fatalf("expiry after bootstrap upsert = %v, want %v", got.ExpiresAt, expiry)
	}
	if got.DailyTokenBudget != 2000 || got.MonthlyTokenBudget != 100_000 {
		t.Fatalf("token budgets after bootstrap upsert = %d/%d, want preserved 2000/100000",
			got.DailyTokenBudget, got.MonthlyTokenBudget)
	}
	if got.PriceOverrides["gpt-4o-mini"].InputPer1M != 0.1 {
		t.Fatalf("price overrides after bootstrap upsert = %v, want preserved", got.PriceOverrides)
	}
	if got.AlertOverrides == nil || got.AlertOverrides.ForecastAlertPct == nil ||
		*got.AlertOverrides.ForecastAlertPct != 80 ||
		got.AlertOverrides.BudgetThresholds == nil ||
		!reflect.DeepEqual(*got.AlertOverrides.BudgetThresholds, []int{25, 90}) ||
		got.AlertOverrides.WebhookURL == nil ||
		*got.AlertOverrides.WebhookURL != "https://example.com/hook" {
		t.Fatalf("alert overrides after bootstrap upsert = %+v, want preserved", got.AlertOverrides)
	}
	// GetKey/UpdateKey round-trip: mutable fields change (including
	// clearing expiry and overrides), identity fields do not.
	byID, err := st.GetKey(ctx, got.ID)
	if err != nil || byID.Hash != key.Hash {
		t.Fatalf("get key by id: %+v %v", byID, err)
	}
	byID.Name = "pg-test-renamed"
	byID.MonthlyBudgetMicro = 30_000_000
	byID.ExpiresAt = nil
	byID.PriceOverrides = nil
	byID.AlertOverrides = nil
	byID.AllowedModels = nil
	byID.Hash = "must-not-stick"
	byID.Revoked = true // must not stick either
	updated, err := st.UpdateKey(ctx, byID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "pg-test-renamed" || updated.MonthlyBudgetMicro != 30_000_000 ||
		updated.ExpiresAt != nil || updated.PriceOverrides != nil ||
		updated.AlertOverrides != nil ||
		len(updated.AllowedModels) != 0 || updated.Hash != key.Hash || updated.Revoked {
		t.Fatalf("updated key = %+v", updated)
	}
	if _, err := st.GetKey(ctx, "key_missing"); err != ErrNotFound {
		t.Fatalf("get missing key err = %v, want ErrNotFound", err)
	}
	if _, err := st.UpdateKey(ctx, Key{ID: "key_missing"}); err != ErrNotFound {
		t.Fatalf("update missing key err = %v, want ErrNotFound", err)
	}
	if err := st.RecordUsage(ctx, Usage{
		ID: NewID("use_"), RequestID: "req_1", KeyID: got.ID, Model: "gpt-4o-mini",
		PromptTokens: 1000, CompletionTokens: 500, CostMicro: 450,
		Status: 200, LatencyMS: 12, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	totals, err := st.UsageForKey(ctx, got.ID, time.Now().Add(-time.Hour))
	if err != nil || totals.CostMicro != 450 || totals.Requests != 1 {
		t.Fatalf("totals %+v %v", totals, err)
	}
	entries, err := st.ListUsage(ctx, 5)
	if err != nil || len(entries) == 0 || entries[0].KeyName != "pg-test-renamed" {
		t.Fatalf("entries %+v %v", entries, err)
	}
	ranged, err := st.UsageInRange(ctx, UsageFilter{
		KeyID: got.ID, Since: time.Now().Add(-time.Hour),
		Until: time.Now().Add(time.Hour), Limit: 10,
	})
	if err != nil || len(ranged) != 1 || ranged[0].CostMicro != 450 || ranged[0].KeyName != "pg-test-renamed" {
		t.Fatalf("UsageInRange %+v %v", ranged, err)
	}
	empty, err := st.UsageInRange(ctx, UsageFilter{
		KeyID: got.ID, Until: time.Now().Add(-time.Hour), Limit: 10,
	})
	if err != nil || len(empty) != 0 {
		t.Fatalf("UsageInRange empty %+v %v", empty, err)
	}
	// Token budgets: 1500 settled tokens of a 2000 daily budget
	// admit one capped hold, then refuse with DeniedTokenBudget.
	tokReq := reserveReq(got.ID, 0, 0, 0, time.Now())
	tokReq.EstimateTokens, tokReq.DailyTokenBudget = 600, 2000
	if _, denied, err := st.TryReserve(ctx, tokReq); err != nil || denied != "" {
		t.Fatalf("pg token reserve: denied=%q err=%v", denied, err)
	}
	tokReq2 := reserveReq(got.ID, 0, 0, 0, time.Now())
	tokReq2.EstimateTokens, tokReq2.DailyTokenBudget = 1, 2000
	if _, denied, err := st.TryReserve(ctx, tokReq2); err != nil || denied != DeniedTokenBudget {
		t.Fatalf("pg exhausted token reserve: denied=%q err=%v", denied, err)
	}
	if err := st.ReleaseReservation(ctx, tokReq.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeKey(ctx, got.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetKeyByHash(ctx, key.Hash)
	if !got.Revoked {
		t.Fatal("key should be revoked")
	}
	if err := st.RevokeKey(ctx, "key_missing"); err != ErrNotFound {
		t.Fatalf("revoke missing: %v", err)
	}

	// Multi-replica reservations: two store instances (separate pools,
	// as two spendgate replicas would have) racing to reserve against
	// one $1 budget with $0.30 estimates must never hold more than $1
	// in total — the per-key advisory lock serialises the check.
	replica, err := NewPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	now := time.Now()
	const workers = 20
	var wg sync.WaitGroup
	results := make(chan int64, workers)
	ids := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := st
			if i%2 == 1 {
				st = replica
			}
			req := reserveReq(got.ID, 300_000, 1_000_000, 0, now)
			held, denied, err := st.TryReserve(ctx, req)
			if err != nil {
				t.Error(err)
				return
			}
			if denied == "" {
				results <- held
				ids <- req.ID
			}
		}(i)
	}
	wg.Wait()
	close(results)
	close(ids)
	var total int64
	var admitted int
	for held := range results {
		total += held
		admitted++
	}
	// $0.30 x3 + one capped $0.10 = $1 exactly. (Settled spend above
	// is 450 micro-USD inside the window, so allow that slack.)
	if total > 1_000_000 || total < 999_000 || admitted != 4 {
		t.Fatalf("replicas admitted=%d total held=%d, want 4 holds totalling ~$1", admitted, total)
	}
	// Releasing every hold frees the budget for a fresh reservation.
	for id := range ids {
		if err := replica.ReleaseReservation(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, denied, err := st.TryReserve(ctx, reserveReq(got.ID, 900_000, 1_000_000, 0, now)); err != nil || denied != "" {
		t.Fatalf("reserve after release: denied=%q err=%v", denied, err)
	}
	// An expired hold is pruned and does not block.
	expired := reserveReq(got.ID, 1_000_000, 0, 0, now)
	expired.ExpiresAt = now.Add(-time.Minute)
	if _, denied, err := st.TryReserve(ctx, expired); err != nil || denied != "" {
		t.Fatalf("expired-hold setup: denied=%q err=%v", denied, err)
	}
	if _, denied, err := replica.TryReserve(ctx, reserveReq(got.ID, 50_000, 1_000_000, 0, now)); err != nil || denied != "" {
		t.Fatalf("reserve past expired hold: denied=%q err=%v", denied, err)
	}

	// Shared rate limits: 50 concurrent hits split across the two
	// replicas against rpm=10 must admit exactly 10 in total — the
	// per-key advisory lock serialises the count-and-record.
	rateNow := time.Now()
	allowed := make(chan bool, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := st
			if i%2 == 1 {
				st = replica
			}
			ok, retry, err := st.TryRateLimit(ctx, got.ID, 10, rateNow)
			if err != nil {
				t.Error(err)
				return
			}
			if !ok && (retry <= 0 || retry > time.Minute) {
				t.Errorf("retryAfter = %v, want in (0, 1m]", retry)
			}
			allowed <- ok
		}(i)
	}
	wg.Wait()
	close(allowed)
	admitted = 0
	for ok := range allowed {
		if ok {
			admitted++
		}
	}
	if admitted != 10 {
		t.Fatalf("replicas admitted %d rate-limit hits, want exactly 10", admitted)
	}
	// Hits older than a minute no longer count (sliding window).
	if ok, _, err := replica.TryRateLimit(ctx, got.ID, 10, rateNow.Add(61*time.Second)); err != nil || !ok {
		t.Fatalf("rate limit after window: ok=%v err=%v", ok, err)
	}
	// rpm <= 0 is unlimited.
	if ok, _, err := st.TryRateLimit(ctx, got.ID, 0, rateNow); err != nil || !ok {
		t.Fatalf("unlimited rpm: ok=%v err=%v", ok, err)
	}

	// Secret rotation with grace: previous hash resolves to the same
	// key, bootstrap upsert with the old secret does not resurrect it,
	// and a zero-grace rotation retires the previous secret.
	// (got was revoked above, so rotation uses a fresh key.)
	rotSecret, _ := NewSecret()
	current := Key{ID: NewID("key_"), Name: "pg-rotate", Hash: HashSecret(rotSecret),
		Prefix: rotSecret[:10], MonthlyBudgetMicro: 10_000_000, CreatedAt: time.Now()}
	if err := st.CreateKey(ctx, current); err != nil {
		t.Fatal(err)
	}
	rotatedSecret, _ := NewSecret()
	graceEnd := time.Now().Add(time.Hour).Truncate(time.Second)
	rotated, err := st.RotateKeySecret(ctx, current.ID, HashSecret(rotatedSecret),
		rotatedSecret[:10], &graceEnd)
	if err != nil || rotated.Hash != HashSecret(rotatedSecret) ||
		rotated.PreviousHash != current.Hash ||
		rotated.PreviousExpiresAt == nil || !rotated.PreviousExpiresAt.Equal(graceEnd) {
		t.Fatalf("rotate: %+v %v", rotated, err)
	}
	if byPrev, err := st.GetKeyByHash(ctx, current.Hash); err != nil || byPrev.ID != current.ID {
		t.Fatalf("previous hash lookup: %+v %v", byPrev, err)
	}
	boot := current
	boot.ID = NewID("key_")
	boot.MonthlyBudgetMicro = 33_000_000
	boot.ExpiresAt, boot.PriceOverrides = nil, nil
	if err := st.UpsertKeyByHash(ctx, boot); err != nil {
		t.Fatal(err)
	}
	if after, err := st.GetKey(ctx, current.ID); err != nil ||
		after.Hash != HashSecret(rotatedSecret) || after.MonthlyBudgetMicro != 33_000_000 {
		t.Fatalf("bootstrap upsert resurrected old secret: %+v %v", after, err)
	}
	finalSecret, _ := NewSecret()
	if _, err := st.RotateKeySecret(ctx, current.ID, HashSecret(finalSecret),
		finalSecret[:10], nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetKeyByHash(ctx, HashSecret(rotatedSecret)); err == nil {
		t.Fatal("previous secret still resolves after zero-grace rotation")
	}
	if err := st.RevokeKey(ctx, current.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RotateKeySecret(ctx, current.ID, "x", "x", nil); err != ErrRevoked {
		t.Fatalf("rotate revoked: err=%v, want ErrRevoked", err)
	}
}

func intPtr(v int) *int           { return &v }
func floatPtr(v float64) *float64 { return &v }

func strPtr(v string) *string { return &v }

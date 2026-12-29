package store

import (
	"context"
	"os"
	"testing"
	"time"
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
	key := Key{ID: NewID("key_"), Name: "pg-test", Hash: HashSecret(secret),
		Prefix: secret[:10], MonthlyBudgetMicro: 10_000_000, RPM: 60,
		AllowedModels: []string{"gpt-4o-mini"}, CreatedAt: time.Now()}
	if err := st.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetKeyByHash(ctx, key.Hash)
	if err != nil || got.Name != "pg-test" || len(got.AllowedModels) != 1 {
		t.Fatalf("get key: %+v %v", got, err)
	}
	// Upsert updates budget without changing identity.
	key.MonthlyBudgetMicro = 20_000_000
	key.ID = NewID("key_")
	if err := st.UpsertKeyByHash(ctx, key); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetKeyByHash(ctx, key.Hash)
	if got.MonthlyBudgetMicro != 20_000_000 {
		t.Fatalf("upsert budget = %d", got.MonthlyBudgetMicro)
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
	if err != nil || len(entries) == 0 || entries[0].KeyName != "pg-test" {
		t.Fatalf("entries %+v %v", entries, err)
	}
	ranged, err := st.UsageInRange(ctx, UsageFilter{
		KeyID: got.ID, Since: time.Now().Add(-time.Hour),
		Until: time.Now().Add(time.Hour), Limit: 10,
	})
	if err != nil || len(ranged) != 1 || ranged[0].CostMicro != 450 || ranged[0].KeyName != "pg-test" {
		t.Fatalf("UsageInRange %+v %v", ranged, err)
	}
	empty, err := st.UsageInRange(ctx, UsageFilter{
		KeyID: got.ID, Until: time.Now().Add(-time.Hour), Limit: 10,
	})
	if err != nil || len(empty) != 0 {
		t.Fatalf("UsageInRange empty %+v %v", empty, err)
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
}

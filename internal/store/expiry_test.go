package store

import (
	"context"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/pricing"
)

func TestKeyExpired(t *testing.T) {
	now := time.Now()
	if (Key{}).Expired(now) {
		t.Fatal("key without expiry must never expire")
	}
	past := now.Add(-time.Second)
	if !(Key{ExpiresAt: &past}).Expired(now) {
		t.Fatal("past expiry should be expired")
	}
	if !(Key{ExpiresAt: &now}).Expired(now) {
		t.Fatal("expiry exactly at now should be expired")
	}
	future := now.Add(time.Second)
	if (Key{ExpiresAt: &future}).Expired(now) {
		t.Fatal("future expiry should not be expired")
	}
}

// Bootstrap upserts carry no expiry; one set via the admin API must
// survive a restart re-upsert, while an explicit new expiry replaces it.
func TestMemoryUpsertPreservesExpiry(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	expiry := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	key := Key{ID: NewID("key_"), Name: "boot", Hash: HashSecret("sg-test"),
		Prefix: "sg-test", ExpiresAt: &expiry, CreatedAt: time.Now()}
	if err := m.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}

	boot := key
	boot.ID = NewID("key_")
	boot.ExpiresAt = nil
	boot.MonthlyBudgetMicro = 5_000_000
	if err := m.UpsertKeyByHash(ctx, boot); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetKeyByHash(ctx, key.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(expiry) {
		t.Fatalf("expiry after bootstrap upsert = %v, want %v", got.ExpiresAt, expiry)
	}
	if got.MonthlyBudgetMicro != 5_000_000 {
		t.Fatalf("budget after upsert = %d, want 5000000", got.MonthlyBudgetMicro)
	}

	later := expiry.Add(24 * time.Hour)
	boot.ExpiresAt = &later
	if err := m.UpsertKeyByHash(ctx, boot); err != nil {
		t.Fatal(err)
	}
	got, _ = m.GetKeyByHash(ctx, key.Hash)
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(later) {
		t.Fatalf("expiry after explicit upsert = %v, want %v", got.ExpiresAt, later)
	}
}

func TestMemoryUpsertPreservesPriceOverrides(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	overrides := map[string]pricing.ModelPrice{"gpt-4o": {InputPer1M: 1, OutputPer1M: 4}}
	key := Key{ID: NewID("key_"), Name: "negotiated", Hash: HashSecret("s3cret"),
		Prefix: "sg-test", PriceOverrides: overrides, CreatedAt: time.Now()}
	if err := m.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	boot := key
	boot.ID = NewID("key_")
	boot.PriceOverrides = nil
	if err := m.UpsertKeyByHash(ctx, boot); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetKeyByHash(ctx, key.Hash)
	if err != nil || got.PriceOverrides["gpt-4o"].OutputPer1M != 4 {
		t.Fatalf("overrides after bootstrap upsert = %v %v, want preserved", got.PriceOverrides, err)
	}
}

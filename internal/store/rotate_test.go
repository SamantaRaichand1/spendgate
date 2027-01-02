package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemoryRotateKeySecret(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	secret, _ := NewSecret()
	key := Key{ID: NewID("key_"), Name: "rot", Hash: HashSecret(secret),
		Prefix: secret[:10], MonthlyBudgetMicro: 5_000_000, CreatedAt: time.Now()}
	if err := m.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}

	second, _ := NewSecret()
	graceEnd := time.Now().Add(time.Hour)
	rotated, err := m.RotateKeySecret(ctx, key.ID, HashSecret(second), second[:10], &graceEnd)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Hash != HashSecret(second) || rotated.PreviousHash != HashSecret(secret) ||
		rotated.MonthlyBudgetMicro != 5_000_000 {
		t.Fatalf("rotated key: %+v", rotated)
	}
	// Both hashes resolve to the same key during grace.
	for _, s := range []string{secret, second} {
		got, err := m.GetKeyByHash(ctx, HashSecret(s))
		if err != nil || got.ID != key.ID {
			t.Fatalf("lookup during grace: %+v %v", got, err)
		}
	}
	if !rotated.PreviousSecretValid(HashSecret(secret), time.Now()) ||
		rotated.PreviousSecretValid(HashSecret(secret), graceEnd.Add(time.Second)) {
		t.Fatal("PreviousSecretValid grace window wrong")
	}

	// A patch (UpdateKey) must not disturb current/previous secrets.
	rotated.Name = "renamed"
	if _, err := m.UpdateKey(ctx, rotated); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.GetKeyByHash(ctx, HashSecret(secret)); got.PreviousHash != HashSecret(secret) {
		t.Fatalf("patch disturbed previous secret: %+v", got)
	}

	// Bootstrap upsert with the rotated-out secret updates settings
	// but does not resurrect it as the current secret.
	boot := Key{ID: NewID("key_"), Name: "rot", Hash: HashSecret(secret),
		Prefix: secret[:10], MonthlyBudgetMicro: 9_000_000, CreatedAt: time.Now()}
	if err := m.UpsertKeyByHash(ctx, boot); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetKey(ctx, key.ID)
	if err != nil || got.Hash != HashSecret(second) || got.MonthlyBudgetMicro != 9_000_000 {
		t.Fatalf("bootstrap upsert resurrected old secret: %+v %v", got, err)
	}

	// Zero-grace rotation retires the previous secret immediately.
	third, _ := NewSecret()
	if _, err := m.RotateKeySecret(ctx, key.ID, HashSecret(third), third[:10], nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetKeyByHash(ctx, HashSecret(second)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("previous secret after zero-grace rotation: err=%v, want ErrNotFound", err)
	}

	if _, err := m.RotateKeySecret(ctx, "key_nope", "x", "x", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rotate missing: err=%v, want ErrNotFound", err)
	}
	if err := m.RevokeKey(ctx, key.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RotateKeySecret(ctx, key.ID, "x", "x", nil); !errors.Is(err, ErrRevoked) {
		t.Fatalf("rotate revoked: err=%v, want ErrRevoked", err)
	}
}

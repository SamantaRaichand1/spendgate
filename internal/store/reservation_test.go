package store

import (
	"context"
	"sync"
	"testing"
	"time"
)

func reserveReq(keyID string, estimate, monthly, daily int64, now time.Time) ReservationRequest {
	return ReservationRequest{
		ID: NewID("res_"), KeyID: keyID, EstimateMicro: estimate,
		MonthlyBudgetMicro: monthly, DailyBudgetMicro: daily,
		MonthStart: now.Add(-24 * time.Hour), DayStart: now.Add(-time.Hour),
		Now: now, ExpiresAt: now.Add(5 * time.Minute),
	}
}

func TestMemoryReservations(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	m := NewMemory()
	key := Key{ID: "key_1", Name: "k", Hash: HashSecret("sg-x"), CreatedAt: now}
	if err := m.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}

	// Settled spend counts: $0.60 settled of a $1 monthly budget
	// leaves $0.40, so a $0.50 estimate is capped to $0.40.
	if err := m.RecordUsage(ctx, Usage{ID: NewID("use_"), KeyID: key.ID,
		CostMicro: 600_000, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	held, ok, err := m.TryReserve(ctx, reserveReq(key.ID, 500_000, 1_000_000, 0, now))
	if err != nil || !ok || held != 400_000 {
		t.Fatalf("capped reserve: held=%d ok=%v err=%v", held, ok, err)
	}
	// Budget now fully held: next reserve is refused, no hold recorded.
	if _, ok, err := m.TryReserve(ctx, reserveReq(key.ID, 1, 1_000_000, 0, now)); err != nil || ok {
		t.Fatalf("exhausted reserve: ok=%v err=%v", ok, err)
	}

	// Daily budget binds even when monthly has room.
	if _, ok, _ := m.TryReserve(ctx, reserveReq(key.ID, 1, 0, 600_000, now)); ok {
		t.Fatal("daily budget should refuse: settled spend already reaches it")
	}

	// Unlimited budgets always reserve the full estimate.
	held, ok, err = m.TryReserve(ctx, reserveReq(key.ID, 123, 0, 0, now))
	if err != nil || !ok || held != 123 {
		t.Fatalf("unlimited reserve: held=%d ok=%v err=%v", held, ok, err)
	}
}

func TestMemoryReservationExpiryAndRelease(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	m := NewMemory()
	key := Key{ID: "key_1", Name: "k", Hash: HashSecret("sg-x"), CreatedAt: now}
	if err := m.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}

	req := reserveReq(key.ID, 1_000_000, 1_000_000, 0, now)
	if _, ok, err := m.TryReserve(ctx, req); err != nil || !ok {
		t.Fatalf("first reserve: ok=%v err=%v", ok, err)
	}
	// After expiry the hold no longer blocks (crashed replica).
	later := now.Add(6 * time.Minute)
	if _, ok, err := m.TryReserve(ctx, reserveReq(key.ID, 1_000_000, 1_000_000, 0, later)); err != nil || !ok {
		t.Fatalf("reserve after expiry: ok=%v err=%v", ok, err)
	}
	// Release is idempotent, including for unknown ids.
	if err := m.ReleaseReservation(ctx, req.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseReservation(ctx, req.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseReservation(ctx, "res_missing"); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryReservationConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	m := NewMemory()
	key := Key{ID: "key_1", Name: "k", Hash: HashSecret("sg-x"), CreatedAt: now}
	if err := m.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	// $1 budget, $0.30 estimates: exactly 3 full holds plus one capped
	// $0.10 hold may pass; the rest must be refused, and total held
	// must never exceed the budget.
	const workers = 20
	var wg sync.WaitGroup
	results := make(chan int64, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			held, ok, err := m.TryReserve(ctx, reserveReq(key.ID, 300_000, 1_000_000, 0, now))
			if err != nil {
				t.Error(err)
				return
			}
			if ok {
				results <- held
			}
		}()
	}
	wg.Wait()
	close(results)
	var total int64
	var admitted int
	for held := range results {
		total += held
		admitted++
	}
	if total != 1_000_000 || admitted != 4 {
		t.Fatalf("admitted=%d total held=%d, want 4 holds totalling the $1 budget", admitted, total)
	}
}

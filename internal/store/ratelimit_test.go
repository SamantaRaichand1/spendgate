package store

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestMemoryRateLimit(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	now := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)

	// rpm <= 0 is unlimited and records nothing: a later finite check
	// at the same instant still sees an empty window.
	for i := 0; i < 5; i++ {
		if ok, _, err := m.TryRateLimit(ctx, "key_1", 0, now); err != nil || !ok {
			t.Fatalf("unlimited: ok=%v err=%v", ok, err)
		}
	}

	// Two hits allowed at rpm=2, third limited with retry-after
	// measured from the oldest hit.
	if ok, _, _ := m.TryRateLimit(ctx, "key_1", 2, now); !ok {
		t.Fatal("first hit should pass")
	}
	if ok, _, _ := m.TryRateLimit(ctx, "key_1", 2, now.Add(10*time.Second)); !ok {
		t.Fatal("second hit should pass")
	}
	ok, retry, err := m.TryRateLimit(ctx, "key_1", 2, now.Add(25*time.Second))
	if err != nil || ok {
		t.Fatalf("third hit: ok=%v err=%v, want limited", ok, err)
	}
	if retry != 35*time.Second {
		t.Fatalf("retryAfter = %v, want 35s (oldest hit leaves at +60s)", retry)
	}

	// A limited attempt records no hit: once the oldest hit ages out
	// (sliding window), exactly one more passes.
	if ok, _, _ := m.TryRateLimit(ctx, "key_1", 2, now.Add(61*time.Second)); !ok {
		t.Fatal("hit after oldest expired should pass")
	}
	if ok, _, _ := m.TryRateLimit(ctx, "key_1", 2, now.Add(62*time.Second)); ok {
		t.Fatal("window full again (hits at +10s and +61s), want limited")
	}

	// Keys are independent.
	if ok, _, _ := m.TryRateLimit(ctx, "key_2", 2, now.Add(62*time.Second)); !ok {
		t.Fatal("other key should pass")
	}
}

func TestMemoryRateLimitConcurrent(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	now := time.Now()
	const rpm, workers = 10, 50
	var wg sync.WaitGroup
	allowed := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _, err := m.TryRateLimit(ctx, "key_1", rpm, now)
			if err != nil {
				t.Error(err)
				return
			}
			allowed <- ok
		}()
	}
	wg.Wait()
	close(allowed)
	n := 0
	for ok := range allowed {
		if ok {
			n++
		}
	}
	if n != rpm {
		t.Fatalf("allowed %d of %d concurrent, want exactly rpm=%d", n, workers, rpm)
	}
}

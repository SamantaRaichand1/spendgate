package alerts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCrossed(t *testing.T) {
	thresholds := []int{50, 80, 100}
	cases := []struct {
		budget, before, after int64
		want                  []int
	}{
		{1000, 0, 450, nil},
		{1000, 450, 900, []int{50, 80}},
		{1000, 900, 1350, []int{100}},
		{1000, 1350, 1800, nil},     // already past: no re-fire
		{1000, 500, 500, nil},       // no movement
		{0, 0, 500, nil},            // unlimited
		{1000, 499, 500, []int{50}}, // exact boundary fires
		{333, 166, 167, []int{50}},  // 166/333 < 50% <= 167/333
	}
	for _, c := range cases {
		got := Crossed(c.budget, c.before, c.after, thresholds)
		if len(got) != len(c.want) {
			t.Errorf("Crossed(%d,%d,%d) = %v, want %v", c.budget, c.before, c.after, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("Crossed(%d,%d,%d) = %v, want %v", c.budget, c.before, c.after, got, c.want)
			}
		}
	}
}

func TestDeliverSignedWithRetry(t *testing.T) {
	var attempts atomic.Int32
	received := make(chan Event, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError) // force one retry
			return
		}
		mac := hmac.New(sha256.New, []byte("hook-secret"))
		mac.Write(body)
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if got := r.Header.Get("X-Spendgate-Signature"); got != want {
			t.Errorf("signature = %q, want %q", got, want)
		}
		if r.Header.Get("X-Spendgate-Event-Id") != "evt_test" {
			t.Errorf("event id header = %q", r.Header.Get("X-Spendgate-Event-Id"))
		}
		var e Event
		if err := json.Unmarshal(body, &e); err != nil {
			t.Errorf("decode: %v", err)
		}
		received <- e
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	d := New(srv.URL, "hook-secret", slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.retryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	d.Enqueue(Event{ID: "evt_test", Type: "budget_threshold", KeyName: "ci",
		Period: "monthly", ThresholdPct: 80, BudgetMicroUSD: 1000, SpentMicroUSD: 900})

	select {
	case e := <-received:
		if e.ThresholdPct != 80 || e.SpentMicroUSD != 900 {
			t.Fatalf("event = %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("webhook not delivered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.Close(ctx)
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (one failure + retry)", attempts.Load())
	}
}

func TestAnomalyCrossed(t *testing.T) {
	// Baseline $0.10/day, multiplier 3, floor $1: threshold is $1.
	cases := []struct {
		baseline   int64
		multiplier float64
		min        int64
		before     int64
		after      int64
		want       bool
	}{
		{100_000, 3, 1_000_000, 900_000, 1_000_000, true},    // crosses floor
		{100_000, 3, 1_000_000, 0, 999_999, false},           // below floor
		{100_000, 3, 1_000_000, 1_000_000, 2_000_000, false}, // no re-fire
		{500_000, 3, 1_000_000, 1_400_000, 1_500_000, true},  // 3x baseline > floor
		{500_000, 3, 1_000_000, 0, 1_499_999, false},
		{0, 3, 0, 0, 10_000_000, false},       // no baseline history
		{100_000, 0, 0, 0, 10_000_000, false}, // disabled
		{100_000, 1, 0, 0, 10_000_000, false}, // multiplier must exceed 1
		{333, 2.5, 0, 832, 833, true},         // ceil(2.5*333) = 833
	}
	for _, c := range cases {
		if got := AnomalyCrossed(c.baseline, c.multiplier, c.min, c.before, c.after); got != c.want {
			t.Errorf("AnomalyCrossed(%d,%v,%d,%d,%d) = %v, want %v",
				c.baseline, c.multiplier, c.min, c.before, c.after, got, c.want)
		}
	}
}

func TestForecastCrossed(t *testing.T) {
	cases := []struct {
		budget, before, after int64
		pct                   int
		want                  bool
	}{
		{1000, 999, 1000, 100, true},   // reaches 100% of budget
		{1000, 1000, 1500, 100, false}, // already over: no re-fire
		{1000, 500, 799, 80, false},    // still under 80%
		{1000, 500, 800, 80, true},     // early-warning line
		{1000, 1199, 1200, 120, true},  // severe-overrun line
		{1000, 900, 800, 100, false},   // projection fell: no event
		{0, 0, 1000, 100, false},       // unlimited budget
		{1000, 0, 1000, 0, false},      // disabled
	}
	for _, c := range cases {
		if got := ForecastCrossed(c.budget, c.pct, c.before, c.after); got != c.want {
			t.Errorf("ForecastCrossed(%d, %d, %d, %d) = %v, want %v",
				c.budget, c.pct, c.before, c.after, got, c.want)
		}
	}
}

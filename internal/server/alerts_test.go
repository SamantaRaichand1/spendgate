package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/alerts"
	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// Budget $0.001, each fake-upstream request costs 450 micro-USD:
// spend goes 450 (45%), 900 (90%: crosses 50+80), 1350 (crosses 100).
// Each threshold must fire exactly once, in order.
func TestBudgetAlertWebhooksFireOncePerThreshold(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()

	var mu sync.Mutex
	var events []alerts.Event
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e alerts.Event
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			t.Errorf("decode webhook: %v", err)
		}
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()

	cfg := config.Config{
		UpstreamBaseURL: up.URL, UpstreamAPIKey: "upstream-secret",
		AdminToken: "admin-token", MaxBodyBytes: 1 << 20,
		UpstreamTimeout: 10 * time.Second, InjectStreamUsage: true,
		ReserveOutputTokens: 1024,
		AlertWebhookURL:     hook.URL, AlertThresholds: []int{50, 80, 100},
	}
	s := New(cfg, store.NewMemory(), pricing.Default(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	defer s.Close(context.Background())

	secret, _ := createKey(t, srv.URL, `{"name":"alerts","monthly_budget_usd":0.001}`)
	for i := 0; i < 3; i++ {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("request %d: %d %s", i+1, status, body)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("events = %+v, want 3", events)
	}
	for i, want := range []int{50, 80, 100} {
		e := events[i]
		if e.ThresholdPct != want || e.Period != "monthly" || e.KeyName != "alerts" ||
			e.BudgetMicroUSD != 1000 || e.Type != "budget_threshold" || e.ID == "" {
			t.Fatalf("event %d = %+v, want threshold %d", i, e, want)
		}
	}
	if events[2].SpentMicroUSD != 1350 {
		t.Fatalf("100%% event spent = %d, want 1350", events[2].SpentMicroUSD)
	}
}

// Baseline: 700 micro-USD yesterday over a 7-day window = 100/day.
// Multiplier 3, no floor: threshold 300. Each fake request costs 450,
// so the first request today crosses and fires exactly once; a key
// with no baseline history never fires.
func TestSpendAnomalyAlertFiresOncePerDay(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()

	var mu sync.Mutex
	var events []alerts.Event
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e alerts.Event
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			t.Errorf("decode webhook: %v", err)
		}
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()

	st := store.NewMemory()
	cfg := config.Config{
		UpstreamBaseURL: up.URL, UpstreamAPIKey: "upstream-secret",
		AdminToken: "admin-token", MaxBodyBytes: 1 << 20,
		UpstreamTimeout: 10 * time.Second, InjectStreamUsage: true,
		ReserveOutputTokens: 1024,
		AlertWebhookURL:     hook.URL, AlertThresholds: []int{50, 80, 100},
		AnomalyMultiplier: 3, AnomalyMinMicroUSD: 0, AnomalyBaselineDays: 7,
	}
	s := New(cfg, st, pricing.Default(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	defer s.Close(context.Background())

	secret, id := createKey(t, srv.URL, `{"name":"spiky"}`)
	if err := st.RecordUsage(context.Background(), store.Usage{
		ID: store.NewID("use_"), KeyID: id, Model: "gpt-4o-mini",
		CostMicro: 700, Status: 200,
		CreatedAt: time.Now().AddDate(0, 0, -1),
	}); err != nil {
		t.Fatal(err)
	}
	freshSecret, _ := createKey(t, srv.URL, `{"name":"fresh"}`)
	for i := 0; i < 2; i++ {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("spiky request %d: %d %s", i+1, status, body)
		}
		if status, body := chat(t, srv.URL, freshSecret, chatBody); status != 200 {
			t.Fatalf("fresh request %d: %d %s", i+1, status, body)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Give any erroneous extra events a chance to arrive.
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("events = %+v, want exactly 1 anomaly event", events)
	}
	e := events[0]
	if e.Type != "spend_anomaly" || e.KeyName != "spiky" || e.Period != "daily" ||
		e.SpentMicroUSD != 450 || e.BaselineDailyMicroUSD != 100 ||
		e.BaselineDays != 7 || e.Multiplier != 3 || e.ID == "" {
		t.Fatalf("event = %+v", e)
	}
}

package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMaxConcurrentLimitsInFlight(t *testing.T) {
	entered := make(chan struct{}, 1)
	unblock := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-unblock
		io.WriteString(w, `{"id":"chatcmpl-1","model":"gpt-4o-mini","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"one-at-a-time","monthly_budget_usd":10,"max_concurrent":1}`)
	other, _ := createKey(t, srv.URL, `{"name":"unlimited","monthly_budget_usd":10}`)
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`

	done := make(chan int, 1)
	go func() {
		status, _ := chatWithHeaders(t, srv.URL, secret, body)
		done <- status
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never reached upstream")
	}

	// Second request on the capped key is rejected, not queued.
	status, hdr := chatWithHeaders(t, srv.URL, secret, body)
	if status != http.StatusTooManyRequests {
		t.Fatalf("second status=%d, want 429", status)
	}
	if hdr.Get("X-Spendgate-Max-Concurrent") != "1" {
		t.Fatalf("cap header=%q, want 1", hdr.Get("X-Spendgate-Max-Concurrent"))
	}

	// A different key is unaffected (its request also blocks upstream,
	// so run it concurrently and let it through with the first).
	otherDone := make(chan int, 1)
	go func() {
		s, _ := chatWithHeaders(t, srv.URL, other, body)
		otherDone <- s
	}()
	time.Sleep(100 * time.Millisecond)
	close(unblock)
	if s := <-done; s != 200 {
		t.Fatalf("first status=%d, want 200", s)
	}
	if s := <-otherDone; s != 200 {
		t.Fatalf("other key status=%d, want 200", s)
	}

	// Slot was released: the capped key works again.
	if status, _ := chatWithHeaders(t, srv.URL, secret, body); status != 200 {
		t.Fatalf("after release status=%d, want 200", status)
	}
}

func TestMaxConcurrentSlotFreedOnBudgetFailure(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	// Budget far below the reservation estimate: every request 402s.
	// If the concurrency slot leaked on that path, the second request
	// would 429 instead.
	secret, _ := createKey(t, srv.URL, `{"name":"broke","monthly_budget_usd":0.000001,"max_concurrent":1}`)
	body := `{"model":"gpt-4o-mini","max_tokens":100000,"messages":[{"role":"user","content":"hi"}]}`
	// First request settles above the tiny budget, exhausting it.
	if status, _ := chatWithHeaders(t, srv.URL, secret, body); status != 200 {
		t.Fatalf("first status=%d, want 200", status)
	}
	for i := 0; i < 2; i++ {
		if status, _ := chatWithHeaders(t, srv.URL, secret, body); status != http.StatusPaymentRequired {
			t.Fatalf("request %d status=%d, want 402", i, status)
		}
	}
}

func TestCreateKeyRejectsNegativeMaxConcurrent(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/keys",
		strings.NewReader(`{"name":"bad","max_concurrent":-1}`))
	req.Header.Set("Authorization", "Bearer admin-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400", resp.StatusCode)
	}
}

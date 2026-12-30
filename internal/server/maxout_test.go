package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// capturingUpstream records the last request body it received.
type capturingUpstream struct {
	*httptest.Server
	mu   sync.Mutex
	body map[string]any
}

func newCapturingUpstream(t *testing.T) *capturingUpstream {
	t.Helper()
	c := &capturingUpstream{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.body = nil // Unmarshal into a reused map would keep stale keys.
		_ = json.Unmarshal(raw, &c.body)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/messages") {
			io.WriteString(w, `{"id":"msg_1","model":"claude-sonnet-4-5","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":10,"output_tokens":5}}`)
			return
		}
		io.WriteString(w, `{"id":"chatcmpl-1","model":"gpt-4o-mini","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	return c
}

func (c *capturingUpstream) last() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body
}

func chatWithHeaders(t *testing.T, base, secret, body string) (int, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header
}

func TestMaxOutputTokensClampsOpenAI(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"capped","monthly_budget_usd":10,"max_output_tokens":100}`)

	// Over-cap max_tokens is lowered, in the field the client used.
	status, hdr := chatWithHeaders(t, srv.URL, secret,
		`{"model":"gpt-4o-mini","max_tokens":5000,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 {
		t.Fatalf("status=%d", status)
	}
	if got := up.last()["max_tokens"]; got != float64(100) {
		t.Fatalf("upstream max_tokens=%v, want 100", got)
	}
	if hdr.Get("X-Spendgate-Max-Output-Tokens") != "100" {
		t.Fatalf("clamp header=%q, want 100", hdr.Get("X-Spendgate-Max-Output-Tokens"))
	}

	// Over-cap max_completion_tokens wins and the stale alias is dropped.
	status, _ = chatWithHeaders(t, srv.URL, secret,
		`{"model":"gpt-4o-mini","max_tokens":50,"max_completion_tokens":9000,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 {
		t.Fatalf("status=%d", status)
	}
	if got := up.last()["max_completion_tokens"]; got != float64(100) {
		t.Fatalf("upstream max_completion_tokens=%v, want 100", got)
	}
	if _, present := up.last()["max_tokens"]; present {
		t.Fatalf("stale max_tokens alias forwarded: %v", up.last())
	}

	// No cap in request: one is injected.
	status, hdr = chatWithHeaders(t, srv.URL, secret, chatBody)
	if status != 200 {
		t.Fatalf("status=%d", status)
	}
	if got := up.last()["max_completion_tokens"]; got != float64(100) {
		t.Fatalf("injected max_completion_tokens=%v, want 100", got)
	}
	if hdr.Get("X-Spendgate-Max-Output-Tokens") != "100" {
		t.Fatalf("inject header=%q, want 100", hdr.Get("X-Spendgate-Max-Output-Tokens"))
	}

	// Under the cap: untouched, no header.
	status, hdr = chatWithHeaders(t, srv.URL, secret,
		`{"model":"gpt-4o-mini","max_tokens":40,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 {
		t.Fatalf("status=%d", status)
	}
	if got := up.last()["max_tokens"]; got != float64(40) {
		t.Fatalf("under-cap max_tokens=%v, want 40", got)
	}
	if hdr.Get("X-Spendgate-Max-Output-Tokens") != "" {
		t.Fatalf("unexpected clamp header %q", hdr.Get("X-Spendgate-Max-Output-Tokens"))
	}
}

func TestMaxOutputTokensUnlimitedKeyUntouched(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"open","monthly_budget_usd":10}`)
	status, hdr := chatWithHeaders(t, srv.URL, secret,
		`{"model":"gpt-4o-mini","max_tokens":5000,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 {
		t.Fatalf("status=%d", status)
	}
	if got := up.last()["max_tokens"]; got != float64(5000) {
		t.Fatalf("unlimited key max_tokens=%v, want 5000", got)
	}
	if hdr.Get("X-Spendgate-Max-Output-Tokens") != "" {
		t.Fatalf("unexpected clamp header %q", hdr.Get("X-Spendgate-Max-Output-Tokens"))
	}
}

func TestMaxOutputTokensNegativeRejected(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/keys",
		strings.NewReader(`{"name":"bad","max_output_tokens":-5}`))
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

func TestMaxOutputTokensClampsAnthropic(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := anthropicTestServer(t, up.URL)
	secret, _ := createKey(t, srv.URL, `{"name":"capped","monthly_budget_usd":10,"max_output_tokens":100}`)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":8000,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if got := up.last()["max_tokens"]; got != float64(100) {
		t.Fatalf("upstream max_tokens=%v, want 100", got)
	}
	if resp.Header.Get("X-Spendgate-Max-Output-Tokens") != "100" {
		t.Fatalf("clamp header=%q, want 100", resp.Header.Get("X-Spendgate-Max-Output-Tokens"))
	}

	// count_tokens generates nothing: body must pass through unclamped.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/v1/messages/count_tokens",
		strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":8000,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", secret)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if got := up.last()["max_tokens"]; got != float64(8000) {
		t.Fatalf("count_tokens max_tokens=%v, want 8000 unclamped", got)
	}
}

package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

type anthropicFake struct {
	srv     *httptest.Server
	calls   atomic.Int64
	version atomic.Value // string
	beta    atomic.Value // string
}

func fakeAnthropic(t *testing.T) *anthropicFake {
	t.Helper()
	f := &anthropicFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if got := r.Header.Get("x-api-key"); got != "anthropic-secret" {
			t.Errorf("upstream x-api-key = %q, want substituted provider key", got)
		}
		f.version.Store(r.Header.Get("anthropic-version"))
		f.beta.Store(r.Header.Get("anthropic-beta"))
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/messages/count_tokens":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"input_tokens":123}`)
		case "/v1/messages":
			if strings.Contains(string(body), `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: message_start\n")
				fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"cache_read_input_tokens":50,"output_tokens":1}}}`+"\n\n")
				fmt.Fprint(w, "event: content_block_delta\n")
				fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`+"\n\n")
				fmt.Fprint(w, "event: message_delta\n")
				fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`+"\n\n")
				fmt.Fprint(w, "event: message_stop\n")
				fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("request-id", "req_upstream_1")
			fmt.Fprint(w, `{"id":"msg_1","type":"message","model":"claude-sonnet-4-5","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1000,"output_tokens":500,"cache_creation_input_tokens":200,"cache_read_input_tokens":400,"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":100}}}`)
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func anthropicTestServer(t *testing.T, anthropicURL string) (*httptest.Server, store.Store) {
	t.Helper()
	cfg := config.Config{
		AnthropicBaseURL: anthropicURL, AnthropicAPIKey: "anthropic-secret",
		AdminToken: "admin-token", MaxBodyBytes: 1 << 20,
		UpstreamTimeout: 10 * time.Second, ReserveOutputTokens: 1024,
	}
	st := store.NewMemory()
	s := New(cfg, st, pricing.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, st
}

func messages(t *testing.T, base, path, secret, body string, headers map[string]string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	if secret != "" {
		req.Header.Set("x-api-key", secret)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

const messagesBody = `{"model":"claude-sonnet-4-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`

func TestAnthropicMessagesRecordsCacheAwareCost(t *testing.T) {
	up := fakeAnthropic(t)
	srv, st := anthropicTestServer(t, up.srv.URL)
	secret, _ := createKey(t, srv.URL, `{"name":"claude-ci","monthly_budget_usd":10}`)
	status, header, body := messages(t, srv.URL, "/v1/messages", secret, messagesBody,
		map[string]string{"anthropic-beta": "prompt-caching-2024-07-31"})
	if status != 200 || !strings.Contains(body, "msg_1") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if header.Get("request-id") != "req_upstream_1" {
		t.Fatalf("request-id not passed through: %v", header)
	}
	if got := up.version.Load(); got != "2023-06-01" {
		t.Fatalf("anthropic-version = %v, want default 2023-06-01", got)
	}
	if got := up.beta.Load(); got != "prompt-caching-2024-07-31" {
		t.Fatalf("anthropic-beta = %v, want forwarded", got)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	// 1000*3 + 100*3*1.25 + 100*3*2 + 400*3*0.1 + 500*15 = 11595 micro.
	if len(entries) != 1 || entries[0].CostMicro != 11595 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 11595-micro entry", entries)
	}
	if entries[0].PromptTokens != 1600 || entries[0].CompletionTokens != 500 {
		t.Fatalf("ledger tokens = %+v, want prompt 1600 completion 500", entries[0])
	}
}

func TestAnthropicStreamingUsage(t *testing.T) {
	up := fakeAnthropic(t)
	srv, st := anthropicTestServer(t, up.srv.URL)
	secret, _ := createKey(t, srv.URL, `{"name":"claude-stream","monthly_budget_usd":10}`)
	body := `{"model":"claude-sonnet-4-5","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	status, _, respBody := messages(t, srv.URL, "/v1/messages", secret, body,
		map[string]string{"anthropic-version": "2024-10-22"})
	if status != 200 || !strings.Contains(respBody, "message_stop") {
		t.Fatalf("status=%d body=%s", status, respBody)
	}
	if got := up.version.Load(); got != "2024-10-22" {
		t.Fatalf("anthropic-version = %v, want client value forwarded", got)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	// 100*3 + 50*3*0.1 + 42*15 = 945 micro.
	if len(entries) != 1 || entries[0].CostMicro != 945 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 945-micro entry", entries)
	}
}

func TestAnthropicAuthBudgetAndAllowlist(t *testing.T) {
	up := fakeAnthropic(t)
	srv, _ := anthropicTestServer(t, up.srv.URL)

	status, _, body := messages(t, srv.URL, "/v1/messages", "sg-wrong", messagesBody, nil)
	if status != 401 || !strings.Contains(body, `"authentication_error"`) {
		t.Fatalf("bad key: %d %s", status, body)
	}

	broke, _ := createKey(t, srv.URL, `{"name":"broke","monthly_budget_usd":0.0001}`)
	// First request fits the reservation cap; spend exceeds budget.
	if status, _, _ := messages(t, srv.URL, "/v1/messages", broke, messagesBody, nil); status != 200 {
		t.Fatalf("first request: %d", status)
	}
	callsBefore := up.calls.Load()
	status, _, body = messages(t, srv.URL, "/v1/messages", broke, messagesBody, nil)
	if status != 402 || !strings.Contains(body, `"billing_error"`) {
		t.Fatalf("budget exceeded: %d %s", status, body)
	}
	if up.calls.Load() != callsBefore {
		t.Fatal("upstream called despite exhausted budget")
	}

	miniOnly, _ := createKey(t, srv.URL, `{"name":"gpt-only","allowed_models":["gpt-4o-mini"]}`)
	status, _, body = messages(t, srv.URL, "/v1/messages", miniOnly, messagesBody, nil)
	if status != 403 || !strings.Contains(body, `"permission_error"`) {
		t.Fatalf("allowlist: %d %s", status, body)
	}
}

func TestAnthropicCountTokensAndNotConfigured(t *testing.T) {
	up := fakeAnthropic(t)
	srv, st := anthropicTestServer(t, up.srv.URL)
	secret, _ := createKey(t, srv.URL, `{"name":"counter","monthly_budget_usd":0.0001}`)
	status, _, body := messages(t, srv.URL, "/v1/messages/count_tokens", secret,
		`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`, nil)
	if status != 200 || !strings.Contains(body, `"input_tokens":123`) {
		t.Fatalf("count_tokens: %d %s", status, body)
	}
	if entries, _ := st.ListUsage(context.Background(), 10); len(entries) != 0 {
		t.Fatalf("count_tokens recorded ledger entries: %+v", entries)
	}

	// Server with only an OpenAI upstream: Anthropic route is 503.
	plain, _ := testServer(t, "http://127.0.0.1:1")
	defer plain.Close()
	status, _, body = messages(t, plain.URL, "/v1/messages", secret, messagesBody, nil)
	if status != 503 || !strings.Contains(body, "ANTHROPIC_API_KEY") {
		t.Fatalf("not configured: %d %s", status, body)
	}
}

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// fakeUpstream mimics an OpenAI-compatible provider.
func fakeUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-secret" {
			t.Errorf("upstream auth = %q", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		if req["stream"] == true {
			if so, ok := req["stream_options"].(map[string]any); !ok || so["include_usage"] != true {
				t.Errorf("stream_options not injected: %v", req["stream_options"])
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-1","model":"gpt-4o-mini","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1000,"completion_tokens":500}}`)
	}))
}

func testServer(t *testing.T, upstreamURL string) (*httptest.Server, store.Store) {
	t.Helper()
	cfg := config.Config{
		UpstreamBaseURL: upstreamURL, UpstreamAPIKey: "upstream-secret",
		AdminToken: "admin-token", MaxBodyBytes: 1 << 20,
		UpstreamTimeout: 10 * time.Second, InjectStreamUsage: true,
		ReserveOutputTokens: 1024,
	}
	st := store.NewMemory()
	s := New(cfg, st, pricing.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	return httptest.NewServer(s.Handler()), st
}

func createKey(t *testing.T, base string, payload string) (secret, id string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/admin/keys", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer admin-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("create key: %d %s", resp.StatusCode, b)
	}
	var out struct {
		Secret string `json:"secret"`
		Key    struct {
			ID string `json:"id"`
		} `json:"key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Secret, out.Key.ID
}

func chat(t *testing.T, base, secret, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const chatBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`

func TestProxyRecordsCost(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"ci","monthly_budget_usd":10}`)
	status, body := chat(t, srv.URL, secret, chatBody)
	if status != 200 || !strings.Contains(body, "chatcmpl-1") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	if len(entries) != 1 || entries[0].CostMicro != 450 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 450-micro entry", entries)
	}
}

func TestAuthAndModelAllowlist(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	if status, _ := chat(t, srv.URL, "", chatBody); status != 401 {
		t.Fatalf("no key: %d", status)
	}
	if status, _ := chat(t, srv.URL, "sg-wrong", chatBody); status != 401 {
		t.Fatalf("bad key: %d", status)
	}
	secret, _ := createKey(t, srv.URL, `{"name":"mini-only","allowed_models":["gpt-4o-mini"]}`)
	other := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	if status, _ := chat(t, srv.URL, secret, other); status != 403 {
		t.Fatalf("disallowed model: %d", status)
	}
}

func TestBudgetExceeded(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	// Budget of $0.0004 < one request's $0.00045 actual cost. The first
	// request reserves min(estimate, remaining) and settles over budget;
	// the second must be rejected with 402 before reaching upstream.
	secret, _ := createKey(t, srv.URL, `{"name":"tiny","monthly_budget_usd":0.0004}`)
	if status, _ := chat(t, srv.URL, secret, chatBody); status != 200 {
		t.Fatalf("first request: %d", status)
	}
	status, body := chat(t, srv.URL, secret, chatBody)
	if status != http.StatusPaymentRequired || !strings.Contains(body, "budget_exceeded") {
		t.Fatalf("second request: %d %s", status, body)
	}
}

func TestConcurrentReservationsRespectBudget(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	// Estimate per request ~ (body/4 + 1024 out) tokens ≈ $0.00062.
	// A $0.001 budget admits at most 2 concurrent reservations.
	secret, _ := createKey(t, srv.URL, `{"name":"conc","monthly_budget_usd":0.001}`)
	var wg sync.WaitGroup
	statuses := make([]int, 10)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i], _ = chat(t, srv.URL, secret, chatBody)
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, s := range statuses {
		if s == 200 {
			ok++
		} else if s != http.StatusPaymentRequired {
			t.Fatalf("unexpected status %d", s)
		}
	}
	if ok == 0 || ok > 3 {
		t.Fatalf("admitted %d requests against $0.001 budget", ok)
	}
}

func TestRateLimit(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"rl","rpm":2}`)
	chat(t, srv.URL, secret, chatBody)
	chat(t, srv.URL, secret, chatBody)
	if status, _ := chat(t, srv.URL, secret, chatBody); status != 429 {
		t.Fatalf("third request: %d, want 429", status)
	}
}

func TestStreamingUsage(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"stream"}`)
	body := `{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	status, respBody := chat(t, srv.URL, secret, body)
	if status != 200 || !strings.Contains(respBody, "[DONE]") {
		t.Fatalf("status=%d body=%s", status, respBody)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	if len(entries) != 1 || entries[0].PromptTokens != 10 || entries[0].CompletionTokens != 5 || entries[0].Estimated {
		t.Fatalf("ledger = %+v", entries)
	}
}

func TestAdminAuthAndRevoke(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/admin/keys")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("admin without token: %d", resp.StatusCode)
	}
	secret, id := createKey(t, srv.URL, `{"name":"revoke-me"}`)
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/admin/keys/"+id, nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if status, _ := chat(t, srv.URL, secret, chatBody); status != 401 {
		t.Fatalf("revoked key chat: %d", status)
	}
}

func TestHealthAndDashboard(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	for path, want := range map[string]string{"/healthz": "ok", "/": "spendgate", "/metrics": "spendgate_month_spent_usd"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), want) {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, b)
		}
	}
}

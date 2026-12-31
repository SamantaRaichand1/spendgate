package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeEmbeddingsUpstream answers /v1/embeddings and records the last
// request body and path it saw.
func fakeEmbeddingsUpstream(t *testing.T, status int, response string) (*httptest.Server, *string, *int) {
	t.Helper()
	var lastBody string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer upstream-secret" {
			t.Errorf("upstream auth = %q", r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, response)
	}))
	return srv, &lastBody, &calls
}

func embed(t *testing.T, base, secret, body string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/embeddings", strings.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

const embedBody = `{"model":"text-embedding-3-small","input":"hello world"}`

func TestEmbeddingsRecordsInputCost(t *testing.T) {
	// 50,000 prompt tokens at $0.02/1M = $0.001 = 1000 micro-USD.
	up, _, _ := fakeEmbeddingsUpstream(t, 200,
		`{"object":"list","model":"text-embedding-3-small","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":50000,"total_tokens":50000}}`)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"rag","monthly_budget_usd":10}`)
	status, header, body := embed(t, srv.URL, secret, embedBody)
	if status != 200 || !strings.Contains(body, `"embedding"`) {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := header.Get("X-Spendgate-Cost-Usd"); got != "0.001000" {
		t.Fatalf("cost header = %q", got)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	if len(entries) != 1 || entries[0].CostMicro != 1000 || entries[0].PromptTokens != 50000 ||
		entries[0].CompletionTokens != 0 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 1000-micro input-only entry", entries)
	}
}

func TestEmbeddingsTotalTokensOnlyAndMissingUsage(t *testing.T) {
	up, _, _ := fakeEmbeddingsUpstream(t, 200,
		`{"object":"list","model":"text-embedding-3-large","data":[],"usage":{"total_tokens":10000}}`)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"rag"}`)
	status, _, _ := embed(t, srv.URL, secret,
		`{"model":"text-embedding-3-large","input":["a","b"]}`)
	if status != 200 {
		t.Fatalf("status=%d", status)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	// 10,000 tokens at $0.13/1M = $0.0013 = 1300 micro-USD.
	if len(entries) != 1 || entries[0].CostMicro != 1300 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 1300-micro entry", entries)
	}

	up2, _, _ := fakeEmbeddingsUpstream(t, 200,
		`{"object":"list","model":"text-embedding-3-small","data":[]}`)
	defer up2.Close()
	srv2, st2 := testServer(t, up2.URL)
	defer srv2.Close()
	secret2, _ := createKey(t, srv2.URL, `{"name":"rag2"}`)
	if status, _, _ := embed(t, srv2.URL, secret2, embedBody); status != 200 {
		t.Fatalf("status=%d", status)
	}
	entries, _ = st2.ListUsage(context.Background(), 10)
	wantTokens := int64(len(embedBody))/4 + 1
	if len(entries) != 1 || !entries[0].Estimated || entries[0].PromptTokens != wantTokens {
		t.Fatalf("ledger = %+v, want estimated %d prompt tokens", entries, wantTokens)
	}
}

func TestEmbeddingsBudgetAllowlistAndOutputCap(t *testing.T) {
	up, lastBody, calls := fakeEmbeddingsUpstream(t, 200,
		`{"object":"list","model":"text-embedding-3-small","data":[],"usage":{"prompt_tokens":100000,"total_tokens":100000}}`)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()

	// Model allowlist applies; upstream must not be called.
	secret, _ := createKey(t, srv.URL, `{"name":"chat-only","allowed_models":["gpt-4o-mini"]}`)
	if status, _, _ := embed(t, srv.URL, secret, embedBody); status != 403 {
		t.Fatalf("disallowed model: %d", status)
	}
	if *calls != 0 {
		t.Fatalf("upstream called %d times for disallowed model", *calls)
	}

	// A per-key output cap must not inject max tokens into an
	// embeddings body (there are no output tokens to cap).
	secret, _ = createKey(t, srv.URL, `{"name":"capped","max_output_tokens":16}`)
	status, header, _ := embed(t, srv.URL, secret, embedBody)
	if status != 200 {
		t.Fatalf("capped key embeddings: %d", status)
	}
	if header.Get("X-Spendgate-Max-Output-Tokens") != "" {
		t.Fatal("output-cap header set on embeddings response")
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(*lastBody), &sent); err != nil {
		t.Fatal(err)
	}
	if _, ok := sent["max_completion_tokens"]; ok {
		t.Fatalf("max_completion_tokens injected into embeddings body: %s", *lastBody)
	}
	if _, ok := sent["max_tokens"]; ok {
		t.Fatalf("max_tokens injected into embeddings body: %s", *lastBody)
	}

	// Budget: one call costs 100,000 * $0.02/1M = $0.002, over a
	// $0.001 budget; the next call is rejected before upstream.
	secret, _ = createKey(t, srv.URL, `{"name":"tiny","monthly_budget_usd":0.001}`)
	if status, _, _ := embed(t, srv.URL, secret, embedBody); status != 200 {
		t.Fatalf("first embeddings call: %d", status)
	}
	before := *calls
	status, _, body := embed(t, srv.URL, secret, embedBody)
	if status != http.StatusPaymentRequired || !strings.Contains(body, "budget_exceeded") {
		t.Fatalf("second embeddings call: %d %s", status, body)
	}
	if *calls != before {
		t.Fatal("upstream called despite budget exceeded")
	}
}

func TestEmbeddingsUpstreamErrorAndPriceOverride(t *testing.T) {
	up, _, _ := fakeEmbeddingsUpstream(t, 400,
		`{"error":{"message":"bad input","type":"invalid_request_error","code":"invalid_input"}}`)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"rag"}`)
	status, header, body := embed(t, srv.URL, secret, embedBody)
	if status != 400 || !strings.Contains(body, "invalid_input") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := header.Get("X-Spendgate-Cost-Usd"); got != "0.000000" {
		t.Fatalf("cost header = %q", got)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	if len(entries) != 1 || entries[0].CostMicro != 0 || entries[0].Status != 400 {
		t.Fatalf("ledger = %+v, want one zero-cost 400 entry", entries)
	}

	// A per-key price override prices an embedding model the global
	// table does not know.
	up2, _, _ := fakeEmbeddingsUpstream(t, 200,
		`{"object":"list","model":"acme-embed-1","data":[],"usage":{"prompt_tokens":2000,"total_tokens":2000}}`)
	defer up2.Close()
	srv2, st2 := testServer(t, up2.URL)
	defer srv2.Close()
	secret2, _ := createKey(t, srv2.URL,
		`{"name":"acme","price_overrides":{"acme-embed-1":{"input_per_1m":0.5,"output_per_1m":0}}}`)
	if status, _, _ := embed(t, srv2.URL, secret2,
		`{"model":"acme-embed-1","input":"hi"}`); status != 200 {
		t.Fatalf("override embeddings: %d", status)
	}
	entries, _ = st2.ListUsage(context.Background(), 10)
	// 2,000 tokens at $0.50/1M = $0.001 = 1000 micro-USD, priced.
	if len(entries) != 1 || entries[0].CostMicro != 1000 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one priced 1000-micro entry", entries)
	}
}

package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPriceOverrideGovernsSettledCost(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	// Global gpt-4o-mini is 0.15/0.60; this key negotiated 1/2.
	secret, _ := createKey(t, srv.URL, `{"name":"negotiated","monthly_budget_usd":10,`+
		`"price_overrides":{"GPT-4o-Mini":{"input_per_1m":1,"output_per_1m":2}}}`)
	status, _ := chat(t, srv.URL, secret, chatBody)
	if status != 200 {
		t.Fatalf("status=%d, want 200", status)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	// 1000 prompt * 1 + 500 completion * 2 = 2000 micro.
	if len(entries) != 1 || entries[0].CostMicro != 2000 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 2000-micro priced entry", entries)
	}
}

func TestPriceOverridePricesUnpricedModel(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"x","model":"internal-llm-1","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":500}}`)
	}))
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	secret, _ := createKey(t, srv.URL, `{"name":"internal","monthly_budget_usd":10,`+
		`"price_overrides":{"internal-llm":{"input_per_1m":0.5,"output_per_1m":1}}}`)
	body := `{"model":"internal-llm-1","messages":[{"role":"user","content":"hi"}]}`
	if status, _ := chat(t, srv.URL, secret, body); status != 200 {
		t.Fatalf("status=%d, want 200", status)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	// Prefix override prices the snapshot: 1000*0.5 + 500*1 = 1000 micro,
	// and the entry is priced, not estimated.
	if len(entries) != 1 || entries[0].CostMicro != 1000 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 1000-micro priced entry", entries)
	}
}

func TestPriceOverrideAnthropicCacheAware(t *testing.T) {
	up := fakeAnthropic(t)
	srv, st := anthropicTestServer(t, up.srv.URL)
	secret, _ := createKey(t, srv.URL, `{"name":"claude-negotiated","monthly_budget_usd":10,`+
		`"price_overrides":{"claude-sonnet-4":{"input_per_1m":1,"output_per_1m":2}}}`)
	status, _, body := messages(t, srv.URL, "/v1/messages", secret, messagesBody, nil)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	entries, _ := st.ListUsage(context.Background(), 10)
	// Cache multipliers apply to the override input price:
	// 1000*1 + 100*1.25 + 100*2 + 400*0.1 + 500*2 = 2365 micro.
	if len(entries) != 1 || entries[0].CostMicro != 2365 || entries[0].Estimated {
		t.Fatalf("ledger = %+v, want one 2365-micro entry", entries)
	}
}

func TestCreateKeyPriceOverrideValidation(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	for _, payload := range []string{
		`{"name":"neg","price_overrides":{"gpt-4o":{"input_per_1m":-1,"output_per_1m":1}}}`,
		`{"name":"dup","price_overrides":{"gpt-4o":{"input_per_1m":1,"output_per_1m":1},"GPT-4O":{"input_per_1m":2,"output_per_1m":2}}}`,
		`{"name":"empty","price_overrides":{"  ":{"input_per_1m":1,"output_per_1m":1}}}`,
	} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/keys", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer admin-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("payload %s: status=%d body=%s, want 400", payload, resp.StatusCode, b)
		}
	}
}

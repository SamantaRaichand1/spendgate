package server

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDailyTokenBudgetBlocksAfterSettledUsage(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	// No USD budget at all: the token budget alone must bind. The
	// fake upstream reports 10 prompt + 5 completion tokens, so a
	// 15-token daily budget is exactly exhausted by one request.
	secret, _ := createKey(t, srv.URL, `{"name":"tok","daily_token_budget":15}`)
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	if status, _ := chatWithHeaders(t, srv.URL, secret, body); status != 200 {
		t.Fatalf("first status=%d, want 200", status)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPaymentRequired ||
		!strings.Contains(string(respBody), "token_budget_exceeded") {
		t.Fatalf("second status=%d body=%s, want 402 token_budget_exceeded",
			resp.StatusCode, respBody)
	}
	// A key without a token budget is unaffected.
	other, _ := createKey(t, srv.URL, `{"name":"free"}`)
	if status, _ := chatWithHeaders(t, srv.URL, other, body); status != 200 {
		t.Fatalf("unbudgeted key status=%d, want 200", status)
	}
}

func TestCreateKeyRejectsNegativeTokenBudget(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	for _, payload := range []string{
		`{"name":"bad","daily_token_budget":-1}`,
		`{"name":"bad","monthly_token_budget":-100}`,
	} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/keys",
			strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer admin-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status=%d, want 400", payload, resp.StatusCode)
		}
	}
}

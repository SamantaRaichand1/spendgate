package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func patchKeyReq(t *testing.T, base, id, payload, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPatch, base+"/admin/keys/"+id,
		strings.NewReader(payload))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPatchKeyRaisesBudgetInPlace(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()

	// One request ($0.00045) overshoots the $0.0001 budget; the
	// next is refused until the budget is raised.
	secret, id := createKey(t, srv.URL,
		`{"name":"ci","monthly_budget_usd":0.0001,"daily_budget_usd":5,"rpm":60}`)
	if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
		t.Fatalf("first chat: status=%d body=%s, want 200", status, body)
	}
	if status, body := chat(t, srv.URL, secret, chatBody); status != http.StatusPaymentRequired ||
		!strings.Contains(body, "budget_exceeded") {
		t.Fatalf("before patch: status=%d body=%s, want 402 budget_exceeded", status, body)
	}

	status, body := patchKeyReq(t, srv.URL, id,
		`{"monthly_budget_usd":10,"name":"ci-renamed"}`, "admin-token")
	if status != 200 {
		t.Fatalf("patch: status=%d body=%s", status, body)
	}
	var out struct {
		Key struct {
			Name               string `json:"name"`
			MonthlyBudgetMicro int64  `json:"monthly_budget_micro_usd"`
			DailyBudgetMicro   int64  `json:"daily_budget_micro_usd"`
			RPM                int    `json:"rpm"`
		} `json:"key"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	// Patched fields change; omitted fields are preserved.
	if out.Key.Name != "ci-renamed" || out.Key.MonthlyBudgetMicro != 10_000_000 ||
		out.Key.DailyBudgetMicro != 5_000_000 || out.Key.RPM != 60 {
		t.Fatalf("patched key = %+v", out.Key)
	}

	// The same secret works immediately — no redistribution.
	if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
		t.Fatalf("after patch: status=%d body=%s, want 200", status, body)
	}
	stored, err := st.GetKey(context.Background(), id)
	if err != nil || stored.Name != "ci-renamed" {
		t.Fatalf("stored key = %+v err=%v", stored, err)
	}
}

func TestPatchKeyClearsFields(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()

	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	secret, id := createKey(t, srv.URL, `{"name":"ci","monthly_budget_usd":10,`+
		`"allowed_models":["some-other-model"],"expires_at":"`+expires+`",`+
		`"price_overrides":{"gpt-4o-mini":{"input_per_1m":1,"output_per_1m":2}}}`)
	if status, body := chat(t, srv.URL, secret, chatBody); status != http.StatusForbidden ||
		!strings.Contains(body, "model_not_allowed") {
		t.Fatalf("before patch: status=%d body=%s, want 403 model_not_allowed", status, body)
	}

	status, body := patchKeyReq(t, srv.URL, id,
		`{"allowed_models":[],"expires_at":null,"price_overrides":{}}`, "admin-token")
	if status != 200 {
		t.Fatalf("patch: status=%d body=%s", status, body)
	}
	stored, err := st.GetKey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.AllowedModels) != 0 || stored.ExpiresAt != nil ||
		stored.PriceOverrides != nil {
		t.Fatalf("fields not cleared: %+v", stored)
	}
	if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
		t.Fatalf("after patch: status=%d body=%s, want 200", status, body)
	}
}

func TestPatchKeyValidation(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	_, id := createKey(t, srv.URL, `{"name":"ci","monthly_budget_usd":10}`)

	cases := []struct {
		payload string
		want    int
	}{
		{`{"monthly_budget_usd":-1}`, 400},
		{`{"rpm":null}`, 400},
		{`{"name":"  "}`, 400},
		{`{"name":42}`, 400},
		{`{"expires_at":"2020-01-01T00:00:00Z"}`, 400},
		{`{"expires_at":"not-a-time"}`, 400},
		{`{"allowed_ips":["999.0.0.1"]}`, 400},
		{`{"price_overrides":{"m":{"input_per_1m":-1,"output_per_1m":0}}}`, 400},
		{`{"montly_budget_usd":10}`, 400}, // typo must not no-op
		{`{"revoked":false}`, 400},        // not patchable
		{`not json`, 400},
		{`{}`, 200}, // empty patch is a no-op
	}
	for _, c := range cases {
		if status, body := patchKeyReq(t, srv.URL, id, c.payload, "admin-token"); status != c.want {
			t.Errorf("patch %s: status=%d body=%s, want %d", c.payload, status, body, c.want)
		}
	}
	if status, _ := patchKeyReq(t, srv.URL, "key_missing", `{"rpm":1}`, "admin-token"); status != 404 {
		t.Errorf("missing key: status=%d, want 404", status)
	}
	if status, _ := patchKeyReq(t, srv.URL, id, `{"rpm":1}`, ""); status != 401 {
		t.Errorf("no admin token: status=%d, want 401", status)
	}
}

func TestPatchKeyKeepsRevoked(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	secret, id := createKey(t, srv.URL, `{"name":"ci","monthly_budget_usd":10}`)

	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/admin/keys/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+"admin-"+"token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("revoke: status=%d", resp.StatusCode)
	}

	status, body := patchKeyReq(t, srv.URL, id, `{"monthly_budget_usd":100}`, "admin-token")
	if status != 200 || !strings.Contains(body, `"revoked":true`) {
		t.Fatalf("patch revoked: status=%d body=%s", status, body)
	}
	if status, _ := chat(t, srv.URL, secret, chatBody); status != 401 {
		t.Fatalf("revoked key after patch: status=%d, want 401", status)
	}
}

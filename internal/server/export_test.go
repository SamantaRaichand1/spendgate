package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/store"
)

func seedExport(t *testing.T) (base string, st store.Store, keyID string, closeFn func()) {
	t.Helper()
	up := fakeUpstream(t)
	srv, st := testServer(t, up.URL)
	_, keyID = createKey(t, srv.URL, `{"name":"=2+5+cmd|' /C calc'!A0","monthly_budget_usd":10}`)
	day := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	for _, e := range []store.Usage{
		{ID: "use_1", RequestID: "req_1", KeyID: keyID, Model: "gpt-4o-mini",
			PromptTokens: 1000, CompletionTokens: 500, CostMicro: 450,
			Status: 200, LatencyMS: 42, CreatedAt: day},
		{ID: "use_2", RequestID: "req_2", KeyID: keyID, Model: "@evil",
			PromptTokens: 10, CompletionTokens: 5, CostMicro: 1500000,
			Estimated: true, Status: 200, LatencyMS: 7, CreatedAt: day.Add(time.Hour)},
		{ID: "use_3", RequestID: "req_3", KeyID: keyID, Model: "gpt-4o-mini",
			PromptTokens: 1, CompletionTokens: 1, CostMicro: 3,
			Status: 502, LatencyMS: 9, CreatedAt: day.AddDate(0, 0, 2)},
	} {
		if err := st.RecordUsage(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	return srv.URL, st, keyID, func() { srv.Close(); up.Close() }
}

func exportReq(t *testing.T, url string, auth bool) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if auth {
		req.Header.Set("Authorization", "Bearer admin-token")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestExportCSV(t *testing.T) {
	base, _, _, done := seedExport(t)
	defer done()
	resp, body := exportReq(t, base+"/admin/usage/export?since=2026-12-29&until=2026-12-29", true)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("content-type %q", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "spendgate-usage-") ||
		!strings.HasSuffix(cd, `.csv"`) {
		t.Fatalf("content-disposition %q", cd)
	}
	rows, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	// Header + the two 2026-12-29 rows; the 31st is outside the date-only until.
	if len(rows) != 3 {
		t.Fatalf("rows = %d: %v", len(rows), rows)
	}
	if rows[1][8] != "0.000450" || rows[2][8] != "1.500000" {
		t.Fatalf("cost_usd column: %q %q", rows[1][8], rows[2][8])
	}
	// Formula injection: key name and model must be quote-prefixed.
	if !strings.HasPrefix(rows[1][3], "'=") || rows[2][4] != "'@evil" {
		t.Fatalf("csvSafe not applied: %q %q", rows[1][3], rows[2][4])
	}
	if resp.Header.Get("X-Spendgate-Truncated") != "" {
		t.Fatal("unexpected truncated header")
	}
}

func TestExportJSONTruncatedAndKeyFilter(t *testing.T) {
	base, _, keyID, done := seedExport(t)
	defer done()
	resp, body := exportReq(t, base+"/admin/usage/export?format=json&limit=2&key_id="+keyID, true)
	if resp.StatusCode != 200 || resp.Header.Get("X-Spendgate-Truncated") != "true" {
		t.Fatalf("status %d truncated %q: %s", resp.StatusCode,
			resp.Header.Get("X-Spendgate-Truncated"), body)
	}
	var out struct {
		Usage     []store.Usage `json:"usage"`
		Count     int           `json:"count"`
		Truncated bool          `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if out.Count != 2 || !out.Truncated || out.Usage[0].ID != "use_1" {
		t.Fatalf("export = %+v", out)
	}
	// Unknown key exports empty, not an error.
	_, body = exportReq(t, base+"/admin/usage/export?format=json&key_id=key_nope", true)
	if !strings.Contains(body, `"count":0`) {
		t.Fatalf("empty export: %s", body)
	}
}

func TestExportValidationAndAuth(t *testing.T) {
	base, _, _, done := seedExport(t)
	defer done()
	if resp, _ := exportReq(t, base+"/admin/usage/export", false); resp.StatusCode != 401 {
		t.Fatalf("unauthenticated: %d", resp.StatusCode)
	}
	for _, u := range []string{
		"/admin/usage/export?format=xml",
		"/admin/usage/export?limit=0",
		"/admin/usage/export?limit=100001",
		"/admin/usage/export?limit=abc",
		"/admin/usage/export?since=yesterday",
		"/admin/usage/export?until=2026-13-01",
		"/admin/usage/export?since=2026-12-30&until=2026-12-29",
	} {
		if resp, body := exportReq(t, base+u, true); resp.StatusCode != 400 {
			t.Fatalf("%s: %d %s", u, resp.StatusCode, body)
		}
	}
}

func TestFormatMicroUSDAndCSVSafe(t *testing.T) {
	for micro, want := range map[int64]string{
		0: "0.000000", 1: "0.000001", 450: "0.000450",
		1500000: "1.500000", -250000: "-0.250000",
	} {
		if got := formatMicroUSD(micro); got != want {
			t.Fatalf("formatMicroUSD(%d) = %q, want %q", micro, got, want)
		}
	}
	for in, want := range map[string]string{
		"=SUM(A1)": "'=SUM(A1)", "+x": "'+x", "-x": "'-x", "@x": "'@x",
		"gpt-4o": "gpt-4o", "": "",
	} {
		if got := csvSafe(in); got != want {
			t.Fatalf("csvSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

const ipChatBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`

func chatFrom(t *testing.T, base, secret, xff string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions",
		strings.NewReader(ipChatBody))
	req.Header.Set("Authorization", "Bearer "+secret)
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The httptest client connects from 127.0.0.1.
func TestIPAllowlistEnforced(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()

	allowed, _ := createKey(t, srv.URL,
		`{"name":"local","monthly_budget_usd":10,"allowed_ips":["127.0.0.0/8"]}`)
	if status, _ := chatFrom(t, srv.URL, allowed, ""); status != 200 {
		t.Fatalf("allowed source: status=%d, want 200", status)
	}

	denied, _ := createKey(t, srv.URL,
		`{"name":"remote","monthly_budget_usd":10,"allowed_ips":["203.0.113.0/24"]}`)
	status, body := chatFrom(t, srv.URL, denied, "")
	if status != http.StatusForbidden || !strings.Contains(body, "ip_not_allowed") {
		t.Fatalf("denied source: status=%d body=%s, want 403 ip_not_allowed", status, body)
	}
	// A spoofed X-Forwarded-For must not help while proxy headers
	// are not trusted (the default).
	if status, _ := chatFrom(t, srv.URL, denied, "203.0.113.9"); status != http.StatusForbidden {
		t.Fatalf("spoofed XFF: status=%d, want 403", status)
	}

	// No allowlist: any source.
	open, _ := createKey(t, srv.URL, `{"name":"open","monthly_budget_usd":10}`)
	if status, _ := chatFrom(t, srv.URL, open, ""); status != 200 {
		t.Fatalf("open key: status=%d, want 200", status)
	}
}

func TestIPAllowlistTrustProxyHeaders(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	cfg := config.Config{
		UpstreamBaseURL: up.URL, UpstreamAPIKey: "upstream-secret",
		AdminToken: "admin-token", MaxBodyBytes: 1 << 20,
		UpstreamTimeout: 10 * time.Second, InjectStreamUsage: true,
		ReserveOutputTokens: 1024, TrustProxyHeaders: true,
	}
	s := New(cfg, store.NewMemory(), pricing.Default(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	secret, _ := createKey(t, srv.URL,
		`{"name":"proxied","monthly_budget_usd":10,"allowed_ips":["203.0.113.0/24"]}`)
	if status, _ := chatFrom(t, srv.URL, secret, "203.0.113.9, 10.0.0.1"); status != 200 {
		t.Fatalf("trusted XFF allowed: status=%d, want 200", status)
	}
	if status, _ := chatFrom(t, srv.URL, secret, "198.51.100.9"); status != http.StatusForbidden {
		t.Fatalf("trusted XFF denied: status=%d, want 403", status)
	}
	// No XFF falls back to the TCP peer (127.0.0.1, not allowlisted).
	if status, _ := chatFrom(t, srv.URL, secret, ""); status != http.StatusForbidden {
		t.Fatalf("no XFF: status=%d, want 403", status)
	}
}

func TestIPAllowlistInvalidRejected(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/keys",
		strings.NewReader(`{"name":"bad","allowed_ips":["not-an-ip"]}`))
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

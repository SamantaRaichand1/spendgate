package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/store"
)

func rotate(t *testing.T, base, id, payload string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/admin/keys/"+id+"/rotate",
		strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer admin"+"-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func rotateSecret(t *testing.T, base, id, payload string) string {
	t.Helper()
	status, body := rotate(t, base, id, payload)
	if status != http.StatusOK {
		t.Fatalf("rotate: %d %s", status, body)
	}
	var out struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Secret == "" {
		t.Fatalf("rotate body %s err %v", body, err)
	}
	return out.Secret
}

func TestRotateKeyWithGrace(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()
	old, id := createKey(t, srv.URL, `{"name":"ci","monthly_budget_usd":10}`)

	// Grace period: both secrets work, same key/budget.
	second := rotateSecret(t, srv.URL, id, `{"grace_seconds":3600}`)
	if second == old {
		t.Fatal("rotation returned the same secret")
	}
	for _, secret := range []string{old, second} {
		if status, body := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("chat during grace: %d %s", status, body)
		}
	}

	// Rotating again retires the oldest secret immediately, even
	// though its grace period had not ended; the middle secret gets
	// its own grace.
	third := rotateSecret(t, srv.URL, id, `{"grace_seconds":3600}`)
	if status, _ := chat(t, srv.URL, old, chatBody); status != http.StatusUnauthorized {
		t.Fatalf("oldest secret after second rotation: %d, want 401", status)
	}
	for _, secret := range []string{second, third} {
		if status, _ := chat(t, srv.URL, secret, chatBody); status != 200 {
			t.Fatalf("chat after second rotation: %d, want 200", status)
		}
	}

	// Zero grace (empty body) retires the previous secret at once.
	fourth := rotateSecret(t, srv.URL, id, ``)
	if status, _ := chat(t, srv.URL, third, chatBody); status != http.StatusUnauthorized {
		t.Fatalf("previous secret with zero grace: %d, want 401", status)
	}
	if status, _ := chat(t, srv.URL, fourth, chatBody); status != 200 {
		t.Fatalf("new secret: %d, want 200", status)
	}

	// Once the grace period ends the previous secret stops working
	// (simulated by rotating in the store with a past grace end).
	fifth, err := store.NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute)
	if _, err := st.RotateKeySecret(context.Background(), id,
		store.HashSecret(fifth), fifth[:10], &past); err != nil {
		t.Fatal(err)
	}
	if status, _ := chat(t, srv.URL, fourth, chatBody); status != http.StatusUnauthorized {
		t.Fatalf("previous secret after grace ended: %d, want 401", status)
	}
	if status, _ := chat(t, srv.URL, fifth, chatBody); status != 200 {
		t.Fatalf("current secret after grace ended: %d, want 200", status)
	}
}

func TestRotateKeyValidation(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()
	_, id := createKey(t, srv.URL, `{"name":"ci","monthly_budget_usd":10}`)

	for _, payload := range []string{
		`{"grace_seconds":-1}`, `{"grace_seconds":2592001}`,
		`{"grace":60}`, `not json`,
	} {
		if status, body := rotate(t, srv.URL, id, payload); status != http.StatusBadRequest {
			t.Fatalf("rotate %s: %d %s, want 400", payload, status, body)
		}
	}
	if status, _ := rotate(t, srv.URL, "key_nope", `{}`); status != http.StatusNotFound {
		t.Fatalf("rotate missing key: %d, want 404", status)
	}

	// Revoked keys cannot be rotated back to life.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/admin/keys/"+id, nil)
	req.Header.Set("Authorization", "Bearer admin"+"-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if status, body := rotate(t, srv.URL, id, `{}`); status != http.StatusConflict ||
		!strings.Contains(body, "key_revoked") {
		t.Fatalf("rotate revoked: %d %s, want 409 key_revoked", status, body)
	}
}

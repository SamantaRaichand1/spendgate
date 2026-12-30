package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// insertKey stores a key directly, bypassing admin validation, so
// tests can create already-expired keys.
func insertKey(t *testing.T, st store.Store, expiresAt *time.Time) string {
	t.Helper()
	secret, err := store.NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	key := store.Key{
		ID: store.NewID("key_"), Name: "expiry-test",
		Hash: store.HashSecret(secret), Prefix: secret[:10],
		MonthlyBudgetMicro: 10_000_000, ExpiresAt: expiresAt,
		CreatedAt: time.Now(),
	}
	if err := st.CreateKey(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	return secret
}

func TestExpiredKeyRejected(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, st := testServer(t, up.URL)
	defer srv.Close()

	past := time.Now().Add(-time.Hour)
	expired := insertKey(t, st, &past)
	status, body := chatFrom(t, srv.URL, expired, "")
	if status != http.StatusUnauthorized || !strings.Contains(body, "key_expired") {
		t.Fatalf("expired key: status=%d body=%s, want 401 key_expired", status, body)
	}

	future := time.Now().Add(time.Hour)
	live := insertKey(t, st, &future)
	if status, _ := chatFrom(t, srv.URL, live, ""); status != 200 {
		t.Fatalf("unexpired key: status=%d, want 200", status)
	}

	never := insertKey(t, st, nil)
	if status, _ := chatFrom(t, srv.URL, never, ""); status != 200 {
		t.Fatalf("no-expiry key: status=%d, want 200", status)
	}
}

func TestExpiredKeyRejectedAnthropic(t *testing.T) {
	up := fakeAnthropic(t)
	srv, st := anthropicTestServer(t, up.srv.URL)

	past := time.Now().Add(-time.Minute)
	expired := insertKey(t, st, &past)
	status, _, body := messages(t, srv.URL, "/v1/messages", expired, messagesBody, nil)
	// The Anthropic envelope carries type+message, not our code.
	if status != http.StatusUnauthorized ||
		!strings.Contains(body, `"type":"authentication_error"`) ||
		!strings.Contains(body, "API key expired") {
		t.Fatalf("expired key: status=%d body=%s, want 401 authentication_error/API key expired", status, body)
	}
}

func TestCreateKeyExpiryValidation(t *testing.T) {
	up := newCapturingUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()

	create := func(payload string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/keys",
			strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer admin-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	status, body := create(fmt.Sprintf(
		`{"name":"past","monthly_budget_usd":10,"expires_at":%q}`, past))
	if status != http.StatusBadRequest || !strings.Contains(body, "expires_at") {
		t.Fatalf("past expiry: status=%d body=%s, want 400 mentioning expires_at", status, body)
	}

	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	status, body = create(fmt.Sprintf(
		`{"name":"future","monthly_budget_usd":10,"expires_at":%q}`, future))
	if status != http.StatusCreated || !strings.Contains(body, `"expires_at":"`+future+`"`) {
		t.Fatalf("future expiry: status=%d body=%s, want 201 echoing expires_at", status, body)
	}
}

package server

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// The dashboard must expose the edit-key form wired to
// PATCH /admin/keys/{id} (v0.14.0), prefilled from the summary's
// key list, so budgets can be raised without the API.
func TestDashboardHasEditKeyForm(t *testing.T) {
	up := fakeUpstream(t)
	defer up.Close()
	srv, _ := testServer(t, up.URL)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("dashboard: status=%d", resp.StatusCode)
	}
	html := string(b)
	for _, want := range []string{
		`id="edit-form"`, `id="e-monthly"`, `id="e-expires"`,
		`data-edit=`, `method: "PATCH"`, "startEdit",
		"expires_at:", "price_overrides: prices",
		"data-rotate=", "/rotate", "grace_seconds:",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("dashboard HTML missing %q", want)
		}
	}
}

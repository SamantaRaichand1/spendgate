package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// maxGraceSeconds caps the previous-secret grace period at 30 days:
// long enough for a slow client rollout, short enough that a leaked
// old secret does not stay valid indefinitely by accident.
const maxGraceSeconds = 30 * 24 * 3600

type rotateKeyRequest struct {
	// GraceSeconds is how long the replaced secret keeps working.
	// Omit or 0 to retire it immediately (e.g. after a leak).
	GraceSeconds int64 `json:"grace_seconds"`
}

// rotateKey handles POST /admin/keys/{id}/rotate: issue a new secret
// for the same key (budgets, limits, allowlists, ledger all carry
// over). The old secret keeps authenticating for grace_seconds so
// clients can be updated without downtime; rotating again retires
// the older secret immediately.
func (s *Server) rotateKey(w http.ResponseWriter, r *http.Request) {
	var req rotateKeyRequest
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_request",
				`body must be {"grace_seconds": N}`)
			return
		}
	}
	if req.GraceSeconds < 0 || req.GraceSeconds > maxGraceSeconds {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"grace_seconds must be between 0 and 2592000 (30 days)")
		return
	}
	secret, err := store.NewSecret()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	var previousExpiresAt *time.Time
	if req.GraceSeconds > 0 {
		t := s.now().Add(time.Duration(req.GraceSeconds) * time.Second)
		previousExpiresAt = &t
	}
	key, err := s.store.RotateKeySecret(r.Context(), r.PathValue("id"),
		store.HashSecret(secret), secret[:10], previousExpiresAt)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if errors.Is(err, store.ErrRevoked) {
		writeError(w, http.StatusConflict, "key_revoked",
			"key is revoked; create a new key instead")
		return
	}
	if err != nil {
		s.log.Error("rotate key", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key": key, "secret": secret,
		"previous_secret_expires_at": previousExpiresAt,
		"note":                       "store this secret now; it is not shown again",
	})
}

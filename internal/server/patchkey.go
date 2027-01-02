package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// patchKey handles PATCH /admin/keys/{id}: change a key's budgets and
// limits in place, without revoking it or redistributing a new secret.
//
// The body is a partial create-key object. Omitted fields keep their
// stored values; a field that is present replaces the stored value,
// so 0 removes a budget/limit and "expires_at": null,
// "allowed_models": [], "allowed_ips": [], "price_overrides": {}
// and "alert_overrides": {} (or null) clear those settings. Unknown fields are rejected so a
// typo cannot silently no-op. The secret, creation time and revoked
// state cannot be changed here: a revoked key stays revoked.
func (s *Server) patchKey(w http.ResponseWriter, r *http.Request) {
	key, err := s.store.GetKey(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if err != nil {
		s.log.Error("patch key lookup", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}

	var fields map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&fields); err != nil || fields == nil {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"body must be a JSON object of fields to change")
		return
	}

	invalid := func(msg string) {
		writeError(w, http.StatusBadRequest, "invalid_request", msg)
	}
	// decode unmarshals one present field; ok=false means the caller
	// should stop (an error response has been written). JSON null is
	// rejected for scalar fields: it would otherwise decode as a
	// silent no-op.
	decode := func(name string, dst any) (present, ok bool) {
		raw, present := fields[name]
		if !present {
			return false, true
		}
		delete(fields, name)
		if string(raw) == "null" {
			invalid(name + " must not be null")
			return true, false
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			invalid(name + " has the wrong type")
			return true, false
		}
		return true, true
	}
	nonNegative := func(name string, v float64) bool {
		if v < 0 {
			invalid(name + " must be non-negative")
			return false
		}
		return true
	}

	var name string
	if present, ok := decode("name", &name); !ok {
		return
	} else if present {
		if strings.TrimSpace(name) == "" {
			invalid("name must not be empty")
			return
		}
		key.Name = name
	}
	var monthlyUSD, dailyUSD float64
	if present, ok := decode("monthly_budget_usd", &monthlyUSD); !ok {
		return
	} else if present {
		if !nonNegative("monthly_budget_usd", monthlyUSD) {
			return
		}
		key.MonthlyBudgetMicro = pricing.USDToMicro(monthlyUSD)
	}
	if present, ok := decode("daily_budget_usd", &dailyUSD); !ok {
		return
	} else if present {
		if !nonNegative("daily_budget_usd", dailyUSD) {
			return
		}
		key.DailyBudgetMicro = pricing.USDToMicro(dailyUSD)
	}
	if present, ok := decode("rpm", &key.RPM); !ok {
		return
	} else if present && !nonNegative("rpm", float64(key.RPM)) {
		return
	}
	if present, ok := decode("max_output_tokens", &key.MaxOutputTokens); !ok {
		return
	} else if present && !nonNegative("max_output_tokens", float64(key.MaxOutputTokens)) {
		return
	}
	if present, ok := decode("max_concurrent", &key.MaxConcurrent); !ok {
		return
	} else if present && !nonNegative("max_concurrent", float64(key.MaxConcurrent)) {
		return
	}
	if present, ok := decode("daily_token_budget", &key.DailyTokenBudget); !ok {
		return
	} else if present && !nonNegative("daily_token_budget", float64(key.DailyTokenBudget)) {
		return
	}
	if present, ok := decode("monthly_token_budget", &key.MonthlyTokenBudget); !ok {
		return
	} else if present && !nonNegative("monthly_token_budget", float64(key.MonthlyTokenBudget)) {
		return
	}

	// Collection/expiry fields accept null (or empty) as "clear".
	if raw, present := fields["allowed_models"]; present {
		delete(fields, "allowed_models")
		var models []string
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &models); err != nil {
				invalid("allowed_models must be an array of strings")
				return
			}
		}
		key.AllowedModels = models
	}
	if raw, present := fields["allowed_ips"]; present {
		delete(fields, "allowed_ips")
		var ips []string
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &ips); err != nil {
				invalid("allowed_ips must be an array of strings")
				return
			}
		}
		normalised, err := store.NormalizeAllowedIPs(ips)
		if err != nil {
			invalid("allowed_ips entries must be IPs or CIDR prefixes")
			return
		}
		key.AllowedIPs = normalised
	}
	if raw, present := fields["expires_at"]; present {
		delete(fields, "expires_at")
		if string(raw) == "null" {
			key.ExpiresAt = nil
		} else {
			var expires time.Time
			if err := json.Unmarshal(raw, &expires); err != nil {
				invalid("expires_at must be an RFC 3339 timestamp or null")
				return
			}
			if !expires.After(s.now()) {
				invalid("expires_at must be in the future")
				return
			}
			key.ExpiresAt = &expires
		}
	}
	if raw, present := fields["price_overrides"]; present {
		delete(fields, "price_overrides")
		var overrides map[string]pricing.ModelPrice
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &overrides); err != nil {
				invalid("price_overrides must be an object of model prices")
				return
			}
		}
		normalised, err := pricing.NormalizeOverrides(overrides)
		if err != nil {
			invalid(err.Error())
			return
		}
		key.PriceOverrides = normalised
	}

	if raw, present := fields["alert_overrides"]; present {
		delete(fields, "alert_overrides")
		var overrides *store.AlertOverrides
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &overrides); err != nil {
				invalid("alert_overrides must be an object of alert settings")
				return
			}
		}
		normalised, err := store.NormalizeAlertOverrides(overrides)
		if err != nil {
			invalid(err.Error())
			return
		}
		key.AlertOverrides = normalised
	}

	if len(fields) > 0 {
		for unknown := range fields {
			invalid("unknown field: " + unknown)
			return
		}
	}

	updated, err := s.store.UpdateKey(r.Context(), key)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if err != nil {
		s.log.Error("patch key", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": updated})
}

package server

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/store"
)

const (
	defaultExportLimit = 10000
	maxExportLimit     = 100000
)

// exportUsage streams the ledger as a downloadable CSV (default) or JSON
// file for billing reconciliation. Query params: format=csv|json,
// since/until (RFC 3339, or YYYY-MM-DD; a date-only until covers that
// whole UTC day), key_id, limit (default 10000, max 100000). Entries are
// chronological. When more entries match than the limit, the response
// carries X-Spendgate-Truncated: true (and "truncated": true in JSON) —
// narrow the range or raise the limit; nothing is silently dropped.
func (s *Server) exportUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format := q.Get("format")
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "json" {
		writeError(w, http.StatusBadRequest, "invalid_format", "format must be csv or json")
		return
	}
	limit := defaultExportLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > maxExportLimit {
			writeError(w, http.StatusBadRequest, "invalid_limit",
				fmt.Sprintf("limit must be 1..%d", maxExportLimit))
			return
		}
		limit = n
	}
	since, err := parseExportTime(q.Get("since"), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_since", "since must be RFC 3339 or YYYY-MM-DD")
		return
	}
	until, err := parseExportTime(q.Get("until"), true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_until", "until must be RFC 3339 or YYYY-MM-DD")
		return
	}
	if !since.IsZero() && !until.IsZero() && !until.After(since) {
		writeError(w, http.StatusBadRequest, "invalid_range", "until must be after since")
		return
	}
	// Fetch one extra row so truncation is reported, not guessed.
	entries, err := s.store.UsageInRange(r.Context(), store.UsageFilter{
		KeyID: q.Get("key_id"), Since: since, Until: until, Limit: limit + 1,
	})
	if err != nil {
		s.log.Error("export usage", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	truncated := len(entries) > limit
	if truncated {
		entries = entries[:limit]
		w.Header().Set("X-Spendgate-Truncated", "true")
	}
	stamp := s.now().UTC().Format("20060102")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="spendgate-usage-%s.%s"`, stamp, format))
	if format == "json" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"usage": entries, "count": len(entries), "truncated": truncated,
		})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"created_at", "request_id", "key_id", "key_name", "model",
		"prompt_tokens", "completion_tokens", "cost_micro_usd", "cost_usd",
		"estimated", "status", "latency_ms"})
	for _, e := range entries {
		_ = cw.Write([]string{
			e.CreatedAt.UTC().Format(time.RFC3339), csvSafe(e.RequestID),
			csvSafe(e.KeyID), csvSafe(e.KeyName), csvSafe(e.Model),
			strconv.FormatInt(e.PromptTokens, 10),
			strconv.FormatInt(e.CompletionTokens, 10),
			strconv.FormatInt(e.CostMicro, 10),
			formatMicroUSD(e.CostMicro),
			strconv.FormatBool(e.Estimated),
			strconv.Itoa(e.Status),
			strconv.FormatInt(e.LatencyMS, 10),
		})
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		s.log.Error("export usage csv", "err", err)
	}
}

// parseExportTime accepts RFC 3339 or a UTC date. A date-only until is
// moved to the next midnight so the named day is fully included (the
// store treats until as exclusive).
func parseExportTime(v string, isUntil bool) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse("2006-01-02", v)
	if err != nil {
		return time.Time{}, err
	}
	if isUntil {
		t = t.AddDate(0, 0, 1)
	}
	return t, nil
}

// formatMicroUSD renders integer micro-USD as an exact decimal string
// (no float rounding): 450 -> "0.000450", -1500000 -> "-1.500000".
func formatMicroUSD(micro int64) string {
	sign := ""
	if micro < 0 {
		sign, micro = "-", -micro
	}
	return fmt.Sprintf("%s%d.%06d", sign, micro/1_000_000, micro%1_000_000)
}

// csvSafe neutralises spreadsheet formula injection: a cell starting
// with =, +, -, @, tab or CR is prefixed with a single quote so Excel /
// Sheets treat it as text. Key names and model strings are operator- or
// client-influenced, so they must never execute as formulas.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

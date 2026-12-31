package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/SamantaRaichand1/spendgate/internal/pricing"
)

// proxyEmbeddings is the OpenAI-compatible embeddings route: same
// keys, budgets, rate limits and allowlists as chat, but the cost is
// input tokens only, so the reservation prices the estimated input
// alone and the per-key output cap does not apply. Embedding models
// are priced by their input rate (output rate unused); see
// pricing.Default for the built-in text-embedding-* rates.
func (s *Server) proxyEmbeddings(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	if s.cfg.UpstreamAPIKey == "" {
		writeError(w, http.StatusServiceUnavailable, "provider_not_configured",
			"UPSTREAM_API_KEY is not configured")
		return
	}
	key, body, req, reservationID, priced, ok, release := s.prepareProxy(w, r,
		proxyOptions{withBudget: true, inputOnly: true})
	if !ok {
		return
	}
	defer s.settle(reservationID)
	defer release()

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		s.cfg.UpstreamBaseURL+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.UpstreamAPIKey)
	// No retries, as with chat: a retry could double-bill.
	resp, err := s.client.Do(upReq)
	if err != nil {
		s.record(r, key, req.Model, usage{}, 0, true, http.StatusBadGateway, start)
		writeError(w, http.StatusBadGateway, "upstream_unavailable", "upstream request failed")
		return
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_unavailable", "reading upstream response failed")
		return
	}
	var parsed struct {
		Model string `json:"model"`
		Usage *struct {
			PromptTokens int64 `json:"prompt_tokens"`
			TotalTokens  int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	model := req.Model
	if parsed.Model != "" {
		model = parsed.Model
	}
	var cost int64
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		u, estimated := usage{}, true
		if parsed.Usage != nil {
			// Providers report prompt_tokens, sometimes only
			// total_tokens; for embeddings they are the same count.
			u.PromptTokens = parsed.Usage.PromptTokens
			if u.PromptTokens == 0 {
				u.PromptTokens = parsed.Usage.TotalTokens
			}
			estimated = false
		} else {
			// No usage reported: the input is the whole cost and
			// its size is known, so estimate it (~4 chars/token,
			// as the reservation did) instead of recording zero.
			u.PromptTokens = int64(len(body))/4 + 1
		}
		var costPriced bool
		cost, costPriced = s.pricesFor(key).CostMicro(model, u.PromptTokens, 0)
		s.record(r, key, model, u, cost, estimated || !costPriced || !priced, resp.StatusCode, start)
	} else {
		s.record(r, key, model, usage{}, 0, true, resp.StatusCode, start)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Spendgate-Cost-Usd", strconv.FormatFloat(pricing.MicroToUSD(cost), 'f', 6, 64))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

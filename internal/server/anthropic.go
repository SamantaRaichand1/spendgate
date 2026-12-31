package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/pricing"
)

// writeProxyError emits the error envelope of the provider route the
// client called, so OpenAI and Anthropic SDKs both surface it natively.
func writeProxyError(w http.ResponseWriter, anthropic bool, status int, code, msg string) {
	if !anthropic {
		writeError(w, status, code, msg)
		return
	}
	errType := "api_error"
	switch status {
	case http.StatusBadRequest:
		errType = "invalid_request_error"
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case http.StatusForbidden:
		errType = "permission_error"
	case http.StatusPaymentRequired:
		// Anthropic has no 402; billing_error is its closest type and
		// keeps budget exhaustion distinct from rate limiting.
		errType = "billing_error"
	case http.StatusRequestEntityTooLarge:
		errType = "request_too_large"
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
	}
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": msg},
	})
}

// anthropicUsage mirrors Anthropic's usage object. InputTokens
// excludes cache tokens; cache creation may carry a 5m/1h breakdown.
type anthropicUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

func (u anthropicUsage) cacheCreate() (create5m, create1h int64) {
	if u.CacheCreation != nil {
		return u.CacheCreation.Ephemeral5mInputTokens,
			u.CacheCreation.Ephemeral1hInputTokens
	}
	// No breakdown reported: price creation at the default 5m rate.
	return u.CacheCreationInputTokens, 0
}

// toUsage folds cache tokens into prompt tokens for the ledger, so
// token totals stay comparable across providers.
func (u anthropicUsage) toUsage() usage {
	create5m, create1h := u.cacheCreate()
	return usage{
		PromptTokens:     u.InputTokens + create5m + create1h + u.CacheReadInputTokens,
		CompletionTokens: u.OutputTokens,
	}
}

func (u anthropicUsage) cost(prices *pricing.Table, model string) (int64, bool) {
	create5m, create1h := u.cacheCreate()
	return prices.CostMicroWithCache(model, u.InputTokens,
		create5m, create1h, u.CacheReadInputTokens, u.OutputTokens)
}

// anthropicUpstream builds the upstream request with the real provider
// key substituted and the client's anthropic-version / anthropic-beta
// headers forwarded (version defaults to 2023-06-01).
func (s *Server) anthropicUpstream(r *http.Request, path string, body []byte) (*http.Request, error) {
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		s.cfg.AnthropicBaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("x-api-key", s.cfg.AnthropicAPIKey)
	version := r.Header.Get("anthropic-version")
	if version == "" {
		version = "2023-06-01"
	}
	upReq.Header.Set("anthropic-version", version)
	if beta := r.Header.Get("anthropic-beta"); beta != "" {
		upReq.Header.Set("anthropic-beta", beta)
	}
	return upReq, nil
}

func (s *Server) anthropicConfigured(w http.ResponseWriter) bool {
	if s.cfg.AnthropicAPIKey == "" {
		writeProxyError(w, true, http.StatusServiceUnavailable,
			"provider_not_configured", "ANTHROPIC_API_KEY is not configured")
		return false
	}
	return true
}

// proxyMessages is the Anthropic-native twin of proxyChat: same keys,
// budgets, rate limits and allowlists, Anthropic wire format.
func (s *Server) proxyMessages(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	if !s.anthropicConfigured(w) {
		return
	}
	key, body, req, reservationID, priced, ok, release := s.prepareProxy(w, r, proxyOptions{anthropic: true, withBudget: true})
	if !ok {
		return
	}
	defer s.settle(reservationID)
	defer release()

	// No retries: messages are not idempotent and a retry could
	// double-bill the upstream account.
	upReq, err := s.anthropicUpstream(r, "/v1/messages", body)
	if err != nil {
		writeProxyError(w, true, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		s.record(r, key, req.Model, usage{}, 0, true, http.StatusBadGateway, start)
		writeProxyError(w, true, http.StatusBadGateway, "upstream_unavailable",
			"upstream request failed")
		return
	}
	defer resp.Body.Close()
	if rid := resp.Header.Get("request-id"); rid != "" {
		w.Header().Set("request-id", rid)
	}

	if req.Stream && resp.StatusCode == http.StatusOK {
		model, u, estimated := s.streamAnthropic(w, resp)
		if model == "" {
			model = req.Model
		}
		cost, costPriced := u.cost(s.pricesFor(key), model)
		s.record(r, key, model, u.toUsage(), cost,
			estimated || !costPriced || !priced, resp.StatusCode, start)
		return
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		writeProxyError(w, true, http.StatusBadGateway, "upstream_unavailable",
			"reading upstream response failed")
		return
	}
	var parsed struct {
		Model string          `json:"model"`
		Usage *anthropicUsage `json:"usage"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	u := anthropicUsage{}
	estimated := true
	if parsed.Usage != nil {
		u, estimated = *parsed.Usage, false
	}
	model := req.Model
	if parsed.Model != "" {
		model = parsed.Model
	}
	cost, costPriced := u.cost(s.pricesFor(key), model)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		s.record(r, key, model, u.toUsage(), cost,
			estimated || !costPriced, resp.StatusCode, start)
	} else {
		cost = 0
		s.record(r, key, model, usage{}, 0, true, resp.StatusCode, start)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Spendgate-Cost-Usd", strconv.FormatFloat(pricing.MicroToUSD(cost), 'f', 6, 64))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// streamAnthropic copies Anthropic SSE to the client, flushing per
// line, and extracts usage: input/cache tokens from message_start,
// cumulative output tokens from message_delta. Without a message_delta
// usage it estimates output from streamed text length.
func (s *Server) streamAnthropic(w http.ResponseWriter, resp *http.Response) (string, anthropicUsage, bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	var u anthropicUsage
	var model string
	sawOutputUsage := false
	var textChars int64
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		_, _ = w.Write(line)
		_, _ = w.Write([]byte("\n"))
		if flusher != nil {
			flusher.Flush()
		}
		data, ok := strings.CutPrefix(string(line), "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type    string `json:"type"`
			Message *struct {
				Model string         `json:"model"`
				Usage anthropicUsage `json:"usage"`
			} `json:"message"`
			Delta *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
			Usage *anthropicUsage `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &event) != nil {
			continue
		}
		switch event.Type {
		case "message_start":
			if event.Message != nil {
				model = event.Message.Model
				u = event.Message.Usage
			}
		case "content_block_delta":
			if event.Delta != nil && event.Delta.Type == "text_delta" {
				textChars += int64(len(event.Delta.Text))
			}
		case "message_delta":
			if event.Usage != nil {
				// message_delta usage is cumulative for the message.
				if event.Usage.OutputTokens > u.OutputTokens {
					u.OutputTokens = event.Usage.OutputTokens
				}
				sawOutputUsage = true
			}
		}
	}
	estimated := !sawOutputUsage
	if estimated && textChars > 0 {
		u.OutputTokens = textChars/4 + 1
	}
	return model, u, estimated
}

// countTokens proxies Anthropic's free token-count endpoint: auth,
// rate limit and allowlist apply, but no budget is reserved and
// nothing is recorded in the ledger.
func (s *Server) countTokens(w http.ResponseWriter, r *http.Request) {
	if !s.anthropicConfigured(w) {
		return
	}
	_, body, _, _, _, ok, _ := s.prepareProxy(w, r, proxyOptions{anthropic: true})
	if !ok {
		return
	}
	upReq, err := s.anthropicUpstream(r, "/v1/messages/count_tokens", body)
	if err != nil {
		writeProxyError(w, true, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	// count_tokens is a quick metadata call; bound it tighter than a
	// full generation so a hung upstream cannot pin the client.
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	resp, err := s.client.Do(upReq.WithContext(ctx))
	if err != nil {
		writeProxyError(w, true, http.StatusBadGateway, "upstream_unavailable",
			"upstream request failed")
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		writeProxyError(w, true, http.StatusBadGateway, "upstream_unavailable",
			"reading upstream response failed")
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if rid := resp.Header.Get("request-id"); rid != "" {
		w.Header().Set("request-id", rid)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

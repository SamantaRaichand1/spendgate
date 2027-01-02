// Package server is spendgate's HTTP layer: the OpenAI-compatible and
// Anthropic-native proxies, the admin API, and the embedded dashboard.
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/alerts"
	"github.com/SamantaRaichand1/spendgate/internal/config"
	"github.com/SamantaRaichand1/spendgate/internal/pricing"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

//go:embed dashboard.html
var dashboardHTML []byte

type Server struct {
	cfg    config.Config
	store  store.Store
	prices *pricing.Table
	client *http.Client
	log    *slog.Logger
	now    func() time.Time

	// Budget reservations and rate-limit hits live in the store, so
	// with Postgres strict budget and rpm enforcement hold across
	// replicas. See docs/architecture.md.

	// Budget-alert webhook dispatcher. Always created: a key with
	// its own alert_overrides.webhook_url receives alerts even
	// when the global ALERT_WEBHOOK_URL is unset. alertMu
	// serialises ledger write + threshold check so concurrent
	// requests cannot double-fire or skip a crossing.
	alerter *alerts.Dispatcher
	alertMu sync.Mutex

	// inFlight counts proxied requests currently running per key,
	// for the per-key max_concurrent cap. In-process only: with N
	// replicas the effective cap is max_concurrent x N.
	inFlightMu sync.Mutex
	inFlight   map[string]int
}

func New(cfg config.Config, st store.Store, prices *pricing.Table, log *slog.Logger) *Server {
	s := &Server{
		cfg: cfg, store: st, prices: prices, log: log,
		client:   &http.Client{Timeout: cfg.UpstreamTimeout},
		now:      time.Now,
		inFlight: map[string]int{},
	}
	s.alerter = alerts.New(cfg.AlertWebhookURL, cfg.AlertWebhookSecret, log)
	return s
}

// Close drains pending budget-alert webhooks. Call after HTTP shutdown.
func (s *Server) Close(ctx context.Context) {
	s.alerter.Close(ctx)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("POST /v1/chat/completions", s.proxyChat)
	mux.HandleFunc("POST /v1/embeddings", s.proxyEmbeddings)
	mux.HandleFunc("POST /v1/messages", s.proxyMessages)
	mux.HandleFunc("POST /v1/messages/count_tokens", s.countTokens)
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("POST /admin/keys", s.admin(s.createKey))
	mux.HandleFunc("GET /admin/keys", s.admin(s.listKeys))
	mux.HandleFunc("PATCH /admin/keys/{id}", s.admin(s.patchKey))
	mux.HandleFunc("DELETE /admin/keys/{id}", s.admin(s.revokeKey))
	mux.HandleFunc("POST /admin/keys/{id}/rotate", s.admin(s.rotateKey))
	mux.HandleFunc("GET /admin/keys/{id}/forecast", s.admin(s.keyForecast))
	mux.HandleFunc("GET /admin/usage", s.admin(s.listUsage))
	mux.HandleFunc("GET /admin/usage/export", s.admin(s.exportUsage))
	mux.HandleFunc("GET /admin/summary", s.admin(s.summary))
	return s.withRequestID(mux)
}

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			id = store.NewID("req_")
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

type ctxKey struct{}

func requestID(r *http.Request) string {
	if v, ok := r.Context().Value(ctxKey{}).(string); ok {
		return v
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError emits the OpenAI-style error envelope clients already parse.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": msg, "type": "spendgate_error", "code": code,
	}})
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(dashboardHTML)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// --- client auth ---

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (store.Key, bool) {
	return s.authenticateAs(w, r, false)
}

// authenticateAs accepts a spendgate secret as Bearer token (OpenAI
// style) or x-api-key header (Anthropic style). anthropic selects the
// error envelope so each SDK surfaces errors natively.
func (s *Server) authenticateAs(w http.ResponseWriter, r *http.Request, anthropic bool) (store.Key, bool) {
	secret := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		secret = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if secret == "" {
		secret = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if secret == "" {
		writeProxyError(w, anthropic, http.StatusUnauthorized, "missing_api_key",
			"missing API key (Bearer token or x-api-key header)")
		return store.Key{}, false
	}
	hash := store.HashSecret(secret)
	key, err := s.store.GetKeyByHash(r.Context(), hash)
	if errors.Is(err, store.ErrNotFound) {
		writeProxyError(w, anthropic, http.StatusUnauthorized, "invalid_api_key", "invalid API key")
		return store.Key{}, false
	}
	if err != nil {
		s.log.Error("auth lookup", "err", err)
		writeProxyError(w, anthropic, http.StatusInternalServerError, "internal", "internal error")
		return store.Key{}, false
	}
	if hash != key.Hash && !key.PreviousSecretValid(hash, s.now()) {
		// Matched the rotated-out secret after its grace period.
		writeProxyError(w, anthropic, http.StatusUnauthorized, "invalid_api_key", "invalid API key")
		return store.Key{}, false
	}
	if key.Revoked {
		writeProxyError(w, anthropic, http.StatusUnauthorized, "key_revoked", "API key revoked")
		return store.Key{}, false
	}
	if key.Expired(s.now()) {
		writeProxyError(w, anthropic, http.StatusUnauthorized, "key_expired", "API key expired")
		return store.Key{}, false
	}
	return key, true
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	key, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	names := s.prices.Models()
	if len(key.AllowedModels) > 0 {
		names = key.AllowedModels
	}
	data := make([]map[string]any, 0, len(names))
	for _, n := range names {
		data = append(data, map[string]any{"id": n, "object": "model", "owned_by": "spendgate"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// pricesFor returns the price table effective for a key: the global
// table with the key's per-model overrides applied. Reservation
// estimates and settled costs both use it, so a negotiated or
// internal-transfer price governs the budget end to end.
func (s *Server) pricesFor(key store.Key) *pricing.Table {
	return s.prices.WithOverrides(key.PriceOverrides)
}

// --- budgets ---

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func dayStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// reserve holds an estimate against the key's daily/monthly budgets
// in the store until settle, so the hold is visible to every replica
// sharing the store. Returns the reservation id to settle.
func (s *Server) reserve(ctx context.Context, key store.Key, estimateMicro, estimateTokens int64) (string, error) {
	now := s.now()
	// The hold must outlive the upstream call (the HTTP client timeout
	// bounds it, streaming included) plus ledger write and release.
	// If this process dies first, expiry frees the budget instead of
	// wedging the key.
	ttl := s.cfg.UpstreamTimeout + 2*time.Minute
	if ttl < 5*time.Minute {
		ttl = 5 * time.Minute
	}
	id := store.NewID("res_")
	_, denied, err := s.store.TryReserve(ctx, store.ReservationRequest{
		ID: id, KeyID: key.ID, EstimateMicro: estimateMicro,
		MonthlyBudgetMicro: key.MonthlyBudgetMicro,
		DailyBudgetMicro:   key.DailyBudgetMicro,
		EstimateTokens:     estimateTokens,
		MonthlyTokenBudget: key.MonthlyTokenBudget,
		DailyTokenBudget:   key.DailyTokenBudget,
		MonthStart:         monthStart(now), DayStart: dayStart(now),
		Now: now, ExpiresAt: now.Add(ttl),
	})
	if err != nil {
		return "", err
	}
	switch denied {
	case store.DeniedBudget:
		return "", errBudgetExceeded
	case store.DeniedTokenBudget:
		return "", errTokenBudgetExceeded
	}
	return id, nil
}

var errBudgetExceeded = errors.New("budget exceeded")
var errTokenBudgetExceeded = errors.New("token budget exceeded")

// settle releases a reservation. It runs after the ledger write, so
// there is no window where neither the hold nor the settled cost
// counts; a failed release only leaves the hold to expire, which is
// conservative, but it is logged loudly.
func (s *Server) settle(reservationID string) {
	if reservationID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.ReleaseReservation(ctx, reservationID); err != nil {
		s.log.Error("release reservation", "err", err, "reservation_id", reservationID)
	}
}

// --- proxy ---

type chatRequest struct {
	Model     string `json:"model"`
	Stream    bool   `json:"stream"`
	MaxTokens *int64 `json:"max_tokens"`
	// MaxCompletionTokens is OpenAI's newer name for the output cap;
	// when both are present it wins, matching provider behaviour.
	MaxCompletionTokens *int64          `json:"max_completion_tokens"`
	Messages            json.RawMessage `json:"messages"`
}

// requestedOutputTokens returns the client's output cap, or 0 when
// unset/invalid.
func (r chatRequest) requestedOutputTokens() int64 {
	if r.MaxCompletionTokens != nil && *r.MaxCompletionTokens > 0 {
		return *r.MaxCompletionTokens
	}
	if r.MaxTokens != nil && *r.MaxTokens > 0 {
		return *r.MaxTokens
	}
	return 0
}

// clampOutputTokens rewrites body so the provider generates at most
// cap tokens: an over-cap request is lowered, and a request with no
// cap gets one injected. The field written is the one the provider
// honours — max_tokens for Anthropic; for OpenAI the field the
// client already used, else max_completion_tokens. Other fields are
// preserved byte-for-byte via RawMessage. Returns body unchanged on
// any parse failure (prepareProxy already validated the JSON, so
// this is defensive only).
func clampOutputTokens(body []byte, anthropic bool, req chatRequest, cap int64) []byte {
	field := "max_completion_tokens"
	switch {
	case anthropic:
		field = "max_tokens"
	case req.MaxCompletionTokens == nil && req.MaxTokens != nil:
		field = "max_tokens"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body
	}
	raw, err := json.Marshal(cap)
	if err != nil {
		return body
	}
	fields[field] = raw
	// A stale second cap field could still bind (or confuse) the
	// provider; drop the OpenAI alias we did not write.
	if !anthropic {
		if field == "max_completion_tokens" {
			delete(fields, "max_tokens")
		} else {
			delete(fields, "max_completion_tokens")
		}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

// clientIP resolves the address IP allowlists are checked against:
// the TCP peer, or — only when TRUST_PROXY_HEADERS is set — the first
// X-Forwarded-For entry. An unparseable result is the zero Addr,
// which matches no prefix, so allowlisted keys fail closed.
func (s *Server) clientIP(r *http.Request) netip.Addr {
	if s.cfg.TrustProxyHeaders {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if addr, err := netip.ParseAddr(strings.TrimSpace(first)); err == nil {
				return addr.Unmap()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, _ := netip.ParseAddr(host)
	return addr.Unmap()
}

// proxyOptions selects the route flavour for prepareProxy.
type proxyOptions struct {
	// anthropic selects the Anthropic error envelope.
	anthropic bool
	// withBudget reserves an estimate against the key's budgets.
	withBudget bool
	// inputOnly is for embeddings: there are no output tokens, so the
	// per-key output cap does not apply and the reservation prices
	// the estimated input alone.
	inputOnly bool
}

// prepareProxy runs the shared pre-flight for the provider routes:
// auth, rate limit, body/model validation, model allowlist, and (when
// withBudget) the budget reservation. On failure it has already
// written the provider-shaped error. Caller must settle the
// reservation when ok.
func (s *Server) prepareProxy(w http.ResponseWriter, r *http.Request,
	opts proxyOptions) (key store.Key, body []byte, req chatRequest,
	reservationID string, priced, ok bool, release func()) {
	release = func() {}
	anthropic, withBudget := opts.anthropic, opts.withBudget
	key, ok = s.authenticateAs(w, r, anthropic)
	if !ok {
		return key, nil, req, "", false, false, release
	}
	if len(key.AllowedIPs) > 0 && !store.IPAllowed(key.AllowedIPs, s.clientIP(r)) {
		writeProxyError(w, anthropic, http.StatusForbidden, "ip_not_allowed",
			fmt.Sprintf("source IP is not allowed for key %q", key.Name))
		return key, nil, req, "", false, false, release
	}
	allowed, retry, err := s.store.TryRateLimit(r.Context(), key.ID, key.RPM, s.now())
	if err != nil {
		// Fail closed, like the budget reservation: a store outage
		// must not silently drop the rpm cap.
		s.log.Error("rate limit", "err", err)
		writeProxyError(w, anthropic, http.StatusInternalServerError, "internal", "internal error")
		return key, nil, req, "", false, false, release
	}
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeProxyError(w, anthropic, http.StatusTooManyRequests, "rate_limited",
			fmt.Sprintf("rate limit exceeded for key %q", key.Name))
		return key, nil, req, "", false, false, release
	}
	body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		writeProxyError(w, anthropic, http.StatusRequestEntityTooLarge,
			"body_too_large", "request body too large")
		return key, nil, req, "", false, false, release
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		writeProxyError(w, anthropic, http.StatusBadRequest, "invalid_request",
			"body must be JSON with a model")
		return key, nil, req, "", false, false, release
	}
	if len(key.AllowedModels) > 0 && !modelAllowed(key.AllowedModels, req.Model) {
		writeProxyError(w, anthropic, http.StatusForbidden, "model_not_allowed",
			fmt.Sprintf("model %q is not allowed for key %q", req.Model, key.Name))
		return key, nil, req, "", false, false, release
	}
	if !withBudget {
		return key, body, req, "", false, true, release
	}
	if key.MaxConcurrent > 0 {
		s.inFlightMu.Lock()
		if s.inFlight[key.ID] >= key.MaxConcurrent {
			s.inFlightMu.Unlock()
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-Spendgate-Max-Concurrent", strconv.Itoa(key.MaxConcurrent))
			writeProxyError(w, anthropic, http.StatusTooManyRequests, "concurrency_limited",
				fmt.Sprintf("concurrency limit exceeded for key %q", key.Name))
			return key, nil, req, "", false, false, release
		}
		s.inFlight[key.ID]++
		s.inFlightMu.Unlock()
		release = func() {
			s.inFlightMu.Lock()
			if s.inFlight[key.ID] <= 1 {
				delete(s.inFlight, key.ID)
			} else {
				s.inFlight[key.ID]--
			}
			s.inFlightMu.Unlock()
		}
	}
	// Enforce the key's per-request output cap before reserving, so
	// the reservation prices what the provider can actually generate.
	// Clamping (not rejecting) keeps clients that default to a huge
	// max_tokens working; the header makes the clamp visible.
	if key.MaxOutputTokens > 0 && !opts.inputOnly {
		if req.requestedOutputTokens() == 0 ||
			req.requestedOutputTokens() > key.MaxOutputTokens {
			body = clampOutputTokens(body, anthropic, req, key.MaxOutputTokens)
			w.Header().Set("X-Spendgate-Max-Output-Tokens",
				strconv.FormatInt(key.MaxOutputTokens, 10))
		}
	}
	// Reserve an estimate: ~4 chars/token of request body plus the
	// requested (or default) output cap, priced at the model's rates.
	// Input-only routes (embeddings) reserve the input estimate alone.
	var outTokens int64
	if !opts.inputOnly {
		outTokens = s.cfg.ReserveOutputTokens
		if requested := req.requestedOutputTokens(); requested > 0 {
			outTokens = requested
		}
		if key.MaxOutputTokens > 0 && key.MaxOutputTokens < outTokens {
			outTokens = key.MaxOutputTokens
		}
	}
	inTokens := int64(len(body))/4 + 1
	estimate, priced := s.pricesFor(key).CostMicro(req.Model, inTokens, outTokens)
	reservationID, err = s.reserve(r.Context(), key, estimate, inTokens+outTokens)
	if err != nil {
		release()
	}
	if errors.Is(err, errBudgetExceeded) {
		writeProxyError(w, anthropic, http.StatusPaymentRequired, "budget_exceeded",
			fmt.Sprintf("budget exceeded for key %q", key.Name))
		return key, nil, req, "", priced, false, release
	}
	if errors.Is(err, errTokenBudgetExceeded) {
		writeProxyError(w, anthropic, http.StatusPaymentRequired, "token_budget_exceeded",
			fmt.Sprintf("token budget exceeded for key %q", key.Name))
		return key, nil, req, "", priced, false, release
	}
	if err != nil {
		s.log.Error("reserve", "err", err)
		writeProxyError(w, anthropic, http.StatusInternalServerError, "internal", "internal error")
		return key, nil, req, "", priced, false, release
	}
	return key, body, req, reservationID, priced, true, release
}

func (s *Server) proxyChat(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	if s.cfg.UpstreamAPIKey == "" {
		writeError(w, http.StatusServiceUnavailable, "provider_not_configured",
			"UPSTREAM_API_KEY is not configured")
		return
	}
	key, body, req, reservationID, priced, ok, release := s.prepareProxy(w, r, proxyOptions{withBudget: true})
	if !ok {
		return
	}
	defer s.settle(reservationID)
	defer release()

	upBody := body
	if req.Stream && s.cfg.InjectStreamUsage {
		upBody = injectStreamUsage(body)
	}
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		s.cfg.UpstreamBaseURL+"/v1/chat/completions", bytes.NewReader(upBody))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.UpstreamAPIKey)
	// No retries: chat completions are not idempotent and a retry could
	// double-bill the upstream account.
	resp, err := s.client.Do(upReq)
	if err != nil {
		s.record(r, key, req.Model, usage{}, 0, true, http.StatusBadGateway, start)
		writeError(w, http.StatusBadGateway, "upstream_unavailable", "upstream request failed")
		return
	}
	defer resp.Body.Close()

	if req.Stream && resp.StatusCode == http.StatusOK {
		u, estimated := s.streamThrough(w, resp)
		cost, costPriced := s.pricesFor(key).CostMicro(req.Model, u.PromptTokens, u.CompletionTokens)
		s.record(r, key, req.Model, u, cost, estimated || !costPriced || !priced, resp.StatusCode, start)
		return
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_unavailable", "reading upstream response failed")
		return
	}
	var parsed struct {
		Model string `json:"model"`
		Usage *usage `json:"usage"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	u := usage{}
	estimated := true
	if parsed.Usage != nil {
		u, estimated = *parsed.Usage, false
	}
	model := req.Model
	if parsed.Model != "" {
		model = parsed.Model
	}
	cost, costPriced := s.pricesFor(key).CostMicro(model, u.PromptTokens, u.CompletionTokens)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		s.record(r, key, model, u, cost, estimated || !costPriced, resp.StatusCode, start)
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

// streamThrough copies SSE to the client, flushing per line, and
// extracts usage from the final chunk. Without a usage chunk it
// estimates completion tokens from streamed content length.
func (s *Server) streamThrough(w http.ResponseWriter, resp *http.Response) (usage, bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	var u usage
	estimated := true
	var contentChars int64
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
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Usage   *usage `json:"usage"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Usage != nil {
			u, estimated = *chunk.Usage, false
		}
		for _, c := range chunk.Choices {
			contentChars += int64(len(c.Delta.Content))
		}
	}
	if estimated && contentChars > 0 {
		u.CompletionTokens = contentChars/4 + 1
	}
	return u, estimated
}

func injectStreamUsage(body []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	if _, exists := m["stream_options"]; exists {
		return body
	}
	m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

func modelAllowed(allowed []string, model string) bool {
	for _, a := range allowed {
		if strings.EqualFold(a, model) || strings.HasPrefix(strings.ToLower(model), strings.ToLower(a)) {
			return true
		}
	}
	return false
}

func (s *Server) record(r *http.Request, key store.Key, model string, u usage,
	costMicro int64, estimated bool, status int, start time.Time) {
	entry := store.Usage{
		ID: store.NewID("use_"), RequestID: requestID(r), KeyID: key.ID,
		Model: model, PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens,
		CostMicro: costMicro, Estimated: estimated, Status: status,
		LatencyMS: s.now().Sub(start).Milliseconds(), CreatedAt: s.now(),
	}
	// Ledger writes must not fail the client request, but must be loud.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Alerts run only when this key has somewhere to send them:
	// its own webhook_url, else the global ALERT_WEBHOOK_URL. An
	// explicit empty webhook_url mutes the key.
	alertsOn := costMicro > 0 && s.alertSettingsFor(key).webhookURL != ""
	if alertsOn {
		// Serialise write + crossing check: before/after totals are
		// only exact if no other request records in between.
		s.alertMu.Lock()
		defer s.alertMu.Unlock()
	}
	if err := s.store.RecordUsage(ctx, entry); err != nil {
		s.log.Error("record usage", "err", err, "request_id", entry.RequestID)
		return
	}
	if alertsOn {
		s.checkBudgetAlerts(ctx, key, costMicro)
		s.checkAnomalyAlert(ctx, key, costMicro)
		s.checkForecastAlert(ctx, key, costMicro)
	}
}

// checkBudgetAlerts enqueues a webhook event for each daily/monthly
// threshold this request's cost crossed. Caller holds alertMu.
func (s *Server) checkBudgetAlerts(ctx context.Context, key store.Key, costMicro int64) {
	settings := s.alertSettingsFor(key)
	now := s.now()
	for _, period := range []struct {
		name   string
		budget int64
		since  time.Time
	}{
		{"monthly", key.MonthlyBudgetMicro, monthStart(now)},
		{"daily", key.DailyBudgetMicro, dayStart(now)},
	} {
		if period.budget <= 0 {
			continue
		}
		totals, err := s.store.UsageForKey(ctx, key.ID, period.since)
		if err != nil {
			s.log.Error("budget alert totals", "err", err, "key", key.Name)
			continue
		}
		after := totals.CostMicro
		for _, pct := range alerts.Crossed(period.budget, after-costMicro, after, settings.budgetThresholds) {
			s.alerter.EnqueueTo(settings.webhookURL, alerts.Event{
				ID: store.NewID("evt_"), Type: "budget_threshold",
				KeyID: key.ID, KeyName: key.Name, Period: period.name,
				ThresholdPct: pct, BudgetMicroUSD: period.budget,
				SpentMicroUSD: after, PeriodStart: period.since, CreatedAt: now,
			})
		}
	}
}

// checkAnomalyAlert enqueues one spend_anomaly event when this
// request pushed today's spend across the anomaly threshold:
// AnomalyMultiplier times the average daily spend over the previous
// AnomalyBaselineDays UTC days, floored at AnomalyMinMicroUSD. Keys
// with no spend in the baseline window never fire (a brand-new key's
// first day is covered by budget thresholds, not velocity). Caller
// holds alertMu, so the crossing fires exactly once per day.
func (s *Server) checkAnomalyAlert(ctx context.Context, key store.Key, costMicro int64) {
	// Effective settings: the key's alert overrides win over the
	// global ANOMALY_* config field by field, including a
	// multiplier of 0 (disabled for this key) or one that enables
	// the alert for this key alone.
	settings := s.alertSettingsFor(key)
	if settings.anomalyMultiplier <= 1 || settings.anomalyBaselineDays < 1 {
		return
	}
	now := s.now()
	today := dayStart(now)
	windowStart := today.AddDate(0, 0, -settings.anomalyBaselineDays)
	window, err := s.store.UsageForKey(ctx, key.ID, windowStart)
	if err != nil {
		s.log.Error("anomaly alert totals", "err", err, "key", key.Name)
		return
	}
	todayTotals, err := s.store.UsageForKey(ctx, key.ID, today)
	if err != nil {
		s.log.Error("anomaly alert totals", "err", err, "key", key.Name)
		return
	}
	after := todayTotals.CostMicro
	baselineDaily := (window.CostMicro - after) / int64(settings.anomalyBaselineDays)
	if !alerts.AnomalyCrossed(baselineDaily, settings.anomalyMultiplier,
		settings.anomalyMinMicroUSD, after-costMicro, after) {
		return
	}
	s.alerter.EnqueueTo(settings.webhookURL, alerts.Event{
		ID: store.NewID("evt_"), Type: "spend_anomaly",
		KeyID: key.ID, KeyName: key.Name, Period: "daily",
		SpentMicroUSD: after, PeriodStart: today, CreatedAt: now,
		Multiplier:            settings.anomalyMultiplier,
		BaselineDailyMicroUSD: baselineDaily,
		BaselineDays:          settings.anomalyBaselineDays,
	})
}

// --- admin ---

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AdminToken == "" {
			writeError(w, http.StatusServiceUnavailable, "admin_disabled",
				"ADMIN_TOKEN is not configured")
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.AdminToken)) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid_admin_token", "invalid admin token")
			return
		}
		next(w, r)
	}
}

type createKeyRequest struct {
	Name             string  `json:"name"`
	MonthlyBudgetUSD float64 `json:"monthly_budget_usd"`
	DailyBudgetUSD   float64 `json:"daily_budget_usd"`
	RPM              int     `json:"rpm"`
	MaxOutputTokens  int64   `json:"max_output_tokens"`
	MaxConcurrent    int     `json:"max_concurrent"`
	// DailyTokenBudget / MonthlyTokenBudget cap total tokens per
	// UTC day / calendar month; 0 means unlimited.
	DailyTokenBudget   int64    `json:"daily_token_budget"`
	MonthlyTokenBudget int64    `json:"monthly_token_budget"`
	AllowedModels      []string `json:"allowed_models"`
	AllowedIPs         []string `json:"allowed_ips"`
	// ExpiresAt is an optional RFC 3339 timestamp after which the
	// key stops authenticating. Omit for a key that never expires.
	ExpiresAt *time.Time `json:"expires_at"`
	// PriceOverrides optionally replaces global model prices for
	// this key: {"model": {"input_per_1m": x, "output_per_1m": y}}.
	PriceOverrides map[string]pricing.ModelPrice `json:"price_overrides"`
	// AlertOverrides optionally replaces individual global
	// forecast/anomaly alert settings for this key; omitted fields
	// inherit the global configuration, 0 disables that alert for
	// this key. See store.AlertOverrides.
	AlertOverrides *store.AlertOverrides `json:"alert_overrides"`
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	var req createKeyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil ||
		strings.TrimSpace(req.Name) == "" || req.MonthlyBudgetUSD < 0 || req.DailyBudgetUSD < 0 || req.RPM < 0 || req.MaxOutputTokens < 0 || req.MaxConcurrent < 0 || req.DailyTokenBudget < 0 || req.MonthlyTokenBudget < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"name is required; budgets, token budgets, rpm, max_output_tokens and max_concurrent must be non-negative")
		return
	}
	allowedIPs, err := store.NormalizeAllowedIPs(req.AllowedIPs)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"allowed_ips entries must be IPs or CIDR prefixes")
		return
	}
	priceOverrides, err := pricing.NormalizeOverrides(req.PriceOverrides)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	alertOverrides, err := store.NormalizeAlertOverrides(req.AlertOverrides)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(s.now()) {
		// An already-expired key is almost always a timezone slip;
		// reject it instead of issuing a key that can never work.
		writeError(w, http.StatusBadRequest, "invalid_request",
			"expires_at must be in the future")
		return
	}
	secret, err := store.NewSecret()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	key := store.Key{
		ID: store.NewID("key_"), Name: req.Name, Hash: store.HashSecret(secret),
		Prefix: secret[:10], MonthlyBudgetMicro: pricing.USDToMicro(req.MonthlyBudgetUSD),
		DailyBudgetMicro: pricing.USDToMicro(req.DailyBudgetUSD), RPM: req.RPM,
		MaxOutputTokens: req.MaxOutputTokens, MaxConcurrent: req.MaxConcurrent,
		DailyTokenBudget: req.DailyTokenBudget, MonthlyTokenBudget: req.MonthlyTokenBudget,
		AllowedModels: req.AllowedModels, AllowedIPs: allowedIPs,
		ExpiresAt: req.ExpiresAt, PriceOverrides: priceOverrides,
		AlertOverrides: alertOverrides,
		CreatedAt:      s.now(),
	}
	if err := s.store.CreateKey(r.Context(), key); err != nil {
		s.log.Error("create key", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"key": key, "secret": secret,
		"note": "store this secret now; it is not shown again",
	})
}

type keyView struct {
	store.Key
	MonthlySpentUSD float64 `json:"monthly_spent_usd"`
	DailySpentUSD   float64 `json:"daily_spent_usd"`
	RequestsMonth   int64   `json:"requests_this_month"`
	MonthlyTokens   int64   `json:"monthly_tokens"`
	DailyTokens     int64   `json:"daily_tokens"`
	// Forecast projects month-end spend at current velocity; see
	// forecast.go. Present for every key, revoked included.
	Forecast Forecast `json:"forecast"`
}

func (s *Server) keyViews(ctx context.Context) ([]keyView, error) {
	keys, err := s.store.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]keyView, 0, len(keys))
	for _, k := range keys {
		month, err := s.store.UsageForKey(ctx, k.ID, monthStart(now))
		if err != nil {
			return nil, err
		}
		day, err := s.store.UsageForKey(ctx, k.ID, dayStart(now))
		if err != nil {
			return nil, err
		}
		forecast, err := s.forecastFor(ctx, k, month.CostMicro)
		if err != nil {
			return nil, err
		}
		out = append(out, keyView{Key: k,
			MonthlySpentUSD: pricing.MicroToUSD(month.CostMicro),
			DailySpentUSD:   pricing.MicroToUSD(day.CostMicro),
			RequestsMonth:   month.Requests,
			MonthlyTokens:   month.PromptTokens + month.CompletionTokens,
			DailyTokens:     day.PromptTokens + day.CompletionTokens,
			Forecast:        forecast})
	}
	return out, nil
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	views, err := s.keyViews(r.Context())
	if err != nil {
		s.log.Error("list keys", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": views})
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) {
	err := s.store.RevokeKey(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

func (s *Server) listUsage(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	entries, err := s.store.ListUsage(r.Context(), limit)
	if err != nil {
		s.log.Error("list usage", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	if entries == nil {
		entries = []store.Usage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"usage": entries})
}

func (s *Server) summary(w http.ResponseWriter, r *http.Request) {
	views, err := s.keyViews(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	var monthUSD, dayUSD float64
	var requests int64
	for _, v := range views {
		monthUSD += v.MonthlySpentUSD
		dayUSD += v.DailySpentUSD
		requests += v.RequestsMonth
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"month_spent_usd": monthUSD, "today_spent_usd": dayUSD,
		"requests_this_month": requests, "keys": views,
		"priced_models": s.prices.Models(),
	})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	// Unauthenticated by design for Prometheus scraping inside a trusted
	// network; do not expose spendgate publicly without a fronting proxy.
	views, err := s.keyViews(r.Context())
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	fmt.Fprintln(w, "# HELP spendgate_month_spent_usd Month-to-date spend per key (USD)")
	fmt.Fprintln(w, "# TYPE spendgate_month_spent_usd gauge")
	for _, v := range views {
		fmt.Fprintf(w, "spendgate_month_spent_usd{key=%q} %f\n", v.Name, v.MonthlySpentUSD)
		fmt.Fprintf(w, "spendgate_requests_month{key=%q} %d\n", v.Name, v.RequestsMonth)
	}
}

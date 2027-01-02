# spendgate architecture

```
clients (SDKs, CI, agents)
  │  Bearer sg-...            ┌──────────────┐   Bearer provider key
  ├──────────────────────────▶│  spendgate   │──────────────────▶ OpenAI-compatible upstream
  │                           │              │
dashboard / admin API ───────▶│  auth        │
                              │  rate limit  │      ┌────────────┐
                              │  budget      │─────▶│  Postgres  │ keys (hashed) + usage ledger
                              │  reserve     │      └────────────┘
                              │  proxy+usage │
                              └──────────────┘
```

## Request path

1. **Auth** — the client secret is SHA-256 hashed and looked up;
   unknown/revoked keys get 401, as do keys past their optional
   `expires_at` (`401 key_expired`). After a rotation
   (`POST /admin/keys/{id}/rotate`) the previous secret's hash also
   resolves, but only until its grace deadline
   (`previous_expires_at`); only one previous secret is kept.
   Plaintext secrets are never stored.
2. **IP allowlist** — when the key sets `allowed_ips` (normalised CIDR
   prefixes; bare IPs become /32 or /128), the client address must fall
   inside one, else `403 ip_not_allowed` before rate limiting. The
   address is the TCP peer; with `TRUST_PROXY_HEADERS=true` it is the
   first `X-Forwarded-For` entry (only safe behind a proxy that
   overwrites that header — otherwise clients spoof it). Unparseable
   addresses match nothing, so allowlisted keys fail closed.
3. **Rate limit** — per-key sliding 60s window (`rpm`, 0 = unlimited).
   Hits are recorded in the store (`spendgate_rate_hits` with Postgres,
   count-and-record serialised per key by advisory lock), so the cap
   is global across replicas; expired hits are pruned per key on each
   check. Hits are stamped with the serving replica's clock — keep
   replica clocks NTP-synced. A store error fails closed (`500`), as
   with budget reservations.
4. **Model allowlist** — exact or prefix match (dated snapshots inherit
   the base model), checked before any upstream call.
   **Output cap** — when the key sets `max_output_tokens`, an over-cap
   or unset output limit is rewritten to the cap (`max_tokens` for
   Anthropic; the client's own field, else `max_completion_tokens`, for
   OpenAI) before reserving, so the reservation prices the true maximum
   generation. Clamping rather than rejecting keeps clients with huge
   default `max_tokens` working; the response carries
   `X-Spendgate-Max-Output-Tokens` when a clamp happened.
   `count_tokens` is never clamped.
   **Concurrency cap** — when the key sets `max_concurrent`, an
   in-process per-key counter admits at most that many simultaneous
   proxied requests; excess requests get `429 concurrency_limited`
   before reserving budget. The slot is released when the handler
   finishes (including streaming) or when the budget reservation
   fails. Per-replica only: effective cap scales with replica count.
5. **Budget reservation** — estimated cost (input ≈ body chars/4,
   output = `max_tokens` or `RESERVE_OUTPUT_TOKENS`, priced per model)
   is held against the key's remaining daily/monthly budget in the
   store (`spendgate_reservations`), atomically with the ledger sum:
   Postgres serialises the check per key with a transaction-scoped
   advisory lock, so concurrent requests on different replicas cannot
   both pass against the same remaining budget. Holds carry an expiry
   (upstream timeout + margin, min 5m); a replica that dies
   mid-request frees its budget at expiry instead of wedging the key.
   Exhausted budget → `402` and the upstream is never called. The
   same reservation also holds the estimated total tokens
   (input estimate + output cap) against the key's optional
   `daily_token_budget` / `monthly_token_budget`, settled from the
   ledger's prompt + completion tokens; token exhaustion is
   `402 token_budget_exceeded` (USD denial wins when both bind).
5. **Proxy** — body forwarded unchanged except credentials (provider
   key substituted: Bearer for OpenAI-compatible, `x-api-key` for
   Anthropic, whose `anthropic-version`/`anthropic-beta` headers are
   forwarded) and, for OpenAI streaming, injected
   `stream_options.include_usage` (configurable). No retries:
   completions are not idempotent. Both provider routes share steps
   1–4 and 6; only wire format, error envelope and usage shape differ.
   Anthropic `count_tokens` skips reservation and ledger (it is free).
6. **Settle** — reservation released; actual cost from provider
   `usage` (non-streaming body or final SSE chunk) written to the
   ledger (Anthropic: `message_start` input/cache tokens plus
   cumulative `message_delta` output when streaming; cache tokens are
   priced at 1.25x/2x/0.1x of input and folded into prompt tokens).
   Missing usage (e.g. upstream ignores `include_usage`) falls
   back to a content-length estimate flagged `estimated=true`.
   Unpriced models record $0, also flagged. Pricing is per key: the
   global table merged with the key's `price_overrides` (validated at
   creation, stored as JSONB in Postgres, preserved across bootstrap
   re-upserts) prices both the step-4 reservation estimate and the
   settled cost, so negotiated/internal rates govern the budget end
   to end.

## Money

All amounts are int64 micro-USD. A price of *P* USD per 1M tokens is
numerically *P* micro-USD per token, so cost conversion has a single
rounding step and budget sums are exact.

## Stores

`store.Store` has two implementations: Postgres (pgx, idempotent DDL
applied at startup under an advisory lock so replicas can start
together, indexes on `(key_id, created_at)`) and in-memory (local
dev/tests, data lost on restart; reservations and rate-limit hits
then only span the one process). Budget periods are UTC calendar
month/day, computed from
ledger sums plus live reservations — there is no separate counter to
drift.

## Known limits

- Budget-alert threshold checks are serialised per replica, so with
  multiple replicas an alert could in
  principle double-fire if two requests cross a threshold at the same
  instant on different replicas; events carry ids for dedup.
- A request can settle above its reservation if actual output exceeds
  the estimate; the next request is then blocked. Set `max_tokens` on
  clients for tighter bounds.
- `/metrics` is unauthenticated by design for Prometheus scraping;
  front spendgate with your ingress and restrict it there.
- No TLS termination; terminate at your proxy/ingress.

## Failure behaviour

- Upstream unreachable → `502 upstream_unavailable`, ledger entry with
  status 502 and $0 cost, reservation released.
- Upstream 4xx/5xx → status and body passed through verbatim, $0 cost
  recorded.
- Ledger write failure → client request still succeeds; error logged
  at ERROR with the request id (money visibility over client failure,
  but loud).
- Graceful shutdown on SIGINT/SIGTERM (15s drain); upstream timeout
  configurable; request bodies capped (`MAX_BODY_BYTES`).

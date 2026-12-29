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
   revoked/unknown keys get 401. Plaintext secrets are never stored.
2. **Rate limit** — per-key sliding 60s window (`rpm`, 0 = unlimited).
3. **Model allowlist** — exact or prefix match (dated snapshots inherit
   the base model), checked before any upstream call.
4. **Budget reservation** — estimated cost (input ≈ body chars/4,
   output = `max_tokens` or `RESERVE_OUTPUT_TOKENS`, priced per model)
   is held against the key's remaining daily/monthly budget under a
   mutex, together with the ledger query, so concurrent requests
   cannot both pass against the same remaining budget. Exhausted
   budget → `402` and the upstream is never called.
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
   Unpriced models record $0, also flagged.

## Money

All amounts are int64 micro-USD. A price of *P* USD per 1M tokens is
numerically *P* micro-USD per token, so cost conversion has a single
rounding step and budget sums are exact.

## Stores

`store.Store` has two implementations: Postgres (pgx, idempotent DDL
applied at startup, indexes on `(key_id, created_at)`) and in-memory
(local dev/tests, data lost on restart). Budget periods are UTC
calendar month/day, computed from ledger sums — there is no separate
counter to drift.

## Known limits (v0.1)

- **Single-replica strict enforcement.** Reservations live in process
  memory. With multiple replicas sharing Postgres, each replica sees
  the same ledger but not the others' in-flight reservations, so a key
  can overshoot by roughly the in-flight estimate per extra replica.
  Roadmap: Postgres advisory-lock reservations.
- Rate limits are likewise per-replica.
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

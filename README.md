# spendgate

**Per-key LLM spend budgets in front of your provider key.** One shared
OpenAI/Anthropic key usually means one surprise bill and no way to say
"CI evals get $50/month, the intern's agent gets $10, and nobody calls
the expensive model." spendgate is a small Go proxy that sits between
your clients and any OpenAI-compatible provider, issues its own API
keys with hard monthly/daily budgets, rate limits and model allowlists,
and records every request's cost in a ledger you can inspect.

- OpenAI-compatible: point existing SDKs at spendgate, swap the key.
  Chat completions and embeddings (`POST /v1/embeddings`, input-token
  pricing, built-in `text-embedding-*` rates) share the same keys and
  budgets, so RAG indexing spend is capped like chat spend.
- Anthropic-native too: `POST /v1/messages` (plus `count_tokens`) with
  the same keys/budgets, `x-api-key` auth, Anthropic error envelopes,
  streaming usage from `message_start`/`message_delta`, and prompt-cache
  pricing (5m creation 1.25x, 1h creation 2x, cache reads 0.1x input).
- Hard budgets (monthly + optional daily, UTC) enforced *before* the
  upstream call via in-flight reservations in Postgres, so concurrent
  requests — including on different replicas — cannot race past a cap.
- Per-key requests/minute limits and model allowlists.
- Streaming supported; usage is captured from the final SSE chunk
  (spendgate injects `stream_options.include_usage` unless disabled).
- Money is integer micro-USD end to end — no float drift.
- Budget-alert webhooks at configurable spend thresholds (default
  50/80/100% of daily and monthly budgets), plus spend-anomaly and
  budget-forecast events (projected month-end spend crossing the
  monthly budget), HMAC-signed if you set a secret, delivered async
  with retries — never blocking a request. Forecast/anomaly settings
  can be overridden per key (earlier warning for one key, silence
  for another).
- Postgres ledger (or in-memory for a quick local try), embedded
  dashboard, Prometheus metrics, structured JSON logs.
- Usage export for billing reconciliation: `GET /admin/usage/export`
  as CSV or JSON, filterable by date range and key, with explicit
  truncation signalling — never a silently partial file.
- Single static binary / distroless Docker image. No retries on
  completions: they are not idempotent and a retry could double-bill.

## Quick start

```bash
export UPSTREAM_API_KEY=sk-...          # your provider key (never given to clients)
export ADMIN_TOKEN=$(openssl rand -hex 24)
docker compose up --build               # spendgate + Postgres on :8080
```

Or without Docker/Postgres (in-memory, data lost on restart):

```bash
UPSTREAM_API_KEY=sk-... ADMIN_TOKEN=dev go run ./cmd/spendgate
```

Create a budgeted key, then call it like OpenAI:

```bash
curl -s localhost:8080/admin/keys -H "Authorization: Bearer $ADMIN_TOKEN" \
  -d '{"name":"ci-evals","monthly_budget_usd":50,"daily_budget_usd":5,"rpm":60,
       "allowed_models":["gpt-4o-mini"]}'
# -> {"key":{...},"secret":"sg-...","note":"store this secret now; ..."}

curl -s localhost:8080/v1/chat/completions -H "Authorization: Bearer sg-..." \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}'
```

With `ANTHROPIC_API_KEY` set, Anthropic SDKs work the same way —
point `base_url` at spendgate and use the spendgate key as the API key:

```bash
curl -s localhost:8080/v1/messages -H "x-api-key: sg-..." \
  -H "anthropic-version: 2023-06-01" \
  -d '{"model":"claude-sonnet-4-5","max_tokens":100,
       "messages":[{"role":"user","content":"hi"}]}'
```

Open `http://localhost:8080/` for the dashboard (enter the admin
token): month/today spend, per-key budget bars, key creation, editing
(budgets/limits/allowlists/expiry in place, secret unchanged),
revocation, secret rotation (with a grace-hours prompt) and recent
requests. It works on mobile.

## How budget enforcement works

Before proxying, spendgate estimates the request cost
(~4 chars/token of input + `max_tokens`, or `RESERVE_OUTPUT_TOKENS`
when unset) and reserves it against the key's remaining daily/monthly
budget. If nothing remains, the client gets `402 budget_exceeded` and
the upstream is never called. After the response, the reservation is
released and the actual cost — from the provider's `usage` — is
written to the ledger. A single request can settle slightly over its
reservation (output longer than estimated); subsequent requests are
then blocked until the period resets. Reservations live in the store:
with Postgres, the budget check is serialised per key with an advisory
lock, so strict enforcement holds across replicas sharing one database
(holds expire if a replica dies mid-request). Rate-limit hits live
in the store too, so the per-key `rpm` cap is likewise global across
replicas sharing one Postgres. A key may also set `max_output_tokens`:
requests asking for more output (or none) are clamped to the cap before
reaching the provider — visible via the `X-Spendgate-Max-Output-Tokens`
response header — so one runaway completion cannot blow the budget.
A key may also set `max_concurrent`: at most that many proxied requests
run at once for the key; excess requests are refused immediately with
`429 concurrency_limited` (plus `Retry-After` and an
`X-Spendgate-Max-Concurrent` header) instead of queueing, so one noisy
client cannot monopolise the upstream. Unlike budgets and `rpm`, the
concurrency cap is enforced in-process per replica — with N replicas
the effective cap is `max_concurrent` × N. `count_tokens` does not
consume a slot.
A key may also set `daily_token_budget` and/or `monthly_token_budget`:
a hard cap on total tokens (prompt + completion, cache tokens
included) per UTC day / calendar month, enforced through the same
store-backed reservation as the USD budgets — so volume is bounded
even for unpriced models or negotiated rates. Exhaustion is refused
with `402 token_budget_exceeded` in the provider's error envelope
before the upstream is called; when both budgets are exhausted the
USD `budget_exceeded` is reported. The admin key list reports
`daily_tokens` / `monthly_tokens` against the caps, and bootstrap
re-upserts preserve token budgets set via the admin API.
A key may also set `allowed_ips` (IPs or CIDR prefixes): requests from
any other source are refused `403 ip_not_allowed` before rate limiting
or budgeting, so a leaked key is useless outside its network. The
source is the TCP peer unless `TRUST_PROXY_HEADERS=true`, which trusts
the first `X-Forwarded-For` entry — only enable that behind a proxy
that sets/overwrites the header. A key may also set `expires_at`
(RFC 3339, admin API or dashboard) for short-lived credentials — CI
jobs, contractors, eval runs: after that instant it stops
authenticating with `401 key_expired` on both provider routes, no
revocation step needed. Creating a key with a past `expires_at` is
rejected. Bootstrap (`SPENDGATE_KEYS`) keys carry no expiry, and a
restart re-upsert preserves an expiry set via the admin API. See
[docs/architecture.md](docs/architecture.md).

A key may also set `price_overrides`
(`{"model":{"input_per_1m":x,"output_per_1m":y}}`, admin API or
dashboard) to replace the global price table for that key only —
negotiated rates, internal transfer pricing, or pricing a model the
global table does not know. Overrides govern both the reservation
estimate and the settled ledger cost on both provider routes
(Anthropic cache multipliers apply to the override input price), use
the same exact-then-longest-prefix lookup (a base-model override
covers dated snapshots), and a zero price counts as priced. Invalid
overrides (negative, duplicate after lower-casing, >100 models) are
rejected `400` at creation. Bootstrap keys carry no overrides, and a
restart re-upsert preserves overrides set via the admin API.

Unpriced models cost $0 and are flagged `estimated` in the ledger —
configure prices for every model you allow. Built-in prices cover a
few common models and are a starting point, not a guarantee: verify
against your provider.

## Configuration

| Env | Default | Meaning |
|---|---|---|
| `UPSTREAM_API_KEY` | — | OpenAI-compatible provider key (one of this / `ANTHROPIC_API_KEY` required) |
| `ANTHROPIC_API_KEY` | — | Enables Anthropic-native `/v1/messages` + `count_tokens` |
| `ANTHROPIC_BASE_URL` | `https://api.anthropic.com` | Anthropic API base URL |
| `ADMIN_TOKEN` | — | Enables `/admin/*` and dashboard data |
| `UPSTREAM_BASE_URL` | `https://api.openai.com` | Any OpenAI-compatible base URL |
| `DATABASE_URL` | — | Postgres DSN; unset = in-memory store |
| `ADDR` / `PORT` | `:8080` | Listen address |
| `SPENDGATE_KEYS` | — | Bootstrap keys `name:secret:monthlyUSD:rpm:maxOutputTokens:allowedIPs,...` (`allowedIPs` is `;`-separated, last; upserted at startup) |
| `TRUST_PROXY_HEADERS` | `false` | Check IP allowlists against first `X-Forwarded-For` entry instead of TCP peer (only behind a trusted proxy) |
| `PRICING_FILE` / `PRICING_JSON` | — | `{"model":{"input_per_1m":x,"output_per_1m":y}}`, merged over defaults |
| `MAX_BODY_BYTES` | `10485760` | Request/response body cap |
| `UPSTREAM_TIMEOUT_SECONDS` | `120` | Upstream client timeout |
| `INJECT_STREAM_USAGE` | `true` | Add `stream_options.include_usage` to streaming requests |
| `RESERVE_OUTPUT_TOKENS` | `1024` | Output-token estimate when `max_tokens` is unset |
| `ALERT_WEBHOOK_URL` | — | POST budget-threshold events here |
| `ALERT_WEBHOOK_SECRET` | — | HMAC-SHA256 sign webhook bodies (`X-Spendgate-Signature: sha256=…`) |
| `ALERT_THRESHOLDS` | `50,80,100` | Percent-of-budget thresholds that fire an alert |
| `ANOMALY_ALERT_MULTIPLIER` | `3` | Fire a `spend_anomaly` event when today's spend crosses this multiple of the trailing daily average; `0` disables |
| `ANOMALY_MIN_USD` | `1` | Minimum spend today (USD) before an anomaly can fire |
| `ANOMALY_BASELINE_DAYS` | `7` | Trailing UTC days averaged for the anomaly baseline (1–90) |
| `FORECAST_ALERT_PCT` | `100` | Fire a `budget_forecast` event when projected month-end spend crosses this percent of the monthly budget; `0` disables |

## API

Client (spendgate key as Bearer token or `x-api-key`):
`POST /v1/chat/completions`, `POST /v1/embeddings`, `GET /v1/models`, `POST /v1/messages`,
`POST /v1/messages/count_tokens` (free: no budget, no ledger entry).
Errors use the called provider's envelope — OpenAI codes
`budget_exceeded` (402), `rate_limited` (429, with `Retry-After`),
`model_not_allowed` (403), `ip_not_allowed` (403), `invalid_api_key` (401); Anthropic types
`billing_error` (402), `rate_limit_error`, `permission_error`,
`authentication_error`. A provider route with no key configured
returns 503.

Admin (Bearer `ADMIN_TOKEN`): `POST /admin/keys`, `GET /admin/keys`,
`PATCH /admin/keys/{id}` (change budgets/limits in place — omitted
fields keep their values, `0` removes a budget/limit,
`"expires_at": null` / `"allowed_models": []` / `"allowed_ips": []` /
`"price_overrides": {}` clear those settings, unknown fields are
rejected, and the secret and revoked state cannot be changed, so
raising a budget never means redistributing a key),
`POST /admin/keys/{id}/rotate` (issue a new secret for the same key —
budgets, limits and ledger carry over; `{"grace_seconds": N}` keeps the
old secret working for N seconds, max 30 days, so clients can roll
over without downtime, while omitting it retires the old secret
immediately, e.g. after a leak; rotating again retires the older
secret at once, and a revoked key cannot be rotated),
`DELETE /admin/keys/{id}` (revoke), `GET /admin/usage?limit=100`,
`GET /admin/keys/{id}/forecast` (projected month-end spend — see
Budget forecast), `GET /admin/summary`, `GET /admin/usage/export?format=csv|json&since=YYYY-MM-DD&until=YYYY-MM-DD&key_id=…&limit=10000`
(chronological; date-only `until` includes that whole UTC day;
`X-Spendgate-Truncated: true` when more rows match than `limit`,
max 100000; CSV cells are formula-injection-safe and carry both
`cost_micro_usd` and exact decimal `cost_usd`). Ops: `GET /healthz`, `GET /readyz`,
`GET /metrics` (Prometheus; unauthenticated — keep it on a trusted
network or behind your ingress).

## Budget alerts

With `ALERT_WEBHOOK_URL` set, spendgate POSTs one JSON event each time
a key's daily or monthly spend crosses a threshold — exactly once per
crossing, so steady spending past 80% does not re-alert:

```json
{"id":"evt_…","type":"budget_threshold","key_id":"key_…","key_name":"ci-evals",
 "period":"monthly","threshold_pct":80,"budget_micro_usd":50000000,
 "spent_micro_usd":41234567,"period_start":"2026-12-01T00:00:00Z",
 "created_at":"2026-12-29T12:00:00Z"}
```

The same webhook also receives spend-anomaly events: one
`spend_anomaly` event when a key's spend today (UTC) crosses
`ANOMALY_ALERT_MULTIPLIER` (default 3) times its average daily spend
over the previous `ANOMALY_BASELINE_DAYS` days (default 7), provided
today has also reached `ANOMALY_MIN_USD` (default $1, so a key that
normally spends pennies does not alert on a few cents). It fires
exactly once per day per key — the baseline only counts previous
days, so it is fixed within the day — and never for a key with no
spend in the baseline window (a new key's first day is what budget
thresholds are for). Set `ANOMALY_ALERT_MULTIPLIER=0` to disable.

```json
{"id":"evt_…","type":"spend_anomaly","key_id":"key_…","key_name":"ci-evals",
 "period":"daily","spent_micro_usd":41234567,
 "period_start":"2026-12-29T00:00:00Z","created_at":"2026-12-29T12:00:00Z",
 "multiplier":3,"baseline_daily_micro_usd":10000000,"baseline_days":7}
```

The same webhook also receives budget-forecast events: one
`budget_forecast` event when a key's projected month-end spend (see
Budget forecast below) crosses `FORECAST_ALERT_PCT` percent of its
monthly budget — default 100, so you hear about a projected overrun
while there is still month left to act, not when the budget actually
runs out. Set it below 100 for earlier warning, above 100 to alert
only on severe overruns, or `0` to disable. The crossing is computed
from the ledger (the forecast is recomputed with and without the
request that triggered the check), so restarts do not re-fire and
steady spending over the line does not re-alert; if the projection
later falls back under the line and re-crosses, that fires again.

```json
{"id":"evt_…","type":"budget_forecast","key_id":"key_…","key_name":"ci-evals",
 "period":"monthly","threshold_pct":100,"budget_micro_usd":50000000,
 "spent_micro_usd":21234567,"period_start":"2026-12-01T00:00:00Z",
 "created_at":"2026-12-16T12:00:00Z","projected_month_end_micro_usd":61234567,
 "daily_velocity_micro_usd":2500000,"forecast_basis":"trailing_7d",
 "confidence":"high","budget_exhaustion_at":"2026-12-27T00:00:00Z"}
```

Budget-threshold, forecast and anomaly settings can be overridden
per key with `alert_overrides` at key creation or via
`PATCH /admin/keys/{id}` (the dashboard has a JSON field for it
too). Each field — `budget_thresholds`, `forecast_alert_pct`,
`anomaly_multiplier`, `anomaly_min_usd`, `anomaly_baseline_days`,
`webhook_url` — replaces the corresponding global setting for
that key only;
omitted fields inherit the global configuration. `0` disables that
alert for the key even when it is on globally, and a non-zero value
enables it for that key even when it is off globally (the
remaining fields still inherit the global defaults).
`budget_thresholds` replaces the whole `ALERT_THRESHOLDS` list for
the key (percents in 1..100, sorted and deduplicated); an explicit
empty list `[]` disables budget-threshold alerts for that key.
`webhook_url` replaces the global `ALERT_WEBHOOK_URL` as the
destination for that key's events (all three types go to the
key's own endpoint instead of the global one, still HMAC-signed
with `ALERT_WEBHOOK_SECRET` when set); an explicit empty string
`""` sends that key's alerts nowhere, and a key can set its own
`webhook_url` to receive alerts even when no global webhook is
configured. For example, warn earlier about one key's budget and
forecast, mute its anomaly alerts, and route it to its team's
endpoint:

```json
{"name":"ci-evals","monthly_budget_usd":50,
 "alert_overrides":{"budget_thresholds":[25,90],
  "forecast_alert_pct":80,"anomaly_multiplier":0,
  "webhook_url":"https://hooks.example.com/ci-evals"}}
```

`PATCH` replaces the whole object; `"alert_overrides": {}` (or
`null`) clears it back to the global settings. Bootstrap
`SPENDGATE_KEYS` keys keep overrides set via the admin API across
restarts.

Delivery is asynchronous (bounded queue, 3 retries with backoff, 5s
timeout) and never blocks or fails a proxied request; a full queue
drops events with a warning log. Deduplicate on `id` — a retry after a
lost response can deliver twice. Verify `X-Spendgate-Signature` when
`ALERT_WEBHOOK_SECRET` is set. Alert state is derived from the ledger,
so restarts do not re-fire thresholds already crossed.

## Budget forecast

`GET /admin/keys/{id}/forecast` projects a key's month-end spend
from its settled ledger spend, and the same forecast rides along in
every key view (`GET /admin/keys`, `GET /admin/summary`, and the
dashboard's "Projected month-end" column). Two velocities are
reported: month-to-date (spent ÷ elapsed days) and trailing-7-day
(recent spend ÷ 7, or ÷ the key's age for younger keys). The
headline `projected_month_end_micro_usd` uses the trailing velocity
when the key has spent anything in the last 7 days — recent
behaviour is what will recur — and `basis` says which was used.
With a monthly budget set you also get `projected_pct_of_budget`,
`will_exceed_budget`, and `budget_exhaustion_at` (when spend
reaches the budget at the headline velocity, omitted if that falls
after month-end). Denominators are floored at one day so a burst in
the first hours of a month cannot produce an absurd rate, and
`confidence` is `low` under a day into the month, `medium` under a
week, else `high`. In-flight reservations are not counted, so a
forecast taken mid-burst understates by the holds then live.

## Security notes

Client secrets are stored only as SHA-256 hashes and shown once.
spendgate itself does not terminate TLS: run it behind your ingress /
reverse proxy, and do not expose `/metrics` or the dashboard publicly
without that layer. The upstream key never leaves the server.

## Development

```bash
go vet ./... && go test ./...
# Postgres integration test:
TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable go test ./...
```

## Roadmap

- Per-key alert webhook secret: sign one key's alerts with its
  own secret instead of the global `ALERT_WEBHOOK_SECRET`.

MIT licensed. Built with AI assistance.

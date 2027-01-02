# Changelog

## v0.22.0 — 2027-01-03

Per-key alert webhook URL (roadmap done): `alert_overrides` gains
`webhook_url`, replacing the global `ALERT_WEBHOOK_URL` as the
destination for that key's alert events (budget-threshold,
spend-anomaly and budget-forecast events all go to the key's own
endpoint instead of the global one, still HMAC-signed with
`ALERT_WEBHOOK_SECRET` when set; invalid URLs rejected with 400).
An explicit empty string `""` sends that key's alerts nowhere
even when a global webhook is configured, and a key with its own
`webhook_url` receives alerts even when no global webhook is set
at all. Stored inside the existing JSONB `alert_overrides` column
(no schema change); `PATCH` replace/clear and bootstrap-preserve
semantics match the other override fields.

## v0.21.0 — 2027-01-02

Per-key budget-alert thresholds (roadmap done): `alert_overrides`
gains `budget_thresholds`, replacing the global `ALERT_THRESHOLDS`
list for that key (percents in 1..100, sorted and deduplicated on
save; invalid values rejected with 400). An explicit empty list
`[]` disables budget-threshold alerts for the key while other keys
keep the global thresholds; omitting the field inherits them.
Stored inside the existing JSONB `alert_overrides` column (no
schema change); `PATCH` replace/clear and bootstrap-preserve
semantics match the other override fields.

## v0.20.0 — 2027-01-02

Per-key alert overrides (roadmap done): forecast/anomaly alert
settings can now be set per key with `alert_overrides` on key
creation or `PATCH /admin/keys/{id}` (dashboard JSON field in both
forms, badge on the key list). Fields `forecast_alert_pct`,
`anomaly_multiplier`, `anomaly_min_usd` and
`anomaly_baseline_days` replace the global `FORECAST_ALERT_PCT` /
`ANOMALY_*` settings field by field; omitted fields inherit the
global configuration. `0` disables that alert for the key even
when enabled globally, and a non-zero value enables it for that key
even when disabled globally. `PATCH` replaces the whole object,
`{}`/`null` clears it; bootstrap `SPENDGATE_KEYS` upserts preserve
admin-set overrides. Stored as a JSONB `alert_overrides` column
(idempotent ALTER) or in the memory store.

## v0.19.0 — 2027-01-02

Forecast alert webhook (roadmap done): the alert webhook now also
receives one `budget_forecast` event when a key's projected
month-end spend crosses `FORECAST_ALERT_PCT` percent of its monthly
budget (default 100 — a projected overrun, while there is still
month left to act; below 100 warns earlier, above 100 alerts only
on severe overruns, 0 disables). The crossing is ledger-derived:
the forecast is recomputed at the same instant with and without
the triggering request's cost, under the same serialisation as the
other alert checks, so restarts do not re-fire and steady spending
over the line does not re-alert. A projection that falls back under
the line and later re-crosses fires again. Events carry
`threshold_pct`, `budget_micro_usd`, month-to-date
`spent_micro_usd`, `projected_month_end_micro_usd`,
`daily_velocity_micro_usd`, `forecast_basis`, `confidence` and
`budget_exhaustion_at` when applicable. Unlimited-budget keys never
fire.

## v0.18.0 — 2027-01-02

Per-key budget forecast (roadmap done): `GET /admin/keys/{id}/forecast`
projects month-end spend from settled ledger spend, and the same
forecast is embedded in every key view (`GET /admin/keys`,
`GET /admin/summary`, dashboard "Projected month-end" column with an
over-budget warning and budget-exhaustion date). Two velocities are
reported — month-to-date and trailing-7-day (denominator is the
key's age for younger keys) — and the headline projection uses the
trailing velocity when the key has spent in the last 7 days, with
`basis` naming the choice. Budgeted keys also get
`projected_pct_of_budget`, `will_exceed_budget`, `already_exhausted`
and `budget_exhaustion_at` (omitted when exhaustion falls after
month-end). Velocity denominators are floored at one day so an
early-month burst cannot produce an absurd rate, and `confidence`
(low/medium/high) flags early-month projections. In-flight
reservations are not counted.

## v0.17.0 — 2027-01-02

Per-key spend anomaly alerts (roadmap done): the alert webhook now
also receives one `spend_anomaly` event when a key's spend today
(UTC) crosses `ANOMALY_ALERT_MULTIPLIER` (default 3) times its
average daily spend over the previous `ANOMALY_BASELINE_DAYS` days
(default 7), provided today has reached `ANOMALY_MIN_USD` (default
$1). The baseline counts previous days only, so it is fixed within
the day and the event fires exactly once per day per key, derived
from the ledger like budget thresholds — restarts do not re-fire it.
Keys with no spend in the baseline window never fire; set
`ANOMALY_ALERT_MULTIPLIER=0` to disable. Events carry `multiplier`,
`baseline_daily_micro_usd` and `baseline_days`; budget-threshold
events are unchanged apart from omitting the new fields.

## v0.16.0 — 2027-01-02

Secret rotation with a grace period: `POST /admin/keys/{id}/rotate`
issues a new secret for the same key — budgets, limits, allowlists
and ledger carry over, so rotating a leaked or ageing secret no
longer means recreating the key and losing its history.
`{"grace_seconds": N}` (max 30 days) keeps the replaced secret
authenticating until the grace period ends, so clients can be
updated without downtime; omitting it (or 0) retires the old secret
immediately. Only one previous secret is kept: rotating again
retires the older one at once, and a revoked key cannot be rotated
(409). The dashboard gains a Rotate button (grace-hours prompt, new
secret shown once, "old secret works until …" in the key list).
Store gains `RotateKeySecret` (memory + Postgres, idempotent
`previous_*` columns, unique partial index); bootstrap
`SPENDGATE_KEYS` re-upserts with a rotated-out secret update the
key's settings without resurrecting the old secret.

## v0.15.0 — 2027-01-02

Dashboard edit form: each non-revoked key gets an Edit button that
opens a form prefilled with its current name, USD/token budgets,
rpm, output/concurrency caps, model/IP allowlists, expiry and price
overrides, and saves through `PATCH /admin/keys/{id}` — raising a
budget mid-incident no longer needs curl, and the secret never
changes. Clearing a field (or setting it to 0) removes that
budget/limit, matching the API's replace semantics. New
`TestDashboardHasEditKeyForm` covers the served HTML wiring.

## v0.14.0 — 2027-01-01

Patch keys in place: `PATCH /admin/keys/{id}` changes a key's name,
USD/token budgets, rpm, output/concurrency caps, model/IP allowlists,
expiry and price overrides without revoking it or redistributing a
new secret — raising a budget mid-incident is now one call, effective
on the next request. Omitted fields keep their stored values; a
present field replaces it, so `0` removes a budget/limit and
`"expires_at": null`, `"allowed_models": []`, `"allowed_ips": []`
and `"price_overrides": {}` (or null) clear those settings. Unknown
fields and null scalars are rejected (400) so typos cannot silently
no-op; validation matches key creation. The secret, creation time
and revoked state are not patchable — a revoked key stays revoked.
Store gains `GetKey`/`UpdateKey` (memory + Postgres, identity columns
preserved in SQL). README roadmap corrected (token budgets shipped
in v0.13.0).

## v0.13.0 — 2027-01-01

Per-key token budgets: a key may set `daily_token_budget` and/or
`monthly_token_budget` (admin API or dashboard) to cap total tokens
(prompt + completion, cache tokens included) per UTC day / calendar
month. Enforcement rides the existing budget reservation — the
estimated tokens are held in the store alongside the USD estimate,
serialised per key across replicas with Postgres, and settled from
the ledger — so volume is bounded even on unpriced models.
Exhaustion is `402 token_budget_exceeded` in the provider's error
envelope before the upstream is called (USD `budget_exceeded` wins
when both bind). The admin key list reports `daily_tokens` /
`monthly_tokens`; Postgres gains idempotent token-budget and
reservation-token columns, and bootstrap re-upserts preserve
admin-set token budgets.

## v0.12.0 — 2027-01-01

Per-key concurrency caps: a key may set `max_concurrent` (admin API or
dashboard) to bound simultaneous in-flight proxied requests. Excess
requests are refused immediately with `429 concurrency_limited`,
`Retry-After: 1` and an `X-Spendgate-Max-Concurrent` header, in the
provider's error envelope, before any budget reservation — so a noisy
client cannot monopolise the upstream or hold budget hostage. Slots
are released on handler completion (streaming included) and when the
budget reservation fails; `count_tokens` never consumes a slot.
Enforcement is in-process per replica (effective cap = cap × replicas),
unlike store-backed budgets/rpm. Postgres gains an idempotent
`max_concurrent` column; bootstrap re-upserts preserve an admin-set cap.

## v0.11.0 — 2026-12-31

Embeddings route: `POST /v1/embeddings` proxies to the
OpenAI-compatible upstream under the same keys, budgets, rate limits,
model/IP allowlists and price overrides as chat. Cost is input tokens
only — the reservation prices the estimated input alone and the
per-key output cap does not apply (nothing is injected into the
body). Built-in prices for `text-embedding-3-small` ($0.02/1M),
`text-embedding-3-large` ($0.13/1M) and `text-embedding-ada-002`
($0.10/1M); other embedding models price via `PRICING_JSON` or a
per-key override. Settlement uses `usage.prompt_tokens` (falling back
to `total_tokens`); when the provider reports no usage, input tokens
are estimated from body size and the ledger entry is marked
estimated instead of recording zero. Upstream errors pass through
with a zero-cost ledger entry, as on the chat route.

## v0.10.0 — 2026-12-31

Per-key price overrides: a key may set `price_overrides`
(`{"model":{"input_per_1m":x,"output_per_1m":y}}`) via the admin API
or dashboard to replace global model prices for that key only —
negotiated rates, internal transfer pricing, or pricing a model the
global table does not know (such entries are priced, not estimated).
Overrides govern the reservation estimate and the settled cost on
both provider routes, with Anthropic cache multipliers applied to the
override input price; exact-then-longest-prefix lookup means a
base-model override covers dated snapshots, and a zero price counts
as priced. Invalid overrides (negative/non-finite, empty or
case-duplicate model names, more than 100 models) are rejected `400`
at creation. Bootstrap `SPENDGATE_KEYS` entries carry no overrides,
and their restart re-upsert preserves admin-set overrides (memory
and Postgres). Postgres gains an idempotent `price_overrides` JSONB
column.

## v0.9.0 — 2026-12-31

Per-key expiry: a key may set `expires_at` (RFC 3339) via the admin
API or dashboard for short-lived credentials. After that instant it
stops authenticating with `401 key_expired` in the provider's error
envelope, on both provider routes. A past `expires_at` at creation
is rejected (`400`) rather than issuing a key that can never work.
Bootstrap `SPENDGATE_KEYS` entries carry no expiry, and their
restart re-upsert preserves an expiry set via the admin API (memory
and Postgres). Postgres gains an idempotent `expires_at` column.

## v0.8.0 — 2026-12-30

Per-key IP allowlists: a key may set `allowed_ips` (bare IPs or CIDR
prefixes, IPv4/IPv6, normalised at creation; admin API, dashboard, or
the `;`-separated last field of a `SPENDGATE_KEYS` entry). Requests
from outside the list get `403 ip_not_allowed` in the provider's error
envelope, checked after auth and before rate limiting/budgeting, on
both provider routes. Source is the TCP peer by default;
`TRUST_PROXY_HEADERS=true` trusts the first `X-Forwarded-For` entry
for deployments behind a proxy that overwrites it. Postgres gains an
idempotent `allowed_ips` column.

## v0.7.0 — 2026-12-30

Per-key `max_output_tokens` cap (admin API, dashboard, or 5th
`SPENDGATE_KEYS` field): over-cap or unset output limits are clamped
before proxying and reserving — Anthropic `max_tokens`, OpenAI the
client's own field else `max_completion_tokens` — with an
`X-Spendgate-Max-Output-Tokens` response header when clamped.
`count_tokens` is never clamped.

## v0.6.0 — 2026-12-30

Shared rate limits: per-key `rpm` hits moved from process memory into
the store (`spendgate_rate_hits`), count-and-record serialised per key
with a Postgres advisory lock, so the sliding-60s cap is global across
replicas sharing one database — completing the multi-replica story
from v0.5.0. Expired hits are pruned per key on each check; a store
error fails closed. The in-memory store keeps identical semantics for
single-process use.

## v0.5.0 — 2026-12-30

Multi-replica budget enforcement: in-flight reservations moved from
process memory into the store. With Postgres, the budget check is
serialised per key with a transaction-scoped advisory lock and holds
are rows in `spendgate_reservations` with an expiry (upstream timeout
+ margin, min 5m), so concurrent requests on different replicas
cannot race past a cap and a crashed replica's hold frees itself.
Schema DDL at startup is likewise advisory-locked so replicas can
start together. Rate limits remain per-replica.

## v0.4.0 — 2026-12-29

Usage export: `GET /admin/usage/export` as CSV or JSON for billing
reconciliation, filterable by date range and key, with explicit
truncation signalling and formula-injection-safe CSV.

## v0.3.0 — 2026-12-29

Anthropic-native proxy: `POST /v1/messages` and
`POST /v1/messages/count_tokens` behind the same spendgate keys,
budgets, rate limits and model allowlists as the OpenAI route.
`x-api-key` or Bearer auth, Anthropic error envelopes (budget
exhaustion is 402 `billing_error`), streaming usage captured from
`message_start`/`message_delta`, prompt-cache-aware pricing
(5m creation 1.25x, 1h creation 2x, cache reads 0.1x of input price;
cache tokens fold into ledger prompt tokens). Configure with
`ANTHROPIC_API_KEY` / `ANTHROPIC_BASE_URL`; either provider key alone
is now sufficient to start.

## v0.2.0 — 2026-12-29

Budget-alert webhooks: `ALERT_WEBHOOK_URL` receives a JSON event each
time a key's daily/monthly spend crosses a threshold
(`ALERT_THRESHOLDS`, default 50/80/100%), exactly once per crossing.
Optional HMAC-SHA256 signing (`ALERT_WEBHOOK_SECRET`), async bounded
delivery with retries, drained on shutdown.

## v0.1.0 — 2026-12-29

Initial release: OpenAI-compatible proxy with per-key monthly/daily
budgets (in-flight reservations), RPM limits, model allowlists,
streaming usage capture, Postgres or in-memory ledger, admin API,
embedded dashboard, Prometheus metrics, Docker Compose stack.

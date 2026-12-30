# Changelog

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

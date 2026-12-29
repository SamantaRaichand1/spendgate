# Changelog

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

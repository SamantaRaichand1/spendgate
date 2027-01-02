package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS spendgate_keys (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  hash TEXT NOT NULL UNIQUE,
  prefix TEXT NOT NULL,
  monthly_budget_micro BIGINT NOT NULL DEFAULT 0,
  daily_budget_micro BIGINT NOT NULL DEFAULT 0,
  rpm INT NOT NULL DEFAULT 0,
  max_output_tokens BIGINT NOT NULL DEFAULT 0,
  allowed_models TEXT[] NOT NULL DEFAULT '{}',
  allowed_ips TEXT[] NOT NULL DEFAULT '{}',
  expires_at TIMESTAMPTZ,
  price_overrides JSONB,
  max_concurrent INT NOT NULL DEFAULT 0,
  daily_token_budget BIGINT NOT NULL DEFAULT 0,
  monthly_token_budget BIGINT NOT NULL DEFAULT 0,
  revoked BOOLEAN NOT NULL DEFAULT FALSE,
  created_at TIMESTAMPTZ NOT NULL,
  previous_hash TEXT,
  previous_prefix TEXT NOT NULL DEFAULT '',
  previous_expires_at TIMESTAMPTZ,
  alert_overrides JSONB
);
CREATE TABLE IF NOT EXISTS spendgate_usage (
  id TEXT PRIMARY KEY,
  request_id TEXT NOT NULL,
  key_id TEXT NOT NULL REFERENCES spendgate_keys(id),
  model TEXT NOT NULL,
  prompt_tokens BIGINT NOT NULL DEFAULT 0,
  completion_tokens BIGINT NOT NULL DEFAULT 0,
  cost_micro BIGINT NOT NULL DEFAULT 0,
  estimated BOOLEAN NOT NULL DEFAULT FALSE,
  status INT NOT NULL DEFAULT 0,
  latency_ms BIGINT NOT NULL DEFAULT 0,
  created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS spendgate_usage_key_time
  ON spendgate_usage (key_id, created_at DESC);
CREATE INDEX IF NOT EXISTS spendgate_usage_time
  ON spendgate_usage (created_at DESC);
CREATE TABLE IF NOT EXISTS spendgate_reservations (
  id TEXT PRIMARY KEY,
  key_id TEXT NOT NULL REFERENCES spendgate_keys(id),
  amount_micro BIGINT NOT NULL DEFAULT 0,
  tokens BIGINT NOT NULL DEFAULT 0,
  created_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS spendgate_reservations_key_expiry
  ON spendgate_reservations (key_id, expires_at);
CREATE TABLE IF NOT EXISTS spendgate_rate_hits (
  key_id TEXT NOT NULL REFERENCES spendgate_keys(id),
  hit_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS spendgate_rate_hits_key_time
  ON spendgate_rate_hits (key_id, hit_at);
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS max_output_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS allowed_ips TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS price_overrides JSONB;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS max_concurrent INT NOT NULL DEFAULT 0;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS daily_token_budget BIGINT NOT NULL DEFAULT 0;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS monthly_token_budget BIGINT NOT NULL DEFAULT 0;
ALTER TABLE spendgate_reservations
  ADD COLUMN IF NOT EXISTS tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS previous_hash TEXT;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS previous_prefix TEXT NOT NULL DEFAULT '';
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS previous_expires_at TIMESTAMPTZ;
ALTER TABLE spendgate_keys
  ADD COLUMN IF NOT EXISTS alert_overrides JSONB;
CREATE UNIQUE INDEX IF NOT EXISTS spendgate_keys_previous_hash
  ON spendgate_keys (previous_hash) WHERE previous_hash IS NOT NULL;
`

// Postgres is the durable Store. Migrations are idempotent DDL applied
// at startup; there is no separate migration step for v0.1.
type Postgres struct{ pool *pgxpool.Pool }

func NewPostgres(ctx context.Context, url string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	p := &Postgres{pool: pool}
	// Serialise DDL across replicas starting together: concurrent
	// CREATE TABLE IF NOT EXISTS can still collide in the catalog.
	tx, err := pool.Begin(ctx)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('spendgate-schema'))`); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if _, err := tx.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return p, nil
}

const keyCols = `id, name, hash, prefix, monthly_budget_micro, daily_budget_micro,
	rpm, max_output_tokens, allowed_models, allowed_ips, expires_at, price_overrides, max_concurrent, daily_token_budget, monthly_token_budget, revoked, created_at, previous_hash, previous_prefix, previous_expires_at, alert_overrides`

func scanKey(row pgx.Row) (Key, error) {
	var k Key
	var overrides, alertOverrides []byte
	var previousHash *string
	err := row.Scan(&k.ID, &k.Name, &k.Hash, &k.Prefix, &k.MonthlyBudgetMicro,
		&k.DailyBudgetMicro, &k.RPM, &k.MaxOutputTokens, &k.AllowedModels, &k.AllowedIPs,
		&k.ExpiresAt, &overrides, &k.MaxConcurrent, &k.DailyTokenBudget, &k.MonthlyTokenBudget, &k.Revoked, &k.CreatedAt,
		&previousHash, &k.PreviousPrefix, &k.PreviousExpiresAt, &alertOverrides)
	if errors.Is(err, pgx.ErrNoRows) {
		return Key{}, ErrNotFound
	}
	if err != nil {
		return k, err
	}
	if previousHash != nil {
		k.PreviousHash = *previousHash
	}
	if len(alertOverrides) > 0 {
		if err := json.Unmarshal(alertOverrides, &k.AlertOverrides); err != nil {
			return k, fmt.Errorf("decode alert_overrides: %w", err)
		}
	}
	if len(overrides) > 0 {
		if err := json.Unmarshal(overrides, &k.PriceOverrides); err != nil {
			return k, fmt.Errorf("decode price_overrides: %w", err)
		}
	}
	return k, nil
}

// overridesJSON marshals price overrides for the JSONB column; nil
// stays SQL NULL so the upsert can preserve an admin-set value.
func overridesJSON(k Key) ([]byte, error) {
	if k.PriceOverrides == nil {
		return nil, nil
	}
	return json.Marshal(k.PriceOverrides)
}

// alertOverridesJSON marshals alert overrides for the JSONB column;
// nil stays SQL NULL so the upsert can preserve an admin-set value.
func alertOverridesJSON(k Key) ([]byte, error) {
	if k.AlertOverrides == nil {
		return nil, nil
	}
	return json.Marshal(k.AlertOverrides)
}

func (p *Postgres) CreateKey(ctx context.Context, k Key) error {
	overrides, err := overridesJSON(k)
	if err != nil {
		return err
	}
	alertOverrides, err := alertOverridesJSON(k)
	if err != nil {
		return err
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO spendgate_keys (`+keyCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`,
		k.ID, k.Name, k.Hash, k.Prefix, k.MonthlyBudgetMicro, k.DailyBudgetMicro,
		k.RPM, k.MaxOutputTokens, nonNil(k.AllowedModels), nonNil(k.AllowedIPs),
		k.ExpiresAt, overrides, k.MaxConcurrent, k.DailyTokenBudget, k.MonthlyTokenBudget, k.Revoked, k.CreatedAt,
		nullable(k.PreviousHash), k.PreviousPrefix, k.PreviousExpiresAt, alertOverrides)
	return err
}

// nullable maps "" to SQL NULL (previous_hash is unique when set).
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (p *Postgres) UpsertKeyByHash(ctx context.Context, k Key) error {
	overrides, err := overridesJSON(k)
	if err != nil {
		return err
	}
	alertOverrides, err := alertOverridesJSON(k)
	if err != nil {
		return err
	}
	// Bootstrap secret rotated out into previous_hash: update the
	// same key's settings but never resurrect it as current.
	tag, err := p.pool.Exec(ctx, `UPDATE spendgate_keys SET name=$2,
		  monthly_budget_micro=$3, daily_budget_micro=$4, rpm=$5,
		  max_output_tokens=$6, allowed_models=$7, allowed_ips=$8,
		  expires_at=COALESCE($9, expires_at),
		  price_overrides=COALESCE($10, price_overrides),
		  max_concurrent=CASE WHEN $11=0 THEN max_concurrent ELSE $11 END,
		  daily_token_budget=CASE WHEN $12=0 THEN daily_token_budget ELSE $12 END,
		  monthly_token_budget=CASE WHEN $13=0 THEN monthly_token_budget ELSE $13 END,
		  alert_overrides=COALESCE($14, alert_overrides)
		WHERE previous_hash=$1`,
		k.Hash, k.Name, k.MonthlyBudgetMicro, k.DailyBudgetMicro, k.RPM,
		k.MaxOutputTokens, nonNil(k.AllowedModels), nonNil(k.AllowedIPs),
		k.ExpiresAt, overrides, k.MaxConcurrent, k.DailyTokenBudget, k.MonthlyTokenBudget,
		alertOverrides)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO spendgate_keys (`+keyCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
		ON CONFLICT (hash) DO UPDATE SET name=EXCLUDED.name, prefix=EXCLUDED.prefix,
		  monthly_budget_micro=EXCLUDED.monthly_budget_micro,
		  daily_budget_micro=EXCLUDED.daily_budget_micro, rpm=EXCLUDED.rpm,
		  max_output_tokens=EXCLUDED.max_output_tokens,
		  allowed_models=EXCLUDED.allowed_models,
		  allowed_ips=EXCLUDED.allowed_ips,
		  expires_at=COALESCE(EXCLUDED.expires_at, spendgate_keys.expires_at),
		  price_overrides=COALESCE(EXCLUDED.price_overrides, spendgate_keys.price_overrides),
		  max_concurrent=CASE WHEN EXCLUDED.max_concurrent=0 THEN spendgate_keys.max_concurrent ELSE EXCLUDED.max_concurrent END,
		  daily_token_budget=CASE WHEN EXCLUDED.daily_token_budget=0 THEN spendgate_keys.daily_token_budget ELSE EXCLUDED.daily_token_budget END,
		  monthly_token_budget=CASE WHEN EXCLUDED.monthly_token_budget=0 THEN spendgate_keys.monthly_token_budget ELSE EXCLUDED.monthly_token_budget END,
		  alert_overrides=COALESCE(EXCLUDED.alert_overrides, spendgate_keys.alert_overrides)`,
		k.ID, k.Name, k.Hash, k.Prefix, k.MonthlyBudgetMicro, k.DailyBudgetMicro,
		k.RPM, k.MaxOutputTokens, nonNil(k.AllowedModels), nonNil(k.AllowedIPs),
		k.ExpiresAt, overrides, k.MaxConcurrent, k.DailyTokenBudget, k.MonthlyTokenBudget, k.Revoked, k.CreatedAt,
		nullable(k.PreviousHash), k.PreviousPrefix, k.PreviousExpiresAt, alertOverrides)
	return err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (p *Postgres) GetKeyByHash(ctx context.Context, hash string) (Key, error) {
	return scanKey(p.pool.QueryRow(ctx,
		`SELECT `+keyCols+` FROM spendgate_keys WHERE hash=$1 OR previous_hash=$1 ORDER BY hash=$1 DESC LIMIT 1`, hash))
}

func (p *Postgres) GetKey(ctx context.Context, id string) (Key, error) {
	return scanKey(p.pool.QueryRow(ctx,
		`SELECT `+keyCols+` FROM spendgate_keys WHERE id=$1`, id))
}

func (p *Postgres) UpdateKey(ctx context.Context, k Key) (Key, error) {
	overrides, err := overridesJSON(k)
	if err != nil {
		return Key{}, err
	}
	alertOverrides, err := alertOverridesJSON(k)
	if err != nil {
		return Key{}, err
	}
	// Only mutable columns are set: hash/prefix/created_at/revoked
	// keep their stored values whatever k carries. Nil
	// PriceOverrides/AlertOverrides marshal to SQL NULL, clearing
	// any override.
	return scanKey(p.pool.QueryRow(ctx, `UPDATE spendgate_keys SET
		name=$2, monthly_budget_micro=$3, daily_budget_micro=$4,
		rpm=$5, max_output_tokens=$6, allowed_models=$7,
		allowed_ips=$8, expires_at=$9, price_overrides=$10,
		max_concurrent=$11, daily_token_budget=$12,
		monthly_token_budget=$13, alert_overrides=$14
		WHERE id=$1 RETURNING `+keyCols,
		k.ID, k.Name, k.MonthlyBudgetMicro, k.DailyBudgetMicro,
		k.RPM, k.MaxOutputTokens, nonNil(k.AllowedModels),
		nonNil(k.AllowedIPs), k.ExpiresAt, overrides,
		k.MaxConcurrent, k.DailyTokenBudget, k.MonthlyTokenBudget,
		alertOverrides))
}

func (p *Postgres) ListKeys(ctx context.Context) ([]Key, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT `+keyCols+` FROM spendgate_keys ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Key
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (p *Postgres) RevokeKey(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx,
		`UPDATE spendgate_keys SET revoked=TRUE WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) RotateKeySecret(ctx context.Context, id, newHash, newPrefix string, previousExpiresAt *time.Time) (Key, error) {
	k, err := scanKey(p.pool.QueryRow(ctx, `UPDATE spendgate_keys SET
		previous_hash=CASE WHEN $4::timestamptz IS NULL THEN NULL ELSE hash END,
		previous_prefix=CASE WHEN $4::timestamptz IS NULL THEN '' ELSE prefix END,
		previous_expires_at=$4, hash=$2, prefix=$3
		WHERE id=$1 AND NOT revoked RETURNING `+keyCols,
		id, newHash, newPrefix, previousExpiresAt))
	if errors.Is(err, ErrNotFound) {
		// Distinguish missing from revoked.
		var revoked bool
		qerr := p.pool.QueryRow(ctx,
			`SELECT revoked FROM spendgate_keys WHERE id=$1`, id).Scan(&revoked)
		if qerr == nil && revoked {
			return Key{}, ErrRevoked
		}
	}
	return k, err
}

func (p *Postgres) RecordUsage(ctx context.Context, u Usage) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO spendgate_usage
		(id, request_id, key_id, model, prompt_tokens, completion_tokens,
		 cost_micro, estimated, status, latency_ms, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		u.ID, u.RequestID, u.KeyID, u.Model, u.PromptTokens, u.CompletionTokens,
		u.CostMicro, u.Estimated, u.Status, u.LatencyMS, u.CreatedAt)
	return err
}

func (p *Postgres) UsageForKey(ctx context.Context, keyID string, since time.Time) (Totals, error) {
	var t Totals
	err := p.pool.QueryRow(ctx, `SELECT COALESCE(SUM(cost_micro),0), COUNT(*),
		COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0)
		FROM spendgate_usage WHERE key_id=$1 AND created_at >= $2`, keyID, since).
		Scan(&t.CostMicro, &t.Requests, &t.PromptTokens, &t.CompletionTokens)
	return t, err
}

func (p *Postgres) ListUsage(ctx context.Context, limit int) ([]Usage, error) {
	rows, err := p.pool.Query(ctx, `SELECT u.id, u.request_id, u.key_id, k.name,
		u.model, u.prompt_tokens, u.completion_tokens, u.cost_micro, u.estimated,
		u.status, u.latency_ms, u.created_at
		FROM spendgate_usage u JOIN spendgate_keys k ON k.id = u.key_id
		ORDER BY u.created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Usage
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.ID, &u.RequestID, &u.KeyID, &u.KeyName, &u.Model,
			&u.PromptTokens, &u.CompletionTokens, &u.CostMicro, &u.Estimated,
			&u.Status, &u.LatencyMS, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (p *Postgres) UsageInRange(ctx context.Context, f UsageFilter) ([]Usage, error) {
	q := `SELECT u.id, u.request_id, u.key_id, k.name,
		u.model, u.prompt_tokens, u.completion_tokens, u.cost_micro, u.estimated,
		u.status, u.latency_ms, u.created_at
		FROM spendgate_usage u JOIN spendgate_keys k ON k.id = u.key_id WHERE TRUE`
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		q += fmt.Sprintf(" AND %s $%d", cond, len(args))
	}
	if f.KeyID != "" {
		add("u.key_id =", f.KeyID)
	}
	if !f.Since.IsZero() {
		add("u.created_at >=", f.Since)
	}
	if !f.Until.IsZero() {
		add("u.created_at <", f.Until)
	}
	q += " ORDER BY u.created_at, u.id"
	if f.Limit > 0 {
		args = append(args, f.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	rows, err := p.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Usage{}
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.ID, &u.RequestID, &u.KeyID, &u.KeyName, &u.Model,
			&u.PromptTokens, &u.CompletionTokens, &u.CostMicro, &u.Estimated,
			&u.Status, &u.LatencyMS, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// TryReserve serialises per key with a transaction-scoped advisory
// lock, so replicas sharing this database cannot both pass against
// the same remaining budget. Expired holds (crashed replica, lost
// release) are pruned for the key inside the same transaction.
func (p *Postgres) TryReserve(ctx context.Context, req ReservationRequest) (int64, string, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1))`, "spendgate:"+req.KeyID); err != nil {
		return 0, "", err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM spendgate_reservations WHERE key_id=$1 AND expires_at <= $2`,
		req.KeyID, req.Now); err != nil {
		return 0, "", err
	}
	var heldTotal, heldTokens int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(SUM(amount_micro),0), COALESCE(SUM(tokens),0)
		 FROM spendgate_reservations
		 WHERE key_id=$1 AND expires_at > $2`, req.KeyID, req.Now).
		Scan(&heldTotal, &heldTokens); err != nil {
		return 0, "", err
	}
	// remaining returns the tightest headroom across the monthly and
	// daily budgets for one dimension, or nil when both are
	// unlimited. settledSQL sums the ledger column(s) since $2.
	remaining := func(budgets [2]int64, settledSQL string, held int64) (*int64, error) {
		var left *int64
		for i, since := range [2]time.Time{req.MonthStart, req.DayStart} {
			if budgets[i] <= 0 {
				continue
			}
			var settled int64
			if err := tx.QueryRow(ctx, settledSQL, req.KeyID, since).Scan(&settled); err != nil {
				return nil, err
			}
			v := budgets[i] - settled - held
			if left == nil || v < *left {
				left = &v
			}
		}
		return left, nil
	}
	usdLeft, err := remaining([2]int64{req.MonthlyBudgetMicro, req.DailyBudgetMicro},
		`SELECT COALESCE(SUM(cost_micro),0) FROM spendgate_usage
		 WHERE key_id=$1 AND created_at >= $2`, heldTotal)
	if err != nil {
		return 0, "", err
	}
	if usdLeft != nil && *usdLeft <= 0 {
		return 0, DeniedBudget, tx.Commit(ctx)
	}
	tokLeft, err := remaining([2]int64{req.MonthlyTokenBudget, req.DailyTokenBudget},
		`SELECT COALESCE(SUM(prompt_tokens + completion_tokens),0) FROM spendgate_usage
		 WHERE key_id=$1 AND created_at >= $2`, heldTokens)
	if err != nil {
		return 0, "", err
	}
	if tokLeft != nil && *tokLeft <= 0 {
		return 0, DeniedTokenBudget, tx.Commit(ctx)
	}
	held := req.EstimateMicro
	if usdLeft != nil && held > *usdLeft {
		held = *usdLeft
	}
	if held < 0 {
		held = 0
	}
	heldTok := req.EstimateTokens
	if tokLeft != nil && heldTok > *tokLeft {
		heldTok = *tokLeft
	}
	if heldTok < 0 {
		heldTok = 0
	}
	if _, err := tx.Exec(ctx, `INSERT INTO spendgate_reservations
		(id, key_id, amount_micro, tokens, created_at, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		req.ID, req.KeyID, held, heldTok, req.Now, req.ExpiresAt); err != nil {
		return 0, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, "", err
	}
	return held, "", nil
}

func (p *Postgres) ReleaseReservation(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx,
		`DELETE FROM spendgate_reservations WHERE id=$1`, id)
	return err
}

// TryRateLimit serialises per key with a transaction-scoped advisory
// lock (distinct from the budget lock, so rate checks and reservations
// do not block each other), prunes the key's expired hits, and records
// the hit only when the trailing-minute count is below rpm. Replicas
// sharing this database therefore enforce one global rpm cap per key.
func (p *Postgres) TryRateLimit(ctx context.Context, keyID string, rpm int, now time.Time) (bool, time.Duration, error) {
	if rpm <= 0 {
		return true, 0, nil
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1))`, "spendgate-rate:"+keyID); err != nil {
		return false, 0, err
	}
	cutoff := now.Add(-time.Minute)
	if _, err := tx.Exec(ctx,
		`DELETE FROM spendgate_rate_hits WHERE key_id=$1 AND hit_at <= $2`,
		keyID, cutoff); err != nil {
		return false, 0, err
	}
	var count int
	var oldest *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*), MIN(hit_at) FROM spendgate_rate_hits
		 WHERE key_id=$1 AND hit_at > $2`, keyID, cutoff).
		Scan(&count, &oldest); err != nil {
		return false, 0, err
	}
	if count >= rpm {
		retry := time.Minute
		if oldest != nil {
			retry = oldest.Add(time.Minute).Sub(now)
			if retry < 0 {
				retry = 0
			}
		}
		return false, retry, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO spendgate_rate_hits (key_id, hit_at) VALUES ($1,$2)`,
		keyID, now); err != nil {
		return false, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, 0, err
	}
	return true, 0, nil
}

func (p *Postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }
func (p *Postgres) Close()                         { p.pool.Close() }

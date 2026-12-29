package store

import (
	"context"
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
  allowed_models TEXT[] NOT NULL DEFAULT '{}',
  revoked BOOLEAN NOT NULL DEFAULT FALSE,
  created_at TIMESTAMPTZ NOT NULL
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
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return p, nil
}

const keyCols = `id, name, hash, prefix, monthly_budget_micro, daily_budget_micro,
	rpm, allowed_models, revoked, created_at`

func scanKey(row pgx.Row) (Key, error) {
	var k Key
	err := row.Scan(&k.ID, &k.Name, &k.Hash, &k.Prefix, &k.MonthlyBudgetMicro,
		&k.DailyBudgetMicro, &k.RPM, &k.AllowedModels, &k.Revoked, &k.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Key{}, ErrNotFound
	}
	return k, err
}

func (p *Postgres) CreateKey(ctx context.Context, k Key) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO spendgate_keys (`+keyCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		k.ID, k.Name, k.Hash, k.Prefix, k.MonthlyBudgetMicro, k.DailyBudgetMicro,
		k.RPM, nonNil(k.AllowedModels), k.Revoked, k.CreatedAt)
	return err
}

func (p *Postgres) UpsertKeyByHash(ctx context.Context, k Key) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO spendgate_keys (`+keyCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (hash) DO UPDATE SET name=EXCLUDED.name, prefix=EXCLUDED.prefix,
		  monthly_budget_micro=EXCLUDED.monthly_budget_micro,
		  daily_budget_micro=EXCLUDED.daily_budget_micro, rpm=EXCLUDED.rpm,
		  allowed_models=EXCLUDED.allowed_models`,
		k.ID, k.Name, k.Hash, k.Prefix, k.MonthlyBudgetMicro, k.DailyBudgetMicro,
		k.RPM, nonNil(k.AllowedModels), k.Revoked, k.CreatedAt)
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
		`SELECT `+keyCols+` FROM spendgate_keys WHERE hash=$1`, hash))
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

func (p *Postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }
func (p *Postgres) Close()                         { p.pool.Close() }

// Package store persists API keys and the usage ledger.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/pricing"
)

var ErrNotFound = errors.New("not found")

// Key is a spendgate client API key. Only the SHA-256 hash of the secret
// is stored; the plaintext is shown once at creation.
type Key struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Hash               string `json:"-"`
	Prefix             string `json:"prefix"`
	MonthlyBudgetMicro int64  `json:"monthly_budget_micro_usd"`
	DailyBudgetMicro   int64  `json:"daily_budget_micro_usd"`
	RPM                int    `json:"rpm"`
	// MaxOutputTokens caps generated tokens per request; <= 0 means
	// unlimited. Requests asking for more are clamped to the cap
	// before reaching the provider.
	MaxOutputTokens int64 `json:"max_output_tokens"`
	// MaxConcurrent caps simultaneous in-flight proxied requests
	// for the key; <= 0 means unlimited. Enforcement is in-process
	// (per replica), unlike budgets/rpm which are store-backed.
	MaxConcurrent int      `json:"max_concurrent"`
	AllowedModels []string `json:"allowed_models,omitempty"`
	// AllowedIPs restricts which client IPs may use the key, as
	// normalised CIDR prefixes (see NormalizeAllowedIPs). Empty
	// means any source IP.
	AllowedIPs []string `json:"allowed_ips,omitempty"`
	// ExpiresAt, when set, is when the key stops authenticating
	// (401 key_expired). Nil means the key never expires.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// PriceOverrides replaces the global price table for this key,
	// per model (USD per 1M tokens; see pricing.NormalizeOverrides).
	// It can price models the global table does not know. Nil means
	// global pricing only.
	PriceOverrides map[string]pricing.ModelPrice `json:"price_overrides,omitempty"`
	Revoked        bool                          `json:"revoked"`
	CreatedAt      time.Time                     `json:"created_at"`
}

// Expired reports whether the key has an expiry at or before now.
func (k Key) Expired(now time.Time) bool {
	return k.ExpiresAt != nil && !k.ExpiresAt.After(now)
}

// Usage is one proxied request's ledger entry.
type Usage struct {
	ID               string    `json:"id"`
	RequestID        string    `json:"request_id"`
	KeyID            string    `json:"key_id"`
	KeyName          string    `json:"key_name,omitempty"`
	Model            string    `json:"model"`
	PromptTokens     int64     `json:"prompt_tokens"`
	CompletionTokens int64     `json:"completion_tokens"`
	CostMicro        int64     `json:"cost_micro_usd"`
	Estimated        bool      `json:"estimated"`
	Status           int       `json:"status"`
	LatencyMS        int64     `json:"latency_ms"`
	CreatedAt        time.Time `json:"created_at"`
}

// Totals aggregates usage over a period.
type Totals struct {
	CostMicro        int64 `json:"cost_micro_usd"`
	Requests         int64 `json:"requests"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

// UsageFilter selects ledger entries for export. Zero Since/Until mean
// unbounded; Until is exclusive. Results are chronological (oldest
// first), capped at Limit entries.
type UsageFilter struct {
	KeyID string
	Since time.Time
	Until time.Time
	Limit int
}

// ReservationRequest asks the store to hold EstimateMicro against a
// key's budgets until ExpiresAt. Budgets <= 0 mean unlimited for that
// period. MonthStart/DayStart bound the ledger sums the hold is
// checked against; Now is the caller's clock (expired holds are
// ignored and pruned).
type ReservationRequest struct {
	ID                 string
	KeyID              string
	EstimateMicro      int64
	MonthlyBudgetMicro int64
	DailyBudgetMicro   int64
	MonthStart         time.Time
	DayStart           time.Time
	Now                time.Time
	ExpiresAt          time.Time
}

type Store interface {
	CreateKey(ctx context.Context, k Key) error
	UpsertKeyByHash(ctx context.Context, k Key) error
	GetKeyByHash(ctx context.Context, hash string) (Key, error)
	ListKeys(ctx context.Context) ([]Key, error)
	RevokeKey(ctx context.Context, id string) error
	RecordUsage(ctx context.Context, u Usage) error
	UsageForKey(ctx context.Context, keyID string, since time.Time) (Totals, error)
	ListUsage(ctx context.Context, limit int) ([]Usage, error)
	UsageInRange(ctx context.Context, f UsageFilter) ([]Usage, error)
	// TryReserve atomically checks settled spend plus all live
	// reservations for the key against its budgets and, if anything
	// remains, records a hold of min(estimate, remaining). It returns
	// the held amount and ok=false (no hold recorded) when the budget
	// is exhausted. With Postgres the check is serialised per key
	// across replicas, so concurrent requests on different replicas
	// cannot both pass against the same remaining budget.
	TryReserve(ctx context.Context, req ReservationRequest) (held int64, ok bool, err error)
	// ReleaseReservation drops a hold. Idempotent: releasing an
	// unknown or already-expired reservation is not an error.
	ReleaseReservation(ctx context.Context, id string) error
	// TryRateLimit records a request hit for keyID if fewer than rpm
	// hits fall in the trailing minute ending at now (sliding
	// window); rpm <= 0 means unlimited and records nothing. When
	// limited it returns allowed=false and how long until the oldest
	// hit leaves the window. With Postgres the check is serialised
	// per key across replicas, so the rpm cap is global, not
	// per-replica. Replica clocks should be NTP-synced: hits are
	// stamped with the caller's now.
	TryRateLimit(ctx context.Context, keyID string, rpm int, now time.Time) (allowed bool, retryAfter time.Duration, err error)
	Ping(ctx context.Context) error
	Close()
}

// HashSecret returns the stored form of a client secret.
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// NewSecret generates a client secret like sg-<48 hex chars>.
func NewSecret() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sg-" + hex.EncodeToString(b), nil
}

// NewID generates a random prefixed id.
func NewID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return prefix + hex.EncodeToString(b)
}

// Memory is an in-process Store for local development and tests. Data is
// lost on restart; use Postgres (DATABASE_URL) for anything real.
type Memory struct {
	mu    sync.RWMutex
	keys  map[string]Key // by id
	byHsh map[string]string
	usage []Usage
	res   map[string]memoryReservation // by reservation id
	hits  map[string][]time.Time       // rate-limit hits by key id
}

type memoryReservation struct {
	keyID     string
	amount    int64
	expiresAt time.Time
}

func NewMemory() *Memory {
	return &Memory{keys: map[string]Key{}, byHsh: map[string]string{},
		res: map[string]memoryReservation{}, hits: map[string][]time.Time{}}
}

func (m *Memory) CreateKey(_ context.Context, k Key) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.byHsh[k.Hash]; dup {
		return fmt.Errorf("key already exists")
	}
	m.keys[k.ID] = k
	m.byHsh[k.Hash] = k.ID
	return nil
}

func (m *Memory) UpsertKeyByHash(ctx context.Context, k Key) error {
	m.mu.Lock()
	if id, ok := m.byHsh[k.Hash]; ok {
		existing := m.keys[id]
		k.ID, k.CreatedAt, k.Revoked = existing.ID, existing.CreatedAt, existing.Revoked
		if k.MaxConcurrent == 0 {
			// Bootstrap upserts carry no cap; preserve admin-set.
			k.MaxConcurrent = existing.MaxConcurrent
		}
		if k.PriceOverrides == nil {
			// Same preservation as expiry: bootstrap upserts carry
			// no overrides.
			k.PriceOverrides = existing.PriceOverrides
		}
		if k.ExpiresAt == nil {
			// Bootstrap upserts carry no expiry; keep one set via
			// the admin API instead of wiping it on restart.
			k.ExpiresAt = existing.ExpiresAt
		}
		m.keys[id] = k
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	return m.CreateKey(ctx, k)
}

func (m *Memory) GetKeyByHash(_ context.Context, hash string) (Key, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.byHsh[hash]
	if !ok {
		return Key{}, ErrNotFound
	}
	return m.keys[id], nil
}

func (m *Memory) ListKeys(_ context.Context) ([]Key, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Key, 0, len(m.keys))
	for _, k := range m.keys {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *Memory) RevokeKey(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[id]
	if !ok {
		return ErrNotFound
	}
	k.Revoked = true
	m.keys[id] = k
	return nil
}

func (m *Memory) RecordUsage(_ context.Context, u Usage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usage = append(m.usage, u)
	return nil
}

func (m *Memory) UsageForKey(_ context.Context, keyID string, since time.Time) (Totals, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var t Totals
	for _, u := range m.usage {
		if u.KeyID == keyID && !u.CreatedAt.Before(since) {
			t.CostMicro += u.CostMicro
			t.Requests++
			t.PromptTokens += u.PromptTokens
			t.CompletionTokens += u.CompletionTokens
		}
	}
	return t, nil
}

func (m *Memory) ListUsage(_ context.Context, limit int) ([]Usage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Usage, 0, limit)
	for i := len(m.usage) - 1; i >= 0 && len(out) < limit; i-- {
		u := m.usage[i]
		if k, ok := m.keys[u.KeyID]; ok {
			u.KeyName = k.Name
		}
		out = append(out, u)
	}
	return out, nil
}

func (m *Memory) UsageInRange(_ context.Context, f UsageFilter) ([]Usage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Usage{}
	for _, u := range m.usage { // append order is chronological
		if f.KeyID != "" && u.KeyID != f.KeyID {
			continue
		}
		if !f.Since.IsZero() && u.CreatedAt.Before(f.Since) {
			continue
		}
		if !f.Until.IsZero() && !u.CreatedAt.Before(f.Until) {
			continue
		}
		if k, ok := m.keys[u.KeyID]; ok {
			u.KeyName = k.Name
		}
		out = append(out, u)
		if f.Limit > 0 && len(out) >= f.Limit {
			break
		}
	}
	return out, nil
}

func (m *Memory) TryReserve(_ context.Context, req ReservationRequest) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Prune expired holds and sum the live ones for this key. A hold
	// counts against both periods, matching the pre-multi-replica
	// in-process behaviour.
	var heldTotal int64
	for id, r := range m.res {
		if !r.expiresAt.After(req.Now) {
			delete(m.res, id)
			continue
		}
		if r.keyID == req.KeyID {
			heldTotal += r.amount
		}
	}
	var remaining *int64 // nil = unlimited
	for _, period := range []struct {
		budget int64
		since  time.Time
	}{
		{req.MonthlyBudgetMicro, req.MonthStart},
		{req.DailyBudgetMicro, req.DayStart},
	} {
		if period.budget <= 0 {
			continue
		}
		var spent int64
		for _, u := range m.usage {
			if u.KeyID == req.KeyID && !u.CreatedAt.Before(period.since) {
				spent += u.CostMicro
			}
		}
		left := period.budget - spent - heldTotal
		if remaining == nil || left < *remaining {
			v := left
			remaining = &v
		}
	}
	if remaining != nil && *remaining <= 0 {
		return 0, false, nil
	}
	held := req.EstimateMicro
	if remaining != nil && held > *remaining {
		held = *remaining
	}
	if held < 0 {
		held = 0
	}
	m.res[req.ID] = memoryReservation{keyID: req.KeyID, amount: held, expiresAt: req.ExpiresAt}
	return held, true, nil
}

func (m *Memory) ReleaseReservation(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.res, id)
	return nil
}

func (m *Memory) TryRateLimit(_ context.Context, keyID string, rpm int, now time.Time) (bool, time.Duration, error) {
	if rpm <= 0 {
		return true, 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	kept := m.hits[keyID][:0]
	for _, t := range m.hits[keyID] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= rpm {
		m.hits[keyID] = kept
		return false, kept[0].Add(time.Minute).Sub(now), nil
	}
	m.hits[keyID] = append(kept, now)
	return true, 0, nil
}

func (m *Memory) Ping(context.Context) error { return nil }
func (m *Memory) Close()                     {}

package device

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/platform/retryafter"
)

// QuotaCounter stores persisted per-(provider, account_ref) quota and cooldown
// state in device.db (M-C-26).
type QuotaCounter struct {
	Provider      string `json:"provider"`
	AccountRef    string `json:"accountRef"`
	WindowDate    string `json:"windowDate"`
	RequestCount  int64  `json:"requestCount"`
	TokenCount    int64  `json:"tokenCount"`
	CooldownUntil int64  `json:"cooldownUntil"`
	LastRequestAt int64  `json:"lastRequestAt"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// GetQuota reads a single persisted quota counter from device.db.
func (s *Store) GetQuota(ctx context.Context, provider, accountRef string) (QuotaCounter, bool, error) {
	if err := s.requireReadable(); err != nil {
		return QuotaCounter{}, false, err
	}
	prov := normalizeQuotaKey(provider)
	acct := strings.TrimSpace(accountRef)
	if prov == "" {
		return QuotaCounter{}, false, fmt.Errorf("%w: provider is required", ErrInvalidArgument)
	}
	var c QuotaCounter
	err := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT provider, account_ref, window_date, request_count, token_count,
		        cooldown_until, last_request_at, updated_at
		 FROM quota_counters
		 WHERE provider = ? AND account_ref = ?`,
		prov, acct,
	).Scan(
		&c.Provider, &c.AccountRef, &c.WindowDate, &c.RequestCount, &c.TokenCount,
		&c.CooldownUntil, &c.LastRequestAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return QuotaCounter{}, false, nil
	}
	if err != nil {
		return QuotaCounter{}, false, fmt.Errorf("device: get quota: %w", err)
	}
	return c, true, nil
}

// ListQuotas lists all persisted quota counters in device.db.
func (s *Store) ListQuotas(ctx context.Context) ([]QuotaCounter, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	rows, err := s.db.Reader().QueryContext(
		ctx,
		`SELECT provider, account_ref, window_date, request_count, token_count,
		        cooldown_until, last_request_at, updated_at
		 FROM quota_counters
		 ORDER BY provider ASC, account_ref ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("device: list quotas: %w", err)
	}
	defer rows.Close()

	var out []QuotaCounter
	for rows.Next() {
		var c QuotaCounter
		if err := rows.Scan(
			&c.Provider, &c.AccountRef, &c.WindowDate, &c.RequestCount, &c.TokenCount,
			&c.CooldownUntil, &c.LastRequestAt, &c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("device: scan quota: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate quotas: %w", err)
	}
	return out, nil
}

// SaveQuotas upserts a batch of quota counters inside a single transaction.
func (s *Store) SaveQuotas(ctx context.Context, counters []QuotaCounter) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	if len(counters) == 0 {
		return nil
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO quota_counters(
				provider, account_ref, window_date, request_count, token_count,
				cooldown_until, last_request_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(provider, account_ref) DO UPDATE SET
				window_date     = excluded.window_date,
				request_count   = excluded.request_count,
				token_count     = excluded.token_count,
				cooldown_until  = excluded.cooldown_until,
				last_request_at = excluded.last_request_at,
				updated_at      = excluded.updated_at`)
		if err != nil {
			return fmt.Errorf("device: prepare save quota: %w", err)
		}
		defer stmt.Close()

		for _, c := range counters {
			prov := normalizeQuotaKey(c.Provider)
			if prov == "" {
				return fmt.Errorf("%w: empty quota provider", ErrInvalidArgument)
			}
			upd := c.UpdatedAt
			if upd == 0 {
				upd = now
			}
			if _, err := stmt.ExecContext(
				ctx,
				prov, strings.TrimSpace(c.AccountRef), c.WindowDate,
				c.RequestCount, c.TokenCount, c.CooldownUntil, c.LastRequestAt, upd,
			); err != nil {
				return fmt.Errorf("device: upsert quota (%s, %s): %w", prov, c.AccountRef, err)
			}
		}
		return nil
	})
}

// ReserveOptions specifies quota limits and spacing for QuotaTracker.Reserve.
type ReserveOptions struct {
	DailyRequestLimit int64
	DailyTokenLimit   int64
	Tokens            int64
	MinInterval       time.Duration
}

type quotaKey struct {
	provider   string
	accountRef string
}

type trackedQuota struct {
	counter QuotaCounter
	seq     uint64
	flushed uint64
}

// QuotaTracker maintains in-memory quota counters and cooldowns backed by
// periodic persistence to device.db (M-C-26). No DB I/O is performed under lock.
type QuotaTracker struct {
	store *Store
	now   func() time.Time

	mu      sync.Mutex
	entries map[quotaKey]*trackedQuota

	flushMu    sync.Mutex
	beforeSave func(context.Context, []QuotaCounter)

	loopMu sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewQuotaTracker loads persisted quota counters from store into memory.
func NewQuotaTracker(ctx context.Context, store *Store) (*QuotaTracker, error) {
	nowFn := time.Now
	if store != nil && store.now != nil {
		nowFn = store.now
	}
	t := &QuotaTracker{
		store:   store,
		now:     nowFn,
		entries: make(map[quotaKey]*trackedQuota),
	}
	if store != nil {
		existing, err := store.ListQuotas(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range existing {
			k := quotaKey{provider: normalizeQuotaKey(c.Provider), accountRef: strings.TrimSpace(c.AccountRef)}
			t.entries[k] = &trackedQuota{counter: c}
		}
	}
	return t, nil
}

// Reserve atomically checks cooldown, min interval, and daily request/token
// limits in memory, incrementing the counters on success.
func (t *QuotaTracker) Reserve(provider, accountRef string, opts ReserveOptions) error {
	prov := normalizeQuotaKey(provider)
	acct := strings.TrimSpace(accountRef)
	if prov == "" {
		return fmt.Errorf("%w: provider is required", ErrInvalidArgument)
	}
	if opts.Tokens < 0 {
		return fmt.Errorf("%w: negative token count", ErrInvalidArgument)
	}

	nowTime := t.now().UTC()
	nowMs := nowTime.UnixMilli()
	today := nowTime.Format("2006-01-02")
	k := quotaKey{provider: prov, accountRef: acct}

	t.mu.Lock()
	defer t.mu.Unlock()

	entry, ok := t.entries[k]
	if !ok {
		entry = &trackedQuota{
			counter: QuotaCounter{
				Provider:   prov,
				AccountRef: acct,
				WindowDate: today,
			},
		}
		t.entries[k] = entry
	}

	c := &entry.counter
	if c.WindowDate != today {
		c.WindowDate = today
		c.RequestCount = 0
		c.TokenCount = 0
	}
	if c.CooldownUntil > nowMs {
		return fmt.Errorf("%w: retry after %dms", ErrCooldownActive, c.CooldownUntil-nowMs)
	}
	if opts.MinInterval > 0 && c.LastRequestAt > 0 {
		elapsed := nowMs - c.LastRequestAt
		if elapsed < opts.MinInterval.Milliseconds() {
			return fmt.Errorf("%w: min interval not elapsed", ErrCooldownActive)
		}
	}
	if opts.DailyRequestLimit > 0 && c.RequestCount+1 > opts.DailyRequestLimit {
		return fmt.Errorf("%w: daily request limit %d reached", ErrQuotaExceeded, opts.DailyRequestLimit)
	}
	if opts.DailyTokenLimit > 0 && opts.Tokens > 0 && c.TokenCount+opts.Tokens > opts.DailyTokenLimit {
		return fmt.Errorf("%w: daily token limit %d reached", ErrQuotaExceeded, opts.DailyTokenLimit)
	}

	c.RequestCount++
	c.TokenCount += opts.Tokens
	c.LastRequestAt = nowMs
	c.UpdatedAt = nowMs
	entry.seq++
	return nil
}

// RecordRetryAfter updates the cooldown deadline for (provider, accountRef).
func (t *QuotaTracker) RecordRetryAfter(provider, accountRef string, retryAfter time.Duration) error {
	prov := normalizeQuotaKey(provider)
	acct := strings.TrimSpace(accountRef)
	if prov == "" {
		return fmt.Errorf("%w: provider is required", ErrInvalidArgument)
	}
	retryAfter = retryafter.Clamp(retryAfter)
	if retryAfter <= 0 {
		return nil
	}

	nowTime := t.now().UTC()
	nowMs := nowTime.UnixMilli()
	until := nowMs + retryAfter.Milliseconds()
	today := nowTime.Format("2006-01-02")
	k := quotaKey{provider: prov, accountRef: acct}

	t.mu.Lock()
	defer t.mu.Unlock()

	entry, ok := t.entries[k]
	if !ok {
		entry = &trackedQuota{
			counter: QuotaCounter{
				Provider:   prov,
				AccountRef: acct,
				WindowDate: today,
			},
		}
		t.entries[k] = entry
	}
	if until > entry.counter.CooldownUntil {
		entry.counter.CooldownUntil = until
	}
	entry.counter.UpdatedAt = nowMs
	entry.seq++
	return nil
}

// Snapshot returns a copy of the current in-memory counter for (provider, accountRef).
func (t *QuotaTracker) Snapshot(provider, accountRef string) (QuotaCounter, bool) {
	k := quotaKey{provider: normalizeQuotaKey(provider), accountRef: strings.TrimSpace(accountRef)}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[k]
	if !ok {
		return QuotaCounter{}, false
	}
	return entry.counter, true
}

// Flush persists all modified in-memory quota counters to device.db without
// holding the in-memory reservation lock during SQLite I/O. Flushes are
// serialized from snapshot through commit so an older flush cannot overwrite
// a newer one.
func (t *QuotaTracker) Flush(ctx context.Context) error {
	if t == nil || t.store == nil {
		return nil
	}
	type dirtyItem struct {
		key quotaKey
		seq uint64
	}
	t.flushMu.Lock()
	defer t.flushMu.Unlock()

	t.mu.Lock()
	var batch []QuotaCounter
	var items []dirtyItem
	for k, e := range t.entries {
		if e.seq != e.flushed {
			batch = append(batch, e.counter)
			items = append(items, dirtyItem{key: k, seq: e.seq})
		}
	}
	hook := t.beforeSave
	t.mu.Unlock()

	if len(batch) == 0 {
		return nil
	}
	if hook != nil {
		hook(ctx, batch)
	}
	if err := t.store.SaveQuotas(ctx, batch); err != nil {
		return err
	}

	t.mu.Lock()
	for _, it := range items {
		if e, ok := t.entries[it.key]; ok && e.flushed < it.seq {
			e.flushed = it.seq
		}
	}
	t.mu.Unlock()
	return nil
}

// StartPeriodicFlush launches a background ticker that periodically flushes
// dirty quota counters to device.db until ctx is canceled or Stop is called.
func (t *QuotaTracker) StartPeriodicFlush(ctx context.Context, interval time.Duration) {
	if t == nil || interval <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t.loopMu.Lock()
	defer t.loopMu.Unlock()
	if t.cancel != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	t.cancel = cancel
	t.done = done
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				_ = t.Flush(loopCtx)
			}
		}
	}()
}

// Stop stops the active periodic flush goroutine, waits for it to exit, and
// performs a final Flush using ctx.
func (t *QuotaTracker) Stop(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.loopMu.Lock()
	cancel := t.cancel
	done := t.done
	t.cancel = nil
	t.done = nil
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	t.loopMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	return t.Flush(ctx)
}

func normalizeQuotaKey(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

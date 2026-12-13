package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/platform/store"
)

var (
	// ErrNotFound is returned when a requested paper, tag, collection, note, or smart filter does not exist.
	ErrNotFound = errors.New("library: not found")
	// ErrInvalidInput is returned when caller input fails validation.
	ErrInvalidInput = errors.New("library: invalid input")
	// ErrCollectionCycle is returned when moving a collection would create a cycle in the parent chain.
	ErrCollectionCycle = errors.New("library: collection move would create a cycle")
	// ErrSmartFilterCycle is returned when moving a smart filter would create a cycle in the parent chain.
	ErrSmartFilterCycle = errors.New("library: smart filter move would create a cycle")
	// ErrRevisionConflict is returned when an expected revision fails optimistic concurrency check.
	ErrRevisionConflict = errors.New("library: revision conflict")
	// ErrDuplicateCitationKey is returned when an explicit citation key is already used by another active paper.
	ErrDuplicateCitationKey = errors.New("library: citation key already in use")
)

// Notifier receives post-commit notifications when library entries change.
type Notifier interface {
	PapersChanged(ids []string)
}

// Option configures a Store.
type Option func(*Store)

// WithNotifier sets the Notifier invoked after write transactions commit.
func WithNotifier(n Notifier) Option {
	return func(s *Store) {
		s.notifier = n
	}
}

// WithClock overrides the clock used for timestamps (intended for tests).
func WithClock(now func() time.Time) Option {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

// Store manages library records (papers, creators, tags, collections, notes,
// smart filters, trash, and duplicates) backed by *store.DB.
type Store struct {
	db       *store.DB
	notifier Notifier
	now      func() time.Time
}

// New creates a Store backed by db.
func New(db *store.DB, opts ...Option) (*Store, error) {
	if db == nil {
		return nil, errors.New("library: db is required")
	}
	s := &Store{
		db:  db,
		now: time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

func (s *Store) nowMilli() int64 {
	return s.now().UnixMilli()
}

func (s *Store) notifyPapersChanged(ids ...string) {
	if s.notifier == nil || len(ids) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) > 0 {
		s.notifier.PapersChanged(unique)
	}
}

func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.db.WithTx(ctx, fn)
}

func newID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("library: generate uuidv7: %w", err)
	}
	return id.String(), nil
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullIntPtr(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}

func nullInt64Ptr(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

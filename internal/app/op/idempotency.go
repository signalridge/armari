package op

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
)

// DefaultReceiptTTL is the retention period for write idempotency receipts (M-I-18).
const DefaultReceiptTTL = 24 * time.Hour

// ReceiptKey uniquely identifies an idempotent write request (M-I-18).
type ReceiptKey struct {
	LibraryID string
	OpName    string
	Principal string
	RequestID string
}

// Receipt stores the normalized input hash and canonical serialized payload of
// a committed write operation (M-I-18).
type Receipt struct {
	Key        ReceiptKey
	InputHash  string
	ResultJSON []byte
	CreatedAt  int64
	ExpiresAt  int64
}

// ReceiptStore persists idempotency receipts inside the same SQLite transaction
// as the business mutation (M-A-18, M-I-18).
type ReceiptStore interface {
	LookupTx(ctx context.Context, tx *sql.Tx, key ReceiptKey) (*Receipt, error)
	SaveTx(ctx context.Context, tx *sql.Tx, receipt Receipt) error
	PurgeExpired(ctx context.Context, nowMs int64) (int64, error)
}

// TxRunner abstracts *store.DB.WithTx so op remains decoupled from store internals.
type TxRunner interface {
	WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error
	Writer() *sql.DB
}

// SQLiteReceiptStore implements ReceiptStore against migrations/0001_init.sql's
// idempotency_receipts table.
type SQLiteReceiptStore struct {
	db TxRunner
}

// NewSQLiteReceiptStore constructs a SQLiteReceiptStore backed by db.
func NewSQLiteReceiptStore(db TxRunner) *SQLiteReceiptStore {
	return &SQLiteReceiptStore{db: db}
}

// LookupTx reads an existing receipt inside tx. It returns (nil, nil) if absent.
func (s *SQLiteReceiptStore) LookupTx(ctx context.Context, tx *sql.Tx, key ReceiptKey) (*Receipt, error) {
	if tx == nil {
		return nil, errs.New(errs.CodeInternal, "tx is required for idempotency lookup")
	}
	var rec Receipt
	var resultStr string
	err := tx.QueryRowContext(ctx, `
		SELECT input_hash, result_json, created_at, expires_at
		FROM idempotency_receipts
		WHERE library_id = ? AND op_name = ? AND principal = ? AND request_id = ?`,
		key.LibraryID, key.OpName, key.Principal, key.RequestID,
	).Scan(&rec.InputHash, &resultStr, &rec.CreatedAt, &rec.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup idempotency receipt: %w", err)
	}
	rec.Key = key
	rec.ResultJSON = []byte(resultStr)
	return &rec, nil
}

// SaveTx writes or updates an expired receipt inside the same transaction as the mutation.
func (s *SQLiteReceiptStore) SaveTx(ctx context.Context, tx *sql.Tx, receipt Receipt) error {
	if tx == nil {
		return errs.New(errs.CodeInternal, "tx is required for idempotency save")
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO idempotency_receipts (
			library_id, op_name, principal, request_id,
			input_hash, result_json, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(library_id, op_name, principal, request_id) DO UPDATE SET
			input_hash  = excluded.input_hash,
			result_json = excluded.result_json,
			created_at  = excluded.created_at,
			expires_at  = excluded.expires_at`,
		receipt.Key.LibraryID, receipt.Key.OpName, receipt.Key.Principal, receipt.Key.RequestID,
		receipt.InputHash, string(receipt.ResultJSON), receipt.CreatedAt, receipt.ExpiresAt,
	); err != nil {
		return fmt.Errorf("save idempotency receipt: %w", err)
	}
	return nil
}

// PurgeExpired removes receipts whose expires_at <= nowMs.
func (s *SQLiteReceiptStore) PurgeExpired(ctx context.Context, nowMs int64) (int64, error) {
	if s.db == nil {
		return 0, nil
	}
	var deleted int64
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM idempotency_receipts WHERE expires_at <= ?`, nowMs)
		if err != nil {
			return fmt.Errorf("purge expired idempotency receipts: %w", err)
		}
		n, err := res.RowsAffected()
		if err == nil {
			deleted = n
		}
		return nil
	})
	return deleted, err
}

// RunIdempotentTx executes fn inside a single SQLite transaction together with
// idempotency receipt verification and persistence (M-A-18, M-I-18).
//
// When key.RequestID is non-empty, store is mandatory; passing nil returns
// errs.CodeUnavailable with CommitNotCommitted instead of silently bypassing
// idempotency.
//
// If an unexpired receipt exists with the same inputHash, its saved ResultJSON
// is returned with replayed=true without running fn.
// If an unexpired receipt exists with a different inputHash, it returns
// errs.CodeRequestIDConflict with CommitNotCommitted.
func RunIdempotentTx(
	ctx context.Context,
	db TxRunner,
	store ReceiptStore,
	ttl time.Duration,
	now func() time.Time,
	key ReceiptKey,
	inputHash string,
	fn func(tx *sql.Tx) ([]byte, error),
) (resultJSON []byte, replayed bool, err error) {
	if db == nil {
		return nil, false, errs.New(errs.CodeInternal, "database runner is required").
			WithCommitState(errs.CommitNotCommitted)
	}
	if key.RequestID != "" && store == nil {
		return nil, false, errs.New(errs.CodeUnavailable, "idempotency receipt store is required for identified write").
			WithRequestID(key.RequestID).
			WithCommitState(errs.CommitNotCommitted)
	}
	if ttl <= 0 {
		ttl = DefaultReceiptTTL
	}
	if now == nil {
		now = time.Now
	}

	reachedCommit := false
	txErr := db.WithTx(ctx, func(tx *sql.Tx) error {
		nowMs := now().UnixMilli()
		if key.RequestID != "" {
			existing, err := store.LookupTx(ctx, tx, key)
			if err != nil {
				return err
			}
			if existing != nil && existing.ExpiresAt > nowMs {
				if existing.InputHash != inputHash {
					return errs.New(errs.CodeRequestIDConflict, "requestId already used with different input").
						WithRequestID(key.RequestID).
						WithCommitState(errs.CommitNotCommitted)
				}
				resultJSON = existing.ResultJSON
				replayed = true
				reachedCommit = true
				return nil
			}
		}

		out, err := fn(tx)
		if err != nil {
			return err
		}
		resultJSON = out

		if key.RequestID != "" {
			if err := store.SaveTx(ctx, tx, Receipt{
				Key:        key,
				InputHash:  inputHash,
				ResultJSON: out,
				CreatedAt:  nowMs,
				ExpiresAt:  nowMs + ttl.Milliseconds(),
			}); err != nil {
				return err
			}
		}
		reachedCommit = true
		return nil
	})
	if txErr != nil {
		e := errs.FromError(txErr)
		if e.CommitState == "" {
			if reachedCommit {
				e = e.WithCommitState(errs.CommitUnknown)
			} else {
				e = e.WithCommitState(errs.CommitNotCommitted)
			}
		}
		if key.RequestID != "" && e.RequestID == "" {
			e = e.WithRequestID(key.RequestID)
		}
		return nil, false, e
	}
	return resultJSON, replayed, nil
}

// RunIdempotentProjected executes mutate inside an idempotent SQLite transaction
// storing a canonical reference Ref in the receipt, and projects both initial
// commits and replays through project under the caller's current permissions (§11.3).
func RunIdempotentProjected[Ref, Out any](
	ctx context.Context,
	db TxRunner,
	store ReceiptStore,
	ttl time.Duration,
	now func() time.Time,
	key ReceiptKey,
	inputHash string,
	mutate func(tx *sql.Tx) (Ref, error),
	project func(ctx context.Context, ref Ref, replayed bool) (Out, error),
) (Out, error) {
	var zero Out
	rawRef, replayed, err := RunIdempotentTx(ctx, db, store, ttl, now, key, inputHash, func(tx *sql.Tx) ([]byte, error) {
		ref, err := mutate(tx)
		if err != nil {
			return nil, err
		}
		return Marshal(ref)
	})
	if err != nil {
		return zero, err
	}

	var ref Ref
	if err := Unmarshal(rawRef, &ref); err != nil {
		return zero, errs.Wrap(errs.CodeInternal, "decode idempotency receipt reference", err).
			WithRequestID(key.RequestID).
			WithCommitState(errs.CommitCommitted)
	}
	out, err := project(ctx, ref, replayed)
	if err != nil {
		e := errs.FromError(err).WithRequestID(key.RequestID)
		if e.CommitState == "" {
			e = e.WithCommitState(errs.CommitCommitted)
		}
		return zero, e
	}
	return out, nil
}

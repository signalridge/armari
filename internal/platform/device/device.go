package device

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/platform/store"
	devicemigrations "github.com/signalridge/armari/migrations/device"
)

const (
	// DBFileName is the SQLite filename for device-local state inside dataDir.
	DBFileName = "device.db"
	// LockFileName is the flock filename protecting device.db inside dataDir.
	LockFileName = "device.lock"

	metaKeyPolicyRevision = "policy_revision"
	metaKeyOwnerCredHash  = "owner_cred_hash"
)

var (
	// ErrSchemaMismatch indicates an existing device.db does not match the
	// expected schema fingerprint; callers must report the error and never delete it.
	ErrSchemaMismatch = store.ErrSchemaMismatch
	// ErrStoreNotFound indicates device.db does not exist in dataDir.
	ErrStoreNotFound = store.ErrStoreNotFound
	// ErrLockBusy indicates another process holds a conflicting lock on device.lock.
	ErrLockBusy = store.ErrLockBusy

	// ErrNotFound indicates the requested binding, approval, or token was not found.
	ErrNotFound = errors.New("device: not found")
	// ErrAlreadyExists indicates a conflicting library binding or unique entry already exists.
	ErrAlreadyExists = errors.New("device: already exists")
	// ErrInvalidArgument indicates an invalid input argument.
	ErrInvalidArgument = errors.New("device: invalid argument")
	// ErrRevisionConflict indicates a stale expected policy revision.
	ErrRevisionConflict = errors.New("device: revision conflict")
	// ErrTokenExpired indicates the presented token has passed its expiration time.
	ErrTokenExpired = errors.New("device: token expired")
	// ErrTokenRevoked indicates the presented token or its family has been revoked.
	ErrTokenRevoked = errors.New("device: token revoked")
	// ErrTokenReused indicates a single-use code or rotated refresh token was replayed.
	ErrTokenReused = errors.New("device: token reused")
	// ErrOwnerCredentialChanged indicates the passkey or session does not match the current owner credential.
	ErrOwnerCredentialChanged = errors.New("device: owner credential changed")
	// ErrQuotaExceeded indicates a provider/account quota limit has been reached.
	ErrQuotaExceeded = errors.New("device: quota exceeded")
	// ErrCooldownActive indicates a provider/account is currently in Retry-After cooldown.
	ErrCooldownActive = errors.New("device: cooldown active")
)

// Options configures Open and OpenExisting.
type Options struct {
	// Migrations overrides the embedded device migrations FS (for tests).
	Migrations fs.FS
	// MaxReadConns sets the max connections in the read pool.
	MaxReadConns int
	// AppVersion records the armari version.
	AppVersion string
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
}

// Store wraps the device.db *store.DB and exposes typed device-state operations.
type Store struct {
	db          *store.DB
	now         func() time.Time
	lastPruneMs atomic.Int64
}

// Open initializes or opens device.db in dataDir, reusing store's schema
// fingerprint verification and process locking.
func Open(ctx context.Context, dataDir string, opts Options) (*Store, error) {
	mfs := opts.Migrations
	if mfs == nil {
		mfs = devicemigrations.FS
	}
	db, err := store.Open(ctx, dataDir, store.Options{
		Migrations:   mfs,
		MaxReadConns: opts.MaxReadConns,
		AppVersion:   opts.AppVersion,
		DBFileName:   DBFileName,
		LockFileName: LockFileName,
	})
	if err != nil {
		return nil, fmt.Errorf("device: open %s: %w", dataDir, err)
	}
	st := newStore(db, opts.Now)
	_, _ = st.PruneExpiredAuthState(ctx)
	return st, nil
}

// OpenExisting opens an already-initialized device.db without creating
// directories or modifying bytes.
func OpenExisting(ctx context.Context, dataDir string, opts Options) (*Store, error) {
	mfs := opts.Migrations
	if mfs == nil {
		mfs = devicemigrations.FS
	}
	db, err := store.OpenExisting(ctx, dataDir, store.Options{
		Migrations:   mfs,
		MaxReadConns: opts.MaxReadConns,
		AppVersion:   opts.AppVersion,
		DBFileName:   DBFileName,
		LockFileName: LockFileName,
	})
	if err != nil {
		return nil, fmt.Errorf("device: open existing %s: %w", dataDir, err)
	}
	st := newStore(db, opts.Now)
	_, _ = st.PruneExpiredAuthState(ctx)
	return st, nil
}

func newStore(db *store.DB, nowFn func() time.Time) *Store {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Store{db: db, now: nowFn}
}

// Close closes the underlying *store.DB and releases device.lock.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB returns the underlying *store.DB handle.
func (s *Store) DB() *store.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// DataDir returns the absolute data directory holding device.db.
func (s *Store) DataDir() string {
	if s == nil || s.db == nil {
		return ""
	}
	return s.db.DataDir()
}

// DBPath returns the absolute path to device.db.
func (s *Store) DBPath() string {
	if s == nil || s.db == nil {
		return ""
	}
	return s.db.DBPath()
}

// SchemaFingerprint returns the normalized SHA-256 fingerprint of device.db's schema.
func (s *Store) SchemaFingerprint() string {
	if s == nil || s.db == nil {
		return ""
	}
	return s.db.SchemaFingerprint()
}

// PolicyRevision returns the monotonic device policy revision incremented on
// network mode changes, outbound approval grants/revocations, and token revocations.
func (s *Store) PolicyRevision(ctx context.Context) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("device: nil store")
	}
	var raw string
	err := s.db.Reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyPolicyRevision).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("device: read policy revision: %w", err)
	}
	rev, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || rev < 0 {
		return 0, fmt.Errorf("device: corrupt policy revision %q", raw)
	}
	return rev, nil
}

func bumpPolicyRevisionTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var raw string
	var cur int64
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyPolicyRevision).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("device: read policy revision: %w", err)
	}
	if err == nil {
		parsed, pErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if pErr != nil || parsed < 0 {
			return 0, fmt.Errorf("device: corrupt policy revision %q", raw)
		}
		cur = parsed
	}
	next := cur + 1
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		metaKeyPolicyRevision, strconv.FormatInt(next, 10),
	); err != nil {
		return 0, fmt.Errorf("device: update policy revision: %w", err)
	}
	return next, nil
}

func (s *Store) nowMs() int64 {
	return s.now().UnixMilli()
}

func newID() (string, error) {
	u, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("device: generate uuidv7: %w", err)
	}
	return u.String(), nil
}

func (s *Store) requireWritable() error {
	if s == nil || s.db == nil || s.db.Writer() == nil {
		return errors.New("device: store is not writable")
	}
	return nil
}

func (s *Store) requireReadable() error {
	if s == nil || s.db == nil || s.db.Reader() == nil {
		return errors.New("device: store is not open")
	}
	return nil
}

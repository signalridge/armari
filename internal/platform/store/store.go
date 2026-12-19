package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

const (
	dbFileName        = "armari.db"
	defaultAppVersion = "0.1.0"
)

// ErrStoreNotFound is returned by OpenExisting when the data directory or an
// initialized armari.db does not exist.
var ErrStoreNotFound = errors.New("store: database does not exist")

type dsnMode int

const (
	dsnModeReadWrite dsnMode = iota
	dsnModeReadOnlyQuery
	dsnModeReadOnlyRaw
	dsnModeReadOnlyImmutable
	dsnModeRestoreStaging
)

// Options configures Open.
type Options struct {
	// Migrations overrides the embedded migrations FS when non-nil (intended for tests).
	Migrations fs.FS

	// MaxReadConns sets the maximum number of open connections in the read pool.
	// If <= 0, max(4, runtime.NumCPU()) is used.
	MaxReadConns int

	// AppVersion records the armari version for backup manifests.
	// If empty, defaultAppVersion is used.
	AppVersion string

	// DBFileName overrides the SQLite database file name inside dataDir
	// (defaults to "armari.db"). Must be a plain filename without path separators.
	DBFileName string

	// LockFileName overrides the process lock file name inside dataDir
	// (defaults to "armari.lock"). Must be a plain filename without path separators.
	LockFileName string

	// Exclusive acquires an exclusive process lock on armari.lock for the full
	// lifetime of the opened DB instead of a shared lock. Intended for offline
	// maintenance commands that must refuse concurrent daemon/desktop access.
	Exclusive bool
}

// DB manages the SQLite read pool, single-writer connection, and process lock.
type DB struct {
	dataDir           string
	dbPath            string
	appVersion        string
	schemaVersion     int
	schemaFingerprint string

	writer *sql.DB
	reader *sql.DB
	lock   *processLock

	// rootMu serializes library-root changes (writers) against operations that
	// publish managed files into the current root (readers).
	rootMu           sync.RWMutex
	mu               sync.Mutex
	closeOnce        sync.Once
	closed           bool
	closeCh          chan struct{}
	watchWg          sync.WaitGroup
	nextCommitHookID uint64
	commitHooks      map[uint64]func(*sql.Tx, bool)
}

// Open initializes dataDir, acquires a shared process lock on armari.lock,
// initializes a fresh database or automatically migrates an older compatible
// database through the embedded numbered SQL migrations (acquiring an
// exclusive lock and writing a pre-migration backup before upgrading), and
// opens separate single-writer and multi-reader SQLite connection pools.
func Open(ctx context.Context, dataDir string, opts Options) (*DB, error) {
	if dataDir == "" {
		return nil, errors.New("store: dataDir is required")
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve dataDir: %w", err)
	}
	if err := os.MkdirAll(absDataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create dataDir: %w", err)
	}

	dbName, lockName, err := resolveStoreFileNames(opts)
	if err != nil {
		return nil, err
	}

	plan, err := loadMigrations(opts.Migrations)
	if err != nil {
		return nil, fmt.Errorf("load schema: %w", err)
	}
	targetVer := plan.targetVersion()
	targetFP := plan.targetFingerprint()

	dbPath := filepath.Join(absDataDir, dbName)
	lock := newProcessLockNamed(absDataDir, lockName)

	var ok bool
	if opts.Exclusive {
		ok, err = lock.tryExclusive()
		if err != nil {
			return nil, fmt.Errorf("acquire exclusive lock: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("acquire exclusive lock on %s: %w", absDataDir, ErrLockBusy)
		}
	} else {
		ok, err = lock.tryShared()
		if err != nil {
			return nil, fmt.Errorf("acquire shared lock: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("acquire shared lock on %s: %w", absDataDir, ErrLockBusy)
		}
	}

	unlockOnErr := true
	defer func() {
		if unlockOnErr {
			_ = lock.unlock()
		}
	}()

	state, err := inspectSchema(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	action, err := plan.classify(absDataDir, state)
	if err != nil {
		return nil, err
	}

	if action == migrationActionInit || action == migrationActionMigrate {
		if !opts.Exclusive {
			// Upgrade shared lock to exclusive lock for initial schema creation or
			// automatic forward migration.
			if err := lock.unlock(); err != nil {
				return nil, fmt.Errorf("release shared lock before schema update: %w", err)
			}
			ok, err = lock.tryExclusive()
			if err != nil {
				return nil, fmt.Errorf("acquire exclusive lock for schema update: %w", err)
			}
			if !ok {
				return nil, fmt.Errorf("cannot update schema while another process holds the lock: %w", ErrLockBusy)
			}

			// Re-inspect under exclusive lock in case another process initialized or migrated first.
			state, err = inspectSchema(ctx, dbPath)
			if err != nil {
				return nil, err
			}
			action, err = plan.classify(absDataDir, state)
			if err != nil {
				return nil, err
			}
		}
		switch action {
		case migrationActionInit:
			if err := initSchema(ctx, dbPath, plan); err != nil {
				return nil, err
			}
		case migrationActionMigrate:
			if err := migrateSchema(ctx, dbPath, plan, state.version, true, dsnModeReadWrite); err != nil {
				return nil, err
			}
		}

		if !opts.Exclusive {
			// Downgrade back to shared lock for normal operation.
			if err := lock.unlock(); err != nil {
				return nil, fmt.Errorf("release exclusive lock after schema update: %w", err)
			}
			ok, err = lock.tryShared()
			if err != nil {
				return nil, fmt.Errorf("re-acquire shared lock after schema update: %w", err)
			}
			if !ok {
				return nil, fmt.Errorf("re-acquire shared lock after schema update: %w", ErrLockBusy)
			}
		}

		// Re-check once more in case another process touched the database in the window.
		postState, err := inspectSchema(ctx, dbPath)
		if err != nil {
			return nil, err
		}
		postAction, err := plan.classify(absDataDir, postState)
		if err != nil {
			return nil, err
		}
		if postAction != migrationActionReady {
			return nil, fmt.Errorf(
				"%w: database in %s did not reach target schema version %d (got version %d, fingerprint %s)",
				ErrSchemaMismatch, absDataDir, targetVer, postState.version, postState.fingerprint,
			)
		}
	}

	writer, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeReadWrite))
	if err != nil {
		return nil, fmt.Errorf("open writer pool: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("ping writer: %w", err)
	}

	maxRead := opts.MaxReadConns
	if maxRead <= 0 {
		maxRead = max(4, runtime.NumCPU())
	}
	reader, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeReadOnlyQuery))
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open reader pool: %w", err)
	}
	configureReaderPool(reader, maxRead)
	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, fmt.Errorf("ping reader: %w", err)
	}

	appVersion := opts.AppVersion
	if appVersion == "" {
		appVersion = defaultAppVersion
	}

	// P2-20: prune pre-migration backups older than 7 days and log an actionable
	// VACUUM hint when SQLite freelist exceeds 50% of total pages.
	cleanupStaleMigrationBackups(dbPath, time.Now())
	logHighFreelistHint(ctx, reader, dbPath)

	unlockOnErr = false
	return &DB{
		dataDir:           absDataDir,
		dbPath:            dbPath,
		appVersion:        appVersion,
		schemaVersion:     targetVer,
		schemaFingerprint: targetFP,
		writer:            writer,
		reader:            reader,
		lock:              lock,
		closeCh:           make(chan struct{}),
	}, nil
}

// OpenExisting opens an already-initialized database in dataDir without
// creating directories, creating a new database, or modifying existing bytes.
// It acquires a shared process lock and fails with ErrStoreNotFound if dataDir
// or an initialized armari.db does not exist, or ErrSchemaMismatch if the
// schema fingerprint does not match.
func OpenExisting(ctx context.Context, dataDir string, opts Options) (*DB, error) {
	if dataDir == "" {
		return nil, errors.New("store: dataDir is required")
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve dataDir: %w", err)
	}
	dirInfo, err := os.Stat(absDataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("data directory %s: %w", absDataDir, ErrStoreNotFound)
		}
		return nil, fmt.Errorf("stat dataDir: %w", err)
	}
	if !dirInfo.IsDir() {
		return nil, fmt.Errorf("data path %s is not a directory: %w", absDataDir, ErrStoreNotFound)
	}

	dbName, lockName, err := resolveStoreFileNames(opts)
	if err != nil {
		return nil, err
	}

	dbPath := filepath.Join(absDataDir, dbName)
	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("database %s: %w", dbPath, ErrStoreNotFound)
		}
		return nil, fmt.Errorf("stat database: %w", err)
	}
	if dbInfo.Size() == 0 {
		return nil, fmt.Errorf("database %s is uninitialized: %w", dbPath, ErrStoreNotFound)
	}

	plan, err := loadMigrations(opts.Migrations)
	if err != nil {
		return nil, fmt.Errorf("load schema: %w", err)
	}

	lock := newProcessLockNamed(absDataDir, lockName)
	ok, err := lock.tryShared()
	if err != nil {
		return nil, fmt.Errorf("acquire shared lock: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("acquire shared lock on %s: %w", absDataDir, ErrLockBusy)
	}

	unlockOnErr := true
	defer func() {
		if unlockOnErr {
			_ = lock.unlock()
		}
	}()

	state, err := inspectSchema(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	if !state.hasExisting {
		return nil, fmt.Errorf("database %s has no initialized schema: %w", dbPath, ErrStoreNotFound)
	}
	if _, err := plan.classify(absDataDir, state); err != nil {
		return nil, err
	}

	maxRead := opts.MaxReadConns
	if maxRead <= 0 {
		maxRead = max(4, runtime.NumCPU())
	}
	reader, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeReadOnlyRaw))
	if err != nil {
		return nil, fmt.Errorf("open reader pool: %w", err)
	}
	configureReaderPool(reader, maxRead)
	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("ping reader: %w", err)
	}

	appVersion := opts.AppVersion
	if appVersion == "" {
		appVersion = defaultAppVersion
	}

	unlockOnErr = false
	return &DB{
		dataDir:           absDataDir,
		dbPath:            dbPath,
		appVersion:        appVersion,
		schemaVersion:     state.version,
		schemaFingerprint: state.fingerprint,
		reader:            reader,
		lock:              lock,
		closeCh:           make(chan struct{}),
	}, nil
}

// Close stops active watchers, closes the reader and writer pools, and
// releases the process lock.
func (db *DB) Close() error {
	if db == nil {
		return nil
	}
	var errs []error
	db.closeOnce.Do(func() {
		db.mu.Lock()
		db.closed = true
		close(db.closeCh)
		db.mu.Unlock()

		db.watchWg.Wait()

		if db.reader != nil {
			if err := db.reader.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close reader: %w", err))
			}
		}
		if db.writer != nil {
			if err := db.writer.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close writer: %w", err))
			}
		}
		if db.lock != nil {
			if err := db.lock.unlock(); err != nil {
				errs = append(errs, fmt.Errorf("unlock process lock: %w", err))
			}
		}
	})
	return errors.Join(errs...)
}

// Writer returns the single-connection write pool.
func (db *DB) Writer() *sql.DB {
	return db.writer
}

// Reader returns the read-only connection pool.
func (db *DB) Reader() *sql.DB {
	return db.reader
}

// AdaptiveBodyCacheKiB returns a SQLite page cache budget (in KiB) for a
// dedicated paper_body_fts reader pool, scaled to the active database size
// (page_count - freelist_count) * page_size (falling back to on-disk file size
// so a post-migration high-freelist DB does not over-allocate cache):
// small libraries stay lean (4 MiB), medium libraries use 64 MiB, and large
// corpora (>= 500 MiB active) use 256 MiB for fast FTS5 posting-list scans.
func (db *DB) AdaptiveBodyCacheKiB() int {
	const (
		smallKiB  = 4 * 1024
		mediumKiB = 64 * 1024
		largeKiB  = 256 * 1024
		midBytes  = 50 << 20
		highBytes = 500 << 20
	)
	if db == nil || strings.TrimSpace(db.dbPath) == "" {
		return smallKiB
	}
	var activeBytes int64
	if db.reader != nil {
		var pageCount, freelistCount, pageSize int64
		if err1 := db.reader.QueryRow(`PRAGMA page_count`).Scan(&pageCount); err1 == nil && pageCount > 0 {
			_ = db.reader.QueryRow(`PRAGMA freelist_count`).Scan(&freelistCount)
			if err3 := db.reader.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err3 == nil && pageSize > 0 {
				livePages := pageCount - freelistCount
				if livePages < 0 {
					livePages = 0
				}
				activeBytes = livePages * pageSize
			}
		}
	}
	if activeBytes <= 0 {
		fi, err := os.Stat(db.dbPath)
		if err != nil {
			return smallKiB
		}
		activeBytes = fi.Size()
	}
	switch {
	case activeBytes >= highBytes:
		return largeKiB
	case activeBytes >= midBytes:
		return mediumKiB
	default:
		return smallKiB
	}
}

// OpenReadPool opens an independent read-only SQLite connection pool against
// the same database file with a custom per-connection page cache size (in KiB)
// and max open connection cap. Idle connections are retained indefinitely
// (ConnMaxIdleTime=0) so the dedicated FTS5 page cache stays warm across idle
// pauses. Callers own the returned *sql.DB and must close it on shutdown.
func (db *DB) OpenReadPool(ctx context.Context, cacheKiB, maxConns int) (*sql.DB, error) {
	if db == nil || strings.TrimSpace(db.dbPath) == "" {
		return nil, nil
	}
	if cacheKiB <= 0 {
		cacheKiB = readerCacheKiB
	}
	if maxConns <= 0 {
		maxConns = 2
	}
	mode := dsnModeReadOnlyQuery
	if db.writer == nil {
		mode = dsnModeReadOnlyRaw
	}
	dsn := buildDSNWithCache(db.dbPath, mode, cacheKiB)
	pool, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open read pool: %w", err)
	}
	pool.SetMaxOpenConns(maxConns)
	pool.SetMaxIdleConns(min(maxConns, 2))
	pool.SetConnMaxIdleTime(0)
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("store: ping read pool: %w", err)
	}
	return pool, nil
}

const staleMigrationBackupAge = 7 * 24 * time.Hour

func cleanupStaleMigrationBackups(dbPath string, now time.Time) {
	matches, err := filepath.Glob(dbPath + ".pre-v*-to-v*.bak")
	if err != nil {
		return
	}
	for _, p := range matches {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		if now.Sub(info.ModTime()) >= staleMigrationBackupAge {
			if err := os.Remove(p); err == nil {
				slog.Info("store: pruned stale pre-migration backup", "path", p, "age_days", int(now.Sub(info.ModTime()).Hours()/24))
			}
		}
	}
}

func logHighFreelistHint(ctx context.Context, r *sql.DB, dbPath string) {
	if r == nil {
		return
	}
	var pageCount, freelistCount, pageSize int64
	if err := r.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil || pageCount <= 1000 {
		return
	}
	if err := r.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freelistCount); err != nil || freelistCount*2 <= pageCount {
		return
	}
	if err := r.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil || pageSize <= 0 {
		pageSize = 4096
	}
	reclaimMB := (freelistCount * pageSize) / (1024 * 1024)
	slog.Info(
		"store: database has high freelist ratio; consider offline VACUUM to reclaim disk space",
		"db", dbPath,
		"freelist_pct", int(freelistCount*100/pageCount),
		"reclaimable_mb", reclaimMB,
	)
}

// DataDir returns the absolute path to the data directory.
func (db *DB) DataDir() string {
	return db.dataDir
}

// DBPath returns the absolute path to armari.db.
func (db *DB) DBPath() string {
	return db.dbPath
}

// SchemaVersion returns the active schema version.
func (db *DB) SchemaVersion() int {
	return db.schemaVersion
}

// SchemaFingerprint returns the normalized SHA-256 fingerprint of the active schema.
func (db *DB) SchemaFingerprint() string {
	return db.schemaFingerprint
}

// WithTx executes fn inside a write transaction on the writer connection.
func (db *DB) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if db.writer == nil {
		return errors.New("store: database is opened read-only")
	}
	tx, err := db.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	origTx := tx
	committed := false
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			db.notifyTxDoneHooks(origTx, false)
			panic(p)
		}
		if tx != nil {
			_ = tx.Rollback()
			if !committed {
				db.notifyTxDoneHooks(origTx, false)
			}
		}
	}()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	committed = true
	tx = nil
	db.notifyTxDoneHooks(origTx, true)
	return nil
}

// OnTxDone registers fn to be invoked after each WithTx finishes on this DB
// handle, receiving the transaction handle and whether it committed (true) or
// rolled back (false). Callbacks run after Commit/Rollback without holding
// internal DB locks. The returned function unregisters the callback.
func (db *DB) OnTxDone(fn func(tx *sql.Tx, committed bool)) func() {
	if db == nil || fn == nil {
		return func() {}
	}
	db.mu.Lock()
	if db.commitHooks == nil {
		db.commitHooks = make(map[uint64]func(*sql.Tx, bool))
	}
	db.nextCommitHookID++
	id := db.nextCommitHookID
	db.commitHooks[id] = fn
	db.mu.Unlock()
	return func() {
		db.mu.Lock()
		delete(db.commitHooks, id)
		db.mu.Unlock()
	}
}

func (db *DB) notifyTxDoneHooks(tx *sql.Tx, committed bool) {
	if db == nil {
		return
	}
	db.mu.Lock()
	if len(db.commitHooks) == 0 {
		db.mu.Unlock()
		return
	}
	hooks := make([]func(*sql.Tx, bool), 0, len(db.commitHooks))
	for _, fn := range db.commitHooks {
		hooks = append(hooks, fn)
	}
	db.mu.Unlock()
	for _, fn := range hooks {
		fn(tx, committed)
	}
}

// NeedsRebuild reports whether the database has an unconsumed
// restore.needs_rebuild flag set in settings.
func (db *DB) NeedsRebuild(ctx context.Context) (bool, error) {
	var val string
	err := db.reader.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", SettingNeedsRebuild).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", SettingNeedsRebuild, err)
	}
	return val == "1", nil
}

// ConsumeRebuildFlag atomically checks restore.needs_rebuild inside a write
// transaction, runs fn when set, and clears the marker in the same transaction
// so future calls are no-ops.
func (db *DB) ConsumeRebuildFlag(ctx context.Context, fn func(tx *sql.Tx) error) (bool, error) {
	var consumed bool
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		c, txErr := db.ConsumeRebuildFlagTx(ctx, tx, fn)
		consumed = c
		return txErr
	})
	if err != nil {
		return false, err
	}
	return consumed, nil
}

// ConsumeRebuildFlagTx checks restore.needs_rebuild inside tx, runs fn when set,
// and clears the marker inside the same transaction.
func (db *DB) ConsumeRebuildFlagTx(ctx context.Context, tx *sql.Tx, fn func(tx *sql.Tx) error) (bool, error) {
	if tx == nil {
		return false, errors.New("store: nil tx")
	}
	var val string
	err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", SettingNeedsRebuild).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && val != "1") {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", SettingNeedsRebuild, err)
	}
	if fn != nil {
		if err := fn(tx); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO settings(key, value) VALUES (?, '0') ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		SettingNeedsRebuild,
	); err != nil {
		return false, fmt.Errorf("clear %s: %w", SettingNeedsRebuild, err)
	}
	return true, nil
}

// Snapshot writes a transactionally consistent copy of the database to path
// using SQLite's VACUUM INTO.
func (db *DB) Snapshot(ctx context.Context, path string) error {
	if path == "" {
		return errors.New("store: snapshot path is required")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve snapshot path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return fmt.Errorf("create snapshot parent dir: %w", err)
	}
	conn := db.writer
	if conn == nil {
		conn = db.reader
	}
	if conn == nil {
		return errors.New("store: database is not open")
	}
	if _, err := conn.ExecContext(ctx, "VACUUM INTO ?", absPath); err != nil {
		return fmt.Errorf("vacuum into %s: %w", absPath, err)
	}
	return nil
}

// Reader pool idle limits. Every SQLite connection keeps a private page cache
// (2 MiB by default) for as long as it stays open, so a pool that parks one idle
// connection per CPU holds tens of MiB of warm pages on a 10,000-paper library.
// A few warm connections serve bursts; the rest close and give their cache back.
//
// The per-connection cache itself is cut to readerCacheKiB: browsing 10,000 papers
// re-reads index pages from the OS file cache in microseconds, while the default
// 2 MiB x one connection per CPU measured about 30 MiB of the app's idle memory.
const (
	readerMaxIdle     = 4
	readerMaxIdleTime = 30 * time.Second
	readerCacheKiB    = 512
)

func configureReaderPool(reader *sql.DB, maxRead int) {
	reader.SetMaxOpenConns(maxRead)
	reader.SetMaxIdleConns(min(maxRead, readerMaxIdle))
	reader.SetConnMaxIdleTime(readerMaxIdleTime)
}

func buildDSN(dbPath string, mode dsnMode) string {
	return buildDSNWithCache(dbPath, mode, readerCacheKiB)
}

func buildDSNWithCache(dbPath string, mode dsnMode, cacheKiB int) string {
	if cacheKiB <= 0 {
		cacheKiB = readerCacheKiB
	}
	slashPath := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	u := url.URL{
		Scheme: "file",
		Path:   slashPath,
	}

	var params []string
	switch mode {
	case dsnModeReadWrite:
		params = []string{
			"_pragma=busy_timeout(5000)",
			"_pragma=journal_mode(WAL)",
			"_pragma=foreign_keys(ON)",
			"_txlock=immediate",
		}
	case dsnModeReadOnlyQuery:
		params = []string{
			"_pragma=busy_timeout(5000)",
			"_pragma=journal_mode(WAL)",
			"_pragma=foreign_keys(ON)",
			"_pragma=query_only(ON)",
			"_pragma=cache_size(-" + strconv.Itoa(cacheKiB) + ")",
		}
	case dsnModeReadOnlyRaw:
		params = []string{
			"mode=ro",
			"_pragma=busy_timeout(5000)",
			"_pragma=cache_size(-" + strconv.Itoa(cacheKiB) + ")",
		}
	case dsnModeReadOnlyImmutable:
		params = []string{
			"mode=ro",
			"immutable=1",
			"_pragma=busy_timeout(5000)",
		}
	case dsnModeRestoreStaging:
		params = []string{
			"_pragma=busy_timeout(5000)",
			"_pragma=journal_mode(DELETE)",
			"_pragma=foreign_keys(ON)",
			"_pragma=synchronous(FULL)",
			"_txlock=immediate",
		}
	}
	u.RawQuery = strings.Join(params, "&")
	return u.String()
}

func resolveStoreFileNames(opts Options) (dbName, lockName string, err error) {
	dbName = dbFileName
	if opts.DBFileName != "" {
		if err := validatePlainFileName(opts.DBFileName); err != nil {
			return "", "", fmt.Errorf("store: invalid DBFileName %q: %w", opts.DBFileName, err)
		}
		dbName = opts.DBFileName
	}
	lockName = lockFileName
	if opts.LockFileName != "" {
		if err := validatePlainFileName(opts.LockFileName); err != nil {
			return "", "", fmt.Errorf("store: invalid LockFileName %q: %w", opts.LockFileName, err)
		}
		lockName = opts.LockFileName
	}
	return dbName, lockName, nil
}

func validatePlainFileName(name string) error {
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return errors.New("must be a plain filename without path separators")
	}
	return nil
}

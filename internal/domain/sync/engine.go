package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	syncSnapPrefix      = "pre-sync-"
	syncSnapTimeLayout  = "20060102T150405.000000000Z"
	metaKeySyncDeviceID = "sync_device_id"
)

// EngineOptions configures an Engine.
type EngineOptions struct {
	DB                 *store.DB
	LibraryDir         string
	DeviceName         string
	Secrets            SecretStore
	Enqueuer           PipelineEnqueuer
	OnChunksEvicted    func(chunkIDs []int64)
	VisibilityChecker  VisibilityChecker
	HTTPClient         *http.Client
	TransferHTTPClient *http.Client
	PrepareHTTPContext func(ctx context.Context) context.Context
	PrivacyCheck       func(ctx context.Context, remoteURL string) error
	// ResolveLibraryDir, when set, returns the currently active library root so
	// download commits and journal replays can re-verify under the library root
	// read lock that LibraryDir has not been retired by a concurrent move.
	ResolveLibraryDir func(ctx context.Context) (string, error)
	// RLockLibraryRoot, when set, overrides DB.RLockLibraryRoot for coordinating
	// sync file publication with library root moves.
	RLockLibraryRoot          func() func()
	Now                       func() time.Time
	TombstoneRetentionDays    int
	WebDAVGCGracePeriod       time.Duration
	WebDAVGCMinInterval       time.Duration
	WebDAVLockStaleTimeout    time.Duration
	WebDAVLockRefreshInterval time.Duration
	SkipStartupJournalReplay  bool

	// Backends maps a remote kind (KindGit, KindWebDAV) to its transport.
	// A kind without a Backend cannot be synced.
	Backends map[string]Backend
}

// Engine orchestrates remote synchronization, remote configuration, and
// conflict resolution (spec.md §19). Only one sync runs at a time per Engine.
type Engine struct {
	db                        *store.DB
	libraryDir                string
	deviceID                  string
	deviceName                string
	secrets                   SecretStore
	enqueuer                  PipelineEnqueuer
	onChunksEvicted           func(chunkIDs []int64)
	httpClient                *http.Client
	transferHTTPClient        *http.Client
	prepareHTTPContext        func(ctx context.Context) context.Context
	privacyCheck              func(ctx context.Context, remoteURL string) error
	resolveLibraryDir         func(ctx context.Context) (string, error)
	rlockLibraryRootFn        func() func()
	now                       func() time.Time
	tombstoneRetentionDays    int
	webdavGCGracePeriod       time.Duration
	webdavGCMinInterval       time.Duration
	webdavLockStaleTimeout    time.Duration
	webdavLockRefreshInterval time.Duration

	// Optional visibility checker hook (wired in visibility.go).
	visibilityChecker VisibilityChecker

	// backends maps a remote kind to its transport.
	backends map[string]Backend

	// Optional crash/fault-injection hooks for tests at Git, WebDAV, and download boundaries.
	onGitSyncPhase     func(phase string) error
	onWebDAVSyncPhase  func(phase string) error
	onDownloadPhase    func(phase string) error
	onLockRefreshEvent func(err error)

	syncMu               sync.Mutex
	deviceIDMu           sync.Mutex
	remoteOpMu           sync.Mutex
	remoteLocks          map[string]*sync.Mutex
	pendingEvictMu       sync.Mutex
	pendingEvictChunkIDs []int64
}

// DeviceID returns the persistent per-installation UUIDv7 device identifier
// stored in the library DB (used to key WebDAV locks and Retained sets, H1).
func (e *Engine) DeviceID() string {
	id, _ := e.ensureDeviceID(context.Background())
	return id
}

func (e *Engine) ensureDeviceID(ctx context.Context) (string, error) {
	e.deviceIDMu.Lock()
	defer e.deviceIDMu.Unlock()
	if e.deviceID != "" {
		return e.deviceID, nil
	}
	id, err := EnsureDeviceID(ctx, e.db)
	if err != nil {
		return "", err
	}
	e.deviceID = id
	return id, nil
}

func (e *Engine) hitDownloadPhase(phase string) error {
	if e.onDownloadPhase == nil {
		return nil
	}
	return e.onDownloadPhase(phase)
}

// EnsureDeviceID returns (or lazily creates and persists) the per-installation
// UUIDv7 device identifier stored in meta['sync_device_id'] (H1).
func EnsureDeviceID(ctx context.Context, db *store.DB) (string, error) {
	var existing string
	err := db.Reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeySyncDeviceID).Scan(&existing)
	if err == nil && strings.TrimSpace(existing) != "" {
		return strings.TrimSpace(existing), nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read %s: %w", metaKeySyncDeviceID, err)
	}
	gen, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("generate %s: %w", metaKeySyncDeviceID, err)
	}
	id := gen.String()
	if db.Writer() == nil {
		return id, nil
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO meta (key, value) VALUES (?, ?)
		`, metaKeySyncDeviceID, id)
		return err
	}); err != nil {
		return "", fmt.Errorf("persist %s: %w", metaKeySyncDeviceID, err)
	}
	var stored string
	if err := db.Reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeySyncDeviceID).Scan(&stored); err == nil && strings.TrimSpace(stored) != "" {
		return strings.TrimSpace(stored), nil
	}
	return id, nil
}

func (e *Engine) remoteLock(remoteID string) *sync.Mutex {
	e.remoteOpMu.Lock()
	defer e.remoteOpMu.Unlock()
	if e.remoteLocks == nil {
		e.remoteLocks = make(map[string]*sync.Mutex)
	}
	m, ok := e.remoteLocks[remoteID]
	if !ok {
		m = &sync.Mutex{}
		e.remoteLocks[remoteID] = m
	}
	return m
}

// stateDir is the machine-local sync state directory for remoteID.
func (e *Engine) stateDir(remoteID string) string {
	return filepath.Join(e.db.DataDir(), "sync", remoteID)
}

func (e *Engine) gcGracePeriod() time.Duration {
	if e.webdavGCGracePeriod > 0 {
		return e.webdavGCGracePeriod
	}
	return WebDAVGCGracePeriod
}

func (e *Engine) gcMinInterval() time.Duration {
	if e.webdavGCMinInterval > 0 {
		return e.webdavGCMinInterval
	}
	return WebDAVGCMinInterval
}

func (e *Engine) lockStaleTimeout() time.Duration {
	if e.webdavLockStaleTimeout > 0 {
		return e.webdavLockStaleTimeout
	}
	return WebDAVLockStaleTimeout
}

func (e *Engine) lockRefreshInterval() time.Duration {
	if e.webdavLockRefreshInterval > 0 {
		return e.webdavLockRefreshInterval
	}
	return WebDAVLockRefreshInterval
}

func (e *Engine) hitGitSyncPhase(phase string) error {
	if e.onGitSyncPhase == nil {
		return nil
	}
	return e.onGitSyncPhase(phase)
}

func (e *Engine) hitWebDAVSyncPhase(phase string) error {
	if e.onWebDAVSyncPhase == nil {
		return nil
	}
	return e.onWebDAVSyncPhase(phase)
}

// NewEngine constructs a sync Engine.
func NewEngine(opts EngineOptions) (*Engine, error) {
	if opts.DB == nil {
		return nil, errors.New("sync: DB is required")
	}
	if opts.LibraryDir == "" {
		return nil, errors.New("sync: LibraryDir is required")
	}
	absLib, err := filepath.Abs(opts.LibraryDir)
	if err != nil {
		return nil, fmt.Errorf("resolve LibraryDir: %w", err)
	}
	dev := opts.DeviceName
	if dev == "" {
		if host, err := os.Hostname(); err == nil && host != "" {
			dev = host
		} else {
			dev = "armari-device"
		}
	}
	vis := opts.VisibilityChecker
	if vis == nil {
		vis = defaultVisibilityChecker()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	retentionDays := opts.TombstoneRetentionDays
	if retentionDays <= 0 {
		retentionDays = DefaultTombstoneRetentionDays
	}
	gcGrace := opts.WebDAVGCGracePeriod
	if gcGrace <= 0 {
		gcGrace = WebDAVGCGracePeriod
	}
	wrapPrivacyRedirect := func(c *http.Client) *http.Client {
		cloned := *c
		prevCheck := cloned.CheckRedirect
		privacyFn := opts.PrivacyCheck
		cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("sync: stopped after 10 redirects")
			}
			if req == nil || req.URL == nil {
				return errors.New("sync: redirect missing target URL")
			}
			if err := privacyFn(req.Context(), req.URL.String()); err != nil {
				return err
			}
			if len(via) > 0 && via[0].URL != nil &&
				(!strings.EqualFold(via[0].URL.Scheme, req.URL.Scheme) || !strings.EqualFold(via[0].URL.Host, req.URL.Host)) {
				req.Header.Del("Authorization")
			}
			if prevCheck != nil {
				return prevCheck(req, via)
			}
			return nil
		}
		return &cloned
	}
	httpClient := opts.HTTPClient
	if opts.PrivacyCheck != nil {
		base := httpClient
		if base == nil {
			base = &http.Client{Timeout: 30 * time.Second}
		}
		httpClient = wrapPrivacyRedirect(base)
	}
	transferHTTPClient := opts.TransferHTTPClient
	if transferHTTPClient == nil {
		if opts.HTTPClient != nil {
			cloned := *opts.HTTPClient
			cloned.Timeout = 0
			if cloned.Transport == nil {
				cloned.Transport = NewTransferTransport(nil)
			} else if _, ok := cloned.Transport.(*http.Transport); ok {
				cloned.Transport = NewTransferTransport(cloned.Transport)
			}
			transferHTTPClient = &cloned
		} else {
			transferHTTPClient = &http.Client{Transport: NewTransferTransport(nil)}
		}
	}
	if opts.PrivacyCheck != nil {
		transferHTTPClient = wrapPrivacyRedirect(transferHTTPClient)
	}
	// Read any already-persisted device ID via Reader() (never opening a write
	// tx in NewEngine so lazy SyncEngine() construction inside an outer write tx
	// such as AddRemoteTx never deadlocks on SQLite's single writer connection).
	var deviceID string
	if err := opts.DB.Reader().QueryRowContext(context.Background(), `SELECT value FROM meta WHERE key = ?`, metaKeySyncDeviceID).Scan(&deviceID); err == nil {
		deviceID = strings.TrimSpace(deviceID)
	}
	// H3: Replay any pending sync_materialization_journal rows on Engine startup
	// (no-op Reader() check when 0 rows are pending). Callers that already ran
	// startup replay (e.g. wire.Open) set SkipStartupJournalReplay so
	// lazy Engine creation inside an outer write tx never deadlocks SQLite.
	if opts.DB.Writer() != nil && !opts.SkipStartupJournalReplay {
		if err := ReplayAllMaterializationJournals(context.Background(), opts.DB, absLib); err != nil {
			return nil, fmt.Errorf("replay pending sync materialization journals: %w", err)
		}
	}
	backends := make(map[string]Backend, len(opts.Backends))
	for k, b := range opts.Backends {
		backends[k] = b
	}
	return &Engine{
		db:                        opts.DB,
		libraryDir:                absLib,
		deviceID:                  deviceID,
		deviceName:                dev,
		secrets:                   opts.Secrets,
		enqueuer:                  opts.Enqueuer,
		onChunksEvicted:           opts.OnChunksEvicted,
		httpClient:                httpClient,
		transferHTTPClient:        transferHTTPClient,
		prepareHTTPContext:        opts.PrepareHTTPContext,
		privacyCheck:              opts.PrivacyCheck,
		resolveLibraryDir:         opts.ResolveLibraryDir,
		rlockLibraryRootFn:        opts.RLockLibraryRoot,
		now:                       nowFn,
		tombstoneRetentionDays:    retentionDays,
		webdavGCGracePeriod:       gcGrace,
		webdavGCMinInterval:       opts.WebDAVGCMinInterval,
		webdavLockStaleTimeout:    opts.WebDAVLockStaleTimeout,
		webdavLockRefreshInterval: opts.WebDAVLockRefreshInterval,
		visibilityChecker:         vis,
		backends:                  backends,
		remoteLocks:               make(map[string]*sync.Mutex),
	}, nil
}

func (e *Engine) nowMS() int64 {
	if e != nil && e.now != nil {
		return e.now().UTC().UnixMilli()
	}
	return time.Now().UTC().UnixMilli()
}

// AddRemote registers a new sync remote and optionally stores its access token
// in the SecretStore (never in SQLite).
func (e *Engine) AddRemote(ctx context.Context, r Remote, token string) (Remote, error) {
	token = strings.TrimSpace(token)
	if token != "" && e.secrets == nil {
		return Remote{}, fmt.Errorf("%w: secret store is required to store a remote token", ErrSecretUnavailable)
	}
	var created Remote
	if err := e.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		created, err = e.AddRemoteTx(ctx, tx, r)
		return err
	}); err != nil {
		return Remote{}, err
	}

	if token != "" {
		if err := e.SetRemoteToken(created.ID, token); err != nil {
			// Roll back DB row so no half-created remote remains without its token.
			_ = e.db.WithTx(ctx, func(tx *sql.Tx) error {
				_, dErr := tx.ExecContext(ctx, `DELETE FROM remotes WHERE id = ?`, created.ID)
				return dErr
			})
			return Remote{}, err
		}
	}
	return created, nil
}

// AddRemoteTx validates and inserts a new sync remote inside caller-provided tx
// (enabling same-transaction atomic idempotency receipts).
func (e *Engine) AddRemoteTx(ctx context.Context, tx *sql.Tx, r Remote) (Remote, error) {
	if r.ID == "" {
		u, err := uuid.NewV7()
		if err != nil {
			return Remote{}, fmt.Errorf("generate remote id: %w", err)
		}
		r.ID = u.String()
	}
	if r.Kind != KindGit && r.Kind != KindWebDAV {
		return Remote{}, fmt.Errorf("%w: unsupported remote kind %q", ErrInvalidInput, r.Kind)
	}
	cleanURL, err := ValidateRemoteURLForKind(r.Kind, r.URL)
	if err != nil {
		return Remote{}, err
	}
	r.URL = cleanURL
	if r.Branch == "" {
		r.Branch = DefaultBranch
	}
	if r.Kind == KindGit {
		if err := ValidateGitBranchName(r.Branch); err != nil {
			return Remote{}, err
		}
	}
	if err := ValidateAutoSyncInterval(r.Options.AutoSyncIntervalMinutes); err != nil {
		return Remote{}, err
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = e.nowMS()
	}
	r.Revision = 1
	optsBytes, err := json.Marshal(r.Options)
	if err != nil {
		return Remote{}, fmt.Errorf("marshal remote options: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO remotes (id, kind, url, branch, options, enabled, revision, last_sync_at, last_sync_rev, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, r.ID, r.Kind, r.URL, r.Branch, string(optsBytes), BoolToInt(r.Enabled), r.Revision, nullableInt64(r.LastSyncAt), NullIfEmpty(r.LastSyncRev), r.CreatedAt); err != nil {
		return Remote{}, fmt.Errorf("insert remote: %w", err)
	}
	return r, nil
}

// SetRemoteToken stores a non-empty access token for remoteID in SecretStore.
func (e *Engine) SetRemoteToken(remoteID, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("%w: token cannot be empty", ErrInvalidInput)
	}
	if e.secrets == nil {
		return ErrSecretUnavailable
	}
	return classifySecretErr("store remote token", e.secrets.Set(secretKey(remoteID), token))
}

// ClearRemoteToken removes any stored access token for remoteID from SecretStore.
func (e *Engine) ClearRemoteToken(remoteID string) error {
	if e.secrets == nil {
		return ErrSecretUnavailable
	}
	if err := e.secrets.Delete(secretKey(remoteID)); err != nil && !isSecretAbsentErr(err) {
		return classifySecretErr("delete remote token", err)
	}
	return nil
}

// DeleteRemoteSecret performs best-effort secret cleanup after a remote is deleted.
func (e *Engine) DeleteRemoteSecret(remoteID string) {
	if e.secrets != nil {
		_ = e.secrets.Delete(secretKey(remoteID))
	}
}

// GetRemote fetches a remote configuration by ID.
func (e *Engine) GetRemote(ctx context.Context, id string) (Remote, error) {
	return getRemoteFrom(ctx, e.db.Reader(), id)
}

func getRemoteFrom(ctx context.Context, q SQLQuerier, id string) (Remote, error) {
	row := q.QueryRowContext(ctx, `
		SELECT id, kind, url, branch, options, enabled, revision, last_sync_at, COALESCE(last_sync_rev, ''), created_at
		FROM remotes WHERE id = ?
	`, id)
	r, err := scanRemote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Remote{}, ErrRemoteNotFound
	}
	return r, err
}

// ListRemotes returns all configured remotes ordered by creation time.
func (e *Engine) ListRemotes(ctx context.Context) ([]Remote, error) {
	rows, err := e.db.Reader().QueryContext(ctx, `
		SELECT id, kind, url, branch, options, enabled, revision, last_sync_at, COALESCE(last_sync_rev, ''), created_at
		FROM remotes ORDER BY created_at, id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Remote
	for rows.Next() {
		r, err := scanRemote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ConflictListOptions constrains paginated conflict listing.
type ConflictListOptions struct {
	RemoteID        string
	IncludeResolved bool
	AfterID         int64
	Limit           int
}

// DefaultConflictPageLimit and MaxConflictPageLimit bound conflict list pages.
const (
	DefaultConflictPageLimit = 50
	MaxConflictPageLimit     = 200
)

// CountUnresolvedConflicts returns the exact number of unresolved conflicts
// via an indexed SELECT COUNT(*) query.
func (e *Engine) CountUnresolvedConflicts(ctx context.Context, remoteID string) (int, error) {
	q := `SELECT COUNT(*) FROM sync_conflicts WHERE resolved_at IS NULL`
	var args []any
	if strings.TrimSpace(remoteID) != "" {
		q += ` AND remote_id = ?`
		args = append(args, strings.TrimSpace(remoteID))
	}
	var count int
	if err := e.db.Reader().QueryRowContext(ctx, q, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// ListConflictsPage returns one keyset-paginated slice of conflicts ordered by
// ascending ID, along with the next keyset cursor ID and whether more rows exist.
func (e *Engine) ListConflictsPage(ctx context.Context, opts ConflictListOptions) ([]SyncConflict, int64, bool, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultConflictPageLimit
	}
	if limit > MaxConflictPageLimit {
		limit = MaxConflictPageLimit
	}
	q := `
		SELECT sc.id, sc.remote_id, sc.entity, sc.entity_id, COALESCE(p.title, ''),
		       sc.field, COALESCE(sc.kept, ''), COALESCE(sc.discarded, ''),
		       sc.discarded_from, sc.created_at, sc.resolved_at
		FROM sync_conflicts sc
		LEFT JOIN papers p ON sc.entity = 'paper' AND p.id = sc.entity_id
		WHERE 1=1`
	var args []any
	if rid := strings.TrimSpace(opts.RemoteID); rid != "" {
		q += ` AND sc.remote_id = ?`
		args = append(args, rid)
	}
	if !opts.IncludeResolved {
		q += ` AND sc.resolved_at IS NULL`
	}
	if opts.AfterID > 0 {
		q += ` AND sc.id > ?`
		args = append(args, opts.AfterID)
	}
	q += ` ORDER BY sc.id ASC LIMIT ?`
	args = append(args, limit+1)
	rows, err := e.db.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	out := make([]SyncConflict, 0, limit)
	hasMore := false
	for rows.Next() {
		var c SyncConflict
		var resolved sql.NullInt64
		if err := rows.Scan(&c.ID, &c.RemoteID, &c.Entity, &c.EntityID, &c.EntityTitle, &c.Field, &c.Kept, &c.Discarded, &c.DiscardedFrom, &c.CreatedAt, &resolved); err != nil {
			return nil, 0, false, err
		}
		if resolved.Valid {
			v := resolved.Int64
			c.ResolvedAt = &v
		}
		if len(out) == limit {
			hasMore = true
			break
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	var nextAfterID int64
	if hasMore && len(out) > 0 {
		nextAfterID = out[len(out)-1].ID
	}
	return out, nextAfterID, hasMore, nil
}

// ListConflicts returns unresolved (or all if includeResolved is true) sync conflicts
// for remoteID, joining paper titles in a single query (#16).
func (e *Engine) ListConflicts(ctx context.Context, remoteID string, includeResolved bool) ([]SyncConflict, error) {
	q := `
		SELECT sc.id, sc.remote_id, sc.entity, sc.entity_id, COALESCE(p.title, ''),
		       sc.field, COALESCE(sc.kept, ''), COALESCE(sc.discarded, ''),
		       sc.discarded_from, sc.created_at, sc.resolved_at
		FROM sync_conflicts sc
		LEFT JOIN papers p ON sc.entity = 'paper' AND p.id = sc.entity_id
		WHERE sc.remote_id = ?`
	if !includeResolved {
		q += ` AND sc.resolved_at IS NULL`
	}
	q += ` ORDER BY sc.id`
	rows, err := e.db.Reader().QueryContext(ctx, q, remoteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncConflict
	for rows.Next() {
		var c SyncConflict
		var resolved sql.NullInt64
		if err := rows.Scan(&c.ID, &c.RemoteID, &c.Entity, &c.EntityID, &c.EntityTitle, &c.Field, &c.Kept, &c.Discarded, &c.DiscardedFrom, &c.CreatedAt, &resolved); err != nil {
			return nil, err
		}
		if resolved.Valid {
			v := resolved.Int64
			c.ResolvedAt = &v
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Sync runs one complete export -> fetch -> 3-way merge -> import -> push cycle
// for remoteID. Only one Sync can run at a time on an Engine.
func (e *Engine) Sync(ctx context.Context, remoteID string) (*SyncResult, error) {
	if !e.syncMu.TryLock() {
		return nil, ErrSyncInProgress
	}
	defer e.syncMu.Unlock()

	rMu := e.remoteLock(remoteID)
	rMu.Lock()
	defer rMu.Unlock()

	remote, err := e.GetRemote(ctx, remoteID)
	if err != nil {
		return nil, err
	}
	if !remote.Enabled {
		return nil, ErrRemoteDisabled
	}
	if e.privacyCheck != nil {
		if err := e.privacyCheck(ctx, remote.URL); err != nil {
			return nil, err
		}
	}

	if err := e.createPreSyncSnapshot(ctx); err != nil {
		return nil, fmt.Errorf("pre-sync snapshot: %w", err)
	}

	creds, err := e.loadCredentials(remote)
	if err != nil {
		return nil, err
	}

	be, err := e.backend(remote.Kind)
	if err != nil {
		return nil, err
	}
	return be.Sync(ctx, e.host(), remote, creds)
}

func (e *Engine) createPreSyncSnapshot(ctx context.Context) error {
	backupsDir := filepath.Join(e.db.DataDir(), "backups")
	if err := os.MkdirAll(backupsDir, 0o755); err != nil {
		return err
	}
	ts := time.Now().UTC().Format(syncSnapTimeLayout)
	snapPath := filepath.Join(backupsDir, syncSnapPrefix+ts+".db")
	if err := e.db.Snapshot(ctx, snapPath); err != nil {
		return err
	}
	return pruneSyncSnapshots(backupsDir, MaxSyncSnapshots)
}

func pruneSyncSnapshots(backupsDir string, keep int) error {
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		return err
	}
	var snaps []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), syncSnapPrefix) && strings.HasSuffix(entry.Name(), ".db") {
			snaps = append(snaps, entry.Name())
		}
	}
	if len(snaps) <= keep {
		return nil
	}
	sort.Strings(snaps)
	for _, old := range snaps[:len(snaps)-keep] {
		_ = os.Remove(filepath.Join(backupsDir, old))
	}
	return nil
}

func classifySecretErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, secret.ErrLocked) {
		return fmt.Errorf("%w: %s: %v", ErrSecretLocked, op, err)
	}
	if errors.Is(err, secret.ErrUnavailable) {
		return fmt.Errorf("%w: %s: %v", ErrSecretUnavailable, op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func isSecretAbsentErr(err error) bool {
	return errors.Is(err, secret.ErrNotFound) || os.IsNotExist(err)
}

func (e *Engine) loadCredentials(remote Remote) (Credentials, error) {
	creds := Credentials{Username: remote.Options.Username}
	if e.secrets == nil {
		return creds, nil
	}
	tok, err := e.secrets.Get(secretKey(remote.ID))
	if err != nil {
		if isSecretAbsentErr(err) {
			return creds, nil
		}
		return Credentials{}, classifySecretErr("read remote token", err)
	}
	creds.Token = tok
	return creds, nil
}

func secretKey(remoteID string) string {
	return "sync:remote:" + remoteID + ":token"
}

// IsLocalFileURL reports whether u is a file:// URL.
func IsLocalFileURL(u string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(u)), "file://")
}

func scanRemote(scanner interface{ Scan(...any) error }) (Remote, error) {
	var r Remote
	var optsRaw string
	var enabled int
	var lastSyncAt sql.NullInt64
	if err := scanner.Scan(&r.ID, &r.Kind, &r.URL, &r.Branch, &optsRaw, &enabled, &r.Revision, &lastSyncAt, &r.LastSyncRev, &r.CreatedAt); err != nil {
		return Remote{}, err
	}
	r.Enabled = enabled != 0
	if lastSyncAt.Valid {
		v := lastSyncAt.Int64
		r.LastSyncAt = &v
	}
	if optsRaw != "" && optsRaw != "{}" {
		if err := json.Unmarshal([]byte(optsRaw), &r.Options); err != nil {
			return Remote{}, fmt.Errorf("parse remote options: %w", err)
		}
	}
	return r, nil
}

func nullableInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

// UpdateRemote updates mutable configuration fields on remoteID in SQLite.
func (e *Engine) UpdateRemote(ctx context.Context, remoteID string, patch RemoteUpdatePatch) (Remote, error) {
	var updated Remote
	if err := e.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		updated, err = e.UpdateRemoteTx(ctx, tx, remoteID, patch, nil)
		return err
	}); err != nil {
		return Remote{}, err
	}
	return updated, nil
}

// UpdateRemoteTx updates mutable configuration fields on remoteID inside tx,
// optionally enforcing optimistic concurrency via expectedRevision (M-I-17).
func (e *Engine) UpdateRemoteTx(ctx context.Context, tx *sql.Tx, remoteID string, patch RemoteUpdatePatch, expectedRevision *int64) (Remote, error) {
	r, err := getRemoteFrom(ctx, tx, remoteID)
	if err != nil {
		return Remote{}, err
	}
	if expectedRevision != nil && *expectedRevision != r.Revision {
		return Remote{}, &RevisionMismatchError{Expected: *expectedRevision, Actual: r.Revision}
	}
	branchChanged := false
	if patch.Branch != nil {
		b := strings.TrimSpace(*patch.Branch)
		if b == "" {
			return Remote{}, fmt.Errorf("%w: git branch cannot be empty", ErrInvalidInput)
		}
		if r.Kind == KindGit {
			if err := ValidateGitBranchName(b); err != nil {
				return Remote{}, err
			}
		}
		if b != r.Branch && r.Kind == KindGit {
			// A different branch has unrelated history: the recorded merge base
			// and imported revision belong to the old branch and must not be
			// used as a 3-way base (that would delete papers added elsewhere).
			branchChanged = true
			r.LastSyncRev = ""
		}
		r.Branch = b
	}
	if patch.Enabled != nil {
		r.Enabled = *patch.Enabled
	}
	if patch.OnDemandPDF != nil {
		r.Options.OnDemandPDF = *patch.OnDemandPDF
	}
	if patch.IncludePrivate != nil {
		r.Options.IncludePrivate = *patch.IncludePrivate
	}
	if patch.ConvertLinkedToManaged != nil {
		r.Options.ConvertLinkedToManaged = *patch.ConvertLinkedToManaged
	}
	if patch.AllowPublicMetadataOnly != nil {
		r.Options.AllowPublicMetadataOnly = *patch.AllowPublicMetadataOnly
	}
	if patch.ConfirmedNotPublic != nil {
		r.Options.ConfirmedNotPublic = *patch.ConfirmedNotPublic
	}
	if patch.AutoSyncIntervalMinutes != nil {
		if err := ValidateAutoSyncInterval(*patch.AutoSyncIntervalMinutes); err != nil {
			return Remote{}, err
		}
		r.Options.AutoSyncIntervalMinutes = *patch.AutoSyncIntervalMinutes
	}
	if patch.Username != nil {
		r.Options.Username = strings.TrimSpace(*patch.Username)
	}
	if patch.CommitterName != nil {
		r.Options.CommitterName = strings.TrimSpace(*patch.CommitterName)
	}
	if patch.CommitterEmail != nil {
		r.Options.CommitterEmail = strings.TrimSpace(*patch.CommitterEmail)
	}
	optsBytes, err := json.Marshal(r.Options)
	if err != nil {
		return Remote{}, fmt.Errorf("marshal remote options: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE remotes SET branch = ?, enabled = ?, options = ? WHERE id = ?
	`, r.Branch, BoolToInt(r.Enabled), string(optsBytes), r.ID); err != nil {
		return Remote{}, fmt.Errorf("update remote: %w", err)
	}
	if branchChanged {
		if _, err := tx.ExecContext(ctx, `UPDATE remotes SET last_sync_rev = NULL WHERE id = ?`, r.ID); err != nil {
			return Remote{}, fmt.Errorf("clear last_sync_rev: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, MetaKeyGitImportedRev(r.ID)); err != nil {
			return Remote{}, fmt.Errorf("clear imported git revision: %w", err)
		}
	}
	r.Revision++
	return r, nil
}

// LockRemote acquires remoteID's operation lock (the same lock Sync and
// DownloadAttachment hold) and returns the unlock function. Callers that
// mutate or delete a remote take it outside any SQLite transaction.
func (e *Engine) LockRemote(remoteID string) (unlock func()) {
	m := e.remoteLock(remoteID)
	m.Lock()
	return m.Unlock
}

func (e *Engine) queueEvictChunks(ids []int64) {
	if e == nil || len(ids) == 0 {
		return
	}
	e.pendingEvictMu.Lock()
	e.pendingEvictChunkIDs = append(e.pendingEvictChunkIDs, ids...)
	e.pendingEvictMu.Unlock()
}

func (e *Engine) flushEvictChunks() {
	if e == nil || e.onChunksEvicted == nil {
		return
	}
	e.pendingEvictMu.Lock()
	raw := e.pendingEvictChunkIDs
	e.pendingEvictChunkIDs = nil
	e.pendingEvictMu.Unlock()
	if len(raw) == 0 {
		return
	}
	candidates := dedupeInt64s(raw)
	if e.db == nil || e.db.Reader() == nil {
		e.onChunksEvicted(candidates)
		return
	}
	// Only evict paper seqs that are genuinely absent from papers (guards against
	// a rolled-back ResolveConflictTx leaving stale IDs in the pending queue).
	evict := make([]int64, 0, len(candidates))
	for _, id := range candidates {
		var exists int
		err := e.db.Reader().QueryRowContext(context.Background(), `SELECT 1 FROM papers WHERE seq = ?`, id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			evict = append(evict, id)
		}
	}
	if len(evict) > 0 {
		e.onChunksEvicted(evict)
	}
}

func (e *Engine) rlockLibraryRoot() func() {
	if e != nil && e.rlockLibraryRootFn != nil {
		return e.rlockLibraryRootFn()
	}
	if e != nil && e.db != nil {
		return e.db.RLockLibraryRoot()
	}
	return func() {}
}

func (e *Engine) verifyActiveLibraryRoot(ctx context.Context) error {
	if e == nil || e.resolveLibraryDir == nil {
		return nil
	}
	cur, err := e.resolveLibraryDir(ctx)
	if err != nil {
		return fmt.Errorf("resolve active library root: %w", err)
	}
	absCur, err := filepath.Abs(strings.TrimSpace(cur))
	if err != nil {
		return fmt.Errorf("resolve active library root %q: %w", cur, err)
	}
	same, err := store.SameDirectory(absCur, e.libraryDir)
	if err != nil {
		if errors.Is(err, store.ErrDirectoryIdentityUnknown) {
			if filepath.Clean(absCur) == filepath.Clean(e.libraryDir) {
				return nil
			}
			return fmt.Errorf("%w: active root %q differs from captured %q", ErrLibraryRootChanged, absCur, e.libraryDir)
		}
		return fmt.Errorf("compare active library root: %w", err)
	}
	if !same {
		return fmt.Errorf("%w: active root %q differs from captured %q", ErrLibraryRootChanged, absCur, e.libraryDir)
	}
	return nil
}

func (e *Engine) replayJournalWithRootLock(ctx context.Context, remoteID string) error {
	unlockRoot := e.rlockLibraryRoot()
	defer unlockRoot()
	if err := e.verifyActiveLibraryRoot(ctx); err != nil {
		return err
	}
	return ReplayMaterializationJournal(ctx, e.db, remoteID, e.libraryDir)
}

// ReplayRemoteJournal idempotently replays remoteID's pending
// sync_materialization_journal row. The caller must hold LockRemote(remoteID).
func (e *Engine) ReplayRemoteJournal(ctx context.Context, remoteID string) error {
	return e.replayJournalWithRootLock(ctx, remoteID)
}

// DeleteRemote replays any pending materialization journal for remoteID (and
// refuses deletion if replay fails), deletes remoteID from SQLite, and removes
// any stored secret token from the SecretStore (G7).
func (e *Engine) DeleteRemote(ctx context.Context, remoteID string) error {
	rMu := e.remoteLock(remoteID)
	rMu.Lock()
	defer rMu.Unlock()

	if err := e.replayJournalWithRootLock(ctx, remoteID); err != nil {
		return fmt.Errorf("replay pending materialization journal before delete: %w", err)
	}
	if err := e.db.WithTx(ctx, func(tx *sql.Tx) error {
		return e.DeleteRemoteTx(ctx, tx, remoteID)
	}); err != nil {
		return err
	}
	e.DeleteRemoteSecret(remoteID)
	e.RemoveRemoteState(remoteID)
	return nil
}

// RemoveRemoteState deletes the machine-local git repository, LFS cache and
// staging files kept for a deleted remote. The caller must hold
// LockRemote(remoteID). A leftover directory only wastes disk space, so failures
// are logged instead of failing an already committed delete.
func (e *Engine) RemoveRemoteState(remoteID string) {
	if err := ValidateSyncID(remoteID); err != nil {
		return
	}
	if err := os.RemoveAll(e.stateDir(remoteID)); err != nil {
		slog.Warn("sync: remove state of deleted remote", "remote", remoteID, "err", err)
	}
}

// DeleteRemoteTx deletes remoteID inside caller-provided tx, refusing while a
// pending sync_materialization_journal row exists for remoteID (G7).
func (e *Engine) DeleteRemoteTx(ctx context.Context, tx *sql.Tx, remoteID string) error {
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_materialization_journal WHERE remote_id = ?)`, remoteID).Scan(&pending); err != nil {
		return fmt.Errorf("check pending materialization journal: %w", err)
	}
	if pending != 0 {
		return ErrPendingMaterializationJournal
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM remotes WHERE id = ?`, remoteID)
	if err != nil {
		return fmt.Errorf("delete remote: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrRemoteNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, MetaKeyGitImportedRev(remoteID)); err != nil {
		return fmt.Errorf("delete imported git revision: %w", err)
	}
	return nil
}

// RemoteTokenStatus probes the secret store status for remoteID without
// collapsing locked or unavailable backends into absent (docs/code-standards.md).
func (e *Engine) RemoteTokenStatus(remoteID string) (string, error) {
	if e.secrets == nil {
		return TokenStatusUnavailable, nil
	}
	tok, err := e.secrets.Get(secretKey(remoteID))
	if err != nil {
		if isSecretAbsentErr(err) {
			return TokenStatusAbsent, nil
		}
		if errors.Is(err, secret.ErrLocked) {
			return TokenStatusLocked, ErrSecretLocked
		}
		if errors.Is(err, secret.ErrUnavailable) {
			return TokenStatusUnavailable, ErrSecretUnavailable
		}
		return TokenStatusUnavailable, err
	}
	if strings.TrimSpace(tok) == "" {
		return TokenStatusAbsent, nil
	}
	return TokenStatusConfigured, nil
}

// CheckRemoteVisibility queries the hosting service visibility for remoteID (or
// rawURL when remoteID is empty), enforcing URL validation and privacy policy checks.
func (e *Engine) CheckRemoteVisibility(ctx context.Context, remoteID, rawURL, tokenOverride string) (Visibility, error) {
	var targetURL string
	token := strings.TrimSpace(tokenOverride)
	if remoteID != "" {
		r, err := e.GetRemote(ctx, remoteID)
		if err != nil {
			return VisibilityUnknown, err
		}
		if r.Kind == KindWebDAV {
			return VisibilityPrivate, nil
		}
		targetURL = r.URL
		if token == "" {
			creds, err := e.loadCredentials(r)
			if err != nil {
				return VisibilityUnknown, err
			}
			token = creds.Token
		}
	} else {
		var err error
		targetURL, err = ValidateRemoteURL(rawURL)
		if err != nil {
			return VisibilityUnknown, err
		}
	}
	if e.privacyCheck != nil {
		if err := e.privacyCheck(ctx, targetURL); err != nil {
			return VisibilityUnknown, err
		}
	}
	if e.visibilityChecker == nil {
		return VisibilityUnknown, nil
	}
	visCtx := ctx
	if e.prepareHTTPContext != nil {
		visCtx = e.prepareHTTPContext(visCtx)
	}
	return e.visibilityChecker.Check(visCtx, targetURL, token)
}

// StorageStats computes the synced library footprint purely from indexed SQLite
// rows (no filesystem WalkDir on hot read paths, #15) against hosting guidelines.
func (e *Engine) StorageStats(ctx context.Context) (StorageStats, error) {
	var paperCount, noteCount, attCount, annPapers, editPapers int
	var usedBytes int64
	if err := e.db.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM papers WHERE deleted_at IS NULL AND private = 0
	`).Scan(&paperCount); err != nil {
		return StorageStats{}, err
	}
	if err := e.db.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM notes n
		JOIN papers p ON p.id = n.paper_id
		WHERE p.deleted_at IS NULL AND p.private = 0
	`).Scan(&noteCount); err != nil {
		return StorageStats{}, err
	}
	if err := e.db.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(a.size), 0)
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE p.deleted_at IS NULL AND p.private = 0 AND a.link_mode = 'managed'
	`).Scan(&attCount, &usedBytes); err != nil {
		return StorageStats{}, err
	}
	if err := e.db.Reader().QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT a.paper_id)
		FROM annotations an
		JOIN attachments a ON a.id = an.attachment_id
		JOIN papers p ON p.id = a.paper_id
		WHERE p.deleted_at IS NULL AND p.private = 0
	`).Scan(&annPapers); err != nil {
		return StorageStats{}, err
	}
	if err := e.db.Reader().QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT ee.paper_id)
		FROM extraction_edits ee
		JOIN papers p ON p.id = ee.paper_id
		WHERE p.deleted_at IS NULL AND p.private = 0
	`).Scan(&editPapers); err != nil {
		return StorageStats{}, err
	}

	// Root metadata files (.gitattributes, .gitignore, armari.json, collections.json,
	// tags.json, smart-filters.json, extraction-schemas.json) + per-paper files.
	fileCount := 7 + paperCount + noteCount + attCount + annPapers + editPapers
	return StorageStats{
		PaperCount:          paperCount,
		FileCount:           fileCount,
		UsedBytes:           usedBytes,
		NearFileLimit:       fileCount >= NearFileLimitThreshold,
		RecommendedMaxFiles: RecommendedMaxFiles,
		HFQuotaBytes:        HuggingFaceFreeQuotaBytes,
	}, nil
}

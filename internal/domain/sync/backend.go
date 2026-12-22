package sync

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/signalridge/armari/internal/platform/store"
)

// Backend is what a remote transport (git+LFS, WebDAV, ...) provides to the
// Engine. The Engine owns remote configuration, credentials, locking per
// remote, the pre-sync snapshot, privacy gating, and error identity; a Backend
// owns the wire protocol and the order of fetch, merge, import, and push steps
// for its remote kind. Backends are registered per remote kind through
// EngineOptions.Backends and reach engine services through a Host.
type Backend interface {
	// Sync runs one complete export, fetch, merge, import, and publish cycle
	// against remote. The Engine has already serialized the call, checked the
	// privacy gate, taken the pre-sync snapshot, and loaded creds.
	Sync(ctx context.Context, h *Host, remote Remote, creds Credentials) (*SyncResult, error)

	// FetchAttachment downloads the managed attachment stored at relPath on
	// remote into dst and returns once dst holds the plain file bytes. The
	// Engine verifies size and SHA-256 afterwards; expectedSHA is passed so
	// content-addressed transports can address the object directly.
	FetchAttachment(ctx context.Context, h *Host, remote Remote, creds Credentials, relPath, expectedSHA, dst string) error
}

// backend returns the Backend registered for kind.
func (e *Engine) backend(kind string) (Backend, error) {
	b, ok := e.backends[kind]
	if !ok || b == nil {
		return nil, fmt.Errorf("%w: unsupported remote kind %q", ErrInvalidInput, kind)
	}
	return b, nil
}

// Host is the engine surface a Backend may use: the library database and
// directories, deployment configuration, clock, and fault hooks. It is a thin
// view over an Engine and always reflects its live state.
type Host struct {
	e *Engine
}

func (e *Engine) host() *Host { return &Host{e: e} }

// ReplayJournal replays remoteID's pending materialization journal while
// holding the library root read lock and verifying the active library root.
func (h *Host) ReplayJournal(ctx context.Context, remoteID string) error {
	return h.e.replayJournalWithRootLock(ctx, remoteID)
}

// ReplayJournals replays ownRemoteID's pending materialization journal (the
// caller holds that remote's lock) and then every other remote's journal under
// that remote's own lock, so one remote's sync can see files another remote
// imported without racing its replay. A remote whose lock is busy is skipped:
// its holder replays its own journal and no lock is ever waited on while
// holding another (no lock-order deadlock).
func (h *Host) ReplayJournals(ctx context.Context, ownRemoteID string) error {
	if err := h.e.replayJournalWithRootLock(ctx, ownRemoteID); err != nil {
		return err
	}
	ids, err := pendingJournalRemoteIDs(ctx, h.e.db)
	if err != nil {
		return err
	}
	for _, rid := range ids {
		if rid == ownRemoteID {
			continue
		}
		m := h.e.remoteLock(rid)
		if !m.TryLock() {
			continue
		}
		err := h.e.replayJournalWithRootLock(ctx, rid)
		m.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// DB returns the library database.
func (h *Host) DB() *store.DB { return h.e.db }

// LibraryDir returns the absolute library directory.
func (h *Host) LibraryDir() string { return h.e.libraryDir }

// DeviceName returns the human-readable device name used in commit identities.
func (h *Host) DeviceName() string { return h.e.deviceName }

// Enqueuer returns the pipeline enqueuer for newly materialized attachments, or nil.
func (h *Host) Enqueuer() PipelineEnqueuer { return h.e.enqueuer }

// OnChunksEvicted returns the post-commit vector eviction callback, or nil.
func (h *Host) OnChunksEvicted() func(chunkIDs []int64) { return h.e.onChunksEvicted }

// VisibilityChecker returns the repository visibility checker, or nil.
func (h *Host) VisibilityChecker() VisibilityChecker { return h.e.visibilityChecker }

// HTTPClient returns the HTTP client for WebDAV control/metadata traffic
// (already wrapped with the redirect privacy check); nil means the transport default.
func (h *Host) HTTPClient() *http.Client { return h.e.httpClient }

// TransferHTTPClient returns the HTTP client for streaming WebDAV object
// uploads and downloads (no total Client.Timeout, bounded by ctx and
// transport timeouts).
func (h *Host) TransferHTTPClient() *http.Client { return h.e.transferHTTPClient }

// NewTransferTransport returns an http.RoundTripper suitable for streaming
// large sync object uploads and downloads without a total Client.Timeout.
// When base is nil or an *http.Transport, it clones the transport and ensures
// TLS handshake, response-header, idle, and expect-continue timeouts are set
// while preserving any DialContext (such as testkit's loopback guard).
func NewTransferTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	ht, ok := base.(*http.Transport)
	if !ok || ht == nil {
		return base
	}
	cp := ht.Clone()
	if cp.TLSHandshakeTimeout == 0 {
		cp.TLSHandshakeTimeout = 10 * time.Second
	}
	if cp.ResponseHeaderTimeout == 0 {
		cp.ResponseHeaderTimeout = 30 * time.Second
	}
	if cp.IdleConnTimeout == 0 {
		cp.IdleConnTimeout = 90 * time.Second
	}
	if cp.ExpectContinueTimeout == 0 {
		cp.ExpectContinueTimeout = 1 * time.Second
	}
	return cp
}

// PrepareHTTP applies the configured outbound HTTP context preparation (for
// example the privacy approval) to ctx; with none configured it returns ctx.
func (h *Host) PrepareHTTP(ctx context.Context) context.Context {
	if h.e.prepareHTTPContext != nil {
		return h.e.prepareHTTPContext(ctx)
	}
	return ctx
}

// NowMS returns the engine clock as Unix milliseconds.
func (h *Host) NowMS() int64 { return h.e.nowMS() }

// TombstoneCutoffMS returns the deleted_at cutoff before which soft-deleted
// papers may be purged, relative to nowMS.
func (h *Host) TombstoneCutoffMS(nowMS int64) int64 { return h.e.tombstoneCutoffMS(nowMS) }

// StateDir returns the machine-local sync state directory for remoteID
// (staging, temp exports, WebDAV state, the internal git repository).
func (h *Host) StateDir(remoteID string) string { return h.e.stateDir(remoteID) }

// LockStaleTimeout returns the age after which an unrefreshed WebDAV lock is stale.
func (h *Host) LockStaleTimeout() time.Duration { return h.e.lockStaleTimeout() }

// LockRefreshInterval returns how often an active WebDAV lock is refreshed.
func (h *Host) LockRefreshInterval() time.Duration { return h.e.lockRefreshInterval() }

// GCGracePeriod returns the minimum age of an unreferenced WebDAV object before sweep.
func (h *Host) GCGracePeriod() time.Duration { return h.e.gcGracePeriod() }

// GCMinInterval returns the minimum interval between WebDAV GC runs.
func (h *Host) GCMinInterval() time.Duration { return h.e.gcMinInterval() }

// EnsureDeviceID returns the persistent per-installation device identifier.
func (h *Host) EnsureDeviceID(ctx context.Context) (string, error) {
	return h.e.ensureDeviceID(ctx)
}

// StorageStats reports local and remote storage statistics.
func (h *Host) StorageStats(ctx context.Context) (StorageStats, error) {
	return h.e.StorageStats(ctx)
}

// HitGitSyncPhase runs the git fault hook for phase, if installed.
func (h *Host) HitGitSyncPhase(phase string) error { return h.e.hitGitSyncPhase(phase) }

// HitWebDAVSyncPhase runs the WebDAV fault hook for phase, if installed.
func (h *Host) HitWebDAVSyncPhase(phase string) error { return h.e.hitWebDAVSyncPhase(phase) }

// LockRefreshEvent reports one lock refresh outcome to the fault hook, if installed.
func (h *Host) LockRefreshEvent(err error) {
	if h.e.onLockRefreshEvent != nil {
		h.e.onLockRefreshEvent(err)
	}
}

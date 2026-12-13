package sync

import (
	"context"
	"time"
)

// The setters in this file are test-only: scenario tests live outside this
// package (next to the transports, or in an external test package) and cannot
// reach the Engine's fields. They must be called before a sync starts and are
// not safe to call concurrently with one.

// SetGitSyncPhaseHookForTest installs a fault-injection hook run at named phases of a
// git sync; a non-nil error aborts the sync at that phase. nil clears it.
func (e *Engine) SetGitSyncPhaseHookForTest(fn func(phase string) error) { e.onGitSyncPhase = fn }

// SetWebDAVSyncPhaseHookForTest installs a fault-injection hook run at named phases
// of a WebDAV sync, lock, and GC; a non-nil error aborts at that phase.
func (e *Engine) SetWebDAVSyncPhaseHookForTest(fn func(phase string) error) { e.onWebDAVSyncPhase = fn }

// SetDownloadPhaseHookForTest installs a fault-injection hook run at named phases of
// an on-demand attachment download; a non-nil error aborts at that phase.
func (e *Engine) SetDownloadPhaseHookForTest(fn func(phase string) error) { e.onDownloadPhase = fn }

// SetLockRefreshEventHookForTest installs an observer called after every WebDAV lock
// refresh attempt (nil error on success).
func (e *Engine) SetLockRefreshEventHookForTest(fn func(err error)) { e.onLockRefreshEvent = fn }

// SetClockForTest replaces the engine clock.
func (e *Engine) SetClockForTest(now func() time.Time) { e.now = now }

// SetVisibilityCheckerForTest replaces the repository visibility checker.
func (e *Engine) SetVisibilityCheckerForTest(v VisibilityChecker) { e.visibilityChecker = v }

// SetEnqueuerForTest replaces the pipeline enqueuer.
func (e *Engine) SetEnqueuerForTest(q PipelineEnqueuer) { e.enqueuer = q }

// SetLockRefreshIntervalForTest overrides how often an active WebDAV lock is refreshed.
func (e *Engine) SetLockRefreshIntervalForTest(d time.Duration) { e.webdavLockRefreshInterval = d }

// SetLockStaleTimeoutForTest overrides the age after which an unrefreshed WebDAV lock is stale.
func (e *Engine) SetLockStaleTimeoutForTest(d time.Duration) { e.webdavLockStaleTimeout = d }

// RunBackendOpForTest acquires the per-remote lock, checks remote state and
// privacy policy, loads credentials, and runs fn with the engine Host.
// Transport tests use it to drive transport-specific maintenance entry points
// without exposing transport-specific methods on Engine.
func (e *Engine) RunBackendOpForTest(
	ctx context.Context,
	remoteID string,
	fn func(ctx context.Context, h *Host, remote Remote, creds Credentials) error,
) error {
	rMu := e.remoteLock(remoteID)
	rMu.Lock()
	defer rMu.Unlock()

	remote, err := e.GetRemote(ctx, remoteID)
	if err != nil {
		return err
	}
	if !remote.Enabled {
		return ErrRemoteDisabled
	}
	if e.privacyCheck != nil {
		if err := e.privacyCheck(ctx, remote.URL); err != nil {
			return err
		}
	}
	creds, err := e.loadCredentials(remote)
	if err != nil {
		return err
	}
	return fn(ctx, e.host(), remote, creds)
}

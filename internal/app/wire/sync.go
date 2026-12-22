package wire

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/privacy"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/webdav"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
)

type syncEngineState struct {
	mu                sync.Mutex
	eng               *armsync.Engine
	libDir            string
	remoteSyncEnabled atomic.Bool
}

// SetRemoteSyncEnabled explicitly enables or disables the remote_sync feature
// gate on this Container in addition to ops.RemoteSyncFeatureEnabled() (M-A-24, M-S-06).
func (c *Container) SetRemoteSyncEnabled(enabled bool) {
	if c == nil {
		return
	}
	c.syncState.remoteSyncEnabled.Store(enabled)
}

// RemoteSyncEnabled reports whether remote sync is active for this Container.
func (c *Container) RemoteSyncEnabled() bool {
	if c != nil && c.syncState.remoteSyncEnabled.Load() {
		return true
	}
	return ops.RemoteSyncFeatureEnabled()
}

func (c *Container) initSyncStartup(ctx context.Context, readOnly bool) error {
	if readOnly {
		return nil
	}
	if _, err := armsync.EnsureDeviceID(ctx, c.DB); err != nil {
		return fmt.Errorf("wire: ensure sync device id: %w", err)
	}
	if libDir, lErr := c.LibraryDir(ctx); lErr == nil && strings.TrimSpace(libDir) != "" {
		if err := armsync.ReplayAllMaterializationJournals(ctx, c.DB, libDir); err != nil {
			return fmt.Errorf("wire: replay pending sync materialization journals: %w", err)
		}
	}
	return nil
}

func (c *Container) resetSyncEngine() {
	c.syncState.mu.Lock()
	c.syncState.eng = nil
	c.syncState.libDir = ""
	c.syncState.mu.Unlock()
}

type syncWorker struct {
	river.WorkerDefaults[pipeline.SyncJobArgs]
	c *Container
}

func (w *syncWorker) Work(ctx context.Context, job *river.Job[pipeline.SyncJobArgs]) error {
	return w.c.runSyncStage(ctx, job)
}

func (c *Container) runSyncStage(ctx context.Context, job *river.Job[pipeline.SyncJobArgs]) error {
	if c == nil || c.DB == nil {
		return sched.PermanentError(errors.New("sync: container is not initialized"))
	}
	if !c.RemoteSyncEnabled() {
		return sched.SkipError("remote_sync feature is disabled")
	}
	releasePool, poolErr := c.acquirePool(ctx, "sync", job.Priority)
	if poolErr != nil {
		var pausedErr *sched.PoolPausedError
		if errors.As(poolErr, &pausedErr) {
			return sched.DeferError(pausedErr.RetryAfter, pausedErr)
		}
		return sched.TransientError(poolErr)
	}
	defer releasePool()

	syncCtx := withSyncPoolHeld(ctx)
	remoteID := strings.TrimSpace(job.Args.RemoteID)
	var runErr error
	if remoteID != "" {
		runErr = c.runSyncRemote(syncCtx, remoteID)
	} else {
		runErr = c.runSyncAll(syncCtx)
	}
	if runErr != nil {
		runErr = armsync.SanitizeError(runErr)
		var httpErr *armsync.HTTPStatusError
		if errors.As(runErr, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests && c.Sched != nil {
			delay := httpErr.RetryAfter
			if delay <= 0 {
				delay = sched.DefaultProviderPause
			}
			c.Sched.Pool().Pause("sync", delay)
			return sched.DeferError(delay, runErr)
		}
		return classifySyncError(runErr)
	}
	if err := completeTx(ctx, c, job, "", nil); err != nil {
		return wrapStageWriteErr(err)
	}
	return nil
}

// classifySyncError maps a sync run failure to its scheduler retry class.
func classifySyncError(runErr error) error {
	var certErr *tls.CertificateVerificationError
	if errors.As(runErr, &certErr) {
		// An unverifiable server certificate needs the user to fix the remote or
		// trust the CA; retrying until the timeout only hides the cause.
		return sched.PermanentError(fmt.Errorf("sync: server TLS certificate cannot be verified: %v", certErr.Err))
	}
	switch {
	case errors.Is(runErr, privacy.ErrDenied):
		return sched.SkipError(runErr.Error())
	case errors.Is(runErr, armsync.ErrSyncInProgress):
		return sched.DeferError(2*time.Second, runErr)
	case errors.Is(runErr, armsync.ErrRemoteNotFound),
		errors.Is(runErr, armsync.ErrRemoteBaseMissing),
		errors.Is(runErr, armsync.ErrRemoteDisabled),
		errors.Is(runErr, armsync.ErrPublicRepoPDFRefused),
		errors.Is(runErr, armsync.ErrUnconfirmedVisibility),
		errors.Is(runErr, armsync.ErrToolUnavailable):
		return sched.PermanentError(runErr)
	default:
		return sched.TransientError(runErr)
	}
}

type syncPoolHeldKey struct{}

func withSyncPoolHeld(ctx context.Context) context.Context {
	return context.WithValue(ctx, syncPoolHeldKey{}, true)
}

func isSyncPoolHeld(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(syncPoolHeldKey{}).(bool)
	return v
}

func (c *Container) acquireSyncPool(ctx context.Context, priority int) (func(), error) {
	if isSyncPoolHeld(ctx) || c == nil || c.Sched == nil {
		return func() {}, nil
	}
	return c.acquirePool(ctx, "sync", priority)
}

func (c *Container) pauseSyncPoolIf429(err error) {
	if err == nil || c == nil || c.Sched == nil {
		return
	}
	var httpErr *armsync.HTTPStatusError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests {
		delay := httpErr.RetryAfter
		if delay <= 0 {
			delay = sched.DefaultProviderPause
		}
		c.Sched.Pool().Pause("sync", delay)
	}
}

// SyncPoolController adapts Container's shared "sync" ProviderPool for ops.SyncDeps.
type SyncPoolController struct {
	c *Container
}

// Acquire acquires a slot in the shared "sync" ProviderPool.
func (p SyncPoolController) Acquire(ctx context.Context, priority int) (func(), error) {
	return p.c.acquireSyncPool(ctx, priority)
}

// PauseOn429 pauses the shared "sync" ProviderPool when err is an HTTP 429 response.
func (p SyncPoolController) PauseOn429(err error) {
	p.c.pauseSyncPoolIf429(err)
}

// SyncPoolController returns a controller bound to the Container's shared "sync" ProviderPool.
func (c *Container) SyncPoolController() SyncPoolController {
	return SyncPoolController{c: c}
}

type wireSyncEnqueuer struct {
	c *Container
}

func (e wireSyncEnqueuer) EnqueueAttachment(ctx context.Context, tx *sql.Tx, paperID, attachmentID string) error {
	if e.c == nil || e.c.Sched == nil {
		return nil
	}
	var sha string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(sha256, '') FROM attachments WHERE id = ?`, attachmentID).Scan(&sha)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	pArgs := pipeline.ParseBuiltinJobArgs{
		PaperID:          paperID,
		AttachmentID:     attachmentID,
		AttachmentSHA256: sha,
		Parser:           "builtin",
	}
	_, err = e.c.Sched.InsertTx(ctx, tx, pArgs, sched.JobMeta{
		PaperID:   paperID,
		DocKey:    pArgs.GetDocKey(),
		DedupeKey: sched.DedupeKey(pipeline.KindParseBuiltin, attachmentID, sha),
		Priority:  sched.PriorityInteractive,
	}, nil)
	return err
}

func (e wireSyncEnqueuer) EnqueuePaperEmbed(ctx context.Context, tx *sql.Tx, paperID string) error {
	if e.c == nil || e.c.Sched == nil || strings.TrimSpace(paperID) == "" {
		return nil
	}
	err := e.c.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{PaperID: paperID}, sched.PriorityBackground)
	if errors.Is(err, sched.ErrCanceled) {
		return nil
	}
	return err
}

func (c *Container) checkSyncAllowed(ctx context.Context, rawURL string) error {
	if c == nil || c.Privacy == nil {
		return errors.New("wire: container is not initialized")
	}
	trimmed := strings.TrimSpace(rawURL)
	var targetURL *url.URL
	if trimmed != "" {
		u, err := armsync.ParseURLSafe(trimmed)
		if err != nil {
			return err
		}
		targetURL = u
		if strings.EqualFold(u.Scheme, "file") {
			// Validated file:// local Git repositories perform local filesystem
			// I/O only (zero outbound network traffic; docs/subsystems/sync.md).
			if _, vErr := armsync.ValidateRemoteURL(trimmed); vErr != nil {
				return vErr
			}
			return nil
		}
	}
	if targetURL != nil {
		if err := c.checkSyncNetworkMode(ctx, targetURL); err != nil {
			return err
		}
	}
	if err := c.Privacy.CheckContext(ctx, privacy.RequestMeta{
		Kind:   privacy.KindSync,
		Source: "sync",
	}, targetURL); err != nil {
		return err
	}
	if targetURL != nil {
		scheme := strings.ToLower(targetURL.Scheme)
		if scheme == "http" || scheme == "https" {
			if c.Device == nil || strings.TrimSpace(c.LibraryID) == "" {
				return &privacy.DeniedError{
					Reason: privacy.ErrNonLoopbackUnconfirmed,
					Kind:   privacy.KindSync,
					Host:   targetURL.Hostname(),
					Detail: "device outbound approval store is not configured",
				}
			}
			approved, err := c.Device.IsOutboundApproved(ctx, c.LibraryID, device.PurposeSync, trimmed)
			if err != nil {
				return &privacy.DeniedError{
					Reason: privacy.ErrNonLoopbackUnconfirmed,
					Kind:   privacy.KindSync,
					Host:   targetURL.Hostname(),
					Detail: armsync.RedactURLCredentials(err.Error()),
				}
			}
			if !approved {
				return &privacy.DeniedError{
					Reason: privacy.ErrNonLoopbackUnconfirmed,
					Kind:   privacy.KindSync,
					Host:   targetURL.Hostname(),
					Detail: "sync remote origin requires device outbound approval (purpose=sync)",
				}
			}
		}
	}
	return nil
}

// checkSyncNetworkMode refuses http(s) sync remotes in offline and no_upstream
// modes with a message that names the actual mode and what to change. Both
// modes map to the offline privacy policy, whose own denial cannot tell them
// apart.
func (c *Container) checkSyncNetworkMode(ctx context.Context, u *url.URL) error {
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil
	}
	mode := config.DefaultConfig().Privacy.DefaultNetworkMode
	if c.Config != nil {
		mode = c.Config.Snapshot().Config.Privacy.DefaultNetworkMode
	}
	if c.Device != nil && strings.TrimSpace(c.LibraryID) != "" {
		if lb, err := c.Device.GetLibrary(ctx, c.LibraryID); err == nil {
			mode = config.NetworkMode(lb.NetworkMode)
		}
	}
	var reason error
	switch mode {
	case config.NetworkNoUpstream:
		reason = privacy.ErrNoUpstream
	case config.NetworkOffline:
		reason = privacy.ErrOffline
	default:
		return nil
	}
	return &privacy.DeniedError{
		Reason: reason,
		Kind:   privacy.KindSync,
		Host:   u.Hostname(),
		Detail: fmt.Sprintf("sync over %s needs network mode identifiers_only or identifiers_and_title plus an approval with purpose=sync (approval grant --purpose sync)", scheme),
	}
}

func (c *Container) syncCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("sync: stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("sync: redirect missing target URL")
	}
	if err := c.checkSyncAllowed(req.Context(), req.URL.String()); err != nil {
		return err
	}
	if len(via) > 0 && via[0].URL != nil &&
		(!strings.EqualFold(via[0].URL.Scheme, req.URL.Scheme) || !strings.EqualFold(via[0].URL.Host, req.URL.Host)) {
		req.Header.Del("Authorization")
	}
	return nil
}

// SyncEngine returns a cached *sync.Engine configured for the active library directory.
func (c *Container) SyncEngine(ctx context.Context) (*armsync.Engine, error) {
	if c == nil || c.DB == nil {
		return nil, errors.New("wire: container is not initialized")
	}
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		return nil, err
	}
	c.syncState.mu.Lock()
	defer c.syncState.mu.Unlock()
	if c.syncState.eng != nil && c.syncState.libDir == libDir {
		return c.syncState.eng, nil
	}
	eng, err := armsync.NewEngine(armsync.EngineOptions{
		DB:         c.DB,
		LibraryDir: libDir,
		Secrets:    c.syncSecretStore(),
		Enqueuer:   wireSyncEnqueuer{c: c},
		OnChunksEvicted: func(chunkIDs []int64) {
			if c.vecIndex != nil && len(chunkIDs) > 0 {
				c.vecIndex.DeleteBatch(chunkIDs)
			}
		},
		SkipStartupJournalReplay: true,
		Backends: map[string]armsync.Backend{
			armsync.KindGit:    gitremote.New(),
			armsync.KindWebDAV: webdav.New(),
		},
		HTTPClient: privacy.WrapClient(&http.Client{
			Timeout:       30 * time.Second,
			Transport:     c.httpTransport,
			CheckRedirect: c.syncCheckRedirect,
		}, c.Privacy),
		TransferHTTPClient: privacy.WrapClient(&http.Client{
			Transport:     armsync.NewTransferTransport(c.httpTransport),
			CheckRedirect: c.syncCheckRedirect,
		}, c.Privacy),
		PrepareHTTPContext: func(hctx context.Context) context.Context {
			return privacy.WithRequestMeta(hctx, privacy.RequestMeta{
				Kind:   privacy.KindSync,
				Source: "sync",
			})
		},
		PrivacyCheck:      c.checkSyncAllowed,
		ResolveLibraryDir: c.LibraryDir,
		VisibilityChecker: &armsync.HTTPVisibilityChecker{
			Client: privacy.WrapClient(&http.Client{
				Timeout:       10 * time.Second,
				Transport:     c.httpTransport,
				CheckRedirect: c.syncCheckRedirect,
			}, c.Privacy),
		},
	})
	if err != nil {
		return nil, err
	}
	c.syncState.eng = eng
	c.syncState.libDir = libDir
	return eng, nil
}

// runSyncRemote executes one remote sync cycle inside the River sync worker.
func (c *Container) runSyncRemote(ctx context.Context, remoteID string) error {
	eng, err := c.SyncEngine(ctx)
	if err != nil {
		return err
	}
	res, err := eng.Sync(ctx, remoteID)
	if err != nil {
		c.pauseSyncPoolIf429(err)
		return err
	}
	if res.ImportedPapers > 0 {
		c.publishSyncImported(res.ChangedPaperIDs)
	}
	return nil
}

// runSyncAll executes one sync cycle for every enabled remote inside the River sync worker.
func (c *Container) runSyncAll(ctx context.Context) error {
	eng, err := c.SyncEngine(ctx)
	if err != nil {
		return err
	}
	remotes, err := eng.ListRemotes(ctx)
	if err != nil {
		return err
	}
	enabledCount := 0
	for _, r := range remotes {
		if !r.Enabled {
			continue
		}
		enabledCount++
		if err := c.runSyncRemote(ctx, r.ID); err != nil {
			return err
		}
	}
	if enabledCount == 0 {
		if err := c.checkSyncAllowed(ctx, ""); err != nil {
			return err
		}
	}
	return nil
}

// DownloadRemoteAttachment downloads a remote-only attachment PDF from the first
// enabled remote, acquiring the shared "sync" ProviderPool slot.
func (c *Container) DownloadRemoteAttachment(ctx context.Context, attachmentID string) error {
	if !c.RemoteSyncEnabled() {
		return errs.New(errs.CodePolicyDenied, "remote_sync feature is disabled")
	}
	release, err := c.acquireSyncPool(ctx, sched.PriorityInteractive)
	if err != nil {
		return err
	}
	defer release()
	ctx = withSyncPoolHeld(ctx)

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		return err
	}
	remotes, err := eng.ListRemotes(ctx)
	if err != nil {
		return err
	}
	var lastErr error
	enabledCount := 0
	for _, r := range remotes {
		if !r.Enabled {
			continue
		}
		enabledCount++
		err := eng.DownloadAttachment(ctx, r.ID, attachmentID)
		if errors.Is(err, armsync.ErrLibraryRootChanged) {
			if freshEng, fErr := c.SyncEngine(ctx); fErr == nil {
				eng = freshEng
				err = eng.DownloadAttachment(ctx, r.ID, attachmentID)
			}
		}
		if err != nil {
			c.pauseSyncPoolIf429(err)
			lastErr = err
			continue
		}
		c.publishAttachmentChanged(ctx, attachmentID)
		return nil
	}
	if lastErr != nil {
		return armsync.SanitizeError(lastErr)
	}
	if enabledCount == 0 {
		if err := c.checkSyncAllowed(ctx, ""); err != nil {
			return err
		}
	}
	return errors.New("sync: no enabled remote available to download attachment")
}

// publishSyncImported tells consumers that a sync cycle wrote the given papers.
// Naming them lets the bus keep private papers local while remote viewers see
// updates to public ones (an imported update can carry an older updated_at, so
// the polled watermark alone would miss it). With no ids known the event is
// local-only: an ID-less public event could be about private papers (M-R-09).
func (c *Container) publishSyncImported(paperIDs []string) {
	if c.Events == nil {
		return
	}
	if len(paperIDs) == 0 {
		c.Events.PublishPrivate(event.DomainPaper)
		return
	}
	c.Events.Publish(event.DomainPaper, paperIDs...)
}

// publishAttachmentChanged announces that an attachment file arrived, naming
// its paper so the bus can keep a private paper's event away from remote
// callers. An unknown attachment stays local-only.
func (c *Container) publishAttachmentChanged(ctx context.Context, attachmentID string) {
	if c.Events == nil {
		return
	}
	var paperID string
	if c.DB != nil {
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT paper_id FROM attachments WHERE id = ?`, attachmentID).Scan(&paperID)
	}
	if paperID == "" {
		c.Events.PublishPrivate(event.DomainPaper)
		return
	}
	c.Events.Publish(event.DomainPaper, paperID)
}

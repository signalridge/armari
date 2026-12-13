package wire

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
)

type modelDownloadManager struct {
	c          *Container
	rootCtx    context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	active   map[string]context.CancelFunc
	canceled map[string]bool
	states   map[string]ops.ModelDownloadProgressView
	lastEmit map[string]time.Time
}

func newModelDownloadManager(c *Container) *modelDownloadManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &modelDownloadManager{
		c:          c,
		rootCtx:    ctx,
		rootCancel: cancel,
		active:     make(map[string]context.CancelFunc),
		canceled:   make(map[string]bool),
		states:     make(map[string]ops.ModelDownloadProgressView),
		lastEmit:   make(map[string]time.Time),
	}
}

func (m *modelDownloadManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	if m.rootCancel != nil {
		m.rootCancel()
	}
	m.wg.Wait()
}

func (m *modelDownloadManager) startTracked(fn func(ctx context.Context)) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false
	}
	ctx := m.rootCtx
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		fn(ctx)
	}()
	return true
}

func (m *modelDownloadManager) RecordProgress(p modelstore.EnsureProgress) {
	if m == nil || strings.TrimSpace(p.ModelID) == "" {
		return
	}
	m.mu.Lock()
	st := m.states[p.ModelID]
	st.State = p.Stage
	st.CurrentFile = p.CurrentFile
	st.FilesDone = p.FilesDone
	st.FilesTotal = p.FilesTotal
	st.BytesDone = p.BytesDone
	st.BytesTotal = p.BytesTotal
	if p.Stage != "failed" {
		st.Error = ""
	}
	m.states[p.ModelID] = st
	m.mu.Unlock()
}

func (m *modelDownloadManager) snapshotState(canonicalID string) *ops.ModelDownloadProgressView {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[canonicalID]
	if !ok || st.State == "" {
		return nil
	}
	cp := st
	return &cp
}

func (m *modelDownloadManager) shouldEmitEvent(canonicalID, stage string, force bool) bool {
	if m == nil {
		return false
	}
	now := time.Now()
	const minInterval = 400 * time.Millisecond

	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.lastEmit[canonicalID]
	prevState := m.states[canonicalID].State
	if !force && stage == prevState && !prev.IsZero() && now.Sub(prev) < minInterval {
		return false
	}
	m.lastEmit[canonicalID] = now
	return true
}

func sanitizeModelError(errStr, vaultRoot string, exposePaths bool) string {
	s := strings.TrimSpace(errStr)
	if s == "" || exposePaths {
		return s
	}
	if vaultRoot != "" {
		s = strings.ReplaceAll(s, vaultRoot, "<models>")
		if resolved, err := filepath.EvalSymlinks(vaultRoot); err == nil && resolved != "" {
			s = strings.ReplaceAll(s, resolved, "<models>")
		}
	}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		s = strings.ReplaceAll(s, tmp, "<temp>")
		if resolvedTmp, err := filepath.EvalSymlinks(tmp); err == nil && resolvedTmp != "" {
			s = strings.ReplaceAll(s, resolvedTmp, "<temp>")
		}
	}
	return s
}

func (c *Container) ListModels(ctx context.Context, exposePaths bool) ([]ops.ModelInfoView, ops.EmbeddingIndexStatusView, error) {
	if c == nil {
		return nil, ops.EmbeddingIndexStatusView{}, errs.New(errs.CodeUnavailable, "container is not initialized")
	}
	vaultRoot := c.resolveModelsVaultRoot()
	statuses, err := modelstore.Status(vaultRoot, "")
	if err != nil {
		return nil, ops.EmbeddingIndexStatusView{}, errs.Wrap(errs.CodeInternal, "inspect model store status", err)
	}

	out := make([]ops.ModelInfoView, 0, len(statuses))
	for _, st := range statuses {
		var profile string
		var dim int
		if st.Spec.Profile != nil {
			profile = st.Spec.Profile.Name
			dim = st.Spec.Profile.Dimension
		}
		var verifyErr string
		if st.Verify != nil && st.Installed && !st.Verified {
			verifyErr = sanitizeModelError(st.Verify.Error, vaultRoot, exposePaths)
		}
		dl := c.modelDl.snapshotState(st.Spec.CanonicalID)
		if dl != nil && dl.Error != "" && !exposePaths {
			cp := *dl
			cp.Error = sanitizeModelError(cp.Error, vaultRoot, false)
			dl = &cp
		}
		// If the model is verified on disk and no download is active, clear stale failed/canceled transient states.
		if dl != nil && st.Verified && (dl.State == "failed" || dl.State == "canceled") {
			dl = nil
		}
		out = append(out, ops.ModelInfoView{
			ID:          st.Spec.CanonicalID,
			Profile:     profile,
			Kind:        string(st.Spec.Kind),
			Dimension:   dim,
			License:     st.Spec.License,
			Revision:    st.Spec.ModelRevision,
			TotalBytes:  st.TotalBytes,
			Installed:   st.Installed,
			Verified:    st.Verified,
			VerifyError: verifyErr,
			Download:    dl,
		})
	}

	idxStatus, err := c.embeddingIndexStatus(ctx)
	if err != nil {
		return nil, ops.EmbeddingIndexStatusView{}, err
	}
	return out, idxStatus, nil
}

func (c *Container) embeddingIndexStatus(ctx context.Context) (ops.EmbeddingIndexStatusView, error) {
	var status ops.EmbeddingIndexStatusView
	if c == nil || c.DB == nil || c.DB.Reader() == nil {
		return status, nil
	}

	activeSpec, hasActive, _, err := c.loadActiveEmbeddingModel(ctx)
	if err != nil {
		return status, errs.Wrap(errs.CodeInternal, "load active embedding model", err)
	}
	if hasActive {
		status.ActiveModelID = activeSpec.ID
	}

	targetID, hasTarget, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel)
	if err == nil && hasTarget {
		status.TargetModelID = strings.TrimSpace(targetID)
	}

	status.ConfiguredModelInstalled = true
	if c.Config != nil {
		embCfg := c.Config.Snapshot().Config.Services.Embedding
		embTarget := config.ResolveEmbeddingTarget(c.Config.Snapshot().Config.Services)
		if embTarget.Enabled {
			if embTarget.Provider == "builtin" {
				if _, spec, specErr := embed.ResolveBuiltinSpec(embCfg.Profile, embCfg.Model, embCfg.Dim, ""); specErr == nil {
					status.ConfiguredModelID = spec.ID
					_, lErr := modelstore.CheckPreparedLocal(c.resolveModelsVaultRoot(), spec.Name, false)
					status.ConfiguredModelInstalled = (lErr == nil)
				}
			} else {
				c.mu.RLock()
				if c.embedSpec != nil {
					status.ConfiguredModelID = c.embedSpec.ID
				}
				c.mu.RUnlock()
			}
		}
	}

	_ = c.DB.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM chunks c
		JOIN papers p ON p.id = c.paper_id
		LEFT JOIN parsed_docs pd ON pd.id = c.doc_id
		WHERE p.deleted_at IS NULL
		  AND (c.doc_id IS NULL OR pd.is_current = 1)
	`).Scan(&status.TotalChunks)

	measureID := status.TargetModelID
	if measureID == "" {
		measureID = status.ConfiguredModelID
	}
	if measureID == "" {
		measureID = status.ActiveModelID
	}

	if measureID != "" && status.TotalChunks > 0 {
		_ = c.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT e.chunk_id)
			FROM embeddings e
			JOIN chunks c ON c.id = e.chunk_id
			JOIN papers p ON p.id = c.paper_id
			LEFT JOIN parsed_docs pd ON pd.id = c.doc_id
			WHERE e.model_id = ?
			  AND p.deleted_at IS NULL
			  AND (c.doc_id IS NULL OR pd.is_current = 1)
		`, measureID).Scan(&status.IndexedTargetChunks)
		pct := (status.IndexedTargetChunks * 100) / status.TotalChunks
		if pct >= 100 && status.IndexedTargetChunks < status.TotalChunks {
			pct = 99
		}
		if pct < 0 {
			pct = 0
		}
		status.ProgressPercent = pct
	}

	if hasSchedJobs, _ := c.hasSchedTables(ctx); hasSchedJobs {
		_ = c.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM river_job rj
			WHERE rj.kind = ?
			  AND rj.state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
		`, model.JobEmbed).Scan(&status.PendingEmbedJobs)

		if measureID != "" {
			if qErr := c.DB.Reader().QueryRowContext(ctx, `
				WITH latest_embed AS (
					SELECT sj.paper_id,
					       rj.state,
					       COALESCE(sj.error_class, '') AS error_class,
					       ROW_NUMBER() OVER (PARTITION BY sj.paper_id ORDER BY rj.id DESC) AS rn
					FROM river_job rj
					JOIN sched_jobs sj ON sj.river_job_id = rj.id
					JOIN papers p ON p.id = sj.paper_id AND p.deleted_at IS NULL
					WHERE rj.kind = ? AND sj.paper_id <> ''
				)
				SELECT COUNT(*)
				FROM latest_embed le
				WHERE le.rn = 1
				  AND le.state = 'completed'
				  AND le.error_class = 'skipped'
				  AND EXISTS (
					  SELECT 1
					  FROM chunks c
					  LEFT JOIN parsed_docs pd ON pd.id = c.doc_id
					  WHERE c.paper_id = le.paper_id
					    AND (c.doc_id IS NULL OR pd.is_current = 1)
					    AND NOT EXISTS (
						    SELECT 1 FROM embeddings e
						    WHERE e.chunk_id = c.id AND e.model_id = ?
					    )
				  )
			`, model.JobEmbed, measureID).Scan(&status.SkippedEmbedJobs); qErr != nil {
				return status, errs.Wrap(errs.CodeInternal, "query skipped embed jobs", qErr)
			}
		}
	}

	status.Reindexing = status.TargetModelID != "" || status.PendingEmbedJobs > 0
	if status.TotalChunks > 0 && status.ConfiguredModelInstalled {
		mismatch := status.ConfiguredModelID != "" && status.ActiveModelID != "" && status.ConfiguredModelID != status.ActiveModelID
		incomplete := measureID != "" && status.IndexedTargetChunks < status.TotalChunks
		status.NeedsReindex = mismatch || incomplete || status.SkippedEmbedJobs > 0
	}
	return status, nil
}

func (c *Container) hasSchedTables(ctx context.Context) (bool, error) {
	var exists int
	err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'river_job')
	`).Scan(&exists)
	return exists != 0, err
}

func (c *Container) StartModelDownload(ctx context.Context, modelIDOrProfile string, force bool) (ops.ModelDownloadResult, error) {
	if c == nil || c.modelDl == nil {
		return ops.ModelDownloadResult{}, errs.New(errs.CodeUnavailable, "model manager is not initialized")
	}
	spec, ok := modelstore.LookupSpec(strings.TrimSpace(modelIDOrProfile))
	if !ok || !spec.Preparable || !spec.Downloadable {
		return ops.ModelDownloadResult{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported model %q", modelIDOrProfile))
	}
	var totalBytes int64
	for _, f := range spec.ExpectedFiles {
		totalBytes += f.Size
	}

	vaultRoot := c.resolveModelsVaultRoot()
	if !force {
		if _, err := modelstore.CheckPreparedLocal(vaultRoot, spec.CanonicalID, false); err == nil {
			// Files may have arrived out of band (`armari embed import`): make sure
			// the running embedder and the pending embed work know about them.
			c.modelDl.startTracked(func(bgCtx context.Context) {
				c.onModelInstalled(bgCtx, spec)
			})
			c.modelDl.mu.Lock()
			c.modelDl.states[spec.CanonicalID] = ops.ModelDownloadProgressView{
				State:      "committed",
				FilesDone:  len(spec.ExpectedFiles),
				FilesTotal: len(spec.ExpectedFiles),
				BytesDone:  totalBytes,
				BytesTotal: totalBytes,
			}
			c.modelDl.mu.Unlock()
			return ops.ModelDownloadResult{
				Model:            spec.CanonicalID,
				State:            "committed",
				TotalBytes:       totalBytes,
				Downloading:      false,
				AlreadyInstalled: true,
			}, nil
		}
	}

	// Enforce §13.3 privacy policy synchronously before starting background download.
	if c.Privacy != nil {
		dlURL, _ := url.Parse("https://huggingface.co/")
		meta := privacy.RequestMeta{
			Kind:   privacy.KindModelDownload,
			Source: "huggingface",
		}
		if err := c.Privacy.CheckContext(ctx, meta, dlURL); err != nil {
			return ops.ModelDownloadResult{}, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
	}

	m := c.modelDl
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ops.ModelDownloadResult{}, errs.New(errs.CodeUnavailable, "container is closing")
	}
	if m.active[spec.CanonicalID] != nil {
		cur := m.states[spec.CanonicalID]
		m.mu.Unlock()
		state := cur.State
		if state == "" {
			state = "downloading"
		}
		return ops.ModelDownloadResult{
			Model:       spec.CanonicalID,
			State:       state,
			TotalBytes:  totalBytes,
			Downloading: true,
		}, nil
	}
	dlCtx, cancel := context.WithCancel(m.rootCtx)
	m.active[spec.CanonicalID] = cancel
	delete(m.canceled, spec.CanonicalID)
	m.states[spec.CanonicalID] = ops.ModelDownloadProgressView{
		State:      "checking",
		FilesTotal: len(spec.ExpectedFiles),
		BytesTotal: totalBytes,
	}
	m.wg.Add(1)
	m.mu.Unlock()

	dlCtx = privacy.WithRequestMeta(dlCtx, privacy.RequestMeta{
		Kind:   privacy.KindModelDownload,
		Source: "huggingface",
	})
	httpClient := newPrivacyDownloadHTTPClient(c.httpTransport, c.Privacy)

	go func() {
		defer m.wg.Done()
		defer cancel()

		_, dlErr := modelstore.EnsurePrepared(dlCtx, vaultRoot, spec.CanonicalID, modelstore.EnsureOptions{
			HTTPClient:      httpClient,
			ForceRedownload: force,
			Progress: func(p modelstore.EnsureProgress) {
				isStageBoundary := false
				m.mu.Lock()
				prevStage := m.states[spec.CanonicalID].State
				isStageBoundary = p.Stage != prevStage || (p.FilesTotal > 0 && p.FilesDone >= p.FilesTotal)
				m.mu.Unlock()

				m.RecordProgress(p)
				c.emitModelDownloadProgress(p)
				if c.Events != nil && m.shouldEmitEvent(spec.CanonicalID, p.Stage, isStageBoundary) {
					c.Events.Publish(event.DomainJob)
				}
			},
		})

		m.mu.Lock()
		delete(m.active, spec.CanonicalID)
		wasCanceled := m.canceled[spec.CanonicalID] || errors.Is(dlErr, context.Canceled) || errors.Is(dlErr, modelstore.ErrInterrupted)
		delete(m.canceled, spec.CanonicalID)
		switch {
		case dlErr == nil:
			m.states[spec.CanonicalID] = ops.ModelDownloadProgressView{
				State:      "committed",
				FilesDone:  len(spec.ExpectedFiles),
				FilesTotal: len(spec.ExpectedFiles),
				BytesDone:  totalBytes,
				BytesTotal: totalBytes,
			}
		case wasCanceled:
			prev := m.states[spec.CanonicalID]
			prev.State = "canceled"
			prev.Error = ""
			m.states[spec.CanonicalID] = prev
		default:
			prev := m.states[spec.CanonicalID]
			prev.State = "failed"
			prev.Error = dlErr.Error()
			m.states[spec.CanonicalID] = prev
		}
		m.mu.Unlock()

		if dlErr == nil {
			c.onModelInstalled(m.rootCtx, spec)
		}
		if c.Events != nil {
			c.Events.Publish(event.DomainJob)
			c.Events.Publish(event.DomainConfig)
		}
	}()

	return ops.ModelDownloadResult{
		Model:       spec.CanonicalID,
		State:       "checking",
		TotalBytes:  totalBytes,
		Downloading: true,
	}, nil
}

func (c *Container) CancelModelDownload(modelIDOrProfile string) (string, bool, error) {
	if c == nil || c.modelDl == nil {
		return "", false, errs.New(errs.CodeUnavailable, "model manager is not initialized")
	}
	spec, ok := modelstore.LookupSpec(strings.TrimSpace(modelIDOrProfile))
	if !ok {
		return "", false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unknown model %q", modelIDOrProfile))
	}

	m := c.modelDl
	m.mu.Lock()
	cancel := m.active[spec.CanonicalID]
	if cancel != nil {
		m.canceled[spec.CanonicalID] = true
		st := m.states[spec.CanonicalID]
		st.State = "canceled"
		st.Error = ""
		m.states[spec.CanonicalID] = st
	}
	m.mu.Unlock()

	if cancel == nil {
		return spec.CanonicalID, false, nil
	}
	cancel()
	return spec.CanonicalID, true, nil
}

func (c *Container) VerifyModel(ctx context.Context, modelIDOrProfile string, fullHash, exposePaths bool) (ops.ModelVerifyResult, error) {
	if c == nil {
		return ops.ModelVerifyResult{}, errs.New(errs.CodeUnavailable, "container is not initialized")
	}
	vaultRoot := c.resolveModelsVaultRoot()
	rep, err := modelstore.VerifyInstalledContext(ctx, vaultRoot, strings.TrimSpace(modelIDOrProfile), fullHash)
	if errors.Is(err, context.Canceled) {
		return ops.ModelVerifyResult{}, errs.Wrap(errs.CodeCanceled, "model verification canceled", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ops.ModelVerifyResult{}, errs.Wrap(errs.CodeTimeout, "model verification timed out", err)
	}
	if errors.Is(err, modelstore.ErrUnsupportedModel) {
		return ops.ModelVerifyResult{}, errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	}
	errMsg := rep.Error
	if errMsg == "" && err != nil {
		errMsg = err.Error()
	}
	if err == nil && rep.Installed && rep.Verified {
		// Only a model that was recorded as missing needs adopting, and that
		// runs in the background so verify returns promptly.
		c.adoptInstalledBuiltinModel()
	}
	return ops.ModelVerifyResult{
		Model:         rep.ModelID,
		Installed:     rep.Installed,
		Verified:      rep.Verified,
		VerifiedFiles: rep.VerifiedFiles,
		ExpectedFiles: rep.ExpectedFiles,
		FastMemoUsed:  rep.FastMemoUsed,
		Error:         sanitizeModelError(errMsg, vaultRoot, exposePaths),
	}, nil
}

func (c *Container) TriggerEmbeddingReindex(ctx context.Context) (ops.ModelReindexResult, error) {
	if c == nil {
		return ops.ModelReindexResult{}, errs.New(errs.CodeUnavailable, "container is not initialized")
	}
	if c.Config != nil {
		svc := c.Config.Snapshot().Config.Services
		embTarget := config.ResolveEmbeddingTarget(svc)
		if embTarget.Enabled && embTarget.Provider == "builtin" {
			_, _, modelName, _ := resolveEffectiveEmbeddingConfig(svc.Embedding)
			if modelName != "" {
				if _, lErr := modelstore.CheckPreparedLocal(c.resolveModelsVaultRoot(), modelName, false); lErr != nil {
					return ops.ModelReindexResult{}, errs.Wrap(errs.CodeConfirmationRequired, "built-in embedding model is not installed; download with consent before re-indexing", lErr)
				}
			}
		}
	}
	if err := c.configureEmbedder(ctx); err != nil {
		return ops.ModelReindexResult{}, errs.Wrap(errs.CodeInternal, "reconfigure embedder", err)
	}
	if err := c.rebuildSearcher(ctx); err != nil {
		return ops.ModelReindexResult{}, errs.Wrap(errs.CodeInternal, "rebuild searcher", err)
	}

	idxBefore, _ := c.embeddingIndexStatus(ctx)
	if idxBefore.TotalChunks == 0 {
		return ops.ModelReindexResult{
			Enqueued:         false,
			TargetModelID:    idxBefore.ConfiguredModelID,
			PendingEmbedJobs: idxBefore.PendingEmbedJobs,
		}, nil
	}

	enqueued := false
	if c.Sched != nil && !c.readOnly {
		if n, err := c.Sched.RequeueSkippedByKind(ctx, model.JobEmbed); err == nil && n > 0 {
			enqueued = true
		}
		c.mu.RLock()
		specPtr := c.embedSpec
		prio := c.backgroundEmbedPriority()
		if c.targetModelID != "" {
			prio = sched.PriorityLow
		}
		c.mu.RUnlock()
		if specPtr != nil {
			if err := c.enqueueMissingEmbedJobs(ctx, *specPtr, prio); err != nil {
				return ops.ModelReindexResult{}, errs.Wrap(errs.CodeInternal, "enqueue missing embed jobs", err)
			}
		}
	}

	idxStatus, err := c.embeddingIndexStatus(ctx)
	if err != nil {
		return ops.ModelReindexResult{}, err
	}
	targetID := idxStatus.TargetModelID
	if targetID == "" {
		targetID = idxStatus.ConfiguredModelID
	}
	return ops.ModelReindexResult{
		Enqueued:         enqueued || idxStatus.PendingEmbedJobs > 0,
		TargetModelID:    targetID,
		PendingEmbedJobs: idxStatus.PendingEmbedJobs,
	}, nil
}

// onModelInstalled makes a model whose files are now on disk take effect: it
// reconfigures the matching embedder or reranker, rebuilds the searcher,
// requeues embed jobs that ended as skipped, and backfills every paper that
// lacks current vectors. It is idempotent, so the download completion, the
// already-installed shortcut, model verification and the periodic watcher can
// all call it (spec §9.4 model lifecycle: install -> embeddings follow).
func (c *Container) onModelInstalled(ctx context.Context, spec modelstore.ModelSpec) {
	if c == nil || c.isClosed() {
		return
	}
	if spec.Kind == modelstore.KindEmbedding {
		_ = c.configureEmbedder(ctx)
	} else if spec.Kind == modelstore.KindReranker {
		_ = c.configureReranker(ctx)
	}
	_ = c.rebuildSearcher(ctx)
	if c.Sched != nil && !c.readOnly {
		_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobEmbed)
		if spec.Kind == modelstore.KindEmbedding {
			c.mu.RLock()
			specPtr := c.embedSpec
			prio := c.backgroundEmbedPriority()
			if c.targetModelID != "" {
				prio = sched.PriorityLow
			}
			c.mu.RUnlock()
			if specPtr != nil && specPtr.Provider == "builtin" && strings.EqualFold(specPtr.Name, spec.CanonicalID) {
				_ = c.enqueueMissingEmbedJobs(ctx, *specPtr, prio)
			}
		}
	}
	if c.ServiceMgr != nil {
		c.ServiceMgr.ProbeAll(ctx)
	}
}

// backgroundCtx returns the model manager's root context when available so
// follow-up work outlives a short request context.
func (c *Container) backgroundCtx(fallback context.Context) context.Context {
	if c != nil && c.modelDl != nil && c.modelDl.rootCtx != nil {
		return c.modelDl.rootCtx
	}
	return fallback
}

// builtinModelNowInstalled reports whether the cached "built-in model missing"
// flag is set although the model files are on disk, e.g. after an offline
// `armari embed import` by another process. It returns the model spec to adopt.
func (c *Container) builtinModelNowInstalled() (modelstore.ModelSpec, bool) {
	if c == nil || !c.builtinEmbedModelMissing() {
		return modelstore.ModelSpec{}, false
	}
	c.mu.RLock()
	name := c.builtinModelMissingName
	c.mu.RUnlock()
	spec, ok := modelstore.LookupSpec(name)
	if !ok || !spec.Preparable {
		return modelstore.ModelSpec{}, false
	}
	if _, err := modelstore.CheckPreparedLocal(c.resolveModelsVaultRoot(), spec.CanonicalID, false); err != nil {
		return modelstore.ModelSpec{}, false
	}
	return spec, true
}

// adoptInstalledBuiltinModel runs onModelInstalled when the built-in model was
// recorded as missing but its files are now on disk. The adoption runs in the
// background (callers such as the periodic watcher must not block).
func (c *Container) adoptInstalledBuiltinModel() bool {
	spec, ok := c.builtinModelNowInstalled()
	if !ok {
		return false
	}
	if c.modelDl != nil {
		return c.modelDl.startTracked(func(bgCtx context.Context) {
			c.onModelInstalled(bgCtx, spec)
		})
	}
	ctx := c.backgroundCtx(context.Background())
	go c.onModelInstalled(ctx, spec)
	return true
}

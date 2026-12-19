package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
)

// EmbedJobArgs aliases the canonical River embedding job payload in sched.
type EmbedJobArgs = pipeline.EmbedJobArgs

// ReconcileEmbedArgs aliases the periodic reconcile sweep payload in sched.
type ReconcileEmbedArgs = pipeline.ReconcileEmbedArgs

type embedWorker struct {
	river.WorkerDefaults[EmbedJobArgs]
	c *Container
}

func (w *embedWorker) Work(ctx context.Context, job *river.Job[EmbedJobArgs]) error {
	return w.c.runSchedEmbedStage(ctx, job)
}

type reconcileEmbedWorker struct {
	river.WorkerDefaults[ReconcileEmbedArgs]
	c *Container
}

func (w *reconcileEmbedWorker) Work(ctx context.Context, job *river.Job[ReconcileEmbedArgs]) error {
	return w.c.reconcileMissingEmbeddings(ctx, job)
}

func (c *Container) initScheduler(ctx context.Context, readOnly bool) (*sched.Scheduler, error) {
	periodic := []*river.PeriodicJob{
		river.NewPeriodicJob(
			river.PeriodicInterval(5*time.Minute),
			func() (river.JobArgs, *river.InsertOpts) {
				ctx, cancel := context.WithTimeout(context.Background(), periodicCheckTimeout)
				defer cancel()
				if !c.reconcileEmbedHasWork(ctx) {
					return nil, nil
				}
				return ReconcileEmbedArgs{}, nil
			},
			&river.PeriodicJobOpts{ID: "reconcile_embed"},
		),
		// Model files can appear out of band (`armari embed import` runs in
		// another process); notice that quickly and start the embeddings.
		river.NewPeriodicJob(
			river.PeriodicInterval(modelWatchInterval),
			func() (river.JobArgs, *river.InsertOpts) {
				c.adoptInstalledBuiltinModel()
				return nil, nil
			},
			&river.PeriodicJobOpts{ID: "embed_model_watch"},
		),
		river.NewPeriodicJob(
			river.PeriodicInterval(pipeline.SubscriptionScheduleInterval),
			func() (river.JobArgs, *river.InsertOpts) {
				ctx, cancel := context.WithTimeout(context.Background(), periodicCheckTimeout)
				defer cancel()
				if !c.subscriptionScheduleHasWork(ctx) {
					return nil, nil
				}
				return pipeline.SubscriptionScheduleJobArgs{}, nil
			},
			&river.PeriodicJobOpts{ID: "subscription_schedule"},
		),
		river.NewPeriodicJob(
			river.PeriodicInterval(pipeline.PreprintRecheckInterval),
			startupDelayed(func() river.JobArgs { return pipeline.PreprintRecheckJobArgs{} }),
			&river.PeriodicJobOpts{ID: "preprint_recheck", RunOnStart: true},
		),
		river.NewPeriodicJob(
			river.PeriodicInterval(pipeline.RetractionSweepInterval),
			startupDelayed(func() river.JobArgs { return pipeline.RetractionCheckJobArgs{} }),
			&river.PeriodicJobOpts{ID: "retraction_check", RunOnStart: true},
		),
	}

	s, err := sched.Open(ctx, sched.Config{
		Writer:       c.DB.Writer(),
		Reader:       c.DB.Reader(),
		WithTx:       c.DB.WithTx,
		ReadOnly:     readOnly,
		Queues:       c.parseQueues(readOnly),
		PeriodicJobs: periodic,
		Logger:       c.loggerVal,
		EventSink: sched.EventSinkFunc(func(ev sched.ProgressBatchEvent) {
			if c.callbacks.OnJobsProgress == nil {
				return
			}
			c.callbacks.OnJobsProgress(schedBatchToModelProgress(ev))
		}),
	})
	if err != nil {
		return nil, err
	}
	if !readOnly {
		if c.DB != nil && c.DB.Writer() != nil {
			if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, cErr := pipeline.CleanupRetiredJobsTx(ctx, tx)
				return cErr
			}); err != nil {
				c.logger().Warn("wire: cleanup retired chunk jobs failed", "error", err)
			}
		}
		s.Pool().SetLimit("scrape", 3)
		s.Pool().SetLimit("fetch_pdf", 3)
		s.Pool().SetLimit("openalex", 2)
		s.Pool().SetLimit("semanticscholar", 1)
		s.Pool().SetLimit("sync", 1)
		if err := registerAllStageWorkers(s, c); err != nil {
			return nil, err
		}
		if c.DB != nil {
			c.unsubCommitHook = c.DB.OnTxDone(s.NotifyTxDone)
		}
	}
	return s, nil
}

// parseQueues sizes the queues from runtime.parse_concurrency and
// runtime.parse_remote_concurrency. The lane sizes are fixed when the scheduler
// opens, so a change in settings applies after a restart. nil (the defaults)
// for a read-only client, which runs no workers.
func (c *Container) parseQueues(readOnly bool) map[string]river.QueueConfig {
	if readOnly || c.Config == nil {
		return nil
	}
	rt := c.Config.Snapshot().Config.Runtime
	return sched.QueuesWithParse(rt.ParseConcurrency, rt.ParseRemoteConcurrency)
}

// periodicCheckTimeout bounds the idle checks that run inside River's periodic
// constructors, which must not block; on timeout the checks fail open.
const periodicCheckTimeout = 5 * time.Second

// modelWatchInterval is how often the built-in model watcher checks the disk
// while the model is recorded as missing (no I/O once it is installed).
const modelWatchInterval = 20 * time.Second

// Periodic constructors return nil args (River skips the insert) when a tick
// would be a no-op, so idle libraries do not fill the Jobs panel with empty
// maintenance rows.

// subscriptionScheduleHasWork reports whether any enabled subscription is due.
func (c *Container) subscriptionScheduleHasWork(ctx context.Context) bool {
	if c.Subscriptions == nil {
		return false
	}
	subs, err := c.Subscriptions.List(ctx)
	if err != nil {
		return true // let the worker surface the error
	}
	nowMs := time.Now().UnixMilli()
	for _, sub := range subs {
		if subscription.IsDue(sub, nowMs) {
			return true
		}
	}
	return false
}

// reconcileEmbedHasWork reports whether semantic indexing is enabled, an
// embedder is configured, and some paper lacks a current embedding.
func (c *Container) reconcileEmbedHasWork(ctx context.Context) bool {
	c.mu.RLock()
	emb := c.embedder
	specPtr := c.embedSpec
	rawURL := c.embedURL
	c.mu.RUnlock()
	if emb == nil || specPtr == nil || c.Sched == nil || c.DB == nil {
		return false
	}
	if !pipeline.IsSemanticEnabled(ctx, c.DB.Reader()) {
		return false
	}
	spec := *specPtr
	if targetID, ok, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel); err == nil && ok && strings.TrimSpace(targetID) != "" {
		spec.ID = strings.TrimSpace(targetID)
	}
	if spec.Provider == "builtin" {
		if c.builtinEmbedModelMissing() {
			return false
		}
	} else {
		// Mirror the worker: a privacy-blocked remote embedder would only make a no-op job.
		var u *url.URL
		if strings.TrimSpace(rawURL) != "" {
			parsed, err := url.Parse(rawURL)
			if err != nil {
				return false
			}
			u = parsed
		}
		if err := c.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindEmbed, Source: spec.Provider}, u); err != nil {
			return false
		}
	}
	work, err := c.anyEmbedWorkSQLWithURL(ctx, spec, rawURL)
	if err != nil {
		return true
	}
	return work
}

func registerAllStageWorkers(s *sched.Scheduler, c *Container) error {
	workers := []func() error{
		func() error { return sched.Register(s, &embedWorker{c: c}) },
		func() error { return sched.Register(s, &reconcileEmbedWorker{c: c}) },
		func() error { return c.pipelineStages().Register(s) },
		func() error { return sched.Register(s, &graphExpandWorker{c: c}) },
		func() error { return sched.Register(s, &syncWorker{c: c}) },
		func() error { return sched.Register(s, &importZoteroWorker{c: c}) },
	}
	for _, fn := range workers {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

func schedBatchToModelProgress(ev sched.ProgressBatchEvent) JobsProgressEvent {
	out := JobsProgressEvent{
		Type: ev.Type,
		Stats: model.JobStats{
			Queued:   ev.Stats.Available + ev.Stats.Scheduled + ev.Stats.Retryable + ev.Stats.Pending,
			Running:  ev.Stats.Running,
			Done:     ev.Stats.Completed,
			Failed:   ev.Stats.Discarded,
			Skipped:  ev.Stats.Skipped,
			Canceled: ev.Stats.Cancelled,
			Total:    ev.Stats.Total,
			Paused:   ev.Stats.Paused,
		},
		Timestamp: ev.TimestampMS,
	}
	out.Subjects = append(out.Subjects, ev.JobIDs...)
	for _, p := range ev.PaperIDs {
		out.Subjects = append(out.Subjects, "paper:"+p)
	}
	if ev.LatestJob != nil {
		j := schedViewToModel(*ev.LatestJob)
		out.Job = &j
		if ev.LatestJob.EventKind != "" {
			out.Type = ev.LatestJob.EventKind
		}
	}
	return out
}

// SchedViewToModel converts a sched.JobView into a transport/UI model.Job.
func SchedViewToModel(v sched.JobView) model.Job {
	return schedViewToModel(v)
}

func schedViewToModel(v sched.JobView) model.Job {
	return model.Job{
		ID:         fmt.Sprintf("river:%d", v.ID),
		Kind:       v.Kind,
		PaperID:    v.PaperID,
		Status:     sched.StateToUI(v.State, v.ErrorClass),
		Priority:   v.Priority,
		Attempts:   v.Attempt,
		Error:      firstNonEmpty(v.SkipReason, v.LastError, ""),
		ErrorClass: v.ErrorClass,
		CreatedAt:  v.CreatedAt,
		StartedAt:  v.AttemptedAt,
		FinishedAt: v.FinalizedAt,
	}
}

// StartSched starts the River-backed scheduler if configured, clearing any
// stale non-user queue pauses left by a previous session while preserving an
// explicit user pause.
func (c *Container) StartSched(ctx context.Context) error {
	if c == nil || c.Sched == nil {
		return nil
	}
	if err := c.Sched.Start(ctx); err != nil {
		return err
	}
	userPaused, err := c.Sched.IsUserPaused(ctx)
	if err != nil {
		return err
	}
	if !userPaused {
		if err := c.Sched.ResumeAllQueues(ctx); err != nil {
			return err
		}
	}
	return nil
}

// EnqueueEmbed enqueues an embedding job on the River-backed scheduler.
func (c *Container) EnqueueEmbed(ctx context.Context, args EmbedJobArgs, priority int, resetCancel bool) (sched.JobView, error) {
	if c == nil || c.Sched == nil {
		return sched.JobView{}, errors.New("wire: scheduler not initialized")
	}
	if resetCancel && args.PaperID != "" {
		_ = c.ClearEmbedDisposition(ctx, args.PaperID, args.ModelID)
	}
	opts := args.InsertOpts()
	opts.Priority = resolveRiverEmbedPriority(priority, c.backgroundEmbedPriority())
	res, err := sched.Enqueue(ctx, c.Sched, args, sched.JobMeta{
		PaperID:          args.PaperID,
		DocKey:           args.PaperID,
		ResetPaperCancel: resetCancel,
	}, &opts)
	if err != nil {
		return sched.JobView{}, err
	}
	return c.Sched.GetJob(ctx, res.Job.ID)
}

// EnqueueEmbedTx enqueues an embedding job on the River-backed scheduler inside tx.
func (c *Container) EnqueueEmbedTx(ctx context.Context, tx *sql.Tx, args EmbedJobArgs, priority int) error {
	if c == nil || c.Sched == nil {
		return errors.New("wire: scheduler not initialized")
	}
	opts := args.InsertOpts()
	opts.Priority = resolveRiverEmbedPriority(priority, c.backgroundEmbedPriority())
	_, err := sched.EnqueueTx(ctx, tx, c.Sched, args, sched.JobMeta{
		PaperID: args.PaperID,
		DocKey:  args.PaperID,
	}, &opts)
	return err
}

// ClearEmbedDisposition removes stored terminal-failure disposition records for
// paperID (all models when modelID == "") so manual retry or re-enqueue runs again.
func (c *Container) ClearEmbedDisposition(ctx context.Context, paperID, modelID string) error {
	if c == nil || c.DB == nil || paperID == "" {
		return nil
	}
	return c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if modelID != "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM sched_embed_dispositions WHERE paper_id = ? AND model_id = ?`, paperID, modelID)
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sched_embed_dispositions WHERE paper_id = ?`, paperID)
		return err
	})
}

func (c *Container) runSchedEmbedStage(ctx context.Context, job *river.Job[EmbedJobArgs]) error {
	c.mu.RLock()
	emb := c.embedder
	specPtr := c.embedSpec
	rawURL := c.embedURL
	c.mu.RUnlock()

	if emb == nil || specPtr == nil {
		return sched.SkipError("embedding service not configured")
	}
	if c.DB != nil && !pipeline.IsSemanticEnabled(ctx, c.DB.Reader()) {
		return sched.SkipError("semantic indexing disabled for library")
	}
	origSpec := *specPtr
	spec := origSpec

	paperID := strings.TrimSpace(job.Args.PaperID)
	if paperID == "" {
		return sched.PermanentError(errors.New("embed: paper_id is required"))
	}
	if c.isTargetModelSuperseded(job.Args.ModelID) {
		return nil
	}

	paper, err := c.Library.GetPaper(ctx, paperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return nil
		}
		return sched.TransientError(err)
	}

	var u *url.URL
	if strings.TrimSpace(rawURL) != "" {
		u, err = url.Parse(rawURL)
		if err != nil {
			return sched.NeedsUserError(fmt.Errorf("embed: invalid service URL: %w", err))
		}
	}
	reqMeta := privacy.RequestMeta{
		Kind:    privacy.KindEmbed,
		PaperID: paper.ID,
		Private: paper.Private,
		Source:  spec.Provider,
	}
	if spec.Provider != "builtin" {
		if err := c.Privacy.Check(reqMeta, u); err != nil {
			if errors.Is(err, privacy.ErrPrivatePaper) {
				c.tryCompleteModelSwitchAfterSkip(ctx, job, paper.ID, rawURL, spec)
			}
			return sched.SkipError(err.Error())
		}
	}
	reqCtx := privacy.WithRequestMeta(ctx, reqMeta)

	inp, err := BuildPaperEmbeddingInput(ctx, c.DB.Reader(), paper.ID)
	if err != nil {
		return sched.TransientError(err)
	}
	if !inp.HasContent {
		return nil
	}

	// Snapshot the submitted input fingerprint and config generation BEFORE any HTTP
	// call so in-flight paper or credential edits remain distinguishable on failure.
	submittedFP := inp.Fingerprint
	submittedConfigGen := c.currentEmbedConfigGen(ctx, spec)

	// Bind job priority onto reqCtx so privacyEmbedder acquires/releases
	// c.Sched.Pool() per outbound HTTP call (tags/show/embed) without deadlocking
	// or holding slots across SQLite queries (#6).
	reqCtx = sched.WithPriority(reqCtx, job.Priority)

	if vr, ok := emb.(interface {
		ResolveVersion(context.Context) (embed.ModelSpec, error)
	}); ok {
		resolved, verErr := vr.ResolveVersion(reqCtx)
		if verErr != nil {
			classified := c.classifySchedEmbedErr(spec.Provider, verErr)
			c.maybeRecordTerminalDisposition(ctx, job, paper.ID, rawURL, spec, submittedConfigGen, submittedFP, classified)
			if errors.Is(verErr, privacy.ErrPrivatePaper) {
				c.tryCompleteModelSwitchAfterSkip(ctx, job, paper.ID, rawURL, spec)
			}
			return classified
		}
		if resolved.ID != "" {
			spec = resolved
			submittedConfigGen = c.currentEmbedConfigGen(ctx, spec)
		}
	}

	ih := spec.DocumentInputHash(inp.Text)

	var existingHash string
	hasExisting := false
	err = c.DB.Reader().QueryRowContext(ctx, `
		SELECT input_hash
		FROM paper_embeddings
		WHERE paper_id = ? AND model_id = ?
	`, paper.ID, spec.ID).Scan(&existingHash)
	if err == nil {
		hasExisting = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return sched.TransientError(fmt.Errorf("embed: query existing hash: %w", err))
	}

	var qVec []int8
	if !hasExisting || existingHash != ih {
		vecs, embErr := emb.EmbedDocuments(reqCtx, []string{inp.Text})
		if embErr != nil {
			classified := c.classifySchedEmbedErr(spec.Provider, embErr)
			c.maybeRecordTerminalDisposition(ctx, job, paper.ID, rawURL, spec, submittedConfigGen, submittedFP, classified)
			if errors.Is(embErr, privacy.ErrPrivatePaper) {
				c.tryCompleteModelSwitchAfterSkip(ctx, job, paper.ID, rawURL, spec)
			}
			return classified
		}
		if len(vecs) != 1 {
			return sched.TransientError(fmt.Errorf("embed: expected 1 vector, got %d", len(vecs)))
		}
		qVec = embed.QuantizeInt8(vecs[0])
	}

	// All DB mutations (model resolution, paper embedding upsert, disposition
	// clearing, target promotion, and River job completion) occur atomically inside
	// a single fenced tx (M-A-17, M-A-18).
	var inputChangedInFlight bool
	if err := sched.CompleteTx(ctx, c.Sched, job, paper.ID, func(tx *sql.Tx) error {
		if err := ensureEmbeddingModelRowTx(ctx, tx, spec); err != nil {
			return err
		}
		if spec.ID != origSpec.ID {
			if err := c.applyResolvedSpecTx(ctx, tx, rawURL, origSpec, spec); err != nil {
				return err
			}
		}
		nowMS := time.Now().UnixMilli()
		if inp.MaxUpdatedAt > nowMS {
			nowMS = inp.MaxUpdatedAt
		}
		if len(qVec) > 0 {
			if err := vindex.UpsertPaperEmbedding(ctx, tx, paper.ID, spec.ID, ih, qVec, nowMS); err != nil {
				return fmt.Errorf("upsert paper embedding %s: %w", paper.ID, err)
			}
		} else if hasExisting {
			if _, err := tx.ExecContext(ctx, `
				UPDATE paper_embeddings
				SET updated_at = ?
				WHERE paper_id = ? AND model_id = ? AND updated_at < ?
			`, nowMS, paper.ID, spec.ID, nowMS); err != nil {
				return fmt.Errorf("touch paper embedding updated_at %s: %w", paper.ID, err)
			}
		}
		curInp, curErr := BuildPaperEmbeddingInput(ctx, tx, paper.ID)
		if curErr == nil && curInp.HasContent && curInp.Fingerprint != inp.Fingerprint {
			inputChangedInFlight = true
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sched_embed_dispositions WHERE paper_id = ? AND model_id = ?`, paper.ID, spec.ID); err != nil {
			return fmt.Errorf("clear embed disposition: %w", err)
		}
		promoted, err := c.maybeCompleteModelSwitchTx(ctx, tx, rawURL, spec, job.ID)
		if err != nil {
			return err
		}
		if !promoted && len(qVec) > 0 {
			var isActive int
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM embedding_models WHERE id = ? AND active = 1)`, spec.ID).Scan(&isActive); err != nil {
				return fmt.Errorf("check active embedding model %q: %w", spec.ID, err)
			}
			if isActive != 0 {
				if err := bumpMetaGenTx(ctx, tx, "embeddings_gen"); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		if errors.Is(err, sched.ErrCanceled) || errors.Is(err, sched.ErrAttemptFenced) {
			return err
		}
		return sched.TransientError(err)
	}

	if len(qVec) > 0 {
		var delta pipeline.VecDelta
		delta.AddUpsert(spec.ID, inp.Seq, qVec)
		delta.Apply(c.vecIndex)
	}

	if inputChangedInFlight {
		_, _ = c.EnqueueEmbed(ctx, EmbedJobArgs{
			PaperID: paper.ID,
			ModelID: spec.ID,
		}, job.Priority, false)
	}

	if err := c.syncEmbedStateFromDB(ctx, spec, rawURL); err != nil {
		c.logger().Debug("wire: post-commit embed state sync warning", "paper_id", paper.ID, "error", err)
	}
	return nil
}

func (c *Container) tryCompleteModelSwitchAfterSkip(
	ctx context.Context,
	job *river.Job[EmbedJobArgs],
	paperID string,
	rawURL string,
	spec embed.ModelSpec,
) {
	if !c.isMigratingTo(spec.ID) || c.Sched == nil || job == nil {
		return
	}
	cl, ok := sched.ClaimFromContext(ctx)
	if !ok || cl.Gen <= 0 {
		return
	}
	var promoted bool
	err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		if fErr := c.Sched.FenceTx(ctx, tx, job.ID, cl.Gen, paperID); fErr != nil {
			return fErr
		}
		var pErr error
		promoted, pErr = c.maybeCompleteModelSwitchTx(ctx, tx, rawURL, spec, job.ID)
		return pErr
	})
	if err == nil && promoted {
		if syncErr := c.syncEmbedStateFromDB(ctx, spec, rawURL); syncErr != nil {
			c.logger().Debug("wire: post-skip embed state sync warning", "paper_id", paperID, "error", syncErr)
		}
	}
}

func (c *Container) maybeRecordTerminalDisposition(
	ctx context.Context,
	job *river.Job[EmbedJobArgs],
	paperID string,
	rawURL string,
	spec embed.ModelSpec,
	configGen, fp string,
	stageErr error,
) {
	var se *sched.StageError
	if !errors.As(stageErr, &se) {
		return
	}
	exhausted := se.Class == sched.ClassTransient && job != nil && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts
	if se.Class != sched.ClassNeedsUser && se.Class != sched.ClassPermanent && !exhausted {
		return
	}
	cl, ok := sched.ClaimFromContext(ctx)
	if !ok || cl.Gen <= 0 {
		return
	}
	dispClass := string(se.Class)
	nowMS := time.Now().UnixMilli()
	var promoted bool
	err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		if fErr := c.Sched.FenceTx(ctx, tx, job.ID, cl.Gen, paperID); fErr != nil {
			return fErr
		}
		if err := ensureEmbeddingModelRowTx(ctx, tx, spec); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sched_embed_dispositions (
				paper_id, model_id, config_gen, input_fingerprint, error_class, last_error, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(paper_id, model_id) DO UPDATE SET
				config_gen = excluded.config_gen,
				input_fingerprint = excluded.input_fingerprint,
				error_class = excluded.error_class,
				last_error = excluded.last_error,
				updated_at = excluded.updated_at
		`, paperID, spec.ID, configGen, fp, dispClass, stageErr.Error(), nowMS); err != nil {
			return err
		}
		var pErr error
		promoted, pErr = c.maybeCompleteModelSwitchTx(ctx, tx, rawURL, spec, job.ID)
		return pErr
	})
	if err == nil && promoted {
		if syncErr := c.syncEmbedStateFromDB(ctx, spec, rawURL); syncErr != nil {
			c.logger().Debug("wire: post-disposition embed state sync warning", "paper_id", paperID, "error", syncErr)
		}
	}
}

func (c *Container) classifySchedEmbedErr(provider string, err error) error {
	if errors.Is(err, embedlife.ErrRetired) || errors.Is(err, embed.ErrEmbedderClosed) {
		return sched.DeferError(25*time.Millisecond, err)
	}
	if errors.Is(err, privacy.ErrDenied) || errors.Is(err, modelstore.ErrNotInstalled) {
		return sched.SkipError(err.Error())
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	var pausedErr *sched.PoolPausedError
	if errors.As(err, &pausedErr) {
		return sched.DeferError(pausedErr.RetryAfter, pausedErr)
	}
	var embedErr *embed.Error
	if errors.As(err, &embedErr) && embedErr.StatusCode == 429 {
		delay := embedErr.RetryAfter
		if delay <= 0 {
			delay = sched.DefaultProviderPause
		}
		if c.Sched != nil {
			c.Sched.Pool().Pause(provider, delay)
		}
		return sched.DeferError(delay, err)
	}
	switch embed.ClassifyError(err) {
	case model.ErrTransient:
		return sched.TransientError(err)
	case model.ErrNeedsUser:
		return sched.NeedsUserError(err)
	default:
		return sched.PermanentError(err)
	}
}

func (c *Container) reconcileMissingEmbeddings(ctx context.Context, job *river.Job[ReconcileEmbedArgs]) error {
	c.mu.RLock()
	emb := c.embedder
	specPtr := c.embedSpec
	rawURL := c.embedURL
	c.mu.RUnlock()

	if emb == nil || specPtr == nil || c.Sched == nil {
		return nil
	}
	if c.DB != nil && !pipeline.IsSemanticEnabled(ctx, c.DB.Reader()) {
		return nil
	}
	spec := *specPtr

	if targetID, ok, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel); err == nil && ok && strings.TrimSpace(targetID) != "" {
		spec.ID = strings.TrimSpace(targetID)
	}

	if spec.Provider == "builtin" {
		if c.builtinEmbedModelMissing() {
			return nil
		}
	} else {
		var u *url.URL
		if strings.TrimSpace(rawURL) != "" {
			var err error
			u, err = url.Parse(rawURL)
			if err != nil {
				return nil
			}
		}
		if err := c.Privacy.Check(privacy.RequestMeta{
			Kind:   privacy.KindEmbed,
			Source: spec.Provider,
		}, u); err != nil {
			return nil
		}
	}

	var parentJobID, parentClaimGen int64
	if job != nil && job.ID > 0 {
		cl, ok := sched.ClaimFromContext(ctx)
		if !ok || cl.Gen <= 0 {
			return sched.ErrAttemptFenced
		}
		parentJobID = job.ID
		parentClaimGen = cl.Gen
	}
	return c.enqueueMissingEmbedJobsForClaimWithURL(ctx, parentJobID, parentClaimGen, spec, rawURL, sched.PriorityLow)
}

func (c *Container) knownEmbedSpecsTx(ctx context.Context, tx *sql.Tx) []embed.ModelSpec {
	var specs []embed.ModelSpec
	seen := make(map[string]bool)

	c.mu.RLock()
	if c.embedSpec != nil {
		specs = append(specs, *c.embedSpec)
		seen[c.embedSpec.ID] = true
	}
	if c.servingSpec != nil && !seen[c.servingSpec.ID] {
		specs = append(specs, *c.servingSpec)
		seen[c.servingSpec.ID] = true
	}
	c.mu.RUnlock()

	rows, err := tx.QueryContext(ctx, `SELECT id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction FROM embedding_models`)
	if err != nil {
		return specs
	}
	defer rows.Close()

	for rows.Next() {
		var id, provider, name, quant, qi string
		var nativeDim, dim int
		var suppTrunc int
		if err := rows.Scan(&id, &provider, &name, &nativeDim, &dim, &suppTrunc, &quant, &qi); err != nil {
			continue
		}
		if seen[id] {
			continue
		}
		trunc := suppTrunc != 0
		resolved, err := embed.ResolveModel(embed.ModelConfig{
			Provider:           provider,
			Name:               name,
			NativeDim:          nativeDim,
			Dim:                dim,
			SupportsTruncation: &trunc,
			QueryInstruction:   &qi,
			Quantization:       quant,
		})
		if err == nil {
			resolved.ID = id
			specs = append(specs, resolved)
			seen[id] = true
		}
	}
	return specs
}

// startupSweepDelay keeps the run-on-start sweeps out of the way of start-up work.
const startupSweepDelay = 90 * time.Second

// startupDelayed builds a periodic job constructor whose first insert (the
// run-on-start one) is scheduled startupSweepDelay later. River keeps periodic
// schedules in memory only, so without a run on start a desktop app that is
// restarted more often than the interval would never run the sweep.
func startupDelayed(args func() river.JobArgs) func() (river.JobArgs, *river.InsertOpts) {
	var first atomic.Bool
	return func() (river.JobArgs, *river.InsertOpts) {
		if first.CompareAndSwap(false, true) {
			return args(), &river.InsertOpts{ScheduledAt: time.Now().Add(startupSweepDelay)}
		}
		return args(), nil
	}
}

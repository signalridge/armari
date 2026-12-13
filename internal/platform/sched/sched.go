package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
)

// ActiveUniqueStates is the set of non-finalized River job states used for
// active-job deduplication so completed/cancelled/discarded jobs can be re-enqueued.
var ActiveUniqueStates = []rivertype.JobState{
	rivertype.JobStateAvailable,
	rivertype.JobStatePending,
	rivertype.JobStateRunning,
	rivertype.JobStateRetryable,
	rivertype.JobStateScheduled,
}

// Scheduler wraps a River client on SQLite (riversqlite) with attempt fencing,
// per-document serialization, per-paper final cancellation, provider pooling,
// and coalescing progress notifications.
type Scheduler struct {
	cfg           Config
	writer        *sql.DB
	reader        *sql.DB
	driver        *riversqlite.Driver
	wrappedDriver *fencedDriver
	workers       *river.Workers
	client        *river.Client[*sql.Tx]
	docLock       *DocLocker
	pool          *ProviderPool
	coalescer     *ProgressCoalescer
	wakeCh        chan struct{}
	listenerPolls atomic.Int64
	inFlight      atomic.Int64

	mu                 sync.Mutex
	started            bool
	subCancel          context.CancelFunc
	subDone            chan struct{}
	activeCancels      map[int64]context.CancelFunc
	jobClaims          map[any]Claim
	pendingCompletions map[int64][]Claim
	pendingTxQueues    map[*sql.Tx][]string
	pendingTxNotify    map[*sql.Tx]struct{}
	readyQueues        map[string]struct{}
}

// Open initializes a Scheduler over cfg.Writer (and optional cfg.Reader),
// running River's SQLite migrations when !cfg.ReadOnly.
func Open(ctx context.Context, cfg Config) (*Scheduler, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Writer == nil {
		return nil, errors.New("sched: Writer *sql.DB is required")
	}
	if cfg.Reader == nil {
		cfg.Reader = cfg.Writer
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.FetchPollInterval <= 0 {
		cfg.FetchPollInterval = DefaultFetchPollInterval
	}
	if cfg.FetchCooldown <= 0 {
		cfg.FetchCooldown = DefaultFetchCooldown
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = DefaultJobTimeout
	}
	if cfg.RescueStuckJobsAfter <= 0 {
		cfg.RescueStuckJobsAfter = max(DefaultRescueStuckJobsAfter, cfg.JobTimeout+time.Minute)
	}
	if cfg.RescueStuckJobsAfter <= cfg.JobTimeout {
		cfg.RescueStuckJobsAfter = cfg.JobTimeout + time.Minute
	}
	if cfg.SoftStopTimeout <= 0 {
		cfg.SoftStopTimeout = DefaultSoftStopTimeout
	}
	if cfg.RetryBaseBackoff <= 0 {
		cfg.RetryBaseBackoff = DefaultRetryBaseBackoff
	}
	if cfg.RetryMaxBackoff <= 0 {
		cfg.RetryMaxBackoff = DefaultRetryMaxBackoff
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}

	driver := riversqlite.New(cfg.Writer)
	if !cfg.ReadOnly {
		migrator, err := rivermigrate.New(driver, &rivermigrate.Config{
			Logger: cfg.Logger,
		})
		if err != nil {
			return nil, fmt.Errorf("sched: init river migrator: %w", err)
		}
		if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
			return nil, fmt.Errorf("sched: migrate river schema: %w", err)
		}
	}

	workers := river.NewWorkers()
	queues := cfg.Queues
	if len(queues) == 0 && !cfg.ReadOnly {
		queues = DefaultQueues()
	}

	s := &Scheduler{
		cfg:                cfg,
		writer:             cfg.Writer,
		reader:             cfg.Reader,
		driver:             driver,
		workers:            workers,
		docLock:            NewDocLocker(),
		pool:               NewProviderPool(1, cfg.DefaultProviderPause),
		wakeCh:             make(chan struct{}, 1),
		activeCancels:      make(map[int64]context.CancelFunc),
		jobClaims:          make(map[any]Claim),
		pendingCompletions: make(map[int64][]Claim),
		pendingTxQueues:    make(map[*sql.Tx][]string),
		pendingTxNotify:    make(map[*sql.Tx]struct{}),
		readyQueues:        make(map[string]struct{}),
	}
	s.wrappedDriver = newFencedDriver(driver, s)

	s.coalescer = NewProgressCoalescer(
		cfg.EventSink,
		cfg.CoalesceWindow,
		s.Stats,
	)

	periodicJobs := append([]*river.PeriodicJob(nil), cfg.PeriodicJobs...)
	if !cfg.ReadOnly {
		pruneEvery := cfg.PruneInterval
		if pruneEvery <= 0 {
			pruneEvery = DefaultPruneInterval
		}
		if err := river.AddWorkerSafely(workers, &pruneOrphanedJobsWorker{sched: s}); err != nil {
			return nil, fmt.Errorf("sched: register prune worker: %w", err)
		}
		periodicJobs = append(periodicJobs, river.NewPeriodicJob(
			river.PeriodicInterval(pruneEvery),
			func() (river.JobArgs, *river.InsertOpts) {
				return pruneOrphanedJobsArgs{}, &river.InsertOpts{
					Queue:       QueueDefault,
					MaxAttempts: 2,
				}
			},
			&river.PeriodicJobOpts{RunOnStart: false},
		))
	}

	riverCfg := &river.Config{
		FetchPollInterval:    cfg.FetchPollInterval,
		FetchCooldown:        cfg.FetchCooldown,
		JobTimeout:           cfg.JobTimeout,
		RescueStuckJobsAfter: cfg.RescueStuckJobsAfter,
		SoftStopTimeout:      cfg.SoftStopTimeout,
		MaxAttempts:          cfg.MaxAttempts,
		Logger:               cfg.Logger,
		TestOnly:             cfg.TestOnly,
		RetryPolicy: &expRetryPolicy{
			base: cfg.RetryBaseBackoff,
			max:  cfg.RetryMaxBackoff,
		},
	}
	if cfg.ReadOnly {
		riverCfg.SkipUnknownJobCheck = true
		riverCfg.LeaderElectionDisabled = true
	} else {
		riverCfg.Workers = workers
		riverCfg.Queues = queues
		riverCfg.PeriodicJobs = periodicJobs
	}

	client, err := river.NewClient(s.wrappedDriver, riverCfg)
	if err != nil {
		return nil, fmt.Errorf("sched: create river client: %w", err)
	}
	s.client = client
	return s, nil
}

// Client returns the underlying River client.
func (s *Scheduler) Client() *river.Client[*sql.Tx] {
	return s.client
}

// Pool returns the provider concurrency and 429-pause pool.
func (s *Scheduler) Pool() *ProviderPool {
	return s.pool
}

// Reader returns the scheduler's SQLite read handle.
func (s *Scheduler) Reader() *sql.DB {
	if s == nil {
		return nil
	}
	return s.reader
}

// Writer returns the scheduler's SQLite write handle.
func (s *Scheduler) Writer() *sql.DB {
	if s == nil {
		return nil
	}
	return s.writer
}

// Register registers a River worker wrapped with claim registration,
// per-document serialization, cancellation guards, and failure-class mapping.
// Must be called before Start.
func Register[T river.JobArgs](s *Scheduler, worker river.Worker[T]) error {
	if s == nil {
		return errors.New("sched: scheduler is nil")
	}
	if s.cfg.ReadOnly {
		return ErrReadOnly
	}
	if worker == nil {
		return errors.New("sched: worker is nil")
	}
	wrapped := &fencedWorker[T]{
		sched: s,
		inner: worker,
	}
	if err := river.AddWorkerSafely(s.workers, wrapped); err != nil {
		return fmt.Errorf("sched: register worker: %w", err)
	}
	return nil
}

// Start rescues any leftover running rows from a previously killed daemon,
// starts the coalescing event subscriber, and starts the River client.
func (s *Scheduler) Start(ctx context.Context) error {
	if s == nil {
		return errors.New("sched: scheduler is nil")
	}
	if s.cfg.ReadOnly {
		return ErrReadOnly
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return ErrAlreadyStart
	}
	s.started = true
	s.mu.Unlock()

	if _, err := s.RescueOnStartup(ctx); err != nil {
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
		return err
	}

	subCtx, subCancel := context.WithCancel(context.Background())
	subCh, unsub := s.client.Subscribe(
		river.EventKindJobCompleted,
		river.EventKindJobFailed,
		river.EventKindJobCancelled,
		river.EventKindJobSnoozed,
		river.EventKindJobInterrupted,
		river.EventKindQueuePaused,
		river.EventKindQueueResumed,
	)
	subDone := make(chan struct{})
	s.mu.Lock()
	s.subCancel = subCancel
	s.subDone = subDone
	s.mu.Unlock()

	s.coalescer.Start(subCtx)
	go s.pumpRiverEvents(subCtx, subCh, unsub, subDone)

	if err := s.client.Start(ctx); err != nil {
		subCancel()
		<-subDone
		s.coalescer.Stop()
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
		return fmt.Errorf("sched: start river client: %w", err)
	}
	return nil
}

// Stop gracefully stops the River client (falling back to StopAndCancel if ctx
// expires or SoftStopTimeout elapses), drains coalesced progress events, and returns.
func (s *Scheduler) Stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	wasStarted := s.started
	subCancel := s.subCancel
	subDone := s.subDone
	s.mu.Unlock()

	if !wasStarted {
		return nil
	}

	stopErr := s.client.Stop(ctx)
	if stopErr != nil {
		cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.client.StopAndCancel(cancelCtx)
		cancel()
	}

	if subCancel != nil {
		subCancel()
	}
	if subDone != nil {
		<-subDone
	}
	s.coalescer.Stop()

	s.mu.Lock()
	s.started = false
	s.subCancel = nil
	s.subDone = nil
	s.mu.Unlock()

	return stopErr
}

func (s *Scheduler) stageTxQueue(tx *sql.Tx, queue string) {
	if s == nil || tx == nil || queue == "" {
		return
	}
	s.mu.Lock()
	if s.pendingTxQueues == nil {
		s.pendingTxQueues = make(map[*sql.Tx][]string)
	}
	s.pendingTxQueues[tx] = append(s.pendingTxQueues[tx], queue)
	s.mu.Unlock()
}

func (s *Scheduler) stageTxNotified(tx *sql.Tx) {
	if s == nil || tx == nil {
		return
	}
	s.mu.Lock()
	if s.pendingTxNotify == nil {
		s.pendingTxNotify = make(map[*sql.Tx]struct{})
	}
	s.pendingTxNotify[tx] = struct{}{}
	s.mu.Unlock()
}

func (s *Scheduler) notifyCommittedQueues(queues []string) {
	if s == nil || s.wakeCh == nil {
		return
	}
	if len(queues) > 0 {
		s.mu.Lock()
		if s.readyQueues == nil {
			s.readyQueues = make(map[string]struct{}, len(queues))
		}
		for _, q := range queues {
			if q != "" {
				s.readyQueues[q] = struct{}{}
			}
		}
		s.mu.Unlock()
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Scheduler) scheduleDelayedQueueWake(queue string, at time.Time) {
	if s == nil || queue == "" {
		return
	}
	delay := time.Until(at) + 15*time.Millisecond
	if delay <= 0 {
		s.notifyCommittedQueues([]string{queue})
		return
	}
	time.AfterFunc(delay, func() {
		s.mu.Lock()
		started := s.started
		s.mu.Unlock()
		if started {
			s.notifyCommittedQueues([]string{queue})
		}
	})
}

// NotifyTxDone flushes per-transaction staged queue wakeups strictly after tx
// commits, or discards them without waking on rollback. Safe to call multiple
// times for the same tx (subsequent calls are no-ops).
func (s *Scheduler) NotifyTxDone(tx *sql.Tx, committed bool) {
	if s == nil || tx == nil {
		return
	}
	s.mu.Lock()
	queues := s.pendingTxQueues[tx]
	delete(s.pendingTxQueues, tx)
	_, hadNotify := s.pendingTxNotify[tx]
	delete(s.pendingTxNotify, tx)
	if committed && len(queues) > 0 {
		if s.readyQueues == nil {
			s.readyQueues = make(map[string]struct{}, len(queues))
		}
		for _, q := range queues {
			if q != "" {
				s.readyQueues[q] = struct{}{}
			}
		}
	}
	s.mu.Unlock()
	if committed && (len(queues) > 0 || hadNotify) && s.wakeCh != nil {
		select {
		case s.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (s *Scheduler) popReadyQueue() (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for q := range s.readyQueues {
		delete(s.readyQueues, q)
		return q, true
	}
	return "", false
}

// NotifyWake signals the event-driven notification listener immediately so
// newly committed notifications or external DB changes are picked up without
// waiting for the fallback poll timer.
func (s *Scheduler) NotifyWake() {
	if s == nil || s.wakeCh == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// ListenerPollCount returns the total number of SQLite queries issued by the
// notification listener since Open. Intended for tests and diagnostics.
func (s *Scheduler) ListenerPollCount() int64 {
	if s == nil {
		return 0
	}
	return s.listenerPolls.Load()
}

// WithTx executes fn inside a write transaction using cfg.WithTx if provided,
// otherwise opening and committing a transaction directly on Writer.
func (s *Scheduler) WithTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.cfg.WithTx != nil {
		var capturedTx *sql.Tx
		err := s.cfg.WithTx(ctx, func(tx *sql.Tx) error {
			capturedTx = tx
			return fn(tx)
		})
		s.NotifyTxDone(capturedTx, err == nil)
		return err
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sched: begin tx: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		s.NotifyTxDone(tx, false)
		return err
	}
	if err := tx.Commit(); err != nil {
		s.NotifyTxDone(tx, false)
		return fmt.Errorf("sched: commit tx: %w", err)
	}
	s.NotifyTxDone(tx, true)
	return nil
}

// RescueOnStartup recovers any river_job rows left in 'running' state by an
// earlier crashed or killed daemon instance before workers start.
func (s *Scheduler) RescueOnStartup(ctx context.Context) (int, error) {
	if s.cfg.ReadOnly {
		return 0, ErrReadOnly
	}
	var rescued int
	nowMS := time.Now().UnixMilli()
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT
				rj.id,
				rj.attempt,
				rj.max_attempts,
				CASE WHEN typeof(rj.metadata) <> 'text' OR json_valid(rj.metadata)
					THEN json_extract(json(rj.metadata), '$.cancel_attempted_at')
				END AS cancel_attempted_at,
				COALESCE(sj.canceled_at, 0),
				COALESCE(sj.created_at, 0),
				COALESCE(pc.canceled_at, 0)
			FROM river_job rj
			LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
			LEFT JOIN sched_paper_cancels pc ON pc.paper_id = sj.paper_id AND sj.paper_id <> ''
			WHERE rj.state = 'running'
		`)
		if err != nil {
			return fmt.Errorf("sched: query stuck running jobs: %w", err)
		}
		type stuckRow struct {
			id                int64
			attempt           int
			maxAttempts       int
			cancelAttemptedAt sql.NullString
			jobCanceledAt     int64
			jobCreatedAt      int64
			paperCanceledAt   int64
		}
		var stuck []stuckRow
		for rows.Next() {
			var r stuckRow
			if err := rows.Scan(
				&r.id,
				&r.attempt,
				&r.maxAttempts,
				&r.cancelAttemptedAt,
				&r.jobCanceledAt,
				&r.jobCreatedAt,
				&r.paperCanceledAt,
			); err != nil {
				rows.Close()
				return fmt.Errorf("sched: scan stuck running job: %w", err)
			}
			stuck = append(stuck, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("sched: iterate stuck running jobs: %w", err)
		}
		rows.Close()

		for _, r := range stuck {
			isCanceled := (r.cancelAttemptedAt.Valid && strings.TrimSpace(r.cancelAttemptedAt.String) != "") ||
				r.jobCanceledAt > 0 ||
				(r.paperCanceledAt > 0 && r.jobCreatedAt <= r.paperCanceledAt)

			switch {
			case isCanceled:
				if _, err := tx.ExecContext(ctx, `
					UPDATE river_job
					SET state = 'cancelled',
						finalized_at = datetime('now', 'subsec')
					WHERE id = ? AND state = 'running'
				`, r.id); err != nil {
					return fmt.Errorf("sched: cancel rescued job %d: %w", r.id, err)
				}
				_, _ = tx.ExecContext(ctx, `
					UPDATE sched_jobs
					SET error_class = ?, canceled_at = COALESCE(canceled_at, ?), updated_at = ?
					WHERE river_job_id = ?
				`, string(ClassCanceled), nowMS, nowMS, r.id)
			case r.maxAttempts > 0 && r.attempt >= r.maxAttempts:
				if _, err := tx.ExecContext(ctx, `
					UPDATE river_job
					SET state = 'discarded',
						finalized_at = datetime('now', 'subsec')
					WHERE id = ? AND state = 'running'
				`, r.id); err != nil {
					return fmt.Errorf("sched: discard rescued job %d: %w", r.id, err)
				}
				_, _ = tx.ExecContext(ctx, `
					UPDATE sched_jobs
					SET error_class = ?, updated_at = ?
					WHERE river_job_id = ?
				`, string(ClassPermanent), nowMS, r.id)
			default:
				if _, err := tx.ExecContext(ctx, `
					UPDATE river_job
					SET state = 'available',
						scheduled_at = datetime('now', 'subsec'),
						finalized_at = NULL
					WHERE id = ? AND state = 'running'
				`, r.id); err != nil {
					return fmt.Errorf("sched: rescue job %d to available: %w", r.id, err)
				}
				_, _ = tx.ExecContext(ctx, `
					UPDATE sched_jobs
					SET error_class = '', skip_reason = '', updated_at = ?
					WHERE river_job_id = ?
				`, nowMS, r.id)
			}
			rescued++
		}
		return nil
	})
	return rescued, err
}

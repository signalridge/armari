package resident

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	defaultSchedulerScanInterval = 1 * time.Minute

	// SchedulerStateKeyPrefix prefixes SQLite settings keys storing per-task scheduler state.
	SchedulerStateKeyPrefix = "scheduler.state."
)

// ScheduledTask describes a periodic maintenance task managed by Scheduler.
type ScheduledTask struct {
	Name           string
	Interval       time.Duration
	Jitter         time.Duration
	JobKind        string
	SkipOnStartup  bool
	CanRun         func(ctx context.Context) bool
	ForceOnStartup func(ctx context.Context) bool
	Action         func(ctx context.Context) error
}

// SchedulerTaskState records persisted last-run and next-due timestamps for a periodic task.
type SchedulerTaskState struct {
	LastRunMS int64 `json:"last_run_ms"`
	NextDueMS int64 `json:"next_due_ms"`
}

// SchedulerOption configures a Scheduler.
type SchedulerOption func(*Scheduler)

// WithScanInterval overrides the periodic scan interval (defaults to 1 minute).
func WithScanInterval(d time.Duration) SchedulerOption {
	return func(s *Scheduler) {
		if d > 0 {
			s.scanInterval = d
		}
	}
}

// WithSchedulerClock overrides the wall-clock time source (intended for tests).
func WithSchedulerClock(now func() time.Time) SchedulerOption {
	return func(s *Scheduler) {
		if now != nil {
			s.now = now
		}
	}
}

// Scheduler scans registered tasks once per minute using wall-clock time,
// persists last-run timestamps in SQLite settings, catches up overdue tasks
// once on startup, and enqueues River jobs without executing them inline.
// Both desktop and headless serve resident hosts run Scheduler per open library.
type Scheduler struct {
	db           *store.DB
	sched        *sched.Scheduler
	scanInterval time.Duration
	now          func() time.Time

	mu      sync.Mutex
	tasks   []ScheduledTask
	seen    map[string]bool
	running bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewScheduler creates a Scheduler backed by db and s.
func NewScheduler(db *store.DB, s *sched.Scheduler, opts ...SchedulerOption) (*Scheduler, error) {
	if db == nil {
		return nil, errors.New("app: scheduler requires store.DB")
	}
	if s == nil {
		return nil, errors.New("app: scheduler requires platform scheduler")
	}
	out := &Scheduler{
		db:           db,
		sched:        s,
		scanInterval: defaultSchedulerScanInterval,
		now:          time.Now,
		seen:         make(map[string]bool),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(out)
		}
	}
	return out, nil
}

// Register adds a task to the scheduler's registry.
func (s *Scheduler) Register(task ScheduledTask) error {
	if task.Name == "" {
		return errors.New("app: scheduled task name is required")
	}
	if task.Interval <= 0 {
		return fmt.Errorf("app: scheduled task %q interval must be positive", task.Name)
	}
	if task.JobKind == "" && task.Action == nil {
		return fmt.Errorf("app: scheduled task %q requires JobKind or Action", task.Name)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[task.Name] {
		return fmt.Errorf("app: scheduled task %q already registered", task.Name)
	}
	s.seen[task.Name] = true
	s.tasks = append(s.tasks, task)
	return nil
}

// TaskNames returns the sorted names of all registered periodic tasks.
func (s *Scheduler) TaskNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.tasks))
	for _, t := range s.tasks {
		names = append(names, t.Name)
	}
	slices.Sort(names)
	return names
}

// Start runs one startup catch-up pass for overdue tasks and begins the
// 1-minute wall-clock scan loop in a background goroutine.
func (s *Scheduler) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return errors.New("app: scheduler already running")
	}
	s.running = true
	s.mu.Unlock()

	if err := s.runDuePass(ctx, true); err != nil {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
		return err
	}

	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.scanLoop(runCtx)
	}()
	s.mu.Unlock()
	return nil
}

// Stop stops the periodic scan loop and waits for its goroutine to exit.
func (s *Scheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	cancel := s.cancel
	s.cancel = nil
	s.running = false
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.wg.Wait()
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RunOnce executes a single overdue check pass using the scheduler clock.
func (s *Scheduler) RunOnce(ctx context.Context) error {
	return s.runDuePass(ctx, false)
}

func (s *Scheduler) scanLoop(ctx context.Context) {
	ticker := time.NewTicker(s.scanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = s.runDuePass(ctx, false)
		}
	}
}

func (s *Scheduler) runDuePass(ctx context.Context, isStartup bool) error {
	s.mu.Lock()
	tasks := append([]ScheduledTask(nil), s.tasks...)
	s.mu.Unlock()

	nowMS := s.now().UnixMilli()
	var errs []error

	for _, task := range tasks {
		if ctx.Err() != nil {
			break
		}
		if isStartup && task.SkipOnStartup {
			// Record initial schedule state without running the action inline
			// during startup (e.g. ServiceMgr.Start already probes async).
			nextState := SchedulerTaskState{
				LastRunMS: nowMS,
				NextDueMS: nowMS + task.Interval.Milliseconds() + randomJitterMS(task.Jitter),
			}
			if err := s.saveState(ctx, task.Name, nextState); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if task.CanRun != nil && !task.CanRun(ctx) {
			continue
		}

		state, hasState, err := s.loadState(ctx, task.Name)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		due := false
		switch {
		case isStartup && task.ForceOnStartup != nil && task.ForceOnStartup(ctx):
			due = true
		case !hasState || state.LastRunMS == 0:
			due = true
		case nowMS < state.LastRunMS:
			// Wall clock moved backwards (e.g. NTP adjustment).
			due = true
		case isStartup && nowMS-state.LastRunMS >= task.Interval.Milliseconds():
			due = true
		case state.NextDueMS > 0 && nowMS >= state.NextDueMS:
			due = true
		case state.NextDueMS == 0 && nowMS-state.LastRunMS >= task.Interval.Milliseconds():
			due = true
		}

		if !due {
			continue
		}

		if err := s.triggerTask(ctx, task, nowMS); err != nil {
			errs = append(errs, fmt.Errorf("scheduler %s: %w", task.Name, err))
			continue
		}

		nextState := SchedulerTaskState{
			LastRunMS: nowMS,
			NextDueMS: nowMS + task.Interval.Milliseconds() + randomJitterMS(task.Jitter),
		}
		if err := s.saveState(ctx, task.Name, nextState); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Scheduler) triggerTask(ctx context.Context, task ScheduledTask, nowMS int64) error {
	if task.JobKind != "" {
		bucket := fmt.Sprintf("%s:%d", task.Name, nowMS/max(1, task.Interval.Milliseconds()))
		switch task.JobKind {
		case model.JobCheckFiles:
			args := pipeline.CheckFilesJobArgs{Bucket: bucket}
			_, err := sched.Enqueue(ctx, s.sched, args, sched.JobMeta{
				DocKey:    args.GetDocKey(),
				DedupeKey: sched.DedupeKey(pipeline.KindCheckFiles, "scheduled", bucket),
				Priority:  sched.PriorityLow,
			}, nil)
			return err
		case model.JobTrashPurge:
			args := pipeline.TrashPurgeJobArgs{Bucket: bucket}
			_, err := sched.Enqueue(ctx, s.sched, args, sched.JobMeta{
				DocKey:    args.GetDocKey(),
				DedupeKey: sched.DedupeKey(pipeline.KindTrashPurge, "scheduled", bucket),
				Priority:  sched.PriorityLow,
			}, nil)
			return err
		default:
			return fmt.Errorf("scheduler: unsupported job kind %q", task.JobKind)
		}
	}
	if task.Action != nil {
		return task.Action(ctx)
	}
	return nil
}

func (s *Scheduler) loadState(ctx context.Context, name string) (SchedulerTaskState, bool, error) {
	var raw string
	err := s.db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SchedulerStateKeyPrefix+name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return SchedulerTaskState{}, false, nil
	}
	if err != nil {
		return SchedulerTaskState{}, false, fmt.Errorf("scheduler: load state %q: %w", name, err)
	}
	var st SchedulerTaskState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return SchedulerTaskState{}, false, fmt.Errorf("scheduler: decode state %q: %w", name, err)
	}
	return st, true, nil
}

func (s *Scheduler) saveState(ctx context.Context, name string, st SchedulerTaskState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("scheduler: encode state %q: %w", name, err)
	}
	if _, err := s.db.Writer().ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		SchedulerStateKeyPrefix+name, string(raw),
	); err != nil {
		return fmt.Errorf("scheduler: save state %q: %w", name, err)
	}
	return nil
}

func randomJitterMS(maxJitter time.Duration) int64 {
	if maxJitter <= 0 {
		return 0
	}
	return rand.Int64N(maxJitter.Milliseconds() + 1)
}

// RegisterDefaultTasks registers all standard periodic maintenance tasks on s.
func RegisterDefaultTasks(s *Scheduler, c *wire.Container) error {
	if s == nil || c == nil {
		return errors.New("app: scheduler and container are required")
	}
	tasks := []ScheduledTask{
		{
			Name:     "check_restore_rebuild",
			Interval: 5 * time.Minute,
			Jitter:   15 * time.Second,
			ForceOnStartup: func(ctx context.Context) bool {
				return IsRestoreRebuildPending(ctx, c)
			},
			Action: func(ctx context.Context) error {
				return enqueueRestoreRebuild(ctx, c)
			},
		},
		{
			Name:     "reconcile_paper_docs",
			Interval: 5 * time.Minute,
			Jitter:   15 * time.Second,
			CanRun: func(ctx context.Context) bool {
				if c.IsBackupActive() || c.Sched == nil || c.DB == nil {
					return false
				}
				if IsRestoreRebuildPending(ctx, c) {
					return false
				}
				if paused, err := c.Sched.IsUserPaused(ctx); err == nil && paused {
					return false
				}
				return true
			},
			ForceOnStartup: func(ctx context.Context) bool {
				return c.DB != nil && pipeline.HasOutdatedPaperDocs(ctx, c.DB.Reader())
			},
			Action: func(ctx context.Context) error {
				if c.DB == nil || c.Sched == nil {
					return nil
				}
				return c.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := pipeline.EnqueueOutdatedPaperDocsTx(ctx, tx, c.Sched, 200)
					return err
				})
			},
		},
		{
			Name:     "check_files",
			Interval: 15 * time.Minute,
			Jitter:   2 * time.Minute,
			JobKind:  model.JobCheckFiles,
		},
		{
			Name:     "purge_idempotency_receipts",
			Interval: 6 * time.Hour,
			Jitter:   15 * time.Minute,
			Action: func(ctx context.Context) error {
				if c.DB == nil {
					return nil
				}
				var receipts op.ReceiptStore = op.NewSQLiteReceiptStore(c.DB)
				_, err := receipts.PurgeExpired(ctx, s.now().UnixMilli())
				return err
			},
		},
		{
			Name:     "trash_purge",
			Interval: 6 * time.Hour,
			Jitter:   15 * time.Minute,
			JobKind:  model.JobTrashPurge,
			CanRun: func(_ context.Context) bool {
				return !c.IsBackupActive()
			},
		},
		{
			Name:          "probe_services",
			Interval:      5 * time.Minute,
			Jitter:        30 * time.Second,
			SkipOnStartup: true,
			Action: func(ctx context.Context) error {
				if c.ServiceMgr != nil {
					c.ServiceMgr.ProbeAll(ctx)
				}
				return nil
			},
		},
	}

	for _, t := range tasks {
		if err := s.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// enqueueRestoreRebuild atomically consumes restore.needs_rebuild and queues a full rebuild.
func enqueueRestoreRebuild(ctx context.Context, c *wire.Container) error {
	if c == nil || c.DB == nil || c.Sched == nil {
		return nil
	}
	_, err := c.DB.ConsumeRebuildFlag(ctx, func(tx *sql.Tx) error {
		args := pipeline.RebuildIndexJobArgs{
			RebuildAllDerived: true,
			RunTag:            "restore-rebuild",
		}
		_, err := c.Sched.InsertTx(ctx, tx, args, sched.JobMeta{
			DocKey:    args.GetDocKey(),
			DedupeKey: sched.DedupeKey(pipeline.KindRebuildIndex, "restore-rebuild"),
			Priority:  sched.PriorityBackground,
		}, nil)
		return err
	})
	return err
}

// IsRestoreRebuildPending checks settings for the post-restore rebuild flag.
func IsRestoreRebuildPending(ctx context.Context, c *wire.Container) bool {
	if c == nil || c.DB == nil {
		return false
	}
	needs, err := c.IsRestoreRebuildPending(ctx)
	return err == nil && needs
}

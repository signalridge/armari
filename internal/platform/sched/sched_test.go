package sched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/platform/store"
)

type testJobArgs struct {
	PaperID string `json:"paperId"`
	DocKey  string `json:"docKey,omitempty"`
	Seq     int    `json:"seq,omitempty"`
	Mode    string `json:"mode,omitempty"`
}

func (a testJobArgs) Kind() string       { return "test_job" }
func (a testJobArgs) GetPaperID() string { return a.PaperID }
func (a testJobArgs) GetDocKey() string {
	if a.DocKey != "" {
		return a.DocKey
	}
	return a.PaperID
}

type nextJobArgs struct {
	PaperID string `json:"paperId"`
}

func (a nextJobArgs) Kind() string       { return "next_job" }
func (a nextJobArgs) GetPaperID() string { return a.PaperID }
func (a nextJobArgs) GetDocKey() string  { return a.PaperID }

type sweepJobArgs struct{}

func (sweepJobArgs) Kind() string { return "test_sweep" }

func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestScheduler(t *testing.T, db *store.DB, mut func(*Config)) *Scheduler {
	t.Helper()
	ctx := context.Background()
	cfg := Config{
		Writer:               db.Writer(),
		Reader:               db.Reader(),
		WithTx:               db.WithTx,
		FetchPollInterval:    20 * time.Millisecond,
		FetchCooldown:        5 * time.Millisecond,
		JobTimeout:           5 * time.Second,
		RescueStuckJobsAfter: 10 * time.Second,
		SoftStopTimeout:      2 * time.Second,
		RetryBaseBackoff:     20 * time.Millisecond,
		RetryMaxBackoff:      200 * time.Millisecond,
		MaxAttempts:          4,
		CoalesceWindow:       20 * time.Millisecond,
		DefaultProviderPause: 150 * time.Millisecond,
		TestOnly:             true,
	}
	if mut != nil {
		mut(&cfg)
	}
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Stop(stopCtx)
	})
	return s
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() (bool, error)) {
	t.Helper()
	waitForConditionEvery(t, timeout, 15*time.Millisecond, desc, fn)
}

// waitForConditionEvery polls fn until it holds. The timeout is only an upper
// bound, so it is stretched for shared CI runners under the race detector.
func waitForConditionEvery(t *testing.T, timeout, poll time.Duration, desc string, fn func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(6 * timeout)
	for {
		ok, err := fn()
		if err != nil {
			t.Fatalf("%s: %v", desc, err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(poll)
	}
}

func TestAttemptFencingRejectsStaleAttempt(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{
			QueueDefault: {MaxWorkers: 2},
		}
	})

	var attemptNum atomic.Int32
	staleStarted := make(chan struct{})
	releaseStale := make(chan struct{})
	var staleErr atomic.Value
	var attempt2Done atomic.Bool

	err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[testJobArgs]) error {
		n := attemptNum.Add(1)
		if n == 1 {
			close(staleStarted)
			<-releaseStale
			// Attempt 1 tries to write a paper note and complete AFTER attempt 2 took over.
			compErr := CompleteTx(context.Background(), s, job, job.Args.PaperID, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(context.Background(),
					`INSERT INTO settings(key, value) VALUES ('stale_write', 'should_not_land')`,
				)
				return err
			})
			if compErr != nil {
				staleErr.Store(compErr)
			}
			return compErr
		}
		// Attempt 2 writes the legitimate result.
		if err := CompleteTx(ctx, s, job, job.Args.PaperID, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO settings(key, value) VALUES ('fresh_write', 'ok')`,
			)
			return err
		}); err != nil {
			return err
		}
		attempt2Done.Store(true)
		return nil
	}))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	res, err := Enqueue(ctx, s, testJobArgs{PaperID: "paper-fence"}, JobMeta{PaperID: "paper-fence"}, nil)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	<-staleStarted

	// Simulate crash rescue: move river_job back to available while attempt 1 is stuck,
	// without releasing docLock? Note docLock is held per docKey in-process, so simulate
	// an out-of-band attempt bump (as if another process or rescuer re-claimed).
	// Wait: docLock only blocks inside the same process for same docKey, so to exercise
	// attempt-number fencing directly in DB, move river_job to available & bump attempt via RescueOnStartup
	// or test FenceTx directly while attempt 2 runs on a non-conflicting docKey or after attempt bump!
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE river_job SET attempt = 2 WHERE id = ?`, res.Job.ID)
		return err
	}); err != nil {
		t.Fatalf("bump attempt: %v", err)
	}

	close(releaseStale)
	waitForCondition(t, 3*time.Second, "stale attempt error recorded", func() (bool, error) {
		return staleErr.Load() != nil, nil
	})
	gotErr, _ := staleErr.Load().(error)
	if !errors.Is(gotErr, ErrAttemptFenced) {
		t.Fatalf("stale attempt err = %v, want ErrAttemptFenced", gotErr)
	}

	// Verify stale_write did NOT land in DB.
	var cnt int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM settings WHERE key = 'stale_write'`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("stale_write landed %d rows, want 0", cnt)
	}

	// Now let attempt 2 run cleanly by resetting state to available (keeping attempt=1 so claim bumps to 2).
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE river_job SET state = 'available', attempt = 1, finalized_at = NULL WHERE id = ?`, res.Job.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "attempt 2 completed", func() (bool, error) {
		return attempt2Done.Load(), nil
	})

	var freshVal string
	if err := db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'fresh_write'`).Scan(&freshVal); err != nil {
		t.Fatalf("fresh_write missing: %v", err)
	}
	if freshVal != "ok" {
		t.Fatalf("fresh_write = %q, want ok", freshVal)
	}
}

func TestCancelByPaperIsFinalAndBlocksInFlightWrites(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{
			QueueDefault: {MaxWorkers: 2},
		}
	})

	started := make(chan struct{})
	release := make(chan struct{})
	var workErr atomic.Value

	if err := Register(s, river.WorkFunc(func(workCtx context.Context, job *river.Job[testJobArgs]) error {
		if job.Args.Mode == "block" {
			close(started)
			<-release
			// Intentionally ignore workCtx cancellation and try to write + complete!
			err := CompleteTx(context.Background(), s, job, job.Args.PaperID, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(context.Background(),
					`INSERT INTO settings(key, value) VALUES ('canceled_side_effect', 'bad')`,
				)
				return e
			})
			if err != nil {
				workErr.Store(err)
			}
			return err
		}
		return CompleteTx(workCtx, s, job, job.Args.PaperID, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(workCtx, `INSERT INTO settings(key, value) VALUES ('queued_side_effect', 'bad')`)
			return e
		})
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	runningJob, err := Enqueue(ctx, s, testJobArgs{PaperID: "paper-cancel", DocKey: "d1", Mode: "block"}, JobMeta{PaperID: "paper-cancel", DocKey: "d1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	<-started

	queuedJob, err := Enqueue(ctx, s, testJobArgs{PaperID: "paper-cancel", DocKey: "d2", Mode: "fast"}, JobMeta{PaperID: "paper-cancel", DocKey: "d2"}, &river.InsertOpts{
		ScheduledAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	canceledIDs, err := s.CancelByPaper(ctx, "paper-cancel")
	if err != nil {
		t.Fatalf("CancelByPaper: %v", err)
	}
	if len(canceledIDs) < 2 {
		t.Fatalf("canceledIDs = %v, want >= 2", canceledIDs)
	}

	// Subsequent enqueue without ResetPaperCancel must be rejected.
	if _, err := Enqueue(ctx, s, testJobArgs{PaperID: "paper-cancel", DocKey: "d3"}, JobMeta{PaperID: "paper-cancel"}, nil); !errors.Is(err, ErrCanceled) {
		t.Fatalf("post-cancel Enqueue err = %v, want ErrCanceled", err)
	}

	close(release)
	waitForCondition(t, 3*time.Second, "blocked worker rejected", func() (bool, error) {
		return workErr.Load() != nil, nil
	})
	if err := workErr.Load().(error); !errors.Is(err, ErrCanceled) {
		t.Fatalf("in-flight canceled worker err = %v, want ErrCanceled", err)
	}

	waitForCondition(t, 3*time.Second, "both jobs finalized as cancelled", func() (bool, error) {
		j1, err := s.GetJob(ctx, runningJob.Job.ID)
		if err != nil {
			return false, err
		}
		j2, err := s.GetJob(ctx, queuedJob.Job.ID)
		if err != nil {
			return false, err
		}
		return j1.State == "cancelled" && j2.State == "cancelled", nil
	})

	var cnt int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM settings WHERE key IN ('canceled_side_effect', 'queued_side_effect')`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("cancelled work landed %d rows, want 0", cnt)
	}
}

func TestPerDocumentSerialization(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{
			QueueDefault: {MaxWorkers: 4},
		}
	})

	var mu sync.Mutex
	inFlightByDoc := make(map[string]int)
	maxByDoc := make(map[string]int)
	var completed atomic.Int32

	if err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[testJobArgs]) error {
		doc := job.Args.GetDocKey()
		mu.Lock()
		inFlightByDoc[doc]++
		if inFlightByDoc[doc] > maxByDoc[doc] {
			maxByDoc[doc] = inFlightByDoc[doc]
		}
		mu.Unlock()

		time.Sleep(25 * time.Millisecond)

		mu.Lock()
		inFlightByDoc[doc]--
		mu.Unlock()
		completed.Add(1)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 6; i++ {
		if _, err := Enqueue(ctx, s, testJobArgs{PaperID: "same-doc", Seq: i}, JobMeta{PaperID: "same-doc"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitForCondition(t, 5*time.Second, "all 6 same-doc jobs done", func() (bool, error) {
		return completed.Load() == 6, nil
	})
	if maxByDoc["same-doc"] != 1 {
		t.Fatalf("max concurrent executions for same-doc = %d, want 1", maxByDoc["same-doc"])
	}
}

func TestFailureClassesRetryDeferPermanentNeedsUserSkip(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{
			QueueDefault: {MaxWorkers: 2},
		}
		c.MaxAttempts = 4
	})

	var retryCalls, deferCalls atomic.Int32

	if err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[testJobArgs]) error {
		switch job.Args.Mode {
		case "transient":
			if retryCalls.Add(1) < 3 {
				return TransientError(errors.New("temporary 503"))
			}
			return nil
		case "defer":
			if deferCalls.Add(1) < 3 {
				return DeferError(20*time.Millisecond, errors.New("429 rate limited"))
			}
			return nil
		case "permanent":
			return PermanentError(errors.New("bad input"))
		case "needs_user":
			return NeedsUserError(errors.New("missing api key"))
		case "skip":
			return SkipError("offline mode")
		default:
			return nil
		}
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	jRetry, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-retry", Mode: "transient"}, JobMeta{PaperID: "p-retry"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	jDefer, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-defer", Mode: "defer"}, JobMeta{PaperID: "p-defer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	jPerm, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-perm", Mode: "permanent"}, JobMeta{PaperID: "p-perm"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	jUser, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-user", Mode: "needs_user"}, JobMeta{PaperID: "p-user"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	jSkip, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-skip", Mode: "skip"}, JobMeta{PaperID: "p-skip"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	waitForCondition(t, 5*time.Second, "all failure class jobs finalized", func() (bool, error) {
		for _, id := range []int64{jRetry.Job.ID, jDefer.Job.ID, jPerm.Job.ID, jUser.Job.ID, jSkip.Job.ID} {
			v, err := s.GetJob(ctx, id)
			if err != nil {
				return false, err
			}
			if v.FinalizedAt == nil {
				return false, nil
			}
		}
		return true, nil
	})

	vRetry, _ := s.GetJob(ctx, jRetry.Job.ID)
	if vRetry.State != "completed" || vRetry.Attempt != 3 {
		t.Fatalf("transient job = %+v, want completed with attempt=3", vRetry)
	}
	vDefer, _ := s.GetJob(ctx, jDefer.Job.ID)
	// Defer/JobSnooze must NOT consume retry attempts!
	if vDefer.State != "completed" || vDefer.Attempt != 1 {
		t.Fatalf("defer job = %+v, want completed with attempt=1 (no consumed retries)", vDefer)
	}
	vPerm, _ := s.GetJob(ctx, jPerm.Job.ID)
	if vPerm.State != "cancelled" || vPerm.Attempt != 1 || vPerm.ErrorClass != string(ClassPermanent) {
		t.Fatalf("permanent job = %+v, want cancelled/attempt=1/permanent", vPerm)
	}
	vUser, _ := s.GetJob(ctx, jUser.Job.ID)
	if vUser.State != "cancelled" || vUser.Attempt != 1 || vUser.ErrorClass != string(ClassNeedsUser) {
		t.Fatalf("needs_user job = %+v, want cancelled/attempt=1/needs_user", vUser)
	}
	vSkip, _ := s.GetJob(ctx, jSkip.Job.ID)
	if vSkip.State != "completed" || vSkip.ErrorClass != string(ClassSkipped) || vSkip.SkipReason != "offline mode" {
		t.Fatalf("skip job = %+v, want completed/skipped/'offline mode'", vSkip)
	}
}

func TestStageChainingAndPeriodicSweep(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	var sRef atomic.Pointer[Scheduler]
	var swept atomic.Int32
	var chained atomic.Int32

	sweepJob := river.NewPeriodicJob(
		river.PeriodicInterval(80*time.Millisecond),
		func() (river.JobArgs, *river.InsertOpts) {
			return sweepJobArgs{}, &river.InsertOpts{Queue: QueueDefault}
		},
		&river.PeriodicJobOpts{ID: "test_sweep", RunOnStart: true},
	)

	s := newTestScheduler(t, db, func(c *Config) {
		c.PeriodicJobs = []*river.PeriodicJob{sweepJob}
		// River producers polling every 20 ms starve the single writer under
		// -race load; this is the real source of the flake.
		c.FetchPollInterval = 200 * time.Millisecond
	})
	sRef.Store(s)

	if err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[testJobArgs]) error {
		return CompleteTx(ctx, s, job, job.Args.PaperID, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO settings(key, value) VALUES ('stage1', 'done')`); err != nil {
				return err
			}
			_, err := EnqueueTx(ctx, tx, s, nextJobArgs{PaperID: job.Args.PaperID}, JobMeta{PaperID: job.Args.PaperID}, &river.InsertOpts{
				Queue: QueueEmbed,
			})
			return err
		})
	})); err != nil {
		t.Fatal(err)
	}

	if err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[nextJobArgs]) error {
		return CompleteTx(ctx, s, job, job.Args.PaperID, func(tx *sql.Tx) error {
			chained.Add(1)
			_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO settings(key, value) VALUES ('stage2', 'done')`)
			return err
		})
	})); err != nil {
		t.Fatal(err)
	}

	if err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[sweepJobArgs]) error {
		swept.Add(1)
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := Enqueue(ctx, s, testJobArgs{PaperID: "paper-chain"}, JobMeta{PaperID: "paper-chain"}, nil); err != nil {
		t.Fatal(err)
	}

	// Generous wait and slow poll: under full -race load the leader election and
	// periodic insert can take several seconds.
	waitForConditionEvery(t, 15*time.Second, 200*time.Millisecond, "chained stage2 done and sweep ran", func() (bool, error) {
		if chained.Load() < 1 || swept.Load() < 1 {
			return false, nil
		}
		var s2 string
		err := db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'stage2'`).Scan(&s2)
		return err == nil && s2 == "done", nil
	})
}

func TestProviderPoolInteractivePriorityAnd429Pause(t *testing.T) {
	ctx := context.Background()
	pool := NewProviderPool(1, 100*time.Millisecond)

	// Hold the single slot.
	rel0, err := pool.Acquire(ctx, "ollama", PriorityBackground)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var order []string

	bgReady := make(chan struct{})
	hiReady := make(chan struct{})
	done := make(chan struct{}, 2)

	go func() {
		close(bgReady)
		rel, err := pool.Acquire(ctx, "ollama", PriorityBackground)
		if err != nil {
			t.Errorf("bg acquire: %v", err)
			done <- struct{}{}
			return
		}
		mu.Lock()
		order = append(order, "background")
		mu.Unlock()
		rel()
		done <- struct{}{}
	}()
	<-bgReady
	time.Sleep(15 * time.Millisecond)

	go func() {
		close(hiReady)
		rel, err := pool.Acquire(ctx, "ollama", PriorityInteractive)
		if err != nil {
			t.Errorf("interactive acquire: %v", err)
			done <- struct{}{}
			return
		}
		mu.Lock()
		order = append(order, "interactive")
		mu.Unlock()
		rel()
		done <- struct{}{}
	}()
	<-hiReady
	time.Sleep(15 * time.Millisecond)

	// Release slot 0: interactive waiter MUST wake before background waiter.
	rel0()
	<-done
	<-done

	if len(order) != 2 || order[0] != "interactive" || order[1] != "background" {
		t.Fatalf("acquire order = %v, want [interactive background]", order)
	}

	// Test 429 pool pause.
	pool.Pause("ollama", 120*time.Millisecond)
	_, err = pool.Acquire(ctx, "ollama", PriorityBackground)
	var pausedErr *PoolPausedError
	if !errors.As(err, &pausedErr) || pausedErr.RetryAfter <= 0 {
		t.Fatalf("expected PoolPausedError while paused, got %v", err)
	}
	// Other provider is unaffected.
	relOther, err := pool.Acquire(ctx, "openai", PriorityBackground)
	if err != nil {
		t.Fatalf("unrelated provider failed: %v", err)
	}
	relOther()

	time.Sleep(140 * time.Millisecond)
	relAfter, err := pool.Acquire(ctx, "ollama", PriorityBackground)
	if err != nil {
		t.Fatalf("expected acquire to succeed after pause expired, got %v", err)
	}
	relAfter()
}

func TestProgressCoalescerZeroPerEventQueries(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	var (
		mu             sync.Mutex
		batches        []ProgressBatchEvent
		completedTotal int
		statsQueries   atomic.Int32
	)

	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{
			QueueDefault: {MaxWorkers: 4},
		}
		c.CoalesceWindow = 30 * time.Millisecond
		c.EventSink = EventSinkFunc(func(ev ProgressBatchEvent) {
			mu.Lock()
			batches = append(batches, ev)
			completedTotal += ev.CompletedCount
			mu.Unlock()
		})
	})

	// Wrap coalescer's fetchStats to count exact DB stats queries.
	origFetch := s.coalescer.fetchStats
	s.coalescer.fetchStats = func(fCtx context.Context) (Stats, error) {
		statsQueries.Add(1)
		return origFetch(fCtx)
	}

	releaseWorkers := make(chan struct{})
	var releaseOnce sync.Once
	unlockWorkers := func() {
		releaseOnce.Do(func() { close(releaseWorkers) })
	}
	defer unlockWorkers()

	if err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[testJobArgs]) error {
		select {
		case <-releaseWorkers:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	const numJobs = 100
	for i := 0; i < numJobs; i++ {
		pid := fmt.Sprintf("paper-%03d", i)
		if _, err := Enqueue(ctx, s, testJobArgs{PaperID: pid, Seq: i}, JobMeta{PaperID: pid}, nil); err != nil {
			t.Fatal(err)
		}
	}
	unlockWorkers()

	waitForCondition(t, 15*time.Second, "all 100 completed events coalesced", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return completedTotal >= numJobs, nil
	})

	// Stop the scheduler and its coalescer before comparing statsQueries against
	// batches so no in-flight flush can increment statsQueries ahead of EventSink.
	stopCtx, stopCancel := context.WithTimeout(ctx, 5*time.Second)
	defer stopCancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	mu.Lock()
	numBatches := len(batches)
	var prevSeq uint64
	for _, b := range batches {
		if b.Seq <= prevSeq {
			t.Fatalf("non-monotonic batch seq: prev=%d cur=%d", prevSeq, b.Seq)
		}
		prevSeq = b.Seq
	}
	mu.Unlock()

	qCount := int(statsQueries.Load())
	t.Logf("E-09 coalescing: %d jobs -> %d batches, %d stats DB queries", numJobs, numBatches, qCount)
	if qCount != numBatches {
		t.Fatalf("expected 1 Stats DB query per coalesced batch (%d batches), got %d queries", numBatches, qCount)
	}
	if numBatches >= numJobs {
		t.Fatalf("expected events to coalesce into fewer batches than %d jobs, got %d", numJobs, numBatches)
	}
}

func TestSchedulerInFlightCount(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{
			QueueDefault: {MaxWorkers: 2},
		}
	})
	if got := s.InFlightCount(); got != 0 {
		t.Fatalf("initial InFlightCount = %d, want 0", got)
	}

	if err := Register(s, river.WorkFunc(func(wctx context.Context, _ *river.Job[testJobArgs]) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-wctx.Done():
			return wctx.Err()
		}
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	if _, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-inflight", Seq: 1}, JobMeta{PaperID: "p-inflight"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}

	if got := s.InFlightCount(); got != 1 {
		t.Fatalf("InFlightCount while running = %d, want 1", got)
	}

	close(release)
	waitForCondition(t, 5*time.Second, "InFlightCount returns to 0", func() (bool, error) {
		return s.InFlightCount() == 0, nil
	})
}

func TestActiveOrQueuedCountIncludesAvailableJobs(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, nil)
	if err := Register(s, river.WorkFunc(func(context.Context, *river.Job[testJobArgs]) error { return nil })); err != nil {
		t.Fatal(err)
	}

	if got := s.ActiveOrQueuedCount(ctx); got != 0 {
		t.Fatalf("initial ActiveOrQueuedCount = %d, want 0", got)
	}

	// Enqueue while scheduler is not yet started so the job remains 'available'.
	if _, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-queued", Seq: 1}, JobMeta{PaperID: "p-queued"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.ActiveOrQueuedCount(ctx); got != 1 {
		t.Fatalf("ActiveOrQueuedCount with available job = %d, want 1", got)
	}

	// Pausing all queues (settings['pipeline.paused']='true') must exclude paused
	// available jobs so paused backlogs do not block daemon restarts or idle-exit.
	if err := s.PauseAllQueues(ctx); err != nil {
		t.Fatalf("PauseAllQueues: %v", err)
	}
	if got := s.ActiveOrQueuedCount(ctx); got != 0 {
		t.Fatalf("ActiveOrQueuedCount while PauseAllQueues = %d, want 0", got)
	}
	if err := s.ResumeAllQueues(ctx); err != nil {
		t.Fatalf("ResumeAllQueues: %v", err)
	}
	if got := s.ActiveOrQueuedCount(ctx); got != 1 {
		t.Fatalf("ActiveOrQueuedCount after ResumeAllQueues = %d, want 1", got)
	}

	// Pausing only the job's specific queue must also exclude its available jobs.
	if err := s.PauseQueue(ctx, QueueDefault); err != nil {
		t.Fatalf("PauseQueue: %v", err)
	}
	if got := s.ActiveOrQueuedCount(ctx); got != 0 {
		t.Fatalf("ActiveOrQueuedCount while queue paused = %d, want 0", got)
	}
}

// A deferred job keeps its reason (for example a provider quota and when it
// resets) so the queue can show why it is waiting; the reason is dropped once
// the job finally completes.
func TestDeferredJobKeepsReasonUntilItCompletes(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{QueueDefault: {MaxWorkers: 1}}
	})
	var calls atomic.Int32
	release := make(chan struct{})
	if err := Register(s, river.WorkFunc(func(wctx context.Context, job *river.Job[testJobArgs]) error {
		if calls.Add(1) == 1 {
			return DeferError(400*time.Millisecond, errors.New("budget used up (resets at 2026-12-08T00:00:00Z)"))
		}
		<-release
		return CompleteTx(wctx, s, job, job.Args.PaperID, func(*sql.Tx) error { return nil })
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-defer"}, JobMeta{PaperID: "p-defer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "deferred reason recorded", func() (bool, error) {
		v, err := s.GetJob(ctx, res.Job.ID)
		return err == nil && v.State != "completed" && v.SkipReason == "budget used up (resets at 2026-12-08T00:00:00Z)" && v.ErrorClass == string(ClassDefer), err
	})
	waitForCondition(t, 3*time.Second, "second attempt running", func() (bool, error) { return calls.Load() == 2, nil })
	close(release)
	waitForCondition(t, 3*time.Second, "completed and reason cleared", func() (bool, error) {
		v, err := s.GetJob(ctx, res.Job.ID)
		return err == nil && v.State == "completed" && v.SkipReason == "" && v.ErrorClass == "", err
	})
}

// UpdateJobProgress ticks name their job, so a consumer can tell whose
// progress it is (private imports must not look like public activity).
func TestUpdateJobProgressNamesItsJob(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	var mu sync.Mutex
	var ids []string
	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{QueueDefault: {MaxWorkers: 1}}
		c.CoalesceWindow = 30 * time.Millisecond
		c.EventSink = EventSinkFunc(func(ev ProgressBatchEvent) {
			mu.Lock()
			ids = append(ids, ev.JobIDs...)
			mu.Unlock()
		})
	})
	if err := Register(s, river.WorkFunc(func(context.Context, *river.Job[testJobArgs]) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseAllQueues(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-prog"}, JobMeta{PaperID: "p-prog"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateJobProgress(ctx, res.Job.ID, JobProgress{Phase: "x", Current: 1, Total: 2}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("river:%d", res.Job.ID)
	waitForCondition(t, 3*time.Second, "progress batch naming the job", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, id := range ids {
			if id == want {
				return true, nil
			}
		}
		return false, nil
	})
}

func TestProviderPoolInteractiveReservedSlot(t *testing.T) {
	ctx := context.Background()
	pool := NewProviderPool(1, time.Second)
	pool.SetInteractiveReserve("ollama", 1)

	// A background request holds the whole limit (stands in for a hung embed).
	relBG, err := pool.Acquire(ctx, "ollama", PriorityBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer relBG()

	// A second background request must queue behind it.
	bgGot := make(chan func(), 1)
	go func() {
		rel, err := pool.Acquire(ctx, "ollama", PriorityBackground)
		if err != nil {
			t.Errorf("bg acquire: %v", err)
			close(bgGot)
			return
		}
		bgGot <- rel
	}()

	// An interactive request completes without the background slot being freed.
	type res struct {
		rel func()
		err error
	}
	hi := make(chan res, 1)
	go func() {
		rel, err := pool.Acquire(ctx, "ollama", PriorityInteractive)
		hi <- res{rel, err}
	}()
	r := <-hi
	if r.err != nil {
		t.Fatalf("interactive acquire: %v", r.err)
	}
	select {
	case <-bgGot:
		t.Fatal("queued background request ran while the limit was still held")
	default:
	}

	// Releasing the interactive extra slot must not admit the queued background
	// request (inUse is back to the limit); releasing the held one does.
	r.rel()
	select {
	case <-bgGot:
		t.Fatal("background request exceeded the provider limit")
	default:
	}
	relBG()
	if rel := <-bgGot; rel != nil {
		rel()
	}
}

func TestProviderPoolNoReserveKeepsStrictLimit(t *testing.T) {
	pool := NewProviderPool(1, time.Second)
	rel, err := pool.Acquire(context.Background(), "site:x", PriorityInteractive)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if rel2, err := pool.Acquire(ctx, "site:x", PriorityInteractive); err == nil {
		rel2()
		t.Fatal("interactive request exceeded the limit on a provider without a reserve")
	}
	rel()
}

func TestUpdateJobProgressPreservesRiverMetadata(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, func(c *Config) {
		c.Queues = map[string]river.QueueConfig{QueueDefault: {MaxWorkers: 1}}
	})
	if err := Register(s, river.WorkFunc(func(context.Context, *river.Job[testJobArgs]) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseAllQueues(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-meta"}, JobMeta{PaperID: "p-meta"}, &river.InsertOpts{
		UniqueOpts: river.UniqueOpts{ByArgs: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate River setting cancel_attempted_at on the JSONB metadata blob.
	if _, err := db.Writer().ExecContext(ctx, `
		UPDATE river_job
		SET metadata = jsonb_set(metadata, '$.cancel_attempted_at', jsonb('"2026-01-01T00:00:00Z"'))
		WHERE id = ?
	`, res.Job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateJobProgress(ctx, res.Job.ID, JobProgress{Phase: "import", Current: 2, Total: 5}); err != nil {
		t.Fatalf("UpdateJobProgress: %v", err)
	}
	var typ, rawMeta string
	if err := db.Reader().QueryRowContext(ctx, `
		SELECT typeof(metadata), json(metadata) FROM river_job WHERE id = ?
	`, res.Job.ID).Scan(&typ, &rawMeta); err != nil {
		t.Fatal(err)
	}
	if typ != "blob" {
		t.Fatalf("metadata typeof = %q, want blob; raw=%s", typ, rawMeta)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
		t.Fatalf("unmarshal metadata %q: %v", rawMeta, err)
	}
	if meta["cancel_attempted_at"] != "2026-01-01T00:00:00Z" {
		t.Fatalf("cancel_attempted_at lost after UpdateJobProgress: %s", rawMeta)
	}
	if _, ok := meta["river:unique_nonce"]; !ok {
		t.Fatalf("river:unique_nonce lost after UpdateJobProgress: %s", rawMeta)
	}
	if _, ok := meta["armari_progress"]; !ok {
		t.Fatalf("armari_progress missing after UpdateJobProgress: %s", rawMeta)
	}
}

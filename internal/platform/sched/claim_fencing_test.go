package sched

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertype"
)

// Repro #1: JobSnooze resets River's attempt counter so a delayed write from
// the pre-snooze claim must still be rejected by a monotonic claim identity
// without consuming River retry budget.
func TestRepro01_SnoozeThenOldClaimRejected(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, nil)

	type claimInfo struct {
		attempt  int
		claimGen int64
	}
	claims := make(chan claimInfo, 4)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32

	err := Register(s, river.WorkFunc(func(ctx context.Context, j *river.Job[testJobArgs]) error {
		cl, ok := ClaimFromContext(ctx)
		if !ok {
			t.Errorf("missing Claim in worker context")
		}
		claims <- claimInfo{attempt: j.Attempt, claimGen: cl.Gen}
		if calls.Add(1) == 1 {
			return DeferError(time.Millisecond, errors.New("rate limited"))
		}
		<-release
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	r, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-snooze"}, JobMeta{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	var first, second claimInfo
	select {
	case first = <-claims:
	case <-time.After(5 * time.Second):
		t.Fatal("first claim never arrived")
	}
	select {
	case second = <-claims:
	case <-time.After(8 * time.Second):
		t.Fatal("second claim never arrived after snooze")
	}
	// Snooze preserves River retry budget (attempt stays 1), while claimGen advances monotonically.
	if second.attempt != first.attempt {
		t.Fatalf("expected snooze to preserve attempt=%d, got %d", first.attempt, second.attempt)
	}
	if second.claimGen <= first.claimGen {
		t.Fatalf("expected second claimGen > first claimGen (%d <= %d)", second.claimGen, first.claimGen)
	}

	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.FenceTx(ctx, tx, r.Job.ID, first.claimGen, "p-snooze"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('late_snooze_write', '1')`)
		return err
	})
	if err == nil {
		t.Fatalf("old pre-snooze claim (gen=%d) was accepted during resumed claim (gen=%d)", first.claimGen, second.claimGen)
	}
}

// Repro #2: Fenced old worker return must NOT overwrite sched_jobs outcome metadata
// or transition a newer running claim in river_job, including when the next
// claim is blocked waiting on docLock.
func TestRepro02_FencedWorkerCannotClobberNewerClaim(t *testing.T) {
	t.Run("out_of_band_attempt_bump", func(t *testing.T) {
		ctx := context.Background()
		db := openTestDB(t)
		s := newTestScheduler(t, db, func(c *Config) {
			c.RetryBaseBackoff = time.Minute
			c.RetryMaxBackoff = time.Minute
			c.Queues = map[string]river.QueueConfig{
				QueueDefault: {MaxWorkers: 2},
			}
		})

		staleStarted := make(chan struct{})
		releaseStale := make(chan struct{})
		var staleErr atomic.Value

		err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[testJobArgs]) error {
			close(staleStarted)
			<-releaseStale
			compErr := CompleteTx(context.Background(), s, job, job.Args.PaperID, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(context.Background(), `INSERT INTO settings(key, value) VALUES ('stale_oob', 'bad')`)
				return err
			})
			if compErr != nil {
				staleErr.Store(compErr)
			}
			return compErr
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}

		res, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-oob"}, JobMeta{PaperID: "p-oob"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-staleStarted

		if err := s.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE river_job SET attempt = 2 WHERE id = ?`, res.Job.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		close(releaseStale)
		waitForCondition(t, 3*time.Second, "stale error captured", func() (bool, error) {
			return staleErr.Load() != nil, nil
		})
		if got, _ := staleErr.Load().(error); !errors.Is(got, ErrAttemptFenced) {
			t.Fatalf("stale CompleteTx err = %v, want ErrAttemptFenced", got)
		}

		// Give AsyncCompleter time to flush any state transition if unguarded.
		deadline := time.Now().Add(400 * time.Millisecond)
		for time.Now().Before(deadline) {
			j, err := s.GetJob(ctx, res.Job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if j.State != "running" {
				t.Fatalf("fenced worker transitioned current attempt %d to %q; want running", j.Attempt, j.State)
			}
			time.Sleep(15 * time.Millisecond)
		}
	})

	t.Run("newer_worker_waiting_on_doclock", func(t *testing.T) {
		ctx := context.Background()
		db := openTestDB(t)
		s := newTestScheduler(t, db, func(c *Config) {
			c.Queues = map[string]river.QueueConfig{
				QueueDefault: {MaxWorkers: 2},
			}
		})

		worker1Started := make(chan struct{})
		releaseWorker1 := make(chan struct{})
		worker2Done := make(chan struct{})
		var calls atomic.Int32

		err := Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[testJobArgs]) error {
			n := calls.Add(1)
			if n == 1 {
				close(worker1Started)
				<-releaseWorker1
				// Worker 1 fails with a permanent-like error AFTER worker 2 claimed the job.
				return NeedsUserError(errors.New("stale 401 from old claim"))
			}
			// Worker 2 completes legitimately once it acquires docLock.
			if err := CompleteTx(ctx, s, job, job.Args.PaperID, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('worker2_ok', '1')`)
				return err
			}); err != nil {
				return err
			}
			close(worker2Done)
			return nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}

		res, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-lock-race"}, JobMeta{PaperID: "p-lock-race"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-worker1Started

		// Move row back to available so worker 2 claims it while worker 1 still holds docLock.
		if err := s.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE river_job SET state = 'available', scheduled_at = datetime('now', 'subsec') WHERE id = ?`, res.Job.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		waitForCondition(t, 5*time.Second, "worker 2 claimed job in river_job", func() (bool, error) {
			j, err := s.GetJob(ctx, res.Job.ID)
			if err != nil {
				return false, err
			}
			return j.State == "running" && j.Attempt == 2, nil
		})
		// Allow worker 2 goroutine a moment to enter Work and block on docLock.
		time.Sleep(50 * time.Millisecond)

		close(releaseWorker1)

		select {
		case <-worker2Done:
		case <-time.After(5 * time.Second):
			j, _ := s.GetJob(ctx, res.Job.ID)
			t.Fatalf("worker 2 never completed; current job state=%q attempt=%d errClass=%q", j.State, j.Attempt, j.ErrorClass)
		}

		j, err := s.GetJob(ctx, res.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != "completed" || j.ErrorClass != "" {
			t.Fatalf("job state=%q errorClass=%q after worker 2 completed; want completed/empty", j.State, j.ErrorClass)
		}
	})
}

// Repro #11: Orphaned sched_jobs rows whose river_job rows were deleted (e.g.
// by River's JobCleaner) must be pruned periodically.
func TestRepro11_PruneOrphanedSchedJobs(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, func(c *Config) {
		// Slower than one prune takes on a loaded runner, or prune jobs pile up and starve the two jobs below.
		c.PruneInterval = 500 * time.Millisecond
	})
	if err := Register(s, river.WorkFunc(func(ctx context.Context, j *river.Job[testJobArgs]) error {
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	res, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-prune"}, JobMeta{PaperID: "p-prune"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resKeep, err := Enqueue(ctx, s, testJobArgs{PaperID: "p-keep"}, JobMeta{PaperID: "p-keep"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for both jobs to complete so deletion simulates River JobCleaner.
	waitForCondition(t, 5*time.Second, "both jobs completed", func() (bool, error) {
		j1, err := s.GetJob(ctx, res.Job.ID)
		if err != nil {
			return false, err
		}
		j2, err := s.GetJob(ctx, resKeep.Job.ID)
		if err != nil {
			return false, err
		}
		return j1.State == "completed" && j2.State == "completed", nil
	})

	// Simulate River's JobCleaner deleting finalized river_job row against pinned migrations.
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM river_job WHERE id = ?`, res.Job.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Wait for periodic prune job to run and clean the orphaned sched_jobs row.
	waitForCondition(t, 5*time.Second, "periodic prune cleans orphan sched_jobs row", func() (bool, error) {
		var cnt int
		if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE river_job_id = ?`, res.Job.ID).Scan(&cnt); err != nil {
			return false, err
		}
		return cnt == 0, nil
	})

	var keepCnt int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE river_job_id = ?`, resKeep.Job.ID).Scan(&keepCnt); err != nil {
		t.Fatal(err)
	}
	if keepCnt != 1 {
		t.Fatalf("live sched_jobs row was deleted unexpectedly (cnt=%d)", keepCnt)
	}
}

func TestGate2_FinalizerWriteBoundary(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, nil)
	w := river.WorkFunc(func(context.Context, *river.Job[testJobArgs]) error { return nil })
	if err := Register(s, w); err != nil {
		t.Fatal(err)
	}
	args := testJobArgs{PaperID: "finalizer-review"}
	res, err := Enqueue(ctx, s, args, JobMeta{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := res.Job.ID
	if _, err := db.Writer().ExecContext(ctx, "UPDATE river_job SET state='running', attempt=1 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	row, err := s.client.JobGet(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := fencedWorker[testJobArgs]{sched: s, inner: w}
	if err := wrapped.Work(ctx, &river.Job[testJobArgs]{JobRow: row, Args: args}); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE river_job SET attempt=2 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sched_jobs SET claim_gen=claim_gen+1,active_attempt=2 WHERE river_job_id=?", id); err != nil {
		t.Fatal(err)
	}
	waits := db.Writer().Stats().WaitCount
	done := make(chan error, 1)
	now := time.Now()
	go func() {
		_, err := s.wrappedDriver.GetExecutor().JobSetStateIfRunningMany(ctx, &riverdriver.JobSetStateIfRunningManyParams{
			ID:              []int64{id},
			State:           []rivertype.JobState{rivertype.JobStateCompleted},
			Attempt:         []*int{nil},
			ErrData:         [][]byte{nil},
			FinalizedAt:     []*time.Time{&now},
			ScheduledAt:     []*time.Time{nil},
			MetadataDoMerge: []bool{false},
			MetadataUpdates: [][]byte{nil},
		})
		done <- err
	}()
	waitForCondition(t, time.Second*3, "finalizer requested sole writer", func() (bool, error) {
		return db.Writer().Stats().WaitCount > waits, nil
	})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	v, err := s.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "running" {
		t.Fatalf("old success callback changed successor attempt %d to %s", v.Attempt, v.State)
	}
}

func TestGate2_RetryCanceled(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, nil)
	inner := make(chan struct{}, 2)
	if err := Register(s, river.WorkFunc(func(context.Context, *river.Job[testJobArgs]) error {
		inner <- struct{}{}
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	res, err := Enqueue(ctx, s, testJobArgs{PaperID: "retry"}, JobMeta{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := res.Job.ID
	if err := s.CancelJob(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryJob(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "retried job finalized", func() (bool, error) {
		v, err := s.GetJob(ctx, id)
		if err != nil {
			return false, err
		}
		if v.State == "cancelled" && v.Attempt > 0 {
			t.Fatalf("manual retry ended %s at attempt %d; worker invocations %d", v.State, v.Attempt, len(inner))
		}
		return v.State == "completed", nil
	})
}

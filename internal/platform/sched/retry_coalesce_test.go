package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
)

func TestRetryDuplicateConflictAndBatchEmit(t *testing.T) {
	db := openTestDB(t)
	var mu sync.Mutex
	var events []ProgressBatchEvent
	sink := EventSinkFunc(func(ev ProgressBatchEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	s := newTestScheduler(t, db, func(cfg *Config) {
		cfg.EventSink = sink
		cfg.CoalesceWindow = 15 * time.Millisecond
	})
	_ = Register(s, newNoopEmbedWorker())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.PauseAllQueues(ctx); err != nil {
		t.Fatalf("PauseAllQueues: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	insertEmbed := func(paperID string, prio int) (int64, error) {
		var id int64
		err := s.WithTx(ctx, func(tx *sql.Tx) error {
			res, err := EnqueueTx(ctx, tx, s, testEmbedJobArgs{PaperID: paperID}, JobMeta{
				PaperID:   paperID,
				DocKey:    paperID,
				DedupeKey: DedupeKey(testKindEmbed, paperID),
				Priority:  prio,
			}, nil)
			if err != nil {
				return err
			}
			id = res.Job.ID
			return nil
		})
		return id, err
	}

	j1ID, err := insertEmbed("paper-dup", PriorityInteractive)
	if err != nil {
		t.Fatalf("insert j1: %v", err)
	}
	j2ID, err := insertEmbed("paper-b", PriorityBackground)
	if err != nil {
		t.Fatalf("insert j2: %v", err)
	}

	if err := s.CancelJob(ctx, j1ID); err != nil {
		t.Fatalf("CancelJob j1: %v", err)
	}
	if err := s.CancelJob(ctx, j2ID); err != nil {
		t.Fatalf("CancelJob j2: %v", err)
	}

	// Re-enqueue a new active job for paper-dup so j1 conflicts on RetryJob.
	j3ID, err := insertEmbed("paper-dup", PriorityBackground)
	if err != nil || j3ID == j1ID {
		t.Fatalf("re-enqueue active duplicate: err=%v j3ID=%d j1ID=%d", err, j3ID, j1ID)
	}

	if err := s.RetryJob(ctx, j1ID); !errors.Is(err, ErrDuplicateActiveJob) {
		t.Fatalf("expected ErrDuplicateActiveJob when retrying j1, got %v", err)
	}

	// RetryByStatus should skip j1 (conflict) and retry j2 in one batch with Succeeded=1 Failed=1.
	res, err := s.RetryByStatus(ctx, []string{testKindEmbed}, []string{"canceled"})
	if err != nil {
		t.Fatalf("RetryByStatus: %v", err)
	}
	if res.Succeeded != 1 || res.Failed != 1 {
		t.Fatalf("expected Succeeded=1 Failed=1, got %+v", res)
	}

	waitForCondition(t, 2*time.Second, "retried coalesced event", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.RetriedCount >= 1 && ev.Stats.Total == 3 && ev.Stats.Paused {
				// The batch names the job it retried (so remote privacy filters
				// can classify it) and carries no unattributable marker.
				if !slices.Contains(ev.JobIDs, fmt.Sprintf("river:%d", j2ID)) || slices.Contains(ev.JobIDs, "queue") {
					return false, fmt.Errorf("retried batch JobIDs = %v, want river:%d and no queue marker", ev.JobIDs, j2ID)
				}
				return true, nil
			}
		}
		return false, nil
	})
}

func TestProgressCoalescerOneStatsSnapshotPerBatch(t *testing.T) {
	var statsCalls atomic.Int32
	var mu sync.Mutex
	var events []ProgressBatchEvent

	sink := EventSinkFunc(func(ev ProgressBatchEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	coalescer := NewProgressCoalescer(sink, 40*time.Millisecond, func(context.Context) (Stats, error) {
		n := statsCalls.Add(1)
		return Stats{Completed: int(n) * 10, Total: 50}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	coalescer.Start(ctx)
	defer coalescer.Stop()

	for i := 0; i < 50; i++ {
		coalescer.Emit(rawProgressEvent{
			kind:    "completed",
			paperID: fmt.Sprintf("paper-pc-%02d", i),
		})
	}
	waitForCondition(t, 2*time.Second, "50 transitions coalesced", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		sum := 0
		for _, ev := range events {
			sum += ev.CompletedCount
		}
		return sum == 50, nil
	})
	mu.Lock()
	batchCount := len(events)
	mu.Unlock()
	if batchCount == 0 || batchCount >= 10 {
		t.Fatalf("expected 50 transitions coalesced into few batches (<10), got %d", batchCount)
	}
	if int(statsCalls.Load()) != batchCount {
		t.Fatalf("expected 1 stats snapshot per emitted batch (%d), got %d stats queries", batchCount, statsCalls.Load())
	}
}

type noopEmbedWorker struct {
	river.WorkerDefaults[testEmbedJobArgs]
}

func newNoopEmbedWorker() *noopEmbedWorker { return &noopEmbedWorker{} }

func (w *noopEmbedWorker) Work(context.Context, *river.Job[testEmbedJobArgs]) error { return nil }

type gatingEmbedWorker struct {
	river.WorkerDefaults[testEmbedJobArgs]
	fn func(context.Context, *river.Job[testEmbedJobArgs]) error
}

func (w *gatingEmbedWorker) Work(ctx context.Context, job *river.Job[testEmbedJobArgs]) error {
	return w.fn(ctx, job)
}

func TestRetryCanceledAfterPaperCancel(t *testing.T) {
	db := openTestDB(t)
	var runs atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 4)

	s := newTestScheduler(t, db, func(cfg *Config) {
		cfg.Queues = map[string]river.QueueConfig{QueueEmbed: {MaxWorkers: 1}}
	})
	_ = Register(s, &gatingEmbedWorker{
		fn: func(ctx context.Context, job *river.Job[testEmbedJobArgs]) error {
			n := runs.Add(1)
			started <- struct{}{}
			if n == 1 {
				select {
				case <-gate:
				case <-ctx.Done():
					return ErrCanceled
				}
			}
			return nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	res, err := Enqueue(ctx, s, testEmbedJobArgs{PaperID: "p1"}, JobMeta{PaperID: "p1", DocKey: "p1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("job never started")
	}

	// Paper trashed -> paper-wide cancel; then restored -> marker cleared; user retries job.
	if _, err := s.CancelByPaper(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 10*time.Second, "job cancelled", func() (bool, error) {
		v, err := s.GetJob(ctx, res.Job.ID)
		return err == nil && v.State == "cancelled", nil
	})
	if err := s.ClearPaperCancel(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryJob(ctx, res.Job.ID); err != nil {
		t.Fatalf("RetryJob: %v", err)
	}
	waitForCondition(t, 10*time.Second, "retried job completed", func() (bool, error) {
		v, err := s.GetJob(ctx, res.Job.ID)
		return err == nil && v.State == "completed", nil
	})
	close(gate)
	if runs.Load() != 2 {
		t.Fatalf("runs = %d, want 2", runs.Load())
	}
}

func TestIsUserPausedStrictness(t *testing.T) {
	// IsUserPaused strictly matches "true" written by setUserPaused and surfaces missing-table errors.
	db := openTestDB(t)
	ctx := context.Background()
	s := newTestScheduler(t, db, nil)
	if err := Register(s, newNoopEmbedWorker()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('pipeline.paused', '1')`); err != nil {
		t.Fatal(err)
	}
	if paused, err := s.IsUserPaused(ctx); err != nil || paused {
		t.Fatalf("expected non-\"true\" spelling '1' to be false without tolerance, got paused=%v err=%v", paused, err)
	}
	if err := s.setUserPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if paused, err := s.IsUserPaused(ctx); err != nil || !paused {
		t.Fatalf("expected setUserPaused(true) -> IsUserPaused=true, got paused=%v err=%v", paused, err)
	}
	// L7: RescueOnStartup making a running job available clears stale error_class.
	res, err := Enqueue(ctx, s, testEmbedJobArgs{PaperID: "p-rescue"}, JobMeta{PaperID: "p-rescue", DocKey: "p-rescue"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Writer().ExecContext(ctx, `UPDATE river_job SET state = 'running' WHERE id = ?`, res.Job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Writer().ExecContext(ctx, `UPDATE sched_jobs SET error_class = 'transient', skip_reason = 'stale' WHERE river_job_id = ?`, res.Job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RescueOnStartup(ctx); err != nil {
		t.Fatalf("RescueOnStartup: %v", err)
	}
	v, err := s.GetJob(ctx, res.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "available" || v.ErrorClass != "" || v.SkipReason != "" {
		t.Fatalf("expected rescued job available with cleared error_class/skip_reason, got state=%s errorClass=%q skipReason=%q", v.State, v.ErrorClass, v.SkipReason)
	}
}

func TestCancelActiveFinalAttemptWorkerMarksCancelled(t *testing.T) {
	for _, viaPaper := range []bool{true, false} {
		name := "CancelJob"
		if viaPaper {
			name = "CancelByPaper"
		}
		t.Run(name, func(t *testing.T) {
			db := openTestDB(t)
			started := make(chan struct{}, 2)

			s := newTestScheduler(t, db, func(cfg *Config) {
				cfg.Queues = map[string]river.QueueConfig{QueueEmbed: {MaxWorkers: 1}}
			})
			if err := Register(s, &gatingEmbedWorker{
				fn: func(ctx context.Context, _ *river.Job[testEmbedJobArgs]) error {
					started <- struct{}{}
					<-ctx.Done()
					return ctx.Err()
				},
			}); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}

			res, err := Enqueue(ctx, s, testEmbedJobArgs{PaperID: "p-final"}, JobMeta{PaperID: "p-final", DocKey: "p-final"}, &river.InsertOpts{
				MaxAttempts: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("job never started")
			}

			if viaPaper {
				if _, err := s.CancelByPaper(ctx, "p-final"); err != nil {
					t.Fatalf("CancelByPaper: %v", err)
				}
			} else {
				if err := s.CancelJob(ctx, res.Job.ID); err != nil {
					t.Fatalf("CancelJob: %v", err)
				}
			}

			var v JobView
			waitForCondition(t, 10*time.Second, "final-attempt worker finalized", func() (bool, error) {
				got, err := s.GetJob(ctx, res.Job.ID)
				if err != nil {
					return false, nil
				}
				if got.State == "running" {
					return false, nil
				}
				v = got
				return true, nil
			})
			if v.State != "cancelled" || v.ErrorClass != string(ClassCanceled) {
				t.Fatalf("got state=%q errorClass=%q, want state=%q errorClass=%q", v.State, v.ErrorClass, "cancelled", ClassCanceled)
			}

			stats, err := s.Stats(ctx)
			if err != nil {
				t.Fatalf("Stats: %v", err)
			}
			if stats.Cancelled != 1 || stats.Discarded != 0 {
				t.Fatalf("stats cancelled=%d discarded=%d, want 1 and 0", stats.Cancelled, stats.Discarded)
			}
		})
	}
}

const testKindEmbed = "embed"

// testEmbedJobArgs mirrors the pipeline embed job shape so scheduler tests do
// not depend on the application job kinds.
type testEmbedJobArgs struct {
	PaperID      string `json:"paperId" river:"unique"`
	AttachmentID string `json:"attachmentId,omitempty"`
	DocID        string `json:"docId,omitempty"`
	ModelID      string `json:"modelId,omitempty" river:"unique"`
}

func (testEmbedJobArgs) Kind() string         { return testKindEmbed }
func (a testEmbedJobArgs) GetPaperID() string { return a.PaperID }
func (a testEmbedJobArgs) GetDocKey() string  { return a.PaperID }

func (a testEmbedJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    QueueEmbed,
		Priority: PriorityBackground,
		Tags:     PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: ActiveUniqueStates,
		},
	}
}

// A bulk transition names every job it touched, even past the 64 ids the
// coalescing bus keeps per envelope; only events the pending buffer had to drop
// fall back to the unresolvable "queue" marker.
func TestProgressCoalescerCarriesAllBulkJobIDs(t *testing.T) {
	var mu sync.Mutex
	var events []ProgressBatchEvent
	sink := EventSinkFunc(func(ev ProgressBatchEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	c := NewProgressCoalescer(sink, 20*time.Millisecond, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Start(ctx)
	defer c.Stop()

	ids := make([]int64, 300)
	for i := range ids {
		ids[i] = int64(1000 + i)
	}
	c.Emit(rawProgressEvent{kind: "retried", count: len(ids), jobIDs: ids})
	waitForCondition(t, 2*time.Second, "bulk retry batch", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.RetriedCount != len(ids) {
				continue
			}
			if len(ev.JobIDs) != len(ids) || slices.Contains(ev.JobIDs, "queue") {
				return false, fmt.Errorf("JobIDs = %d entries (queue marker: %v), want exactly %d job ids", len(ev.JobIDs), slices.Contains(ev.JobIDs, "queue"), len(ids))
			}
			return true, nil
		}
		return false, nil
	})

	// A queue-level event has nothing to attribute and stays a public tick.
	c.Emit(rawProgressEvent{kind: "queue_paused"})
	waitForCondition(t, 2*time.Second, "queue event", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if slices.Contains(ev.JobIDs, "queue") {
				return true, nil
			}
		}
		return false, nil
	})
}

func TestRetryByStatusPreservesCancelTombstoneOnUniqueConflict(t *testing.T) {
	db := openTestDB(t)
	s := newTestScheduler(t, db, nil)
	_ = Register(s, newNoopEmbedWorker())
	ctx := context.Background()

	// Pause queue so jobs stay in available/cancelled state deterministically.
	if err := s.PauseAllQueues(ctx); err != nil {
		t.Fatalf("PauseAllQueues: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	paperID := "paper-conflict-tombstone"
	var j1ID int64
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := EnqueueTx(ctx, tx, s, testEmbedJobArgs{PaperID: paperID}, JobMeta{
			PaperID:   paperID,
			DocKey:    paperID,
			DedupeKey: "embed:old-key",
		}, nil)
		if err != nil {
			return err
		}
		j1ID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatalf("Enqueue j1: %v", err)
	}
	// Cancel paper so j1 is cancelled and a sched_paper_cancels tombstone exists.
	if _, err := s.CancelByPaper(ctx, paperID); err != nil {
		t.Fatalf("CancelByPaper: %v", err)
	}

	// Insert an active duplicate with the same River unique_key (same ByArgs)
	// but a different sched_jobs.dedupe_key so the dedupe_key pre-check passes
	// and JobRetryTx hits SQLite's River unique constraint.
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sched_paper_cancels WHERE paper_id = ?`, paperID); err != nil {
			return err
		}
		if _, err := EnqueueTx(ctx, tx, s, testEmbedJobArgs{PaperID: paperID}, JobMeta{
			PaperID:   paperID,
			DocKey:    paperID,
			DedupeKey: "embed:different-key",
		}, nil); err != nil {
			return err
		}
		// Re-plant the cancel tombstone.
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sched_paper_cancels(paper_id, canceled_at) VALUES (?, 9999)`, paperID)
		return err
	}); err != nil {
		t.Fatalf("seed unique conflict: %v", err)
	}

	res, err := s.RetryByStatus(ctx, []string{testKindEmbed}, []string{"canceled"})
	if err != nil {
		t.Fatalf("RetryByStatus: %v", err)
	}
	if res.Succeeded != 0 || res.Failed != 1 {
		t.Fatalf("RetryByStatus = %+v, want Succeeded=0 Failed=1", res)
	}

	var tombstones int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_paper_cancels WHERE paper_id = ?`, paperID).Scan(&tombstones); err != nil {
		t.Fatalf("query sched_paper_cancels: %v", err)
	}
	if tombstones != 1 {
		t.Fatalf("sched_paper_cancels count = %d, want 1 (tombstone must not be cleared on unique conflict)", tombstones)
	}
	var canceledAt sql.NullInt64
	if err := db.Reader().QueryRowContext(ctx, `SELECT canceled_at FROM sched_jobs WHERE river_job_id = ?`, j1ID).Scan(&canceledAt); err != nil {
		t.Fatalf("query sched_jobs.canceled_at: %v", err)
	}
	if !canceledAt.Valid {
		t.Fatal("sched_jobs.canceled_at was cleared even though JobRetryTx failed with unique conflict")
	}
}

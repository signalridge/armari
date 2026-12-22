package sched

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
)

type wakeupTestArgs struct {
	Tag string `json:"tag"`
}

func (wakeupTestArgs) Kind() string { return "test_wakeup" }

func (wakeupTestArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueDefault, MaxAttempts: 2}
}

type wakeupTestWorker struct {
	river.WorkerDefaults[wakeupTestArgs]
	failFirst *atomic.Bool
	ran       chan string
}

func (w *wakeupTestWorker) Work(_ context.Context, job *river.Job[wakeupTestArgs]) error {
	if w.failFirst != nil && w.failFirst.CompareAndSwap(true, false) {
		return PermanentError(sql.ErrNoRows)
	}
	select {
	case w.ran <- job.Args.Tag:
	default:
	}
	return nil
}

func TestScheduler_DefaultFetchPollIntervalAndImmediateEventWakeup(t *testing.T) {
	if DefaultFetchPollInterval < 10*time.Second {
		t.Fatalf("DefaultFetchPollInterval = %v, want >= 10s (event-driven wakeups should replace tight polling)", DefaultFetchPollInterval)
	}

	db := openTestDB(t)
	ctx := context.Background()
	s, err := Open(ctx, Config{
		Writer:   db.Writer(),
		Reader:   db.Reader(),
		WithTx:   db.WithTx,
		TestOnly: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var failFirst atomic.Bool
	ran := make(chan string, 4)
	if err := Register(s, &wakeupTestWorker{failFirst: &failFirst, ran: ran}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(stopCtx)
	}()

	// 1. In-process Enqueue must execute almost immediately even with a long DefaultFetchPollInterval.
	start := time.Now()
	if _, err := Enqueue(ctx, s, wakeupTestArgs{Tag: "direct"}, JobMeta{}, nil); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case tag := <-ran:
		if tag != "direct" {
			t.Fatalf("got tag %q, want direct", tag)
		}
		if d := time.Since(start); d > wakeBound(2*time.Second) {
			t.Fatalf("Enqueue took %v, expected immediate event-driven wakeup (< 2s)", d)
		}
	case <-time.After(wakeBound(3 * time.Second)):
		t.Fatalf("direct Enqueue did not execute within 3s (DefaultFetchPollInterval=%v)", DefaultFetchPollInterval)
	}

	// 2. RetryJob must also wake the producer immediately without waiting for FetchPollInterval.
	failFirst.Store(true)
	res, err := Enqueue(ctx, s, wakeupTestArgs{Tag: "retried"}, JobMeta{}, nil)
	if err != nil {
		t.Fatalf("Enqueue retry candidate: %v", err)
	}
	deadline := time.Now().Add(wakeBound(3 * time.Second))
	for time.Now().Before(deadline) {
		v, gErr := s.GetJob(ctx, res.Job.ID)
		if gErr == nil && v.State == "cancelled" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	retryStart := time.Now()
	if err := s.RetryJob(ctx, res.Job.ID); err != nil {
		t.Fatalf("RetryJob: %v", err)
	}
	select {
	case tag := <-ran:
		if tag != "retried" {
			t.Fatalf("got tag %q, want retried", tag)
		}
		if d := time.Since(retryStart); d > wakeBound(2*time.Second) {
			t.Fatalf("RetryJob took %v, expected immediate event-driven wakeup (< 2s)", d)
		}
	case <-time.After(wakeBound(3 * time.Second)):
		t.Fatalf("RetryJob did not execute within 3s (DefaultFetchPollInterval=%v)", DefaultFetchPollInterval)
	}
}

func TestScheduler_IdleListenerDoesNotSpinPoll(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	s, err := Open(ctx, Config{
		Writer:   db.Writer(),
		Reader:   db.Reader(),
		WithTx:   db.WithTx,
		TestOnly: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(stopCtx)
	}()

	// Allow initial startup subscriptions to settle, then observe idle polls over 500ms.
	time.Sleep(100 * time.Millisecond)
	before := s.ListenerPollCount()
	time.Sleep(500 * time.Millisecond)
	after := s.ListenerPollCount()

	if delta := after - before; delta > 2 {
		t.Fatalf("idle listener polled %d times in 500ms (want <= 2; old 50ms ticker would poll ~10x)", delta)
	}
}

func TestScheduler_BurstEnqueuesWithinFetchCooldownNeverWaitForPoll(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	s, err := Open(ctx, Config{
		Writer:   db.Writer(),
		Reader:   db.Reader(),
		WithTx:   db.WithTx,
		TestOnly: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ran := make(chan string, 10)
	if err := Register(s, &wakeupTestWorker{ran: ran}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(stopCtx)
	}()

	const n = 5
	start := time.Now()
	for i := range n {
		if _, err := Enqueue(ctx, s, wakeupTestArgs{Tag: "burst"}, JobMeta{
			DedupeKey: "burst-" + string(rune('a'+i)),
		}, nil); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	for i := range n {
		select {
		case <-ran:
		case <-time.After(wakeBound(3 * time.Second)):
			t.Fatalf("burst job %d/%d did not run within 3s (DefaultFetchPollInterval=%v)", i+1, n, DefaultFetchPollInterval)
		}
	}
	if d := time.Since(start); d > wakeBound(3*time.Second) {
		t.Fatalf("burst of %d jobs took %v, expected immediate wakeups", n, d)
	}
}

type executorTxWakeArgs struct {
	Mode string `json:"mode"` // "defer", "transient", "plain"
}

func (executorTxWakeArgs) Kind() string { return "test_executor_tx_wake" }

func (executorTxWakeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueDefault, MaxAttempts: 4}
}

type executorTxWakeWorker struct {
	river.WorkerDefaults[executorTxWakeArgs]
	deferHits     atomic.Int32
	transientHits atomic.Int32
	done          chan string
}

func (w *executorTxWakeWorker) Work(_ context.Context, job *river.Job[executorTxWakeArgs]) error {
	switch job.Args.Mode {
	case "defer":
		if w.deferHits.Add(1) == 1 {
			return DeferError(80*time.Millisecond, errors.New("snooze test"))
		}
	case "transient":
		if w.transientHits.Add(1) == 1 {
			return TransientError(errors.New("transient test"))
		}
	}
	select {
	case w.done <- job.Args.Mode:
	default:
	}
	return nil
}

// TestScheduler_ExecutorTxWakeupsCoverSnoozeRetryScheduledPeriodicAndControl
// verifies that River's internal transactional services (JobScheduler,
// PeriodicJobEnqueuer, QueuePause/Resume) wake eventListener immediately on
// ExecutorTx.Commit instead of stalling for DefaultFetchPollInterval (30s).
func TestScheduler_ExecutorTxWakeupsCoverSnoozeRetryScheduledPeriodicAndControl(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	periodicRan := make(chan time.Time, 8)
	done := make(chan string, 16)
	// Set once the periodic step has passed: on a slow runner the 180ms job would
	// otherwise pile up in front of the jobs the later steps wait for.
	var periodicOff atomic.Bool

	s, err := Open(ctx, Config{
		Writer:           db.Writer(),
		Reader:           db.Reader(),
		WithTx:           db.WithTx,
		RetryBaseBackoff: 60 * time.Millisecond,
		RetryMaxBackoff:  100 * time.Millisecond,
		PeriodicJobs: []*river.PeriodicJob{
			river.NewPeriodicJob(
				river.PeriodicInterval(180*time.Millisecond),
				func() (river.JobArgs, *river.InsertOpts) {
					if periodicOff.Load() {
						return nil, nil
					}
					return wakeupTestArgs{Tag: "periodic"}, &river.InsertOpts{
						Queue:       QueueDefault,
						MaxAttempts: 2,
					}
				},
				&river.PeriodicJobOpts{RunOnStart: false},
			),
		},
		// TestOnly disables River's random 0-5s maintenance startup stagger while
		// keeping JobScheduler, PeriodicJobEnqueuer, QueuePause/Resume, and the
		// 30s DefaultFetchPollInterval / DefaultNotificationFallbackInterval active.
		TestOnly: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Wire store.DB.OnTxDone just like wire/embed_sched.go does in production.
	unsub := db.OnTxDone(s.NotifyTxDone)
	defer unsub()

	periodicTagCh := make(chan string, 16)
	if err := Register(s, &wakeupTestWorker{ran: periodicTagCh}); err != nil {
		t.Fatalf("Register wakeupTestWorker: %v", err)
	}
	if err := Register(s, &executorTxWakeWorker{done: done}); err != nil {
		t.Fatalf("Register executorTxWakeWorker: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(stopCtx)
	}()

	// Forward periodic job completions with timestamps.
	stopFwd := make(chan struct{})
	defer close(stopFwd)
	go func() {
		for {
			select {
			case <-stopFwd:
				return
			case tag := <-periodicTagCh:
				if tag == "periodic" {
					select {
					case periodicRan <- time.Now():
					default:
					}
				}
			}
		}
	}()

	// 1. PeriodicJob: 180ms interval must fire promptly (< 1s past due).
	periodicStart := time.Now()
	select {
	case ts := <-periodicRan:
		if late := ts.Sub(periodicStart) - 180*time.Millisecond; late > wakeBound(time.Second) {
			t.Fatalf("periodic job ran %v past due (want < 1s)", late)
		}
	case <-time.After(180*time.Millisecond + wakeBound(time.Second)):
		t.Fatalf("180ms PeriodicJob did not run within 1s past due")
	}

	periodicOff.Store(true)

	// 2-4. Snoozed (ClassDefer), Retried (ClassTransient), and ScheduledAt jobs:
	// Enqueue all three concurrently. River's JobScheduler ticks every 5s
	// (JobSchedulerIntervalDefault) and promotes jobs via ExecutorTx.JobSchedule +
	// ExecutorTx.NotifyMany + ExecutorTx.Commit. With fencedExecutorTx wired, all
	// three wake the producer immediately upon promotion (well under 7s, never
	// stalling for DefaultFetchPollInterval = 30s).
	batchStart := time.Now()
	if _, err := Enqueue(ctx, s, executorTxWakeArgs{Mode: "defer"}, JobMeta{DedupeKey: "defer-1"}, nil); err != nil {
		t.Fatalf("Enqueue defer: %v", err)
	}
	if _, err := Enqueue(ctx, s, executorTxWakeArgs{Mode: "transient"}, JobMeta{DedupeKey: "transient-1"}, nil); err != nil {
		t.Fatalf("Enqueue transient: %v", err)
	}
	if _, err := Enqueue(ctx, s, executorTxWakeArgs{Mode: "plain"}, JobMeta{DedupeKey: "sched-1"}, &river.InsertOpts{
		Queue:       QueueDefault,
		ScheduledAt: batchStart.Add(300 * time.Millisecond),
	}); err != nil {
		t.Fatalf("Enqueue ScheduledAt: %v", err)
	}

	gotModes := make(map[string]time.Duration, 3)
	batchDeadline := time.After(wakeBound(7 * time.Second))
	for len(gotModes) < 3 {
		select {
		case m := <-done:
			gotModes[m] = time.Since(batchStart)
		case <-batchDeadline:
			t.Fatalf("snooze/transient/scheduled batch stalled (got=%v, want defer+transient+plain; DefaultFetchPollInterval=%v)", gotModes, DefaultFetchPollInterval)
		}
	}
	t.Logf("ExecutorTx promotion latencies (JobScheduler 5s interval, 30s fetch poll): %v", gotModes)

	// 5. PauseAllQueues / ResumeAllQueues: river_control notifications wake immediately.
	pausedEvents, unsubscribe := s.Client().Subscribe(river.EventKindQueuePaused)
	defer unsubscribe()
	if err := s.PauseAllQueues(ctx); err != nil {
		t.Fatalf("PauseAllQueues: %v", err)
	}
	pauseDeadline := time.After(wakeBound(time.Second))
	for paused := false; !paused; {
		select {
		case ev := <-pausedEvents:
			paused = ev.Queue != nil && ev.Queue.Name == QueueDefault
		case <-pauseDeadline:
			t.Fatalf("default queue did not pause in time")
		}
	}
	if _, err := Enqueue(ctx, s, executorTxWakeArgs{Mode: "paused"}, JobMeta{DedupeKey: "paused-1"}, nil); err != nil {
		t.Fatalf("Enqueue while paused: %v", err)
	}
	select {
	case m := <-done:
		t.Fatalf("job %q executed while queues were paused", m)
	case <-time.After(250 * time.Millisecond):
	}
	resumeStart := time.Now()
	if err := s.ResumeAllQueues(ctx); err != nil {
		t.Fatalf("ResumeAllQueues: %v", err)
	}
	select {
	case m := <-done:
		if m != "paused" {
			t.Fatalf("got %q, want paused", m)
		}
		if d := time.Since(resumeStart); d > wakeBound(time.Second) {
			t.Fatalf("resumed job took %v (want < 1s)", d)
		}
	case <-time.After(wakeBound(time.Second)):
		t.Fatalf("resumed job stalled past 1s")
	}

	// 6. Rolled-back EnqueueTx must discard per-tx staged wakeups without leaking.
	rollbackErr := errors.New("intentional rollback")
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, eerr := EnqueueTx(ctx, tx, s, executorTxWakeArgs{Mode: "rolledback"}, JobMeta{DedupeKey: "rb-1"}, nil); eerr != nil {
			return eerr
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("WithTx err = %v, want rollbackErr", err)
	}
	s.mu.Lock()
	pendingLen := len(s.pendingTxQueues) + len(s.pendingTxNotify)
	s.mu.Unlock()
	if pendingLen != 0 {
		t.Fatalf("rolled-back tx leaked %d pending wake entries", pendingLen)
	}
}

func TestScheduler_ShortSnoozeWakesPromptly(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	done := make(chan string, 4)
	s, err := Open(ctx, Config{
		Writer:   db.Writer(),
		Reader:   db.Reader(),
		WithTx:   db.WithTx,
		TestOnly: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	unsub := db.OnTxDone(s.NotifyTxDone)
	defer unsub()

	w := &executorTxWakeWorker{done: done}
	if err := Register(s, w); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(stopCtx)
	}()

	start := time.Now()
	if _, err := Enqueue(ctx, s, executorTxWakeArgs{Mode: "defer"}, JobMeta{DedupeKey: "short-defer"}, nil); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case m := <-done:
		if m != "defer" {
			t.Fatalf("got %q, want defer", m)
		}
		if elapsed := time.Since(start); elapsed > wakeBound(5*time.Second) {
			t.Fatalf("short DeferError took %v (want < 5s, DefaultFetchPollInterval=%v)", elapsed, DefaultFetchPollInterval)
		}
	case <-time.After(wakeBound(5 * time.Second)):
		t.Fatalf("short DeferError stalled past 5s (DefaultFetchPollInterval=%v)", DefaultFetchPollInterval)
	}
}

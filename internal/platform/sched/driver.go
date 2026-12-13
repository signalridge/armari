package sched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivertype"
)

const fencedErrMarker = "[armari-fenced]"

// fencedReturnError is returned from fencedWorker.Work when a worker discovers
// before returning that its claim has already been superseded or externally altered.
// fencedExecutor recognizes fencedErrMarker in ErrData and drops the River state
// update inside the sole writer transaction so the newer claim is never modified.
type fencedReturnError struct {
	jobID    int64
	claimGen int64
	attempt  int
}

func (e *fencedReturnError) Error() string {
	return fmt.Sprintf("%s job=%d claim_gen=%d attempt=%d: %s", fencedErrMarker, e.jobID, e.claimGen, e.attempt, ErrAttemptFenced.Error())
}

func (e *fencedReturnError) Unwrap() error {
	return ErrAttemptFenced
}

// fencedDriver wraps *riversqlite.Driver so River executor state transitions
// go through fencedExecutor. Because riversqlite's JobSetStateIfRunning SQL
// filters only by WHERE id = @id AND state = 'running', fencedExecutor opens a
// single SQLite write transaction on the sole writer pool, verifies claim_gen
// and attempt inside that same transaction, and delegates remaining transitions
// via driver.UnwrapExecutor(tx).
type fencedDriver struct {
	*riversqlite.Driver
	sched *Scheduler
}

func newFencedDriver(inner *riversqlite.Driver, s *Scheduler) *fencedDriver {
	return &fencedDriver{
		Driver: inner,
		sched:  s,
	}
}

func (d *fencedDriver) GetExecutor() riverdriver.Executor {
	return &fencedExecutor{
		Executor: d.Driver.GetExecutor(),
		driver:   d.Driver,
		sched:    d.sched,
	}
}

func (d *fencedDriver) UnwrapExecutor(tx *sql.Tx) riverdriver.ExecutorTx {
	return &fencedExecutorTx{
		ExecutorTx: d.Driver.UnwrapExecutor(tx),
		sched:      d.sched,
		sqlTx:      tx,
	}
}

func (d *fencedDriver) GetListener(params *riverdriver.GetListenenerParams) riverdriver.Listener {
	if d.sched == nil {
		return d.Driver.GetListener(params)
	}
	schema := ""
	if params != nil {
		schema = params.Schema
	}
	return newEventListener(d.sched, schema)
}

type fencedExecutor struct {
	riverdriver.Executor
	driver *riversqlite.Driver
	sched  *Scheduler
}

func (e *fencedExecutor) Begin(ctx context.Context) (riverdriver.ExecutorTx, error) {
	tx, err := e.Executor.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &fencedExecutorTx{
		ExecutorTx: tx,
		sched:      e.sched,
	}, nil
}

// fencedExecutorTx intercepts River's transactional notifications and job
// promotions/inserts (JobScheduler, PeriodicJobEnqueuer, QueuePause/Resume,
// JobCancel, InsertTx) and wakes eventListener strictly after Commit succeeds.
// For caller-owned *sql.Tx transactions (via UnwrapExecutor), wakeups are
// staged per-*sql.Tx and flushed on NotifyTxDone(sqlTx, true).
type delayedQueueWake struct {
	queue string
	at    time.Time
}

type fencedExecutorTx struct {
	riverdriver.ExecutorTx
	sched        *Scheduler
	sqlTx        *sql.Tx
	notified     bool
	insertQueues []string
	delayedWakes []delayedQueueWake
}

func (t *fencedExecutorTx) recordNotification(topic string, payloads []string) {
	if t.sched == nil {
		return
	}
	var queues []string
	if topic == "river_insert" {
		for _, p := range payloads {
			var msg struct {
				Queue string `json:"queue"`
			}
			if json.Unmarshal([]byte(p), &msg) == nil && msg.Queue != "" {
				queues = append(queues, msg.Queue)
			}
		}
	}
	if t.sqlTx != nil {
		t.sched.stageTxNotified(t.sqlTx)
		for _, q := range queues {
			t.sched.stageTxQueue(t.sqlTx, q)
		}
		return
	}
	t.notified = true
	t.insertQueues = append(t.insertQueues, queues...)
}

func (t *fencedExecutorTx) recordInsertQueue(queue string) {
	if t.sched == nil || queue == "" {
		return
	}
	if t.sqlTx != nil {
		t.sched.stageTxQueue(t.sqlTx, queue)
		return
	}
	t.notified = true
	t.insertQueues = append(t.insertQueues, queue)
}

func (t *fencedExecutorTx) NotifyMany(ctx context.Context, params *riverdriver.NotifyManyParams) error {
	if err := t.ExecutorTx.NotifyMany(ctx, params); err != nil {
		return err
	}
	if params != nil {
		t.recordNotification(params.Topic, params.Payload)
	}
	return nil
}

func (t *fencedExecutorTx) JobInsertFastMany(ctx context.Context, params *riverdriver.JobInsertFastManyParams) ([]*riverdriver.JobInsertFastResult, error) {
	res, err := t.ExecutorTx.JobInsertFastMany(ctx, params)
	if err != nil {
		return nil, err
	}
	for _, r := range res {
		if r != nil && r.Job.State == rivertype.JobStateAvailable {
			t.recordInsertQueue(r.Job.Queue)
		}
	}
	return res, nil
}

func (t *fencedExecutorTx) JobInsertFastManyNoReturning(ctx context.Context, params *riverdriver.JobInsertFastManyParams) (int, error) {
	n, err := t.ExecutorTx.JobInsertFastManyNoReturning(ctx, params)
	if err != nil {
		return 0, err
	}
	if n > 0 && params != nil {
		for _, j := range params.Jobs {
			if j != nil && j.State == rivertype.JobStateAvailable {
				t.recordInsertQueue(j.Queue)
			}
		}
	}
	return n, nil
}

func (t *fencedExecutorTx) JobSchedule(ctx context.Context, params *riverdriver.JobScheduleParams) ([]*riverdriver.JobScheduleResult, error) {
	res, err := t.ExecutorTx.JobSchedule(ctx, params)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for _, r := range res {
		if r == nil || r.Job.State != rivertype.JobStateAvailable {
			continue
		}
		if r.Job.ScheduledAt.After(now) {
			// River's JobScheduler promotes jobs up to one Interval ahead of
			// scheduled_at and skips NotifyInsert for future timestamps. Schedule
			// a one-shot wakeup right after scheduled_at so the producer fetches
			// it on time without waiting for DefaultFetchPollInterval (30s).
			t.delayedWakes = append(t.delayedWakes, delayedQueueWake{
				queue: r.Job.Queue,
				at:    r.Job.ScheduledAt,
			})
			continue
		}
		t.recordInsertQueue(r.Job.Queue)
	}
	return res, nil
}

func (t *fencedExecutorTx) Commit(ctx context.Context) error {
	if err := t.ExecutorTx.Commit(ctx); err != nil {
		return err
	}
	if t.sched != nil && t.sqlTx == nil {
		if len(t.insertQueues) > 0 {
			t.sched.notifyCommittedQueues(t.insertQueues)
		} else if t.notified {
			t.sched.NotifyWake()
		}
		for _, dw := range t.delayedWakes {
			t.sched.scheduleDelayedQueueWake(dw.queue, dw.at)
		}
	}
	t.notified = false
	t.insertQueues = nil
	t.delayedWakes = nil
	return nil
}

func (t *fencedExecutorTx) Rollback(ctx context.Context) error {
	t.notified = false
	t.insertQueues = nil
	t.delayedWakes = nil
	return t.ExecutorTx.Rollback(ctx)
}

// JobSetStateIfRunningMany verifies originating claim_gen and attempt inside the
// same SQLite write transaction that mutates river_job so a stale worker's
// completion, snooze, or error callback can never advance or overwrite a newer claim.
func (e *fencedExecutor) JobSetStateIfRunningMany(ctx context.Context, params *riverdriver.JobSetStateIfRunningManyParams) ([]*rivertype.JobRow, error) {
	if params == nil || len(params.ID) == 0 {
		return nil, nil
	}
	if e.sched == nil || e.driver == nil {
		return e.Executor.JobSetStateIfRunningMany(ctx, params)
	}

	var setRes []*rivertype.JobRow
	err := e.sched.WithTx(ctx, func(sqlTx *sql.Tx) error {
		filtered := &riverdriver.JobSetStateIfRunningManyParams{
			Now:    params.Now,
			Schema: params.Schema,
		}

		for i, jobID := range params.ID {
			if e.shouldDropTransitionTx(ctx, sqlTx, jobID, params.State[i], params.ErrData[i]) {
				continue
			}
			filtered.ID = append(filtered.ID, jobID)
			filtered.Attempt = append(filtered.Attempt, params.Attempt[i])
			filtered.ErrData = append(filtered.ErrData, params.ErrData[i])
			filtered.FinalizedAt = append(filtered.FinalizedAt, params.FinalizedAt[i])
			filtered.MetadataDoMerge = append(filtered.MetadataDoMerge, params.MetadataDoMerge[i])
			filtered.MetadataUpdates = append(filtered.MetadataUpdates, params.MetadataUpdates[i])
			filtered.ScheduledAt = append(filtered.ScheduledAt, params.ScheduledAt[i])
			filtered.State = append(filtered.State, params.State[i])
		}

		if len(filtered.ID) == 0 {
			return nil
		}
		execTx := e.driver.UnwrapExecutor(sqlTx)
		var callErr error
		setRes, callErr = execTx.JobSetStateIfRunningMany(ctx, filtered)
		return callErr
	})
	if err != nil {
		return nil, err
	}
	for _, r := range setRes {
		if r != nil && r.State == rivertype.JobStateAvailable {
			e.sched.scheduleDelayedQueueWake(r.Queue, r.ScheduledAt)
		}
	}
	return setRes, nil
}

func (e *fencedExecutor) shouldDropTransitionTx(ctx context.Context, tx *sql.Tx, jobID int64, _ rivertype.JobState, errData []byte) bool {
	var errAttempt int
	if len(errData) > 0 {
		var attemptErr rivertype.AttemptError
		if json.Unmarshal(errData, &attemptErr) == nil {
			if strings.Contains(attemptErr.Error, fencedErrMarker) {
				return true
			}
			errAttempt = attemptErr.Attempt
		}
	}

	exp, hasExp := e.sched.popPendingCompletion(jobID, errAttempt)

	var (
		state      string
		dbAttempt  int
		dbClaimGen int64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT rj.state, rj.attempt, COALESCE(sj.claim_gen, 0)
		FROM river_job rj
		LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
		WHERE rj.id = ?
	`, jobID).Scan(&state, &dbAttempt, &dbClaimGen)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		return true
	}

	if errAttempt > 0 && (state != string(rivertype.JobStateRunning) || dbAttempt != errAttempt) {
		return true
	}
	if hasExp {
		if dbClaimGen != 0 && dbClaimGen != exp.Gen {
			return true
		}
		if state == string(rivertype.JobStateRunning) && dbAttempt != exp.Attempt {
			return true
		}
	}
	return false
}

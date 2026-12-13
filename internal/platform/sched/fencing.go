package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// beginClaim allocates a monotonic claim generation for jobID BEFORE acquiring docLock
// so any older running claim immediately sees its claim superseded even while this
// worker waits on docLock.
func (s *Scheduler) beginClaim(ctx context.Context, jobID int64, attempt int, kind, paperID, docKey string, createdAt time.Time) (Claim, error) {
	nowMS := time.Now().UnixMilli()
	var allocated Claim
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if paperID != "" {
			var canceledAt int64
			err := tx.QueryRowContext(ctx, `SELECT canceled_at FROM sched_paper_cancels WHERE paper_id = ?`, paperID).Scan(&canceledAt)
			if err == nil && createdAt.UnixMilli() <= canceledAt {
				return ErrCanceled
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("sched: beginClaim check paper cancel: %w", err)
			}
		}

		var sjCanceled sql.NullInt64
		var curClaimGen int64
		var state string
		var dbAttempt int
		var cancelAttempted sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT
				rj.state,
				rj.attempt,
				CASE WHEN typeof(rj.metadata) <> 'text' OR json_valid(rj.metadata)
					THEN json_extract(json(rj.metadata), '$.cancel_attempted_at')
				END,
				COALESCE(sj.claim_gen, 0),
				sj.canceled_at
			FROM river_job rj
			LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE rj.id = ?
		`, jobID).Scan(&state, &dbAttempt, &cancelAttempted, &curClaimGen, &sjCanceled)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobNotFound
		}
		if err != nil {
			return fmt.Errorf("sched: beginClaim lookup job %d: %w", jobID, err)
		}
		if sjCanceled.Valid || (cancelAttempted.Valid && strings.TrimSpace(cancelAttempted.String) != "") || state == string(rivertype.JobStateCancelled) {
			return ErrCanceled
		}
		if state != string(rivertype.JobStateRunning) || dbAttempt != attempt {
			return ErrAttemptFenced
		}

		nextGen := curClaimGen + 1
		createdMS := createdAt.UnixMilli()
		if createdMS <= 0 {
			createdMS = nowMS
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sched_jobs (
				river_job_id, kind, paper_id, doc_key, dedupe_key,
				active_attempt, claim_gen, error_class, skip_reason, canceled_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, '', ?, ?, '', '', NULL, ?, ?)
			ON CONFLICT(river_job_id) DO UPDATE SET
				active_attempt = excluded.active_attempt,
				claim_gen = sched_jobs.claim_gen + 1,
				paper_id = CASE WHEN sched_jobs.paper_id = '' THEN excluded.paper_id ELSE sched_jobs.paper_id END,
				doc_key = CASE WHEN sched_jobs.doc_key = '' THEN excluded.doc_key ELSE sched_jobs.doc_key END,
				updated_at = excluded.updated_at
		`, jobID, kind, paperID, docKey, attempt, nextGen, createdMS, nowMS); err != nil {
			return fmt.Errorf("sched: beginClaim upsert sched_jobs %d: %w", jobID, err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT claim_gen FROM sched_jobs WHERE river_job_id = ?`, jobID).Scan(&nextGen); err != nil {
			return fmt.Errorf("sched: read allocated claim_gen %d: %w", jobID, err)
		}
		allocated = Claim{JobID: jobID, Attempt: attempt, Gen: nextGen}
		return nil
	})
	return allocated, err
}

func (s *Scheduler) verifyClaimAfterDocLock(ctx context.Context, claim Claim, paperID string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return s.FenceTx(ctx, tx, claim.JobID, claim.Gen, paperID)
	})
}

func (s *Scheduler) finalizeClaimOutcome(
	ctx context.Context,
	claim Claim,
	hasClass bool,
	class FailureClass,
	skipReason string,
	expectCompleted bool,
) (fenced bool) {
	nowMS := time.Now().UnixMilli()
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var (
			state      string
			dbAttempt  int
			dbClaimGen int64
			sjCanceled sql.NullInt64
		)
		err := tx.QueryRowContext(ctx, `
			SELECT rj.state, rj.attempt, COALESCE(sj.claim_gen, 0), sj.canceled_at
			FROM river_job rj
			LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE rj.id = ?
		`, claim.JobID).Scan(&state, &dbAttempt, &dbClaimGen, &sjCanceled)
		if errors.Is(err, sql.ErrNoRows) {
			fenced = true
			return nil
		}
		if err != nil {
			return err
		}

		// If another claim superseded claim.Gen or altered river_job.attempt, this
		// worker is fenced and must neither update outcome metadata nor let River
		// transition river_job.
		stillOwner := dbClaimGen == claim.Gen && dbAttempt == claim.Attempt
		if !stillOwner {
			fenced = true
			return nil
		}
		if state != string(rivertype.JobStateRunning) && !(expectCompleted && state == string(rivertype.JobStateCompleted)) {
			// If externally moved out of running (e.g. to available by RetryJob or
			// cancelled by CancelByPaper), only allow a cancellation outcome when
			// the job is still cancelled; never re-stamp canceled_at onto a retried job.
			if !(state == string(rivertype.JobStateCancelled) && (class == ClassCanceled || sjCanceled.Valid)) {
				fenced = true
				return nil
			}
		}

		if hasClass {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sched_jobs
				SET error_class = CASE WHEN canceled_at IS NOT NULL THEN ? ELSE ? END,
					skip_reason = CASE WHEN canceled_at IS NOT NULL THEN '' ELSE ? END,
					canceled_at = CASE WHEN ? = 'canceled' THEN COALESCE(canceled_at, ?) ELSE canceled_at END,
					updated_at = ?
				WHERE river_job_id = ? AND claim_gen = ?
			`, string(ClassCanceled), string(class), skipReason, string(class), nowMS, nowMS, claim.JobID, claim.Gen); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fenced
	}
	return fenced
}

func (s *Scheduler) registerJobClaim(jobPtr any, claim Claim) {
	s.mu.Lock()
	s.jobClaims[jobPtr] = claim
	s.mu.Unlock()
}

func (s *Scheduler) unregisterJobClaim(jobPtr any) {
	s.mu.Lock()
	delete(s.jobClaims, jobPtr)
	s.mu.Unlock()
}

func (s *Scheduler) lookupJobClaim(jobPtr any) (Claim, bool) {
	s.mu.Lock()
	c, ok := s.jobClaims[jobPtr]
	s.mu.Unlock()
	return c, ok
}

func (s *Scheduler) setPendingCompletion(jobID int64, claim Claim) {
	s.mu.Lock()
	s.pendingCompletions[jobID] = append(s.pendingCompletions[jobID], claim)
	s.mu.Unlock()
}

func (s *Scheduler) popPendingCompletion(jobID int64, matchAttempt int) (Claim, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.pendingCompletions[jobID]
	if len(q) == 0 {
		return Claim{}, false
	}
	idx := 0
	if matchAttempt > 0 {
		found := -1
		for i, c := range q {
			if c.Attempt == matchAttempt {
				found = i
				break
			}
		}
		if found < 0 {
			return Claim{}, false
		}
		idx = found
	}
	c := q[idx]
	q = append(q[:idx], q[idx+1:]...)
	if len(q) == 0 {
		delete(s.pendingCompletions, jobID)
	} else {
		s.pendingCompletions[jobID] = q
	}
	return c, true
}

func (s *Scheduler) registerActiveCancel(jobID int64, cancel context.CancelFunc) {
	s.mu.Lock()
	s.activeCancels[jobID] = cancel
	s.mu.Unlock()
}

func (s *Scheduler) unregisterActiveCancel(jobID int64) {
	s.mu.Lock()
	delete(s.activeCancels, jobID)
	s.mu.Unlock()
}

func (s *Scheduler) hasActiveCancel(jobID int64) bool {
	s.mu.Lock()
	_, ok := s.activeCancels[jobID]
	s.mu.Unlock()
	return ok
}

func deletePendingCancelNotificationTx(ctx context.Context, tx *sql.Tx, jobID int64) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM river_notification
		WHERE topic = 'river_control'
		  AND json_extract(payload, '$.action') = 'cancel'
		  AND CAST(json_extract(payload, '$.job_id') AS INTEGER) = ?
	`, jobID); err != nil {
		return fmt.Errorf("sched: delete pending cancel notification %d: %w", jobID, err)
	}
	return nil
}

func (s *Scheduler) cancelActiveContexts(jobIDs []int64) {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(jobIDs))
	for _, id := range jobIDs {
		if fn, ok := s.activeCancels[id]; ok && fn != nil {
			cancels = append(cancels, fn)
		}
	}
	s.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (s *Scheduler) pumpRiverEvents(ctx context.Context, ch <-chan *river.Event, unsub func(), doneCh chan struct{}) {
	defer close(doneCh)
	defer unsub()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev == nil {
				continue
			}
			raw := rawProgressEvent{}
			switch ev.Kind {
			case river.EventKindJobCompleted:
				raw.kind = "completed"
			case river.EventKindJobFailed:
				raw.kind = "failed"
			case river.EventKindJobCancelled:
				raw.kind = "canceled"
			case river.EventKindJobSnoozed:
				raw.kind = "snoozed"
			case river.EventKindJobInterrupted:
				raw.kind = "interrupted"
			case river.EventKindQueuePaused:
				raw.kind = "queue_paused"
			case river.EventKindQueueResumed:
				raw.kind = "queue_resumed"
			}
			if ev.Job != nil {
				v := viewFromRiverRow(ev.Job)
				v.EventKind = raw.kind
				raw.job = &v
				raw.paperID = extractPaperTag(ev.Job.Tags)
			}
			s.coalescer.Emit(raw)
		}
	}
}

type fencedWorker[T river.JobArgs] struct {
	river.WorkerDefaults[T]
	sched *Scheduler
	inner river.Worker[T]
}

func (w *fencedWorker[T]) Middleware(job *rivertype.JobRow) []rivertype.WorkerMiddleware {
	return w.inner.Middleware(job)
}

func (w *fencedWorker[T]) NextRetry(job *river.Job[T]) time.Time {
	return w.inner.NextRetry(job)
}

func (w *fencedWorker[T]) Timeout(job *river.Job[T]) time.Duration {
	return w.inner.Timeout(job)
}

func (w *fencedWorker[T]) Work(ctx context.Context, job *river.Job[T]) error {
	return w.sched.runFencedWork(ctx, job.JobRow, job.Args, job, func(workCtx context.Context) error {
		return w.inner.Work(workCtx, job)
	})
}

func (s *Scheduler) runFencedWork(
	ctx context.Context,
	job *rivertype.JobRow,
	args river.JobArgs,
	jobKey any,
	run func(context.Context) error,
) error {
	s.inFlight.Add(1)
	defer s.inFlight.Add(-1)

	paperID, docKey := resolveMeta(args, JobMeta{})
	if docKey == "" && paperID == "" {
		// Fallback to sched_jobs metadata if args didn't implement PaperArgs.
		_ = s.reader.QueryRowContext(ctx, `SELECT paper_id, doc_key FROM sched_jobs WHERE river_job_id = ?`, job.ID).Scan(&paperID, &docKey)
	}
	if docKey == "" {
		docKey = paperID
	}

	claim, err := s.beginClaim(ctx, job.ID, job.Attempt, job.Kind, paperID, docKey, job.CreatedAt)
	if err != nil {
		if errors.Is(err, ErrCanceled) {
			return river.JobCancel(err)
		}
		if errors.Is(err, ErrAttemptFenced) {
			return &fencedReturnError{jobID: job.ID, claimGen: 0, attempt: job.Attempt}
		}
		return err
	}

	releaseDoc, err := s.docLock.Acquire(ctx, docKey)
	if err != nil {
		return err
	}
	defer releaseDoc()

	jobCtx, cancelJob := context.WithCancelCause(WithClaim(ctx, claim))
	s.registerActiveCancel(job.ID, func() { cancelJob(ErrCanceled) })
	s.registerJobClaim(jobKey, claim)
	defer func() {
		s.unregisterJobClaim(jobKey)
		s.unregisterActiveCancel(job.ID)
		cancelJob(nil)
	}()

	if err := s.verifyClaimAfterDocLock(jobCtx, claim, paperID); err != nil {
		if errors.Is(err, ErrCanceled) || errors.Is(context.Cause(jobCtx), ErrCanceled) {
			_ = s.finalizeClaimOutcome(context.Background(), claim, true, ClassCanceled, "", false)
			return river.JobCancel(ErrCanceled)
		}
		if errors.Is(err, ErrAttemptFenced) {
			return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
		}
		return err
	}

	s.coalescer.Emit(rawProgressEvent{
		kind:    "started",
		paperID: paperID,
		job: &JobView{
			ID:        job.ID,
			Kind:      job.Kind,
			Queue:     job.Queue,
			PaperID:   paperID,
			DocKey:    docKey,
			State:     string(rivertype.JobStateRunning),
			Priority:  job.Priority,
			Attempt:   job.Attempt,
			EventKind: "started",
		},
	})

	err = run(jobCtx)
	if err == nil {
		if s.finalizeClaimOutcome(context.Background(), claim, true, "", "", true) {
			return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
		}
		s.setPendingCompletion(job.ID, claim)
		return nil
	}

	var se *StageError
	hasSE := errors.As(err, &se)

	// Interrupted attempt (River soft stop/shutdown): clear any prior error_class so
	// the job returns to available cleanly rather than retaining "transient".
	if (!hasSE || se.Class == ClassTransient) && errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Canceled) {
		if s.finalizeClaimOutcome(context.Background(), claim, true, "", "", false) {
			return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
		}
		s.setPendingCompletion(job.ID, claim)
		return err
	}

	if errors.Is(err, ErrCanceled) || (errors.Is(context.Cause(jobCtx), ErrCanceled) && (!hasSE || se.Class == ClassTransient)) {
		if s.finalizeClaimOutcome(context.Background(), claim, true, ClassCanceled, "", false) {
			return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
		}
		s.setPendingCompletion(job.ID, claim)
		return river.JobCancel(ErrCanceled)
	}

	if hasSE {
		switch se.Class {
		case ClassDefer:
			if s.finalizeClaimOutcome(context.Background(), claim, true, ClassDefer, deferReason(se), false) {
				return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
			}
			s.setPendingCompletion(job.ID, claim)
			return river.JobSnooze(se.Delay)
		case ClassSkipped:
			if s.finalizeClaimOutcome(context.Background(), claim, true, ClassSkipped, se.SkipReason, false) {
				return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
			}
			s.setPendingCompletion(job.ID, claim)
			return nil
		case ClassNeedsUser:
			if s.finalizeClaimOutcome(context.Background(), claim, true, ClassNeedsUser, "", false) {
				return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
			}
			s.setPendingCompletion(job.ID, claim)
			return river.JobCancel(se)
		case ClassPermanent:
			if s.finalizeClaimOutcome(context.Background(), claim, true, ClassPermanent, "", false) {
				return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
			}
			s.setPendingCompletion(job.ID, claim)
			return river.JobCancel(se)
		case ClassTransient:
			if s.finalizeClaimOutcome(context.Background(), claim, true, ClassTransient, "", false) {
				return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
			}
			s.setPendingCompletion(job.ID, claim)
			return se
		}
	}

	if errors.Is(err, ErrAttemptFenced) {
		return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
	}
	if s.finalizeClaimOutcome(context.Background(), claim, true, ClassTransient, "", false) {
		return &fencedReturnError{jobID: job.ID, claimGen: claim.Gen, attempt: job.Attempt}
	}
	s.setPendingCompletion(job.ID, claim)
	return err
}

type expRetryPolicy struct {
	base time.Duration
	max  time.Duration
}

func (p *expRetryPolicy) NextRetry(job *rivertype.JobRow) time.Time {
	n := len(job.Errors)
	if n < 1 {
		n = 1
	}
	shift := min(n-1, 20)
	delay := time.Duration(float64(p.base) * math.Pow(2, float64(shift)))
	if delay > p.max || delay <= 0 {
		delay = p.max
	}
	if delay > 0 {
		// Add up to 10% positive jitter to avoid retry herds.
		jitterMax := int64(delay / 10)
		if jitterMax > 0 {
			delay += time.Duration(rand.Int64N(jitterMax + 1))
		}
	}
	return time.Now().UTC().Add(delay)
}

func resolveMeta(args river.JobArgs, meta JobMeta) (paperID, docKey string) {
	paperID = meta.PaperID
	docKey = meta.DocKey
	if pa, ok := args.(PaperArgs); ok {
		if paperID == "" {
			paperID = pa.GetPaperID()
		}
		if docKey == "" {
			docKey = pa.GetDocKey()
		}
	}
	if docKey == "" {
		docKey = paperID
	}
	return paperID, docKey
}

// deferReason is the user-visible reason kept on a deferred job so the queue
// can say why it is waiting (for example a provider quota and its reset time).
func deferReason(se *StageError) string {
	if se == nil || se.Err == nil {
		return ""
	}
	msg := strings.TrimSpace(se.Err.Error())
	const maxLen = 500
	if len(msg) > maxLen {
		msg = msg[:maxLen]
	}
	return msg
}

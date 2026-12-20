package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/riverqueue/river/rivertype"
)

// CancelByPaper permanently cancels all active/queued work for paperID and records
// a final paper cancellation fence so in-flight work can never commit results.
func (s *Scheduler) CancelByPaper(ctx context.Context, paperID string) ([]int64, error) {
	if s == nil {
		return nil, errors.New("sched: scheduler is nil")
	}
	if strings.TrimSpace(paperID) == "" {
		return nil, errors.New("sched: paperID is required")
	}

	var canceledIDs []int64
	nowMS := time.Now().UnixMilli()
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sched_paper_cancels (paper_id, canceled_at)
			VALUES (?, ?)
			ON CONFLICT(paper_id) DO UPDATE SET
				canceled_at = MAX(sched_paper_cancels.canceled_at, excluded.canceled_at)
		`, paperID, nowMS); err != nil {
			return fmt.Errorf("sched: record paper cancel %q: %w", paperID, err)
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT rj.id
			FROM sched_jobs sj
			JOIN river_job rj ON rj.id = sj.river_job_id
			WHERE sj.paper_id = ?
			  AND rj.state NOT IN ('completed', 'cancelled', 'discarded')
		`, paperID)
		if err != nil {
			return fmt.Errorf("sched: list active jobs for paper %q: %w", paperID, err)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("sched: scan job id: %w", err)
			}
			canceledIDs = append(canceledIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("sched: iterate job ids: %w", err)
		}
		rows.Close()

		if _, err := tx.ExecContext(ctx, `
			UPDATE sched_jobs
			SET canceled_at = COALESCE(canceled_at, ?),
				error_class = CASE WHEN error_class = '' THEN ? ELSE error_class END,
				updated_at = ?
			WHERE paper_id = ? AND canceled_at IS NULL
			  AND river_job_id IN (
				SELECT id FROM river_job WHERE state NOT IN ('completed', 'cancelled', 'discarded')
			  )
		`, nowMS, string(ClassCanceled), nowMS, paperID); err != nil {
			return fmt.Errorf("sched: mark sched_jobs canceled for %q: %w", paperID, err)
		}

		for _, id := range canceledIDs {
			if _, err := s.client.JobCancelTx(ctx, tx, id); err != nil && !errors.Is(err, rivertype.ErrNotFound) {
				return fmt.Errorf("sched: cancel river job %d: %w", id, err)
			}
			// In-process running attempts are canceled synchronously via cancelActiveContexts;
			// remove the asynchronous river_control outbox notification so a delayed poll
			// cannot cancel a subsequent RetryJob attempt for the same job ID.
			if s.hasActiveCancel(id) {
				if err := deletePendingCancelNotificationTx(ctx, tx, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.cancelActiveContexts(canceledIDs)
	if len(canceledIDs) > 0 {
		s.coalescer.Emit(rawProgressEvent{
			kind:    "canceled",
			paperID: paperID,
			jobIDs:  slices.Clone(canceledIDs),
		})
	}
	return canceledIDs, nil
}

// RetryJob clears per-job cancellation/error metadata and immediately schedules a
// retryable, scheduled, or cancelled job for retry, returning ErrDuplicateActiveJob
// if an active duplicate already exists.
func (s *Scheduler) RetryJob(ctx context.Context, jobID int64) error {
	if s == nil || s.client == nil {
		return errors.New("sched: scheduler is nil")
	}
	nowMS := time.Now().UnixMilli()
	var paperID string
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var (
			state     string
			kind      string
			dedupeKey string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT rj.state, rj.kind, COALESCE(sj.paper_id, ''), COALESCE(sj.dedupe_key, '')
			FROM river_job rj
			LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE rj.id = ?
		`, jobID).Scan(&state, &kind, &paperID, &dedupeKey)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobNotFound
		}
		if err != nil {
			return fmt.Errorf("sched: load retry job %d: %w", jobID, err)
		}
		if state == string(rivertype.JobStateRunning) {
			// River's JobRetry leaves running jobs untouched; never bump claim_gen or
			// mutate sched_jobs while an active claim is executing.
			return nil
		}

		if dedupeKey != "" {
			var conflictID int64
			err := tx.QueryRowContext(ctx, `
				SELECT rj.id
				FROM sched_jobs sj
				JOIN river_job rj ON rj.id = sj.river_job_id
				WHERE sj.dedupe_key = ?
				  AND rj.id <> ?
				  AND rj.state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
				LIMIT 1
			`, dedupeKey, jobID).Scan(&conflictID)
			if err == nil {
				return fmt.Errorf("%w: job %d conflicts with active job %d", ErrDuplicateActiveJob, jobID, conflictID)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("sched: check duplicate dedupe_key %d: %w", jobID, err)
			}
		}

		if paperID != "" {
			// Ensure active work for a previously canceled paper is allowed to run
			// again once the user explicitly requests retry.
			if _, err := tx.ExecContext(ctx, `DELETE FROM sched_paper_cancels WHERE paper_id = ?`, paperID); err != nil {
				return fmt.Errorf("sched: clear paper cancel on retry %q: %w", paperID, err)
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sched_jobs
			SET canceled_at = NULL,
				error_class = '',
				skip_reason = '',
				claim_gen = claim_gen + 1,
				updated_at = ?
			WHERE river_job_id = ?
		`, nowMS, jobID); err != nil {
			return fmt.Errorf("sched: clear sched_jobs retry state %d: %w", jobID, err)
		}
		retriedRow, err := s.client.JobRetryTx(ctx, tx, jobID)
		if err != nil {
			if errors.Is(err, rivertype.ErrNotFound) {
				return ErrJobNotFound
			}
			if isSQLiteUniqueConstraintError(err) {
				return fmt.Errorf("%w: %v", ErrDuplicateActiveJob, err)
			}
			return fmt.Errorf("sched: retry job %d: %w", jobID, err)
		}
		if err := deletePendingCancelNotificationTx(ctx, tx, jobID); err != nil {
			return err
		}
		if retriedRow != nil {
			s.stageTxQueue(tx, retriedRow.Queue)
			if err := notifyQueueInsertTx(ctx, tx, retriedRow.Queue); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.coalescer.Emit(rawProgressEvent{
		kind:    "retried",
		paperID: paperID,
		jobID:   jobID,
		count:   1,
	})
	return nil
}

// RetryByStatus retries all jobs matching optional kinds and UI statuses in a
// single transaction, emitting one coalesced retried batch event (#9).
func (s *Scheduler) RetryByStatus(ctx context.Context, kinds []string, statuses []string) (BatchRetryResult, error) {
	if s == nil || s.client == nil {
		return BatchRetryResult{}, errors.New("sched: scheduler is nil")
	}
	var res BatchRetryResult
	var retriedIDs []int64
	nowMS := time.Now().UnixMilli()
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		// The callback may run again after a failed commit; start clean.
		res = BatchRetryResult{}
		retriedIDs = retriedIDs[:0]
		conds := []string{"rj.state <> 'running'"}
		var args []any
		if len(kinds) > 0 {
			ph := strings.Repeat("?,", len(kinds)-1) + "?"
			conds = append(conds, "rj.kind IN ("+ph+")")
			for _, k := range kinds {
				args = append(args, k)
			}
		}
		if len(statuses) > 0 {
			if clause, cArgs := UIStatusSQLClause(statuses); clause != "" {
				conds = append(conds, clause)
				args = append(args, cArgs...)
			}
		} else {
			conds = append(conds, "(rj.state IN ('retryable', 'discarded', 'cancelled'))")
		}
		query := fmt.Sprintf(`
			SELECT rj.id, COALESCE(sj.paper_id, ''), COALESCE(sj.dedupe_key, '')
			FROM river_job rj
			LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE %s
		`, strings.Join(conds, " AND "))

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("sched: query retryable jobs: %w", err)
		}
		type candidate struct {
			id        int64
			paperID   string
			dedupeKey string
		}
		var cands []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.id, &c.paperID, &c.dedupeKey); err != nil {
				rows.Close()
				return fmt.Errorf("sched: scan retry candidate: %w", err)
			}
			cands = append(cands, c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("sched: iterate retry candidates: %w", err)
		}
		rows.Close()

		seenDedupe := make(map[string]struct{}, len(cands))
		for _, c := range cands {
			if c.dedupeKey != "" {
				if _, dup := seenDedupe[c.dedupeKey]; dup {
					res.Failed++
					continue
				}
				var conflictID int64
				err := tx.QueryRowContext(ctx, `
					SELECT rj.id
					FROM sched_jobs sj
					JOIN river_job rj ON rj.id = sj.river_job_id
					WHERE sj.dedupe_key = ?
					  AND rj.id <> ?
					  AND rj.state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
					LIMIT 1
				`, c.dedupeKey, c.id).Scan(&conflictID)
				if err == nil {
					res.Failed++
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("sched: check batch retry conflict %d: %w", c.id, err)
				}
			}
			retriedRow, err := s.client.JobRetryTx(ctx, tx, c.id)
			if err != nil {
				if isSQLiteUniqueConstraintError(err) {
					res.Failed++
					continue
				}
				return fmt.Errorf("sched: retry job %d: %w", c.id, err)
			}
			if c.paperID != "" {
				_, _ = tx.ExecContext(ctx, `DELETE FROM sched_paper_cancels WHERE paper_id = ?`, c.paperID)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sched_jobs
				SET canceled_at = NULL,
					error_class = '',
					skip_reason = '',
					claim_gen = claim_gen + 1,
					updated_at = ?
				WHERE river_job_id = ?
			`, nowMS, c.id); err != nil {
				return fmt.Errorf("sched: clear sched_jobs %d: %w", c.id, err)
			}
			if err := deletePendingCancelNotificationTx(ctx, tx, c.id); err != nil {
				return err
			}
			if retriedRow != nil {
				s.stageTxQueue(tx, retriedRow.Queue)
				if err := notifyQueueInsertTx(ctx, tx, retriedRow.Queue); err != nil {
					return err
				}
			}
			if c.dedupeKey != "" {
				seenDedupe[c.dedupeKey] = struct{}{}
			}
			retriedIDs = append(retriedIDs, c.id)
			res.Succeeded++
		}
		return nil
	})
	if err != nil {
		return BatchRetryResult{Err: err}, err
	}
	if res.Succeeded > 0 {
		s.coalescer.Emit(rawProgressEvent{
			kind:   "retried",
			count:  res.Succeeded,
			jobIDs: retriedIDs,
		})
	}
	return res, nil
}

// RequeueSkippedByKind resets previously skipped completed jobs of kind,
// emitting one coalesced event for the burst (#9).
func (s *Scheduler) RequeueSkippedByKind(ctx context.Context, kind string) (int, error) {
	if s == nil || s.client == nil {
		return 0, errors.New("sched: scheduler is nil")
	}
	if strings.TrimSpace(kind) == "" {
		return 0, errors.New("sched: kind is required")
	}
	var retried int
	var retriedIDs []int64
	nowMS := time.Now().UnixMilli()
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		retried = 0
		retriedIDs = retriedIDs[:0]
		rows, err := tx.QueryContext(ctx, `
			SELECT rj.id, COALESCE(sj.paper_id, ''), COALESCE(sj.dedupe_key, '')
			FROM river_job rj
			JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE rj.kind = ? AND sj.error_class = ? AND rj.state <> 'running'
		`, kind, string(ClassSkipped))
		if err != nil {
			return fmt.Errorf("sched: query skipped jobs %s: %w", kind, err)
		}
		type item struct {
			id        int64
			paperID   string
			dedupeKey string
		}
		var items []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.id, &it.paperID, &it.dedupeKey); err != nil {
				rows.Close()
				return fmt.Errorf("sched: scan skipped job: %w", err)
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("sched: iterate skipped jobs: %w", err)
		}
		rows.Close()

		for _, it := range items {
			if it.dedupeKey != "" {
				var conflictID int64
				err := tx.QueryRowContext(ctx, `
					SELECT rj.id FROM sched_jobs sj
					JOIN river_job rj ON rj.id = sj.river_job_id
					WHERE sj.dedupe_key = ? AND rj.id <> ?
					  AND rj.state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
					LIMIT 1
				`, it.dedupeKey, it.id).Scan(&conflictID)
				if err == nil {
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("sched: check skipped conflict %d: %w", it.id, err)
				}
			}
			retriedRow, err := s.client.JobRetryTx(ctx, tx, it.id)
			if err != nil {
				if isSQLiteUniqueConstraintError(err) {
					continue
				}
				return fmt.Errorf("sched: requeue skipped job %d: %w", it.id, err)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sched_jobs
				SET canceled_at = NULL, error_class = '', skip_reason = '', claim_gen = claim_gen + 1, updated_at = ?
				WHERE river_job_id = ?
			`, nowMS, it.id); err != nil {
				return fmt.Errorf("sched: reset skipped sched_jobs %d: %w", it.id, err)
			}
			if err := deletePendingCancelNotificationTx(ctx, tx, it.id); err != nil {
				return err
			}
			if retriedRow != nil {
				s.stageTxQueue(tx, retriedRow.Queue)
				if err := notifyQueueInsertTx(ctx, tx, retriedRow.Queue); err != nil {
					return err
				}
			}
			retriedIDs = append(retriedIDs, it.id)
			retried++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if retried > 0 {
		s.coalescer.Emit(rawProgressEvent{
			kind:   "retried",
			count:  retried,
			jobIDs: retriedIDs,
		})
	}
	return retried, nil
}

// CancelJob cancels jobID if still active, leaving sibling jobs untouched (#4).
// Already-final jobs are left unmodified (C10).
func (s *Scheduler) CancelJob(ctx context.Context, jobID int64) error {
	if s == nil {
		return errors.New("sched: scheduler is nil")
	}
	nowMS := time.Now().UnixMilli()
	var (
		paperID     string
		canceled    bool
		canceledIDs []int64
	)
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRowContext(ctx, `
			SELECT rj.state, COALESCE(sj.paper_id, '')
			FROM river_job rj
			LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE rj.id = ?
		`, jobID).Scan(&state, &paperID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobNotFound
		}
		if err != nil {
			return fmt.Errorf("sched: load job %d: %w", jobID, err)
		}
		if state == string(rivertype.JobStateCompleted) ||
			state == string(rivertype.JobStateCancelled) ||
			state == string(rivertype.JobStateDiscarded) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sched_jobs
			SET canceled_at = COALESCE(canceled_at, ?),
				error_class = CASE WHEN error_class = '' THEN ? ELSE error_class END,
				updated_at = ?
			WHERE river_job_id = ?
		`, nowMS, string(ClassCanceled), nowMS, jobID); err != nil {
			return fmt.Errorf("sched: mark job %d canceled: %w", jobID, err)
		}
		if _, err := s.client.JobCancelTx(ctx, tx, jobID); err != nil && !errors.Is(err, rivertype.ErrNotFound) {
			return fmt.Errorf("sched: cancel river job %d: %w", jobID, err)
		}
		if s.hasActiveCancel(jobID) {
			if err := deletePendingCancelNotificationTx(ctx, tx, jobID); err != nil {
				return err
			}
		}
		canceled = true
		canceledIDs = append(canceledIDs, jobID)
		return nil
	})
	if err != nil {
		return err
	}
	if !canceled {
		return nil
	}
	s.cancelActiveContexts(canceledIDs)
	s.coalescer.Emit(rawProgressEvent{
		kind:    "canceled",
		paperID: paperID,
		jobID:   jobID,
	})
	return nil
}

// ClearPaperCancel removes an active paper cancellation hold so future newly
// enqueued work for paperID is permitted (jobs created before canceled_at remain fenced).
func (s *Scheduler) ClearPaperCancel(ctx context.Context, paperID string) error {
	if s == nil {
		return errors.New("sched: scheduler is nil")
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sched_paper_cancels WHERE paper_id = ?`, paperID); err != nil {
			return fmt.Errorf("sched: clear paper cancel %q: %w", paperID, err)
		}
		return nil
	})
}

// IsUserPaused reports whether user-initiated queue pause is persisted in settings.
func (s *Scheduler) IsUserPaused(ctx context.Context) (bool, error) {
	if s == nil || s.reader == nil {
		return false, nil
	}
	var raw string
	err := s.reader.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'pipeline.paused'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sched: query user pause: %w", err)
	}
	return strings.TrimSpace(raw) == "true", nil
}

func (s *Scheduler) setUserPaused(ctx context.Context, paused bool) error {
	val := "false"
	if paused {
		val = "true"
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO settings (key, value) VALUES ('pipeline.paused', ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value
		`, val); err != nil {
			return fmt.Errorf("sched: persist user pause: %w", err)
		}
		return nil
	})
}

// PauseQueue pauses a named River queue without setting user-initiated global pause.
func (s *Scheduler) PauseQueue(ctx context.Context, queue string) error {
	if s == nil || s.client == nil {
		return errors.New("sched: scheduler is nil")
	}
	if err := s.ensureQueueRows(ctx, queue); err != nil {
		return err
	}
	if err := s.client.QueuePause(ctx, queue, nil); err != nil {
		return fmt.Errorf("sched: pause queue %q: %w", queue, err)
	}
	s.coalescer.Emit(rawProgressEvent{kind: "queue_paused"})
	return nil
}

// ResumeQueue resumes a named River queue without clearing user-initiated global pause.
func (s *Scheduler) ResumeQueue(ctx context.Context, queue string) error {
	if s == nil || s.client == nil {
		return errors.New("sched: scheduler is nil")
	}
	if err := s.ensureQueueRows(ctx, queue); err != nil {
		return err
	}
	if err := s.client.QueueResume(ctx, queue, nil); err != nil {
		return fmt.Errorf("sched: resume queue %q: %w", queue, err)
	}
	s.coalescer.Emit(rawProgressEvent{kind: "queue_resumed"})
	return nil
}

// PauseAllQueues persists the user pause state and pauses every pipeline queue.
func (s *Scheduler) PauseAllQueues(ctx context.Context) error {
	if s == nil || s.client == nil {
		return errors.New("sched: scheduler is nil")
	}
	if err := s.setUserPaused(ctx, true); err != nil {
		return err
	}
	if err := s.ensureQueueRows(ctx, AllQueues...); err != nil {
		return err
	}
	if err := s.client.QueuePause(ctx, "*", nil); err != nil {
		return fmt.Errorf("sched: pause all queues: %w", err)
	}
	s.coalescer.Emit(rawProgressEvent{kind: "queue_paused"})
	return nil
}

// ResumeAllQueues clears the persisted user pause state and resumes every pipeline queue.
func (s *Scheduler) ResumeAllQueues(ctx context.Context) error {
	if s == nil || s.client == nil {
		return errors.New("sched: scheduler is nil")
	}
	if err := s.setUserPaused(ctx, false); err != nil {
		return err
	}
	if err := s.ensureQueueRows(ctx, AllQueues...); err != nil {
		return err
	}
	if err := s.client.QueueResume(ctx, "*", nil); err != nil {
		return fmt.Errorf("sched: resume all queues: %w", err)
	}
	s.coalescer.Emit(rawProgressEvent{kind: "queue_resumed"})
	return nil
}

func (s *Scheduler) ensureQueueRows(ctx context.Context, queues ...string) error {
	if len(queues) == 0 || s.cfg.ReadOnly {
		return nil
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, q := range queues {
			if q == "" || q == "*" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO river_queue (name, created_at, updated_at)
				VALUES (?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
			`, q); err != nil {
				return fmt.Errorf("sched: ensure river_queue %q: %w", q, err)
			}
		}
		return nil
	})
}

// InFlightCount returns the number of River worker attempts currently executing
// inside this Scheduler instance without performing database I/O.
func (s *Scheduler) InFlightCount() int {
	if s == nil {
		return 0
	}
	n := s.inFlight.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// ActiveOrQueuedCount returns the number of River jobs currently running or
// runnable (available/pending in non-paused queues, plus running), falling back
// to InFlightCount if the reader is unavailable. Paused queues' available jobs
// are excluded so a paused backlog does not block daemon idle-exit or restarts.
func (s *Scheduler) ActiveOrQueuedCount(ctx context.Context) int {
	if s == nil {
		return 0
	}
	inFlight := s.InFlightCount()
	if s.reader == nil {
		return inFlight
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	paused, _ := s.IsUserPaused(qCtx)
	var count int
	if paused {
		if err := s.reader.QueryRowContext(qCtx, `
			SELECT COUNT(*) FROM river_job
			WHERE state = 'running'
		`).Scan(&count); err != nil {
			return inFlight
		}
		return max(inFlight, count)
	}
	if err := s.reader.QueryRowContext(qCtx, `
		SELECT COUNT(*) FROM river_job j
		WHERE j.state = 'running'
		   OR (j.state IN ('available', 'pending')
		       AND NOT EXISTS (
		           SELECT 1 FROM river_queue q
		           WHERE q.name = j.queue AND q.paused_at IS NOT NULL
		       ))
	`).Scan(&count); err != nil {
		return inFlight
	}
	return max(inFlight, count)
}

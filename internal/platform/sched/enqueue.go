package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivertype"
)

// Enqueue inserts a River job and records sched_jobs tracking metadata in a single tx.
func Enqueue[T river.JobArgs](ctx context.Context, s *Scheduler, args T, meta JobMeta, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if s == nil {
		return nil, errors.New("sched: scheduler is nil")
	}
	var res *rivertype.JobInsertResult
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		res, err = EnqueueTx(ctx, tx, s, args, meta, opts)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// QueuedJobTx returns the newest not-yet-running job of kind (available, pending,
// scheduled or retryable) inside tx, or nil when none is queued.
func (s *Scheduler) QueuedJobTx(ctx context.Context, tx *sql.Tx, kind string) (*rivertype.JobRow, error) {
	if s == nil || s.client == nil {
		return nil, errors.New("sched: scheduler is nil")
	}
	if tx == nil {
		return nil, errors.New("sched: tx is nil")
	}
	var existingID int64
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM river_job
		WHERE kind = ? AND state IN ('available', 'pending', 'scheduled', 'retryable')
		ORDER BY id DESC LIMIT 1
	`, kind).Scan(&existingID)
	if err == nil && existingID > 0 {
		if row, gErr := s.client.JobGetTx(ctx, tx, existingID); gErr == nil {
			return row, nil
		}
		return nil, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("sched: check queued %s: %w", kind, err)
	}
	return nil, nil
}

// EnqueueTx inserts a River job and records sched_jobs metadata inside tx.
func EnqueueTx[T river.JobArgs](ctx context.Context, tx *sql.Tx, s *Scheduler, args T, meta JobMeta, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if s == nil || s.client == nil {
		return nil, errors.New("sched: scheduler is nil")
	}
	if tx == nil {
		return nil, errors.New("sched: tx is nil")
	}
	paperID, docKey := resolveMeta(args, meta)
	if paperID != "" {
		if meta.ResetPaperCancel {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sched_paper_cancels WHERE paper_id = ?`, paperID); err != nil {
				return nil, fmt.Errorf("sched: clear paper cancel %q: %w", paperID, err)
			}
		} else {
			var canceledAt int64
			err := tx.QueryRowContext(ctx, `SELECT canceled_at FROM sched_paper_cancels WHERE paper_id = ?`, paperID).Scan(&canceledAt)
			if err == nil {
				return nil, fmt.Errorf("%w: paper %s canceled at %d", ErrCanceled, paperID, canceledAt)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("sched: check paper cancel %q: %w", paperID, err)
			}
		}
	}

	opts = resolveInsertOpts(ctx, args, meta, opts)
	res, err := s.client.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, fmt.Errorf("sched: insert job %s: %w", args.Kind(), err)
	}
	if res != nil && res.Job != nil {
		s.stageTxQueue(tx, res.Job.Queue)
	}
	nowMS := time.Now().UnixMilli()
	createdMS := res.Job.CreatedAt.UnixMilli()
	if createdMS <= 0 {
		createdMS = nowMS
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sched_jobs (
			river_job_id, kind, paper_id, doc_key, dedupe_key,
			active_attempt, error_class, skip_reason, canceled_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 0, '', '', NULL, ?, ?)
		ON CONFLICT(river_job_id) DO UPDATE SET
			doc_key = CASE WHEN excluded.doc_key <> '' THEN excluded.doc_key ELSE sched_jobs.doc_key END,
			dedupe_key = CASE WHEN excluded.dedupe_key <> '' THEN excluded.dedupe_key ELSE sched_jobs.dedupe_key END,
			updated_at = excluded.updated_at
	`, res.Job.ID, res.Job.Kind, paperID, docKey, meta.DedupeKey, createdMS, nowMS); err != nil {
		return nil, fmt.Errorf("sched: record sched_jobs %d: %w", res.Job.ID, err)
	}
	return res, nil
}

func resolveInsertOpts(ctx context.Context, args river.JobArgs, meta JobMeta, opts *river.InsertOpts) *river.InsertOpts {
	prio := meta.Priority
	if prio <= 0 {
		prio = PriorityFromContext(ctx, 0)
	}
	if prio <= 0 {
		return opts
	}
	var resolved river.InsertOpts
	if opts != nil {
		resolved = *opts
	} else if withOpts, ok := any(args).(interface{ InsertOpts() river.InsertOpts }); ok {
		resolved = withOpts.InsertOpts()
	}
	if resolved.Priority == 0 || meta.Priority > 0 || PriorityFromContext(ctx, 0) > 0 {
		resolved.Priority = prio
	}
	return &resolved
}

// InsertTx is a non-generic transactional insert method on Scheduler so domain
// callers can insert any river.JobArgs + sched_jobs metadata in a business tx.
func (s *Scheduler) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, meta JobMeta, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return EnqueueTx(ctx, tx, s, args, meta, opts)
}

// FenceTx verifies inside tx that expectedClaimGen still owns jobID,
// river_job is still running on the active attempt, and neither the job nor its
// paper has been cancelled (M-A-17).
func (s *Scheduler) FenceTx(ctx context.Context, tx *sql.Tx, jobID int64, expectedClaimGen int64, paperID string) error {
	if tx == nil {
		return errors.New("sched: tx is nil")
	}
	var (
		state             string
		attempt           int
		cancelAttemptedAt sql.NullString
		createdAt         time.Time
	)
	err := tx.QueryRowContext(ctx, `
		SELECT
			state,
			attempt,
			CASE WHEN typeof(metadata) <> 'text' OR json_valid(metadata)
				THEN json_extract(json(metadata), '$.cancel_attempted_at')
			END,
			created_at
		FROM river_job
		WHERE id = ?
	`, jobID).Scan(&state, &attempt, &cancelAttemptedAt, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrJobNotFound
	}
	if err != nil {
		return fmt.Errorf("sched: fence query river_job %d: %w", jobID, err)
	}
	if state == string(rivertype.JobStateCancelled) || (cancelAttemptedAt.Valid && strings.TrimSpace(cancelAttemptedAt.String) != "") {
		return ErrCanceled
	}
	if state != string(rivertype.JobStateRunning) {
		return fmt.Errorf("%w: job %d state=%s want running", ErrAttemptFenced, jobID, state)
	}

	var (
		activeAttempt int
		claimGen      int64
		sjPaperID     string
		sjCanceledAt  sql.NullInt64
		sjCreatedAt   int64
	)
	err = tx.QueryRowContext(ctx, `
		SELECT active_attempt, claim_gen, paper_id, canceled_at, created_at
		FROM sched_jobs
		WHERE river_job_id = ?
	`, jobID).Scan(&activeAttempt, &claimGen, &sjPaperID, &sjCanceledAt, &sjCreatedAt)
	if err == nil {
		if sjCanceledAt.Valid {
			return ErrCanceled
		}
		if expectedClaimGen <= 0 || claimGen != expectedClaimGen {
			return fmt.Errorf("%w: job %d claim_gen=%d want %d", ErrAttemptFenced, jobID, claimGen, expectedClaimGen)
		}
		if activeAttempt != 0 && attempt != activeAttempt {
			return fmt.Errorf("%w: job %d river attempt=%d active_attempt=%d", ErrAttemptFenced, jobID, attempt, activeAttempt)
		}
		if paperID == "" {
			paperID = sjPaperID
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("sched: fence query sched_jobs %d: %w", jobID, err)
	} else if expectedClaimGen <= 0 {
		return fmt.Errorf("%w: job %d missing sched_jobs claim", ErrAttemptFenced, jobID)
	}

	if paperID != "" {
		var paperCanceledAt int64
		err := tx.QueryRowContext(ctx, `SELECT canceled_at FROM sched_paper_cancels WHERE paper_id = ?`, paperID).Scan(&paperCanceledAt)
		if err == nil {
			jobCreatedMS := sjCreatedAt
			if jobCreatedMS == 0 {
				jobCreatedMS = createdAt.UnixMilli()
			}
			if jobCreatedMS <= paperCanceledAt {
				return fmt.Errorf("%w: paper %s canceled", ErrCanceled, paperID)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sched: fence query paper cancel %q: %w", paperID, err)
		}
	}
	return nil
}

// CompleteTx runs FenceTx using the execution claim bound to ctx or job,
// executes fn (business writes and downstream EnqueueTx calls), clears error_class,
// and completes the River job in a single SQLite tx.
func CompleteTx[T river.JobArgs](
	ctx context.Context,
	s *Scheduler,
	job *river.Job[T],
	paperID string,
	fn func(tx *sql.Tx) error,
) error {
	if s == nil || job == nil {
		return errors.New("sched: scheduler and job are required")
	}
	if paperID == "" {
		paperID, _ = resolveMeta(job.Args, JobMeta{})
	}
	var expectedClaimGen int64
	if cl, ok := ClaimFromContext(ctx); ok && cl.JobID == job.ID {
		expectedClaimGen = cl.Gen
	} else if cl, ok := s.lookupJobClaim(job); ok && cl.JobID == job.ID {
		expectedClaimGen = cl.Gen
	}
	if expectedClaimGen <= 0 {
		return fmt.Errorf("%w: missing claim identity for job %d", ErrAttemptFenced, job.ID)
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.FenceTx(ctx, tx, job.ID, expectedClaimGen, paperID); err != nil {
			return err
		}
		if fn != nil {
			if err := fn(tx); err != nil {
				return err
			}
		}
		nowMS := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `
			UPDATE sched_jobs
			SET error_class = '', skip_reason = '', updated_at = ?
			WHERE river_job_id = ? AND claim_gen = ?
		`, nowMS, job.ID, expectedClaimGen); err != nil {
			return fmt.Errorf("sched: clear sched_jobs error_class %d: %w", job.ID, err)
		}
		if _, err := river.JobCompleteTx[*riversqlite.Driver](ctx, tx, job); err != nil {
			return fmt.Errorf("sched: complete job %d: %w", job.ID, err)
		}
		return nil
	})
}

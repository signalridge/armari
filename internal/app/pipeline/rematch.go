package pipeline

import (
	"context"
	"database/sql"
	"errors"

	"github.com/riverqueue/river/rivertype"

	"github.com/signalridge/armari/internal/platform/sched"
)

// EnqueueRematchRefsTx coalesces rematch_refs triggers inside tx so at most one queued
// (available/pending/scheduled/retryable) rematch_refs job exists at a time, while still
// scheduling a follow-up job if an earlier attempt is running. When a queued job already
// exists, that job row is returned with UniqueSkippedAsDuplicate=true.
func EnqueueRematchRefsTx(ctx context.Context, s *sched.Scheduler, tx *sql.Tx, reason string) (*rivertype.JobInsertResult, error) {
	if s == nil {
		return nil, errors.New("pipeline: scheduler is nil")
	}
	row, err := s.QueuedJobTx(ctx, tx, KindRematchRefs)
	if err != nil {
		return nil, err
	}
	if row != nil {
		return &rivertype.JobInsertResult{Job: row, UniqueSkippedAsDuplicate: true}, nil
	}
	return sched.EnqueueTx(ctx, tx, s, RematchRefsJobArgs{Reason: reason}, sched.JobMeta{
		DocKey: "maintenance:rematch_refs",
	}, nil)
}

// EnqueueRematchRefs coalesces rematch_refs triggers in its own write transaction.
func EnqueueRematchRefs(ctx context.Context, s *sched.Scheduler, reason string) (*rivertype.JobInsertResult, error) {
	if s == nil {
		return nil, errors.New("pipeline: scheduler is nil")
	}
	var res *rivertype.JobInsertResult
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		res, err = EnqueueRematchRefsTx(ctx, s, tx, reason)
		return err
	})
	return res, err
}

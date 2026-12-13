package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
)

type wireOpsJobEnqueuer struct {
	c *Container
}

// OpsJobEnqueuer returns an ops.JobEnqueuer backed directly by Container's River Scheduler.
func (c *Container) OpsJobEnqueuer() ops.JobEnqueuer {
	if c == nil {
		return nil
	}
	return &wireOpsJobEnqueuer{c: c}
}

func (e *wireOpsJobEnqueuer) EnqueueEmbedTx(ctx context.Context, tx *sql.Tx, paperID string) (model.Job, bool, error) {
	if e.c == nil || e.c.Sched == nil {
		return model.Job{}, false, errs.New(errs.CodeUnavailable, "embedding scheduler is unavailable")
	}
	paperID = strings.TrimSpace(paperID)
	if e.c.builtinEmbedModelMissing() {
		// The job would only end as skipped (model not installed); installing the
		// model backfills every paper missing embeddings.
		return model.Job{}, false, nil
	}
	args, meta, err := pipeline.BuildJobArgs(pipeline.EnqueueInput{
		Kind:      model.JobEmbed,
		PaperID:   paperID,
		DedupeKey: sched.DedupeKey(model.JobEmbed, paperID),
		Priority:  e.c.backgroundEmbedPriority(),
	})
	if err != nil {
		return model.Job{}, false, errs.Wrap(errs.CodeInvalidArgument, "build embed job args", err)
	}
	res, err := sched.EnqueueTx(ctx, tx, e.c.Sched, args, meta, nil)
	if err != nil {
		if errors.Is(err, sched.ErrCanceled) {
			return model.Job{}, false, nil
		}
		var unk *river.UnknownJobKindError
		if errors.As(err, &unk) {
			return model.Job{}, false, errs.Wrap(errs.CodeNoExecutor, fmt.Sprintf("no sched worker registered for %s", model.JobEmbed), err)
		}
		return model.Job{}, false, errs.Wrap(errs.CodeInternal, "enqueue embed job", err)
	}
	if res == nil || res.Job == nil {
		return model.Job{}, false, errs.New(errs.CodeInternal, "enqueue embed returned empty job")
	}
	return model.Job{
		ID:        fmt.Sprintf("river:%d", res.Job.ID),
		Kind:      res.Job.Kind,
		PaperID:   paperID,
		Status:    model.JobQueued,
		Priority:  res.Job.Priority,
		CreatedAt: res.Job.CreatedAt.UnixMilli(),
	}, true, nil
}

func (e *wireOpsJobEnqueuer) EnqueueRematchRefsTx(ctx context.Context, tx *sql.Tx) (model.Job, error) {
	if e.c == nil || e.c.Sched == nil {
		return model.Job{}, errs.New(errs.CodeUnavailable, "background job scheduler is unavailable for rematch_refs")
	}
	res, err := pipeline.EnqueueRematchRefsTx(ctx, e.c.Sched, tx, "ops")
	if err != nil {
		var unk *river.UnknownJobKindError
		if errors.As(err, &unk) {
			return model.Job{}, errs.Wrap(errs.CodeNoExecutor, fmt.Sprintf("no sched worker registered for %s", model.JobRematchRefs), err)
		}
		return model.Job{}, errs.Wrap(errs.CodeInternal, "enqueue rematch_refs job", err)
	}
	if res == nil || res.Job == nil {
		return model.Job{}, errs.New(errs.CodeInternal, "enqueue rematch_refs returned empty job")
	}
	return model.Job{
		ID:        fmt.Sprintf("river:%d", res.Job.ID),
		Kind:      res.Job.Kind,
		Status:    model.JobQueued,
		Priority:  res.Job.Priority,
		CreatedAt: res.Job.CreatedAt.UnixMilli(),
	}, nil
}

func (e *wireOpsJobEnqueuer) ClearPaperCancelTx(ctx context.Context, tx *sql.Tx, paperID string) error {
	paperID = strings.TrimSpace(paperID)
	if paperID == "" || tx == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sched_paper_cancels WHERE paper_id = ?`, paperID); err != nil {
		return errs.Wrap(errs.CodeInternal, "clear paper cancel marker", err)
	}
	return nil
}

func (e *wireOpsJobEnqueuer) EnqueueTx(ctx context.Context, tx *sql.Tx, req ops.TxEnqueueRequest) (model.Job, error) {
	if e.c == nil || e.c.Sched == nil {
		return model.Job{}, errs.New(errs.CodeUnavailable, fmt.Sprintf("background job scheduler is unavailable for %s", req.Kind))
	}
	dedupeKey := strings.TrimSpace(req.DedupeKey)
	if dedupeKey == "" {
		dedupeKey = fmt.Sprintf("%s:%s", req.Kind, req.PaperID)
	}
	jb := &ops.SchedJobBackend{Sched: e.c.Sched, Lane: e.c.jobLane}
	j, err := jb.EnqueueJobTx(ctx, tx, ops.EnqueueJobInput{
		Kind:      req.Kind,
		PaperID:   req.PaperID,
		Payload:   req.Payload,
		DedupeKey: dedupeKey,
		Priority:  req.Priority,
	})
	if err != nil {
		if errors.Is(err, sched.ErrCanceled) {
			return model.Job{}, nil
		}
		var unk *river.UnknownJobKindError
		if errors.As(err, &unk) {
			return model.Job{}, errs.Wrap(errs.CodeNoExecutor, fmt.Sprintf("no sched worker registered for %s", req.Kind), err)
		}
		return model.Job{}, errs.Wrap(errs.CodeInternal, fmt.Sprintf("enqueue %s job", req.Kind), err)
	}
	return j, nil
}

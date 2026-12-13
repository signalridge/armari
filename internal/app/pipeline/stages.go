package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/sched"
)

const defaultTrashHold = 30 * 24 * time.Hour

// CompleteTx finishes job inside a fenced write transaction (see sched.CompleteTx).
func CompleteTx[T river.JobArgs](ctx context.Context, s *sched.Scheduler, job *river.Job[T], paperID string, fn func(*sql.Tx) error) error {
	if s == nil || job == nil {
		return fmt.Errorf("%w: missing scheduler or job", sched.ErrAttemptFenced)
	}
	return sched.CompleteTx(ctx, s, job, paperID, fn)
}

// RunFencedPaperTx runs fn in a write transaction after verifying the current
// attempt still holds its claim for paperID.
func RunFencedPaperTx(ctx context.Context, s *sched.Scheduler, paperID string, fn func(*sql.Tx) error) error {
	if s == nil {
		return fmt.Errorf("%w: missing scheduler", sched.ErrAttemptFenced)
	}
	cl, ok := sched.ClaimFromContext(ctx)
	if !ok {
		return fmt.Errorf("%w: missing claim identity", sched.ErrAttemptFenced)
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.FenceTx(ctx, tx, cl.JobID, cl.Gen, paperID); err != nil {
			return err
		}
		if fn == nil {
			return nil
		}
		return fn(tx)
	})
}

// AcquirePool takes a provider concurrency slot from s; a nil scheduler or empty
// provider yields a no-op release.
func AcquirePool(ctx context.Context, s *sched.Scheduler, provider string, priority int) (func(), error) {
	if s == nil || provider == "" {
		return func() {}, nil
	}
	if priority <= 0 {
		priority = sched.PriorityBackground
	}
	return s.Pool().Acquire(ctx, provider, priority)
}

func (d Deps) acquirePool(ctx context.Context, provider string, priority int) (func(), error) {
	return AcquirePool(ctx, d.Sched, provider, priority)
}

func (d Deps) resolvePaperPDF(ctx context.Context, paper model.Paper, preferredAttID string) (*model.Attachment, string, error) {
	libDir, err := d.Host.LibraryDir(ctx)
	if err != nil {
		return nil, "", err
	}
	atts := paper.Attachments
	if len(atts) == 0 {
		atts, err = files.ListByPaper(ctx, d.DB, paper.ID)
		if err != nil {
			return nil, "", err
		}
	}
	for i := range atts {
		if preferredAttID != "" && atts[i].ID != preferredAttID {
			continue
		}
		if atts[i].Role == files.RoleMain || preferredAttID != "" {
			abs, err := files.ResolvePath(atts[i], libDir)
			if err != nil {
				return &atts[i], "", err
			}
			return &atts[i], abs, nil
		}
	}
	return nil, "", files.ErrNotFound
}

// WrapStageWriteErr classifies a write-transaction failure for the scheduler: fencing
// and cancellation pass through, stage errors are kept, everything else is transient.
func WrapStageWriteErr(err error) error {
	if errors.Is(err, sched.ErrAttemptFenced) || errors.Is(err, sched.ErrCanceled) {
		return err
	}
	var se *sched.StageError
	if errors.As(err, &se) {
		return se
	}
	return sched.TransientError(err)
}

type schedChunkEnqueuer struct {
	sched    *sched.Scheduler
	priority int
}

func (se schedChunkEnqueuer) EnqueueChunkJobTx(ctx context.Context, tx *sql.Tx, paperID, attachmentID, docID, docSHA256, parser, parserVersion, configHash string, nowMS int64) error {
	if se.sched == nil {
		return nil
	}
	cArgs := ChunkJobArgs{
		PaperID:        paperID,
		AttachmentID:   attachmentID,
		DocID:          docID,
		ChunkerVersion: chunk.DefaultChunkerVersion,
	}
	if _, err := se.sched.InsertTx(ctx, tx, cArgs, sched.JobMeta{
		PaperID:   paperID,
		DocKey:    cArgs.GetDocKey(),
		DedupeKey: sched.DedupeKey(KindChunk, paperID, attachmentID, docID, parser, parserVersion, configHash),
		Priority:  se.priority,
	}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
		return err
	}
	return nil
}

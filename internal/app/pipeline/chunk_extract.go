package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/sched"
)

func (d Deps) runExtractStage(ctx context.Context, job *river.Job[ExtractJobArgs]) error {
	client, rawURL := d.Host.LLM()

	if client == nil {
		return sched.SkipError("LLM provider not configured")
	}

	args := job.Args
	if args.PaperID == "" {
		return sched.PermanentError(errors.New("extract: paper_id is required"))
	}
	paper, err := d.Library.GetPaper(ctx, args.PaperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
		}
		return sched.TransientError(err)
	}

	var u *url.URL
	if strings.TrimSpace(rawURL) != "" {
		u, err = url.Parse(rawURL)
		if err != nil {
			return sched.NeedsUserError(fmt.Errorf("extract: invalid service URL: %w", err))
		}
	}
	if err := d.Privacy.Check(privacy.RequestMeta{
		Kind:    privacy.KindLLM,
		PaperID: paper.ID,
		Private: paper.Private,
		Source:  client.ModelID(),
	}, u); err != nil {
		return sched.SkipError(err.Error())
	}

	schemaID := args.SchemaID
	if schemaID == "" {
		schemaID = extract.BuiltinPaperCardSchemaID
	}
	reqCtx := sched.WithPriority(ctx, job.Priority)
	prepared, err := d.Extract.PrepareExtractPaper(reqCtx, paper.ID, schemaID, client, extract.ExtractOptions{
		Force: args.Force,
	})
	if err != nil {
		var stageErr *sched.StageError
		if errors.As(err, &stageErr) {
			return stageErr
		}
		var pausedErr *sched.PoolPausedError
		if errors.As(err, &pausedErr) {
			return sched.DeferError(pausedErr.RetryAfter, pausedErr)
		}
		if errors.Is(err, sched.ErrAttemptFenced) || errors.Is(err, sched.ErrCanceled) {
			return err
		}
		if errors.Is(err, privacy.ErrDenied) {
			return sched.SkipError(err.Error())
		}
		var le *llm.Error
		if errors.Is(err, llm.ErrRateLimited) || (errors.As(err, &le) && le.StatusCode == http.StatusTooManyRequests) {
			delay := sched.DefaultProviderPause
			if le != nil && le.RetryAfter > 0 {
				delay = le.RetryAfter
			}
			return sched.DeferError(delay, err)
		}
		if errors.Is(err, extract.ErrPrivatePaperRemote) {
			return sched.NeedsUserError(err)
		}
		if errors.Is(err, extract.ErrNoChunks) || errors.Is(err, extract.ErrPaperNotFound) {
			return sched.PermanentError(err)
		}
		switch llm.ClassifyError(err) {
		case llm.ClassTransient:
			return sched.TransientError(err)
		case llm.ClassNeedsUser:
			return sched.NeedsUserError(err)
		default:
			return sched.PermanentError(err)
		}
	}

	if err := CompleteTx(ctx, d.Sched, job, paper.ID, func(tx *sql.Tx) error {
		return extract.SavePreparedTx(ctx, tx, prepared)
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	if n := d.Host.Notifier(); n != nil {
		n.PapersChanged([]string{paper.ID})
	}
	return nil
}

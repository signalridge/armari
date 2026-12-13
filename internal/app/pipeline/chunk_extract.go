package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/sched"
)

func (d Deps) runChunkStage(ctx context.Context, job *river.Job[ChunkJobArgs]) error {
	args := job.Args
	if args.AttachmentID == "" && args.DocID == "" && args.PaperID == "" {
		return sched.PermanentError(errors.New("chunk: attachment_id or doc_id is required"))
	}

	var (
		docID       string
		attID       string
		paperID     string
		artifactDir string
	)
	if args.DocID != "" {
		var isCurrent int
		err := d.DB.Reader().QueryRowContext(ctx, `
			SELECT pd.id, pd.attachment_id, a.paper_id, pd.artifact_dir, pd.is_current
			FROM parsed_docs pd
			JOIN attachments a ON a.id = pd.attachment_id
			WHERE pd.id = ?
		`, args.DocID).Scan(&docID, &attID, &paperID, &artifactDir, &isCurrent)
		if errors.Is(err, sql.ErrNoRows) || isCurrent == 0 {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
		}
		if err != nil {
			return sched.TransientError(err)
		}
	} else {
		err := d.DB.Reader().QueryRowContext(ctx, `
			SELECT pd.id, pd.attachment_id, a.paper_id, pd.artifact_dir
			FROM parsed_docs pd
			JOIN attachments a ON a.id = pd.attachment_id
			WHERE (? <> '' AND pd.attachment_id = ? OR ? = '' AND a.paper_id = ?)
			  AND pd.is_current = 1
			LIMIT 1
		`, args.AttachmentID, args.AttachmentID, args.AttachmentID, args.PaperID).Scan(&docID, &attID, &paperID, &artifactDir)
		if errors.Is(err, sql.ErrNoRows) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
		}
		if err != nil {
			return sched.TransientError(err)
		}
	}

	libDir, err := d.Host.LibraryDir(ctx)
	if err != nil {
		return sched.PermanentError(err)
	}
	docBytes, err := os.ReadFile(filepath.Join(libDir, filepath.FromSlash(artifactDir), "doc.json"))
	if err != nil {
		return sched.PermanentError(fmt.Errorf("read doc.json: %w", err))
	}
	doc, err := docjson.Decode(docBytes)
	if err != nil {
		return sched.PermanentError(fmt.Errorf("decode doc.json: %w", err))
	}

	paper, err := d.Library.GetPaper(ctx, paperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
		}
		return sched.TransientError(err)
	}
	notes, err := d.Library.ListNotes(ctx, paperID)
	if err != nil {
		return sched.TransientError(err)
	}
	anns, err := library.ListAnnotationsByAttachmentQuery(ctx, d.DB.Reader(), attID)
	if err != nil {
		return sched.TransientError(err)
	}

	embedModelID := d.Host.EmbedModelID()

	embedPrio := d.Host.BackgroundEmbedPriority()
	if job.Priority <= sched.PriorityInteractive {
		embedPrio = sched.PriorityInteractive
	}

	var delta VecDelta
	err = CompleteTx(ctx, d.Sched, job, paperID, func(tx *sql.Tx) error {
		snap, err := snapshotAttachmentChunkEmbeddingsTx(ctx, tx, paperID, attID)
		if err != nil {
			return err
		}
		delta.AddRemoved(snap.oldChunkIDs...)
		knownSpecs := d.Host.KnownEmbedSpecsTx(ctx, tx)

		docIDs, err := chunk.ChunkDocTx(ctx, tx, docID, doc, chunk.Options{})
		if err != nil {
			return err
		}
		absIDs, err := chunk.ReplacePaperAbstractTx(ctx, tx, paperID, paper.Abstract, chunk.Options{})
		if err != nil {
			return err
		}
		noteIDs, err := chunk.ReplacePaperNotesTx(ctx, tx, paperID, notes, chunk.Options{})
		if err != nil {
			return err
		}
		annIDs, err := chunk.ReplaceAttachmentAnnotationsTx(ctx, tx, attID, anns, chunk.Options{})
		if err != nil {
			return err
		}
		allNewIDs := make([]int64, 0, len(docIDs)+len(absIDs)+len(noteIDs)+len(annIDs))
		allNewIDs = append(allNewIDs, docIDs...)
		allNewIDs = append(allNewIDs, absIDs...)
		allNewIDs = append(allNewIDs, noteIDs...)
		allNewIDs = append(allNewIDs, annIDs...)
		reusedEmbs, err := stampAndReuseEmbeddingsTx(ctx, tx, paperID, paper.Title, chunk.DefaultChunkerVersion, allNewIDs, snap, knownSpecs)
		if err != nil {
			return err
		}
		delta.addUpserts(reusedEmbs...)

		if d.Sched != nil && !args.SkipEmbed {
			if err := d.Host.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
				PaperID:      paperID,
				AttachmentID: attID,
				DocID:        docID,
				ModelID:      embedModelID,
			}, embedPrio); err != nil && !errors.Is(err, sched.ErrCanceled) {
				return fmt.Errorf("chunk: enqueue embed: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, chunk.ErrDocNotCurrent) || errors.Is(err, chunk.ErrDocNotFound) {
			return nil
		}
		return WrapStageWriteErr(err)
	}

	delta.Apply(d.Host.VecIndex())

	if s := d.Host.SearcherInstance(); s != nil {
		s.InvalidateCache()
	}
	return nil
}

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

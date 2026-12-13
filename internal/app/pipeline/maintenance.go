package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

func (d Deps) runCheckFilesStage(ctx context.Context, job *river.Job[CheckFilesJobArgs]) error {
	libDir, err := d.Host.LibraryDir(ctx)
	if err != nil {
		return sched.PermanentError(err)
	}
	results, updates, err := files.CollectCheckUpdates(ctx, d.DB, libDir)
	if err != nil {
		return WrapStageWriteErr(err)
	}
	var applied []int
	if err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
		var applyErr error
		applied, applyErr = files.ApplyCheckUpdatesTx(ctx, tx, updates)
		return applyErr
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	// Rows relinked/moved while hashing were skipped by the guarded UPDATE; they
	// are re-checked next round and must not be reported as changed.
	files.ResetUnapplied(results, updates, applied)
	changedPapers := make([]string, 0)
	for _, r := range results {
		if r.OldState != r.NewState {
			changedPapers = append(changedPapers, r.PaperID)
		}
	}
	if len(changedPapers) > 0 {
		if n := d.Host.Notifier(); n != nil {
			n.PapersChanged(changedPapers)
		}
	}
	return nil
}

func (d Deps) runTrashPurgeStage(ctx context.Context, job *river.Job[TrashPurgeJobArgs]) error {
	purgeLock, err := d.DB.AcquireTrashPurgeLock()
	if err != nil {
		if errors.Is(err, store.ErrLockBusy) {
			return sched.SkipError("paused during backup")
		}
		return sched.TransientError(err)
	}
	defer func() {
		_ = purgeLock.Close()
	}()

	libDir, err := d.Host.LibraryDir(ctx)
	if err != nil {
		return sched.PermanentError(err)
	}
	var delta VecDelta
	if err := RunFencedPaperTx(ctx, d.Sched, "", func(tx *sql.Tx) error {
		now := time.Now()
		cutoff := now.Add(-defaultTrashHold).UnixMilli()
		if err := delta.CollectRemovedTx(ctx, tx, `
			SELECT c.id FROM chunks c
			JOIN papers p ON p.id = c.paper_id
			WHERE p.deleted_at IS NOT NULL AND p.deleted_at <= ?
		`, cutoff); err != nil {
			return err
		}
		_, err := library.PurgeExpiredTrashTx(ctx, tx, now, defaultTrashHold)
		return err
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	delta.Apply(d.Host.VecIndex())
	completedRel, err := files.FlushPendingDeletesDiskLocked(ctx, d.DB, libDir)
	if err != nil {
		return WrapStageWriteErr(err)
	}
	if err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
		return files.ClearPendingDeletesTx(ctx, tx, completedRel)
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	return nil
}

type rebuildPaperItem struct {
	id       string
	abstract string
	notes    []model.Note
}

type rebuildAttItem struct {
	paperID     string
	attID       string
	role        string
	contentType string
	sha         string
	state       string
	anns        []model.Annotation
}

func (d Deps) runRebuildIndexStage(ctx context.Context, job *river.Job[RebuildIndexJobArgs]) error {
	args := job.Args

	var (
		papers []rebuildPaperItem
		atts   []rebuildAttItem
	)
	if args.RebuildAllDerived {
		pRows, err := d.DB.Reader().QueryContext(ctx, `
			SELECT id, abstract
			FROM papers
			WHERE deleted_at IS NULL
			ORDER BY seq ASC
		`)
		if err != nil {
			return sched.TransientError(err)
		}
		for pRows.Next() {
			var p rebuildPaperItem
			if err := pRows.Scan(&p.id, &p.abstract); err != nil {
				_ = pRows.Close()
				return sched.TransientError(err)
			}
			papers = append(papers, p)
		}
		if err := pRows.Err(); err != nil {
			_ = pRows.Close()
			return sched.TransientError(err)
		}
		_ = pRows.Close()

		for i := range papers {
			notes, err := d.Library.ListNotes(ctx, papers[i].id)
			if err != nil {
				return sched.TransientError(err)
			}
			papers[i].notes = notes
		}

		aRows, err := d.DB.Reader().QueryContext(ctx, `
			SELECT a.paper_id, a.id, a.role, a.content_type, a.sha256, a.state
			FROM attachments a
			JOIN papers p ON p.id = a.paper_id
			WHERE p.deleted_at IS NULL
			ORDER BY a.added_at ASC, a.id ASC
		`)
		if err != nil {
			return sched.TransientError(err)
		}
		for aRows.Next() {
			var a rebuildAttItem
			if err := aRows.Scan(&a.paperID, &a.attID, &a.role, &a.contentType, &a.sha, &a.state); err != nil {
				_ = aRows.Close()
				return sched.TransientError(err)
			}
			atts = append(atts, a)
		}
		if err := aRows.Err(); err != nil {
			_ = aRows.Close()
			return sched.TransientError(err)
		}
		_ = aRows.Close()

		for i := range atts {
			anns, err := library.ListAnnotationsByAttachmentQuery(ctx, d.DB.Reader(), atts[i].attID)
			if err != nil {
				return sched.TransientError(err)
			}
			atts[i].anns = anns
		}
	}

	papersWithTextChunks := make(map[string]bool)
	runTag := fmt.Sprintf("rebuild:%d", job.ID)
	err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
		if err := d.Library.RebuildPaperFTSTx(ctx, tx); err != nil {
			return err
		}
		if err := ftsindex.ClearChunks(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, text FROM chunks ORDER BY id ASC`)
		if err != nil {
			return err
		}
		type item struct {
			id   int64
			text string
		}
		var items []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.id, &it.text); err != nil {
				rows.Close()
				return err
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, it := range items {
			if err := ftsindex.InsertChunk(ctx, tx, it.id, it.text); err != nil {
				return err
			}
		}
		if err := BumpMetaGenTx(ctx, tx, "chunk_fts_gen"); err != nil {
			return err
		}

		if args.RebuildAllDerived {
			for _, p := range papers {
				absIDs, err := chunk.ReplacePaperAbstractTx(ctx, tx, p.id, p.abstract, chunk.Options{})
				if err != nil {
					return err
				}
				noteIDs, err := chunk.ReplacePaperNotesTx(ctx, tx, p.id, p.notes, chunk.Options{})
				if err != nil {
					return err
				}
				if len(absIDs) > 0 || len(noteIDs) > 0 {
					papersWithTextChunks[p.id] = true
				}
			}
			for _, a := range atts {
				annIDs, err := chunk.ReplaceAttachmentAnnotationsTx(ctx, tx, a.attID, a.anns, chunk.Options{})
				if err != nil {
					return err
				}
				if len(annIDs) > 0 {
					papersWithTextChunks[a.paperID] = true
				}
			}
			if err := d.enqueueDerivedRebuildsTx(ctx, tx, runTag, atts, papersWithTextChunks); err != nil {
				return err
			}
			if _, err := d.DB.ConsumeRebuildFlagTx(ctx, tx, nil); err != nil {
				return err
			}
			if err := BumpMetaGenTx(ctx, tx, "embeddings_gen"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return WrapStageWriteErr(err)
	}
	if args.RebuildAllDerived && d.Host.VecIndex() != nil {
		d.Host.VecIndex().Reset()
	}

	if s := d.Host.SearcherInstance(); s != nil {
		s.InvalidateCache()
	}
	return nil
}

func (d Deps) enqueueDerivedRebuildsTx(ctx context.Context, tx *sql.Tx, runTag string, atts []rebuildAttItem, papersWithTextChunks map[string]bool) error {
	if d.Sched == nil {
		return nil
	}
	papersWithLocalPDFChain := make(map[string]bool)
	for _, a := range atts {
		if a.contentType != "application/pdf" {
			continue
		}
		if a.state == model.StateMissing || a.state == model.StateRemote {
			continue
		}
		idArgs := IdentifyJobArgs{
			PaperID:          a.paperID,
			AttachmentID:     a.attID,
			AttachmentSHA256: a.sha,
			RunTag:           runTag,
		}
		if _, err := d.Sched.InsertTx(ctx, tx, idArgs, sched.JobMeta{
			PaperID:          a.paperID,
			DocKey:           idArgs.GetDocKey(),
			DedupeKey:        sched.DedupeKey(KindIdentify, a.paperID, a.attID, runTag),
			ResetPaperCancel: false,
		}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("rebuild enqueue identify %s: %w", a.attID, err)
		}
		pArgs := ParseBuiltinJobArgs{
			PaperID:          a.paperID,
			AttachmentID:     a.attID,
			AttachmentSHA256: a.sha,
			Parser:           "builtin",
			RunTag:           runTag,
		}
		if _, err := d.Sched.InsertTx(ctx, tx, pArgs, sched.JobMeta{
			PaperID:   a.paperID,
			DocKey:    pArgs.GetDocKey(),
			DedupeKey: sched.DedupeKey(KindParseBuiltin, a.attID, a.sha, runTag),
		}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("rebuild enqueue parse.builtin %s: %w", a.attID, err)
		}
		papersWithLocalPDFChain[a.paperID] = true
	}

	for paperID := range papersWithTextChunks {
		if papersWithLocalPDFChain[paperID] {
			continue
		}
		if err := d.Host.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{PaperID: paperID}, d.Host.BackgroundEmbedPriority()); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("rebuild enqueue embed for paper %s: %w", paperID, err)
		}
	}
	return nil
}

func (d Deps) runRematchRefsStage(ctx context.Context, job *river.Job[RematchRefsJobArgs]) error {
	_, diffs, err := d.ComputeRefRematchDiffs(ctx)
	if err != nil {
		return sched.TransientError(err)
	}
	if err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
		return library.ApplyRefDiffsTx(ctx, tx, diffs)
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	return nil
}

func (d Deps) runSubscriptionRefreshStage(ctx context.Context, job *river.Job[SubscriptionRefreshJobArgs]) error {
	if d.Subscriptions == nil {
		return sched.PermanentError(errors.New("subscription_refresh: subscription store is not initialized"))
	}
	args := job.Args
	subID := strings.TrimSpace(args.ID)

	classifySubErr := func(err error) error {
		if errors.Is(err, subscription.ErrOutboundDenied) {
			return sched.SkipError(err.Error())
		}
		if errors.Is(err, subscription.ErrNotFound) || errors.Is(err, subscription.ErrInvalidInput) {
			return sched.PermanentError(err)
		}
		var httpErr *subscription.HTTPStatusError
		if errors.As(err, &httpErr) {
			switch httpErr.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				return sched.NeedsUserError(err)
			case http.StatusBadRequest, http.StatusNotFound, http.StatusGone:
				return sched.PermanentError(err)
			}
		}
		return sched.TransientError(err)
	}

	refreshWithPool := func(sub subscription.Subscription) (subscription.PreparedRefresh, error) {
		releasePool, poolErr := d.acquirePool(ctx, "scrape", job.Priority)
		if poolErr != nil {
			var pausedErr *sched.PoolPausedError
			if errors.As(poolErr, &pausedErr) {
				return subscription.PreparedRefresh{}, sched.DeferError(pausedErr.RetryAfter, pausedErr)
			}
			return subscription.PreparedRefresh{}, sched.TransientError(poolErr)
		}
		prep := d.Subscriptions.PrepareRefresh(ctx, sub)
		if prep.FetchErr != nil {
			var httpErr *subscription.HTTPStatusError
			if errors.As(prep.FetchErr, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests && d.Sched != nil {
				delay := httpErr.RetryAfter
				if delay <= 0 {
					delay = sched.DefaultProviderPause
				}
				d.Sched.Pool().Pause("scrape", delay)
				releasePool()
				return prep, sched.DeferError(delay, prep.FetchErr)
			}
		}
		releasePool()
		return prep, nil
	}

	if subID != "" {
		sub, err := d.Subscriptions.Get(ctx, subID)
		if err != nil {
			return classifySubErr(err)
		}
		prep, deferOrTransient := refreshWithPool(sub)
		if deferOrTransient != nil {
			return deferOrTransient
		}
		if prep.FetchErr != nil {
			if err := RunFencedPaperTx(ctx, d.Sched, "", func(tx *sql.Tx) error {
				_, err := subscription.ApplyRefreshTx(ctx, tx, prep)
				return err
			}); err != nil {
				return WrapStageWriteErr(err)
			}
			return classifySubErr(prep.FetchErr)
		}
		if err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
			_, err := subscription.ApplyRefreshTx(ctx, tx, prep)
			return err
		}); err != nil {
			return WrapStageWriteErr(err)
		}
		return nil
	}

	subs, err := d.Subscriptions.List(ctx)
	if err != nil {
		return sched.TransientError(err)
	}
	var (
		totalCount int
		okCount    int
		firstErr   error
	)
	for _, sub := range subs {
		if !args.IncludeDisabled && !sub.Enabled {
			continue
		}
		totalCount++
		prep, deferOrTransient := refreshWithPool(sub)
		if deferOrTransient != nil {
			return deferOrTransient
		}
		if err := RunFencedPaperTx(ctx, d.Sched, "", func(tx *sql.Tx) error {
			_, err := subscription.ApplyRefreshTx(ctx, tx, prep)
			return err
		}); err != nil {
			return WrapStageWriteErr(err)
		}
		if prep.FetchErr == nil {
			okCount++
		} else if firstErr == nil {
			firstErr = prep.FetchErr
		}
	}
	if totalCount > 0 && okCount == 0 && firstErr != nil {
		return classifySubErr(firstErr)
	}
	if err := CompleteTx(ctx, d.Sched, job, "", nil); err != nil {
		return WrapStageWriteErr(err)
	}
	return nil
}

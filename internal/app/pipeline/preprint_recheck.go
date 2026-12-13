package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

func (d Deps) runPreprintRecheckStage(ctx context.Context, job *river.Job[PreprintRecheckJobArgs]) error {
	if d.Library == nil || d.DB == nil {
		return sched.PermanentError(errors.New("preprint_recheck: container is not initialized"))
	}
	args := job.Args
	nowMs := time.Now().UnixMilli()
	intervalMs := int64(preprintRecheckInterval / time.Millisecond)

	// Sweep mode fans out one per-paper PreprintRecheckJobArgs so each paper
	// serializes on its "net:<paperID>" docLock and one failure never aborts others.
	paperID := strings.TrimSpace(args.PaperID)
	if paperID == "" {
		if d.Privacy != nil {
			idErr := d.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier}, nil)
			titleErr := d.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindScrapeTitle}, nil)
			if idErr != nil && titleErr != nil {
				return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, "", nil))
			}
		}
		forceFlag := 0
		if args.Force {
			forceFlag = 1
		}
		cutoff := nowMs - intervalMs
		rows, err := d.DB.Reader().QueryContext(ctx, `
			SELECT p.id
			FROM papers p
			LEFT JOIN preprint_rechecks pr ON pr.paper_id = p.id
			WHERE p.deleted_at IS NULL AND p.private = 0 AND p.type = 'preprint'
			  AND (? = 1 OR pr.checked_at IS NULL OR pr.checked_at <= ?)
			ORDER BY p.updated_at ASC
			LIMIT 200
		`, forceFlag, cutoff)
		if err != nil {
			return sched.TransientError(err)
		}
		var candidateIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return sched.TransientError(err)
			}
			candidateIDs = append(candidateIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return sched.TransientError(err)
		}
		_ = rows.Close()

		if err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
			for _, id := range candidateIDs {
				child := PreprintRecheckJobArgs{PaperID: id, Force: args.Force}
				if _, err := d.Sched.InsertTx(ctx, tx, child, sched.JobMeta{
					PaperID:  id,
					DocKey:   child.GetDocKey(),
					Priority: sched.PriorityLow,
				}, nil); err != nil {
					if errors.Is(err, sched.ErrCanceled) {
						continue
					}
					return err
				}
			}
			return nil
		}); err != nil {
			return WrapStageWriteErr(err)
		}
		return nil
	}

	paper, err := d.Library.GetPaper(ctx, paperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
		}
		return sched.TransientError(err)
	}
	if paper.DeletedAt != nil || paper.Type != "preprint" {
		return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
	}
	if paper.Private {
		return sched.SkipError("preprint_recheck skipped: paper is private")
	}
	if d.Privacy != nil {
		idErr := d.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: paper.ID, Private: paper.Private}, nil)
		titleErr := d.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindScrapeTitle, PaperID: paper.ID, Private: paper.Private}, nil)
		if idErr != nil && titleErr != nil {
			return sched.SkipError("preprint_recheck skipped: outbound requests disabled in current privacy mode")
		}
	}
	if !args.Force {
		if checkedAt, ok, err := d.lastPreprintRecheckAt(ctx, paper.ID); err == nil && ok && nowMs-checkedAt < intervalMs {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paper.ID, nil))
		}
	}

	scrapers := d.Host.BuildScrapers(ctx)
	_, patches, _, handled, err := d.scrapeOnePaper(ctx, paper.ID, "", job.ID, job.Attempt, job.Priority, scrapers)
	if err != nil {
		return err
	}
	if !handled {
		return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paper.ID, nil))
	}

	officialPatches := make([]collectedScrapePatch, 0, len(patches))
	for _, cp := range patches {
		p := cp.patch
		if isFormalPublicationPatch(p, paper) {
			p.ResetExternalFields = false
			officialPatches = append(officialPatches, collectedScrapePatch{
				paperID: cp.paperID,
				patch:   p,
			})
		}
	}

	if len(officialPatches) == 0 {
		// Record recheck watermark only; never touch papers.updated_at or papers.revision on no-op.
		if err := CompleteTx(ctx, d.Sched, job, paper.ID, func(tx *sql.Tx) error {
			return upsertPreprintRecheckTx(ctx, tx, paper.ID, nowMs)
		}); err != nil {
			return WrapStageWriteErr(err)
		}
		return nil
	}

	applier := &libraryPatchApplier{lib: d.Library, db: d.DB}
	embedModelID := d.Host.EmbedModelID()
	var delta VecDelta
	if err := CompleteTx(ctx, d.Sched, job, paper.ID, func(tx *sql.Tx) error {
		var needsEmbed bool
		for _, cp := range officialPatches {
			eff, err := applier.ApplyPatchTx(ctx, tx, cp.paperID, cp.patch, &delta)
			if err != nil {
				return err
			}
			if eff.AbstractReplaced || eff.TitleChanged {
				needsEmbed = true
			}
		}
		if _, err := d.Library.ApplyEnrichmentTx(ctx, tx, paper.ID, "preprint_recheck", library.EnrichmentPatch{
			Extra: map[string]any{"preprint_promoted_at": nowMs},
		}); err != nil {
			return err
		}
		if needsEmbed && d.Sched != nil {
			if err := d.Host.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
				PaperID: paper.ID,
				ModelID: embedModelID,
			}, d.Host.BackgroundEmbedPriority()); err != nil && !errors.Is(err, sched.ErrCanceled) {
				return fmt.Errorf("preprint_recheck: enqueue embed for %s: %w", paper.ID, err)
			}
		}
		return upsertPreprintRecheckTx(ctx, tx, paper.ID, nowMs)
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	delta.Apply(d.Host.VecIndex())
	if n := d.Host.Notifier(); n != nil {
		n.PapersChanged([]string{paper.ID})
	}
	return nil
}

func isFormalPublicationPatch(p scrape.Patch, existing model.Paper) bool {
	if p.IsPreprint || strings.EqualFold(strings.TrimSpace(p.Source), scrape.SourceArXiv) {
		return false
	}
	typeLockedByUser := existing.FieldSources != nil && existing.FieldSources[scrape.FieldType] == "user"
	pType := strings.TrimSpace(p.Type)
	if !typeLockedByUser {
		if pType == "" || strings.EqualFold(pType, "preprint") {
			return false
		}
	}
	// Require positive formal publication evidence: a non-preprint formal DOI and/or a non-preprint venue.
	normDOI, hasDOI := ident.NormalizeDOI(p.DOI)
	hasFormalDOI := hasDOI && !ident.IsPreprintDOI(normDOI)
	venue := strings.TrimSpace(p.Venue)
	venueShort := strings.TrimSpace(p.VenueShort)
	hasFormalVenue := (venue != "" && !ident.IsPreprintVenue(venue)) || (venueShort != "" && !ident.IsPreprintVenue(venueShort))
	if !hasFormalDOI && !hasFormalVenue {
		return false
	}
	if p.Title != "" && existing.Title != "" && scrape.TitleSimilarity(p.Title, existing.Title) < 0.85 {
		normCur, okCur := ident.NormalizeDOI(existing.DOI)
		if !(okCur && hasFormalDOI && normCur == normDOI) {
			return false
		}
	}
	return true
}

func upsertPreprintRecheckTx(ctx context.Context, tx *sql.Tx, paperID string, nowMs int64) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO preprint_rechecks (paper_id, checked_at)
		VALUES (?, ?)
		ON CONFLICT(paper_id) DO UPDATE SET checked_at = excluded.checked_at
	`, paperID, nowMs)
	return err
}

// LastPreprintRecheckAt returns the timestamp (Unix ms) recorded in preprint_rechecks
// for paperID without reading or modifying papers.updated_at/revision.
func LastPreprintRecheckAt(ctx context.Context, db *store.DB, paperID string) (int64, bool, error) {
	if db == nil {
		return 0, false, nil
	}
	var checkedAt int64
	err := db.Reader().QueryRowContext(ctx, `SELECT checked_at FROM preprint_rechecks WHERE paper_id = ?`, paperID).Scan(&checkedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return checkedAt, true, nil
}

func (d Deps) lastPreprintRecheckAt(ctx context.Context, paperID string) (int64, bool, error) {
	return LastPreprintRecheckAt(ctx, d.DB, paperID)
}

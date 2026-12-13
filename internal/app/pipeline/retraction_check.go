package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// retractionSweepBatch caps how many due papers one sweep fans out.
const retractionSweepBatch = 200

// runRetractionCheckStage looks up retraction notices for one paper, or sweeps
// the papers that are due and fans out one job per paper (P1-13).
func (d Deps) runRetractionCheckStage(ctx context.Context, job *river.Job[RetractionCheckJobArgs]) error {
	if d.Library == nil || d.DB == nil {
		return sched.PermanentError(errors.New("retraction_check: container is not initialized"))
	}
	args := job.Args
	nowMs := time.Now().UnixMilli()
	intervalMs := int64(RetractionRecheckInterval / time.Millisecond)

	paperID := strings.TrimSpace(args.PaperID)
	if paperID == "" {
		return d.sweepRetractionChecks(ctx, job, nowMs-intervalMs)
	}

	paper, err := d.Library.GetPaper(ctx, paperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
		}
		return sched.TransientError(err)
	}
	if paper.DeletedAt != nil || paper.Private {
		return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
	}
	prev, hadPrev := retraction.ParseExtra(paper.Extra)
	doi, hasDOI := ident.NormalizeDOI(paper.DOI)
	if !hasDOI {
		// The DOI was cleared: whatever was stored belonged to the old one.
		return d.finishRetractionCheck(ctx, job, paper.ID, "", nowMs, hadPrev, nil)
	}
	if d.Privacy != nil {
		meta := privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: paper.ID, Private: paper.Private}
		if err := d.Privacy.Check(meta, nil); err != nil {
			return sched.SkipError("retraction_check skipped: outbound requests disabled in current privacy mode")
		}
	}
	if !args.Force {
		if at, rcDOI, ok, err := retractionCheckRow(ctx, d.DB, paper.ID); err == nil && ok && rcDOI == doi && nowMs-at < intervalMs {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paper.ID, nil))
		}
	}
	checker := d.Host.RetractionChecker()
	if checker == nil {
		return sched.SkipError("retraction_check skipped: checker is not configured")
	}

	res, err := checker.Check(ctx, retraction.Input{PaperID: paper.ID, DOI: doi, Private: paper.Private})
	if err != nil {
		return sched.TransientError(fmt.Errorf("retraction_check: %w", err))
	}
	if res.Status == retraction.StatusUnchecked {
		for _, o := range res.SourceOutcomes {
			if o.Status == "transient" {
				return sched.TransientError(fmt.Errorf("retraction_check: %s", res.Error))
			}
		}
		// Nothing usable (an unknown DOI, a revoked origin, a spent daily
		// budget): keep the previous result and wait for the next interval
		// rather than asking again at every sweep.
		return d.finishRetractionCheck(ctx, job, paper.ID, doi, nowMs, false, nil)
	}

	// Only a retraction, concern or correction is stored; absent means clean.
	var store *retraction.Result
	if res.Status != retraction.StatusClean {
		v := retractionExtraValue(res)
		store = &v
	}
	write := false
	switch {
	case store == nil:
		write = hadPrev
	case !hadPrev || prev.DOI != store.DOI:
		write = true
	default:
		write = retractionOutcomeChanged(prev, *store)
	}
	return d.finishRetractionCheck(ctx, job, paper.ID, doi, nowMs, write, store)
}

// finishRetractionCheck completes the job, records the watermark for doi (an
// empty doi removes it) and, when write is set, stores or clears
// extra.retraction. The write touches neither updated_at nor the FTS rows.
func (d Deps) finishRetractionCheck(ctx context.Context, job *river.Job[RetractionCheckJobArgs], paperID, doi string, nowMs int64, write bool, store *retraction.Result) error {
	if err := CompleteTx(ctx, d.Sched, job, paperID, func(tx *sql.Tx) error {
		if write {
			var err error
			if store != nil {
				var raw []byte
				if raw, err = json.Marshal(store); err == nil {
					_, err = tx.ExecContext(ctx, `UPDATE papers SET extra = json_set(extra, '$.retraction', json(?)) WHERE id = ?`, string(raw), paperID)
				}
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE papers SET extra = json_remove(extra, '$.retraction') WHERE id = ?`, paperID)
			}
			if err != nil {
				return err
			}
		}
		if doi == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM retraction_checks WHERE paper_id = ?`, paperID)
			return err
		}
		return upsertRetractionCheckTx(ctx, tx, paperID, doi, nowMs)
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	if write {
		if n := d.Host.Notifier(); n != nil {
			n.PapersChanged([]string{paperID})
		}
	}
	return nil
}

func (d Deps) sweepRetractionChecks(ctx context.Context, job *river.Job[RetractionCheckJobArgs], cutoff int64) error {
	if d.Privacy != nil {
		if err := d.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier}, nil); err != nil {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, "", nil))
		}
	}
	force := 0
	if job.Args.Force {
		force = 1
	}
	rows, err := d.DB.Reader().QueryContext(ctx, `
		SELECT p.id
		FROM papers p
		LEFT JOIN retraction_checks rc ON rc.paper_id = p.id
		WHERE p.deleted_at IS NULL AND p.private = 0
		  AND ((p.doi IS NOT NULL AND p.doi <> ''
		        AND (? = 1 OR rc.checked_at IS NULL OR rc.doi <> p.doi OR rc.checked_at <= ?))
		       OR ((p.doi IS NULL OR p.doi = '') AND json_type(p.extra, '$.retraction') IS NOT NULL))
		ORDER BY COALESCE(rc.checked_at, 0) ASC, p.updated_at ASC
		LIMIT ?
	`, force, cutoff, retractionSweepBatch)
	if err != nil {
		return sched.TransientError(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return sched.TransientError(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return sched.TransientError(err)
	}
	_ = rows.Close()

	return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
		for _, id := range ids {
			if err := d.enqueueRetractionCheckTx(ctx, tx, id, job.Args.Force); err != nil {
				return err
			}
		}
		return nil
	}))
}

// enqueueRetractionCheckTx queues a low-priority per-paper check inside tx.
func (d Deps) enqueueRetractionCheckTx(ctx context.Context, tx *sql.Tx, paperID string, force bool) error {
	if d.Sched == nil {
		return nil
	}
	child := RetractionCheckJobArgs{PaperID: paperID, Force: force}
	_, err := d.Sched.InsertTx(ctx, tx, child, sched.JobMeta{
		PaperID:  paperID,
		DocKey:   child.GetDocKey(),
		Priority: sched.PriorityLow,
	}, nil)
	if err != nil && !errors.Is(err, sched.ErrCanceled) {
		return fmt.Errorf("retraction_check: enqueue %s: %w", paperID, err)
	}
	return nil
}

// retractionOutcomeChanged reports whether res differs from prev in anything a
// reader sees: the status or the set of notices.
func retractionOutcomeChanged(prev, res retraction.Result) bool {
	if prev.Status != res.Status || prev.DOI != res.DOI || len(prev.Notices) != len(res.Notices) {
		return true
	}
	return strings.Join(prev.NoticeDOIs, ",") != strings.Join(res.NoticeDOIs, ",") ||
		strings.Join(prev.Reasons, "\x00") != strings.Join(res.Reasons, "\x00")
}

// retractionExtraValue is the compact form stored in papers.extra: the status,
// the notices and when they were found, without per-source diagnostics.
func retractionExtraValue(res retraction.Result) retraction.Result {
	res.SourceOutcomes = nil
	res.SourcesChecked = nil
	res.Error = ""
	return res
}

func upsertRetractionCheckTx(ctx context.Context, tx *sql.Tx, paperID, doi string, nowMs int64) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO retraction_checks (paper_id, doi, checked_at)
		VALUES (?, ?, ?)
		ON CONFLICT(paper_id) DO UPDATE SET doi = excluded.doi, checked_at = excluded.checked_at
	`, paperID, doi, nowMs)
	return err
}

func retractionCheckRow(ctx context.Context, db *store.DB, paperID string) (at int64, doi string, ok bool, err error) {
	if db == nil {
		return 0, "", false, nil
	}
	err = db.Reader().QueryRowContext(ctx, `SELECT checked_at, doi FROM retraction_checks WHERE paper_id = ?`, paperID).Scan(&at, &doi)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return at, doi, true, nil
}

// LastRetractionCheckAt returns when paperID was last looked up (Unix ms)
// without touching papers.updated_at or papers.revision.
func LastRetractionCheckAt(ctx context.Context, db *store.DB, paperID string) (int64, bool, error) {
	at, _, ok, err := retractionCheckRow(ctx, db, paperID)
	return at, ok, err
}

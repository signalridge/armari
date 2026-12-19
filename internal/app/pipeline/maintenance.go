package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// isSemanticEnabledTx reports whether per-library paper-level vector indexing
// is enabled (settings['indexing.semantic_enabled']). Defaults to true when absent.
func isSemanticEnabledTx(ctx context.Context, tx *sql.Tx) bool {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'indexing.semantic_enabled'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return true
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	var b bool
	if err := json.Unmarshal([]byte(raw), &b); err == nil {
		return b
	}
	return !strings.EqualFold(raw, "false") && raw != "0"
}

// IsSemanticEnabled reads settings['indexing.semantic_enabled'] using a reader DB.
func IsSemanticEnabled(ctx context.Context, db *sql.DB) bool {
	if db == nil {
		return true
	}
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'indexing.semantic_enabled'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return true
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	var b bool
	if err := json.Unmarshal([]byte(raw), &b); err == nil {
		return b
	}
	return !strings.EqualFold(raw, "false") && raw != "0"
}

// SettingExcludedVenues stores a JSON array of lowercase venue substrings
// excluded from both offline rebuild and online paper_docs reconciliation (P2-4).
const SettingExcludedVenues = "index.excluded_venues"

// ReadExcludedVenues returns normalized lowercase venue exclusion tokens stored
// in settings['index.excluded_venues'].
func ReadExcludedVenues(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}) []string {
	if q == nil {
		return nil
	}
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, SettingExcludedVenues).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var toks []string
	if err := json.Unmarshal([]byte(raw), &toks); err != nil {
		return nil
	}
	out := make([]string, 0, len(toks))
	seen := make(map[string]struct{}, len(toks))
	for _, t := range toks {
		tok := strings.ToLower(strings.TrimSpace(t))
		if tok == "" {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

func buildExcludedVenuesSQLClause(excludes []string) (string, []any) {
	if len(excludes) == 0 {
		return "", nil
	}
	var b strings.Builder
	args := make([]any, 0, len(excludes)*2)
	for _, ex := range excludes {
		pat := "%" + strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(ex, `\`, `\\`), `%`, `\%`), `_`, `\_`) + "%"
		b.WriteString(` AND NOT (lower(COALESCE(p.venue, '')) LIKE ? ESCAPE '\' OR lower(COALESCE(p.venue_short, '')) LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat)
	}
	return b.String(), args
}

// CleanupRetiredJobsTx idempotently deletes retired chunk-era jobs from River's
// river_job table and Armari's sched_jobs projection after rivermigrate (Spec §5.5):
//   - all kind = 'chunk' rows
//   - legacy chunk-level 'embed' rows whose JSON/JSONB args carry "docId" or "attachmentId" (P2-1)
//   - pending 'embed' rows when settings['indexing.semantic_enabled'] is false (P2-2)
func CleanupRetiredJobsTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	if tx == nil {
		return 0, errors.New("pipeline: nil tx for retired job cleanup")
	}
	var total int64
	stmts := []string{
		`DELETE FROM sched_jobs WHERE kind = 'chunk'`,
		`DELETE FROM sched_jobs WHERE kind = 'embed' AND river_job_id IN (SELECT id FROM river_job WHERE kind = 'embed' AND (json_extract(json(args), '$.docId') IS NOT NULL OR json_extract(json(args), '$.attachmentId') IS NOT NULL))`,
		`DELETE FROM river_job WHERE kind = 'chunk'`,
		`DELETE FROM river_job WHERE kind = 'embed' AND (json_extract(json(args), '$.docId') IS NOT NULL OR json_extract(json(args), '$.attachmentId') IS NOT NULL)`,
	}
	if !isSemanticEnabledTx(ctx, tx) {
		stmts = append(stmts,
			`DELETE FROM sched_jobs WHERE kind = 'embed' AND river_job_id IN (SELECT id FROM river_job WHERE kind = 'embed' AND state IN ('available', 'pending', 'retryable', 'scheduled'))`,
			`DELETE FROM river_job WHERE kind = 'embed' AND state IN ('available', 'pending', 'retryable', 'scheduled')`,
		)
	}
	for _, q := range stmts {
		res, err := tx.ExecContext(ctx, q)
		if err != nil {
			// Skip gracefully if river_job does not exist yet in unit-test DBs without River.
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return total, fmt.Errorf("pipeline: cleanup retired jobs (%s): %w", q, err)
		}
		if n, err := res.RowsAffected(); err == nil {
			total += n
		}
	}
	return total, nil
}

const hasOutdatedPaperDocsSQL = `
	SELECT EXISTS(
		SELECT 1
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		LEFT JOIN paper_docs d ON d.attachment_id = a.id
		WHERE p.deleted_at IS NULL
		  AND a.content_type = 'application/pdf'
		  AND a.state NOT IN ('missing', 'remote')
		  AND (
			d.attachment_id IS NULL
			OR d.attachment_sha256 <> a.sha256
			OR (d.parser = 'builtin' AND d.parser_version <> ?)
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM sched_jobs sj
			JOIN river_job rj ON rj.id = sj.river_job_id
			WHERE sj.kind = ?
			  AND sj.paper_id = a.paper_id
			  AND rj.kind = ?
			  AND rj.state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
			  AND json_extract(json(rj.args), '$.attachmentId') = a.id
		  )
	)`

const enqueueOutdatedPaperDocsSQL = `
	SELECT a.paper_id, a.id, a.sha256
	FROM attachments a
	JOIN papers p ON p.id = a.paper_id
	LEFT JOIN paper_docs d ON d.attachment_id = a.id
	WHERE p.deleted_at IS NULL
	  AND a.content_type = 'application/pdf'
	  AND a.state NOT IN ('missing', 'remote')
	  AND (
		d.attachment_id IS NULL
		OR d.attachment_sha256 <> a.sha256
		OR (d.parser = 'builtin' AND d.parser_version <> ?)
	  )
	  AND NOT EXISTS (
		SELECT 1
		FROM sched_jobs sj
		JOIN river_job rj ON rj.id = sj.river_job_id
		WHERE sj.kind = ?
		  AND sj.paper_id = a.paper_id
		  AND rj.kind = ?
		  AND rj.state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
		  AND json_extract(json(rj.args), '$.attachmentId') = a.id
	  )
	ORDER BY a.added_at ASC, a.id ASC
	LIMIT ?`

// HasOutdatedPaperDocs reports whether any local PDF attachment of a non-deleted
// paper (excluding persisted settings['index.excluded_venues']) lacks a current
// paper_docs row (missing, SHA mismatch, or older builtin version) without an
// already-active parse.builtin job.
func HasOutdatedPaperDocs(ctx context.Context, db *sql.DB) bool {
	if db == nil {
		return false
	}
	excludes := ReadExcludedVenues(ctx, db)
	q := hasOutdatedPaperDocsSQL
	args := []any{parse.BuiltinVersion, KindParseBuiltin, KindParseBuiltin}
	if len(excludes) > 0 {
		exClause, exArgs := buildExcludedVenuesSQLClause(excludes)
		q = strings.Replace(q, "AND NOT EXISTS (", exClause+"\n\t\t  AND NOT EXISTS (", 1)
		args = append([]any{parse.BuiltinVersion}, exArgs...)
		args = append(args, KindParseBuiltin, KindParseBuiltin)
	}
	var exists int
	err := db.QueryRowContext(ctx, q, args...).Scan(&exists)
	return err == nil && exists != 0
}

// EnqueueOutdatedPaperDocsTx performs state-based low-priority reconciliation
// (Spec §5.5): finds local PDF attachments of non-deleted papers (excluding
// settings['index.excluded_venues']) that lack a current paper_docs row
// (missing, SHA mismatch, or older builtin version) and have no active
// parse.builtin job, and enqueues up to batchLimit parse.builtin jobs at
// PriorityBackground.
func EnqueueOutdatedPaperDocsTx(ctx context.Context, tx *sql.Tx, s *sched.Scheduler, batchLimit int) (int, error) {
	if tx == nil || s == nil {
		return 0, nil
	}
	if batchLimit <= 0 {
		batchLimit = 200
	}
	excludes := ReadExcludedVenues(ctx, tx)
	q := enqueueOutdatedPaperDocsSQL
	args := []any{parse.BuiltinVersion, KindParseBuiltin, KindParseBuiltin, batchLimit}
	if len(excludes) > 0 {
		exClause, exArgs := buildExcludedVenuesSQLClause(excludes)
		q = strings.Replace(q, "AND NOT EXISTS (", exClause+"\n\t  AND NOT EXISTS (", 1)
		args = append([]any{parse.BuiltinVersion}, exArgs...)
		args = append(args, KindParseBuiltin, KindParseBuiltin, batchLimit)
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("pipeline: query outdated paper_docs: %w", err)
	}
	type item struct {
		paperID string
		attID   string
		sha     string
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.paperID, &it.attID, &it.sha); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("pipeline: scan outdated paper_doc: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("pipeline: iterate outdated paper_docs: %w", err)
	}
	_ = rows.Close()

	enqueued := 0
	for _, it := range items {
		pArgs := ParseBuiltinJobArgs{
			PaperID:          it.paperID,
			AttachmentID:     it.attID,
			AttachmentSHA256: it.sha,
			Parser:           "builtin",
			RunTag:           "v2-reconcile:" + parse.BuiltinVersion,
		}
		if _, err := s.InsertTx(ctx, tx, pArgs, sched.JobMeta{
			PaperID:   it.paperID,
			DocKey:    pArgs.GetDocKey(),
			DedupeKey: sched.DedupeKey(KindParseBuiltin, it.attID, it.sha, parse.BuiltinVersion),
			Priority:  sched.PriorityBackground,
		}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return enqueued, fmt.Errorf("pipeline: enqueue reconcile parse.builtin %s: %w", it.attID, err)
		}
		enqueued++
	}
	return enqueued, nil
}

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
			SELECT seq FROM papers
			WHERE deleted_at IS NOT NULL AND deleted_at <= ?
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

type rebuildAttItem struct {
	paperID     string
	attID       string
	role        string
	contentType string
	sha         string
	state       string
}

func (d Deps) runRebuildIndexStage(ctx context.Context, job *river.Job[RebuildIndexJobArgs]) error {
	args := job.Args

	var (
		paperIDs []string
		atts     []rebuildAttItem
	)
	if args.RebuildAllDerived {
		pRows, err := d.DB.Reader().QueryContext(ctx, `
			SELECT id
			FROM papers
			WHERE deleted_at IS NULL
			ORDER BY seq ASC
		`)
		if err != nil {
			return sched.TransientError(err)
		}
		for pRows.Next() {
			var id string
			if err := pRows.Scan(&id); err != nil {
				_ = pRows.Close()
				return sched.TransientError(err)
			}
			paperIDs = append(paperIDs, id)
		}
		if err := pRows.Err(); err != nil {
			_ = pRows.Close()
			return sched.TransientError(err)
		}
		_ = pRows.Close()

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
	}

	runTag := fmt.Sprintf("rebuild:%d", job.ID)
	err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
		if err := d.Library.RebuildPaperFTSTx(ctx, tx); err != nil {
			return err
		}
		if args.RebuildAllDerived {
			// Preserve paid external/cloud parser results (mineru, paddleocr, docling,
			// grobid) matching offline --drop-derived (MF-4). Only clear builtin rows
			// and only enqueue parse.builtin for attachments lacking a valid external parse.
			var extCount int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE lower(parser) <> ?`, parse.BuiltinName).Scan(&extCount); err != nil {
				return err
			}
			if extCount == 0 {
				if err := ftsindex.ClearPaperBodies(ctx, tx); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM paper_docs WHERE lower(parser) = ?`, parse.BuiltinName); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM paper_embeddings`); err != nil {
				return err
			}
			if err := BumpMetaGenTx(ctx, tx, "paper_body_fts_gen"); err != nil {
				return err
			}
			preservedExt := make(map[string]bool)
			if extCount > 0 {
				erows, err := tx.QueryContext(ctx, `
					SELECT d.attachment_id
					FROM paper_docs d
					JOIN attachments a ON a.id = d.attachment_id
					WHERE d.status = 'ok'
					  AND lower(d.parser) <> ?
					  AND d.attachment_sha256 = a.sha256
				`, parse.BuiltinName)
				if err != nil {
					return err
				}
				for erows.Next() {
					var attID string
					if err := erows.Scan(&attID); err != nil {
						_ = erows.Close()
						return err
					}
					preservedExt[attID] = true
				}
				if err := erows.Err(); err != nil {
					_ = erows.Close()
					return err
				}
				_ = erows.Close()
			}
			if err := d.enqueueDerivedRebuildsTx(ctx, tx, runTag, atts, paperIDs, preservedExt); err != nil {
				return err
			}
			if _, err := d.DB.ConsumeRebuildFlagTx(ctx, tx, nil); err != nil {
				return err
			}
			if err := BumpMetaGenTx(ctx, tx, "embeddings_gen"); err != nil {
				return err
			}
			return nil
		}

		// FTS-only rebuild: repopulate paper_body_fts from existing ok paper_docs rows.
		if err := rebuildPaperBodyFTSFromDocsTx(ctx, tx); err != nil {
			return err
		}
		return BumpMetaGenTx(ctx, tx, "paper_body_fts_gen")
	})
	if err != nil {
		return WrapStageWriteErr(err)
	}
	if args.RebuildAllDerived && d.Host.VecIndex() != nil {
		d.Host.VecIndex().Reset()
	}
	return nil
}

// rebuildPaperBodyFTSFromDocsTx repopulates paper_body_fts in bounded 50-row
// cursor batches (P2-19) so large corpora never load all text_z blobs into RAM.
func rebuildPaperBodyFTSFromDocsTx(ctx context.Context, tx *sql.Tx) error {
	if err := ftsindex.ClearPaperBodies(ctx, tx); err != nil {
		return err
	}
	const batchLimit = 50
	type docRow struct {
		seq        int64
		outlineRaw string
		textZ      []byte
	}
	var lastSeq int64
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT seq, outline_json, text_z
			FROM paper_docs
			WHERE status = 'ok' AND text_z IS NOT NULL AND seq > ?
			ORDER BY seq ASC
			LIMIT ?
		`, lastSeq, batchLimit)
		if err != nil {
			return fmt.Errorf("rebuild: query paper_docs: %w", err)
		}
		docs := make([]docRow, 0, batchLimit)
		for rows.Next() {
			var r docRow
			if err := rows.Scan(&r.seq, &r.outlineRaw, &r.textZ); err != nil {
				_ = rows.Close()
				return fmt.Errorf("rebuild: scan paper_docs: %w", err)
			}
			docs = append(docs, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("rebuild: iterate paper_docs: %w", err)
		}
		_ = rows.Close()
		if len(docs) == 0 {
			break
		}

		for _, d := range docs {
			dec, err := paperdoc.Decompress(d.textZ)
			if err != nil {
				return fmt.Errorf("rebuild: decompress seq=%d: %w", d.seq, err)
			}
			text := string(dec)
			var outline docjson.Outline
			if d.outlineRaw != "" && d.outlineRaw != "{}" {
				_ = json.Unmarshal([]byte(d.outlineRaw), &outline)
			}
			headings, body := extractFTSFieldsFromStoredDoc(text, outline)
			if err := ftsindex.InsertPaperBody(ctx, tx, d.seq, ftsindex.PaperBodyDoc{
				Headings: headings,
				Body:     body,
			}); err != nil {
				return err
			}
			lastSeq = d.seq
		}
		if len(docs) < batchLimit {
			break
		}
	}
	return nil
}

func extractFTSFieldsFromStoredDoc(text string, outline docjson.Outline) (string, string) {
	var headings []string
	var refSpans [][2]int
	for _, n := range outline.Nodes {
		if n.Kind == docjson.OutlineKindRefs && n.Len > 0 {
			refSpans = append(refSpans, [2]int{n.Off, n.Off + n.Len})
			continue
		}
		if n.Kind == docjson.OutlineKindSection && strings.TrimSpace(n.Title) != "" && n.Title != "Front Matter" {
			headings = append(headings, n.Title)
		}
	}
	if len(refSpans) == 0 {
		return strings.Join(headings, "\n"), text
	}
	var bodyLines []string
	off := 0
	for off <= len(text) {
		nl := strings.IndexByte(text[off:], '\n')
		end := len(text)
		if nl >= 0 {
			end = off + nl
		}
		inRef := false
		for _, sp := range refSpans {
			if off >= sp[0] && off < sp[1] {
				inRef = true
				break
			}
		}
		if !inRef && end > off {
			bodyLines = append(bodyLines, text[off:end])
		}
		if nl < 0 {
			break
		}
		off = end + 1
	}
	return strings.Join(headings, "\n"), strings.Join(bodyLines, "\n")
}

func (d Deps) enqueueDerivedRebuildsTx(ctx context.Context, tx *sql.Tx, runTag string, atts []rebuildAttItem, paperIDs []string, preservedExt map[string]bool) error {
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
		if preservedExt[a.attID] {
			continue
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

	if d.Host != nil && isSemanticEnabledTx(ctx, tx) {
		for _, paperID := range paperIDs {
			if papersWithLocalPDFChain[paperID] {
				continue
			}
			if err := d.Host.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{PaperID: paperID}, d.Host.BackgroundEmbedPriority()); err != nil && !errors.Is(err, sched.ErrCanceled) {
				return fmt.Errorf("rebuild enqueue embed for paper %s: %w", paperID, err)
			}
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

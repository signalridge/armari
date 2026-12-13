package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

// ResolveConflict marks a sync conflict as resolved.
// choice must be "kept" (keep the currently stored value) or "discarded"
// (apply the discarded value back to the underlying entity in the same transaction).
func (e *Engine) ResolveConflict(ctx context.Context, conflictID int64, choice string) error {
	var cleanupPaths []string
	if err := e.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		cleanupPaths, err = e.ResolveConflictTx(ctx, tx, conflictID, choice)
		return err
	}); err != nil {
		return err
	}
	e.CleanupResolvedConflictFiles(cleanupPaths)
	return nil
}

// ResolveConflictTx resolves conflictID inside caller-provided tx and returns
// any managed attachment relative paths that should be deleted from disk once
// tx commits (enabling same-transaction atomic idempotency receipts).
func (e *Engine) ResolveConflictTx(ctx context.Context, tx *sql.Tx, conflictID int64, choice string) ([]string, error) {
	choice = strings.ToLower(strings.TrimSpace(choice))
	if choice != "kept" && choice != "discarded" {
		return nil, fmt.Errorf("%w: invalid conflict resolution choice %q (expected kept or discarded)", ErrInvalidInput, choice)
	}
	now := e.nowMS()

	var (
		entity    string
		entityID  string
		field     string
		kept      string
		discarded string
		resolved  sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT entity, entity_id, field, COALESCE(kept, ''), COALESCE(discarded, ''), resolved_at
		FROM sync_conflicts
		WHERE id = ?
	`, conflictID).Scan(&entity, &entityID, &field, &kept, &discarded, &resolved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrConflictNotFound
	}
	if err != nil {
		return nil, err
	}
	if resolved.Valid {
		return nil, fmt.Errorf("%w: conflict %d", ErrConflictAlreadyResolved, conflictID)
	}

	var cleanupPaths []string
	var removedChunkIDs []int64
	if entity == "attachment" && field == "suspected_duplicate" {
		cleanupPaths, removedChunkIDs, err = resolveSuspectedDuplicateTx(ctx, tx, entityID, kept, choice, now)
		if err != nil {
			return nil, err
		}
		if choice == "discarded" {
			_, err = tx.ExecContext(ctx, `
				UPDATE sync_conflicts
				SET kept = ?, discarded = ?, resolved_at = ?
				WHERE id = ?
			`, discarded, kept, now, conflictID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE sync_conflicts SET resolved_at = ? WHERE id = ?`, now, conflictID)
		}
		if err == nil {
			e.queueEvictChunks(removedChunkIDs)
		}
		return cleanupPaths, err
	}

	if entity == "attachment" && field == "deleted" && choice == "discarded" {
		cleanupPaths, removedChunkIDs, err = resolveAttachmentDeletedTx(ctx, tx, entityID, discarded, now)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE sync_conflicts
			SET kept = ?, discarded = ?, resolved_at = ?
			WHERE id = ?
		`, discarded, kept, now, conflictID)
		if err == nil {
			e.queueEvictChunks(removedChunkIDs)
		}
		return cleanupPaths, err
	}

	if choice == "discarded" {
		removedChunkIDs, err = applyConflictValueTx(ctx, tx, entity, entityID, field, discarded, now, e.enqueuer)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE sync_conflicts
			SET kept = ?, discarded = ?, resolved_at = ?
			WHERE id = ?
		`, discarded, kept, now, conflictID)
		if err == nil {
			e.queueEvictChunks(removedChunkIDs)
		}
		return nil, err
	}

	_, err = tx.ExecContext(ctx, `UPDATE sync_conflicts SET resolved_at = ? WHERE id = ?`, now, conflictID)
	return nil, err
}

// CleanupResolvedConflictFiles removes managed attachment files returned by
// ResolveConflictTx and flushes any evicted chunk vectors after the SQLite
// transaction has committed.
func (e *Engine) CleanupResolvedConflictFiles(relPaths []string) {
	if e == nil {
		return
	}
	e.flushEvictChunks()
	if e.libraryDir == "" || len(relPaths) == 0 {
		return
	}
	libRoot, err := os.OpenRoot(e.libraryDir)
	if err != nil {
		return
	}
	defer libRoot.Close()
	for _, rel := range relPaths {
		normRel, err := ValidateSyncRelPath(rel)
		if err != nil {
			continue
		}
		nativeRel := filepath.FromSlash(normRel)
		fi, statErr := libRoot.Lstat(nativeRel)
		if statErr != nil || !fi.Mode().IsRegular() {
			continue
		}
		_ = libRoot.Remove(nativeRel)
	}
}

func applyConflictValueTx(ctx context.Context, tx *sql.Tx, entity, entityID, field, rawJSON string, now int64, enq PipelineEnqueuer) ([]int64, error) {
	switch entity {
	case "paper":
		return applyPaperConflictTx(ctx, tx, entityID, field, rawJSON, now)
	case "note":
		return applyNoteConflictTx(ctx, tx, entityID, field, rawJSON, now, enq)
	case "annotation":
		return applyAnnotationConflictTx(ctx, tx, entityID, field, rawJSON, now, enq)
	case "collection":
		return nil, applyCollectionConflictTx(ctx, tx, entityID, field, rawJSON)
	case "tag":
		return nil, applyTagConflictTx(ctx, tx, entityID, field, rawJSON)
	case "smart_filter":
		return nil, applySmartFilterConflictTx(ctx, tx, entityID, field, rawJSON)
	case "extraction_schema":
		return nil, applyExtractionSchemaConflictTx(ctx, tx, entityID, field, rawJSON)
	case "extraction_edit":
		return nil, applyExtractionEditConflictTx(ctx, tx, entityID, field, rawJSON, now)
	case "attachment":
		return nil, applyAttachmentConflictTx(ctx, tx, entityID, field, rawJSON, now)
	default:
		return nil, fmt.Errorf("sync: unsupported conflict entity %q", entity)
	}
}

var paperStringCols = map[string]bool{
	"status":       false,
	"type":         false,
	"title":        false,
	"abstract":     false,
	"date":         true,
	"venue":        false,
	"venue_short":  false,
	"volume":       true,
	"issue":        true,
	"pages":        true,
	"publisher":    true,
	"doi":          true,
	"arxiv_id":     true,
	"pmid":         true,
	"url":          true,
	"language":     true,
	"citation_key": true,
	"read_status":  false,
}

func applyPaperConflictTx(ctx context.Context, tx *sql.Tx, paperID, field, rawJSON string, now int64) ([]int64, error) {
	if field == "deleted" {
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return nil, fmt.Errorf("decode deleted value: %w", err)
		}
		if s == "deleted" {
			removedChunks, err := deleteChunksFTSOnlyTx(ctx, tx, `paper_id = ?`, paperID)
			if err != nil {
				return nil, err
			}
			var seq int64
			if err := tx.QueryRowContext(ctx, `SELECT seq FROM papers WHERE id = ?`, paperID).Scan(&seq); err == nil {
				if err := ftsindex.DeletePaper(ctx, tx, seq); err != nil {
					return nil, err
				}
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, paperID)
			return removedChunks, err
		}
		return nil, nil
	}
	return nil, applyPaperFieldConflictTx(ctx, tx, paperID, field, rawJSON, now)
}

func applyPaperFieldConflictTx(ctx context.Context, tx *sql.Tx, paperID, field, rawJSON string, now int64) error {

	if nullable, ok := paperStringCols[field]; ok {
		var val string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &val); err != nil {
				return fmt.Errorf("decode paper.%s: %w", field, err)
			}
		}
		// When restoring a discarded citation_key onto paperID, re-suffix any other
		// active paper currently holding that key in the same transaction so
		// papers_citekey UNIQUE index never fails and no key is blanked.
		if field == "citation_key" && strings.TrimSpace(val) != "" {
			var holderID string
			hErr := tx.QueryRowContext(ctx,
				`SELECT id FROM papers WHERE citation_key = ? AND deleted_at IS NULL AND id <> ?`,
				val, paperID,
			).Scan(&holderID)
			if hErr == nil && holderID != "" {
				freshKey, aErr := allocateUniqueCitationKeyTx(ctx, tx, val)
				if aErr != nil {
					return fmt.Errorf("allocate unique citation_key for displaced paper %s: %w", holderID, aErr)
				}
				if _, uErr := tx.ExecContext(ctx,
					`UPDATE papers SET citation_key = ?, updated_at = ? WHERE id = ?`,
					freshKey, now, holderID,
				); uErr != nil {
					return fmt.Errorf("reassign citation_key on displaced paper %s: %w", holderID, uErr)
				}
			} else if hErr != nil && !errors.Is(hErr, sql.ErrNoRows) {
				return hErr
			}
		}
		var arg any = val
		if nullable {
			arg = NullIfEmpty(val)
		}
		q := fmt.Sprintf(`UPDATE papers SET %s = ?, updated_at = ? WHERE id = ?`, field)
		if _, err := tx.ExecContext(ctx, q, arg, now, paperID); err != nil {
			return err
		}
		switch field {
		case "title", "abstract", "venue", "venue_short":
			return RefreshPaperFTSTx(ctx, tx, paperID)
		}
		return nil
	}

	switch field {
	case "deleted_at":
		var val sql.NullInt64
		if rawJSON != "null" && rawJSON != "" {
			var v int64
			if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
				return fmt.Errorf("decode paper.deleted_at: %w", err)
			}
			val = sql.NullInt64{Int64: v, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, val, now, paperID); err != nil {
			return err
		}
		return RefreshPaperFTSTx(ctx, tx, paperID)
	case "year":
		var val sql.NullInt64
		if rawJSON != "null" && rawJSON != "" {
			var v int64
			if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
				return fmt.Errorf("decode paper.year: %w", err)
			}
			val = sql.NullInt64{Int64: v, Valid: true}
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET year = ?, updated_at = ? WHERE id = ?`, val, now, paperID)
		return err
	case "rating":
		var v int
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return fmt.Errorf("decode paper.rating: %w", err)
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET rating = ?, updated_at = ? WHERE id = ?`, v, now, paperID)
		return err
	case "flagged", "private":
		var v bool
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return fmt.Errorf("decode paper.%s: %w", field, err)
		}
		q := fmt.Sprintf(`UPDATE papers SET %s = ?, updated_at = ? WHERE id = ?`, field)
		_, err := tx.ExecContext(ctx, q, BoolToInt(v), now, paperID)
		return err
	}

	if strings.HasPrefix(field, "extra.") {
		key := strings.TrimPrefix(field, "extra.")
		var rawCur string
		if err := tx.QueryRowContext(ctx, `SELECT extra FROM papers WHERE id = ?`, paperID).Scan(&rawCur); err != nil {
			return err
		}
		m := make(map[string]any)
		if rawCur != "" && rawCur != "{}" {
			_ = decodeJSONUseNumber([]byte(rawCur), &m)
		}
		if rawJSON == "null" || rawJSON == "" {
			delete(m, key)
		} else {
			var v any
			if err := decodeJSONUseNumber([]byte(rawJSON), &v); err != nil {
				return fmt.Errorf("decode extra.%s: %w", key, err)
			}
			m[key] = v
		}
		encoded := "{}"
		if len(m) > 0 {
			s, err := canonicalJSONString(m)
			if err != nil {
				return err
			}
			encoded = s
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET extra = ?, updated_at = ? WHERE id = ?`, encoded, now, paperID)
		return err
	}

	if strings.HasPrefix(field, "field_sources.") {
		key := strings.TrimPrefix(field, "field_sources.")
		var rawCur string
		if err := tx.QueryRowContext(ctx, `SELECT field_sources FROM papers WHERE id = ?`, paperID).Scan(&rawCur); err != nil {
			return err
		}
		m := make(map[string]string)
		if rawCur != "" && rawCur != "{}" {
			_ = json.Unmarshal([]byte(rawCur), &m)
		}
		if rawJSON == "null" || rawJSON == "" {
			delete(m, key)
		} else {
			var v string
			if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
				return fmt.Errorf("decode field_sources.%s: %w", key, err)
			}
			m[key] = v
		}
		encoded := "{}"
		if len(m) > 0 {
			s, err := canonicalJSONString(m)
			if err != nil {
				return err
			}
			encoded = s
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET field_sources = ?, updated_at = ? WHERE id = ?`, encoded, now, paperID)
		return err
	}

	if strings.HasPrefix(field, "tag_source:") {
		tagID := strings.TrimPrefix(field, "tag_source:")
		var src string
		if err := json.Unmarshal([]byte(rawJSON), &src); err != nil {
			return fmt.Errorf("decode tag_source: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE paper_tags SET source = ? WHERE paper_id = ? AND tag_id = ?`, src, paperID, tagID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	}

	if strings.HasPrefix(field, "tag_origin:") {
		tagID := strings.TrimPrefix(field, "tag_origin:")
		var orig string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &orig); err != nil {
				return fmt.Errorf("decode tag_origin: %w", err)
			}
		}
		if orig == "" {
			orig = "user"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE paper_tags SET origin = ? WHERE paper_id = ? AND tag_id = ?`, orig, paperID, tagID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	}

	if strings.HasPrefix(field, "collection_origin:") {
		colID := strings.TrimPrefix(field, "collection_origin:")
		var orig string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &orig); err != nil {
				return fmt.Errorf("decode collection_origin: %w", err)
			}
		}
		if orig == "" {
			orig = "user"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE collection_papers SET origin = ? WHERE paper_id = ? AND collection_id = ?`, orig, paperID, colID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	}

	if strings.HasPrefix(field, "creator.") {
		rest := strings.TrimPrefix(field, "creator.")
		col, creatorKey, ok := strings.Cut(rest, ":")
		if !ok || (col != "family" && col != "given" && col != "literal" && col != "orcid") {
			return fmt.Errorf("sync: unsupported creator conflict field %q", field)
		}
		_, creatorID, hasID := strings.Cut(creatorKey, ":")
		if !hasID || creatorID == "" {
			return fmt.Errorf("sync: invalid creator conflict key %q", creatorKey)
		}
		var val string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &val); err != nil {
				return fmt.Errorf("decode creator.%s: %w", col, err)
			}
		}
		var arg any = val
		if col == "literal" || col == "orcid" {
			arg = NullIfEmpty(val)
		}
		q := fmt.Sprintf(`UPDATE creators SET %s = ? WHERE id = ?`, col)
		if _, err := tx.ExecContext(ctx, q, arg, creatorID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID); err != nil {
			return err
		}
		return RefreshPaperFTSTx(ctx, tx, paperID)
	}

	if strings.HasPrefix(field, "creators_order_") {
		role := strings.TrimPrefix(field, "creators_order_")
		var keys []string
		if err := json.Unmarshal([]byte(rawJSON), &keys); err != nil {
			return fmt.Errorf("decode %s: %w", field, err)
		}
		cRows, err := tx.QueryContext(ctx, `
			SELECT creator_id FROM paper_creators WHERE paper_id = ? AND role = ? ORDER BY position ASC
		`, paperID, role)
		if err != nil {
			return err
		}
		var existing []string
		have := make(map[string]bool)
		for cRows.Next() {
			var cid string
			if err := cRows.Scan(&cid); err != nil {
				_ = cRows.Close()
				return err
			}
			existing = append(existing, cid)
			have[cid] = true
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return err
		}
		_ = cRows.Close()

		ordered := make([]string, 0, len(existing))
		seen := make(map[string]bool, len(existing))
		for _, k := range keys {
			_, creatorID, ok := strings.Cut(k, ":")
			if !ok || creatorID == "" || !have[creatorID] || seen[creatorID] {
				continue
			}
			seen[creatorID] = true
			ordered = append(ordered, creatorID)
		}
		for _, cid := range existing {
			if !seen[cid] {
				ordered = append(ordered, cid)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM paper_creators WHERE paper_id = ? AND role = ?
		`, paperID, role); err != nil {
			return err
		}
		for pos, cid := range ordered {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, ?, ?)
			`, paperID, cid, role, pos); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	}

	return fmt.Errorf("sync: conflict field %q on paper requires manual resolution", field)
}

func applyNoteConflictTx(ctx context.Context, tx *sql.Tx, noteID, field, rawJSON string, now int64, enq PipelineEnqueuer) ([]int64, error) {
	var paperID string
	_ = tx.QueryRowContext(ctx, `SELECT paper_id FROM notes WHERE id = ?`, noteID).Scan(&paperID)

	switch field {
	case "body_md":
		var body string
		if err := json.Unmarshal([]byte(rawJSON), &body); err != nil {
			return nil, fmt.Errorf("decode note.body_md: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET body_md = ?, updated_at = ? WHERE id = ?`, body, now, noteID); err != nil {
			return nil, err
		}
	case "deleted":
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return nil, fmt.Errorf("decode note.deleted: %w", err)
		}
		if s == "deleted" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM notes WHERE id = ?`, noteID); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("sync: unsupported note conflict field %q", field)
	}
	if paperID != "" {
		if err := RefreshPaperFTSTx(ctx, tx, paperID); err != nil {
			return nil, err
		}
		return rebuildPaperNoteChunksTx(ctx, tx, paperID, enq)
	}
	return nil, nil
}

func applyAnnotationConflictTx(ctx context.Context, tx *sql.Tx, annID, field, rawJSON string, now int64, enq PipelineEnqueuer) ([]int64, error) {
	var paperID, oldAttID string
	_ = tx.QueryRowContext(ctx, `
		SELECT a.paper_id, an.attachment_id FROM annotations an
		JOIN attachments a ON a.id = an.attachment_id
		WHERE an.id = ?
	`, annID).Scan(&paperID, &oldAttID)

	affectedAtts := make([]string, 0, 2)
	if oldAttID != "" {
		affectedAtts = append(affectedAtts, oldAttID)
	}

	if field == "deleted" {
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return nil, fmt.Errorf("decode annotation.deleted: %w", err)
		}
		if s == "deleted" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM annotations WHERE id = ?`, annID); err != nil {
				return nil, err
			}
			if paperID != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID); err != nil {
					return nil, err
				}
			}
			if oldAttID != "" {
				return rebuildAttachmentAnnotationChunksTx(ctx, tx, oldAttID, paperID, enq)
			}
		}
		return nil, nil
	}
	switch field {
	case "attachment_id", "type", "text", "comment", "color", "page_label", "sort_index":
		var val string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &val); err != nil {
				return nil, fmt.Errorf("decode annotation.%s: %w", field, err)
			}
		}
		var arg any = val
		if field == "text" || field == "comment" || field == "page_label" {
			arg = NullIfEmpty(val)
		}
		q := fmt.Sprintf(`UPDATE annotations SET %s = ?, updated_at = ? WHERE id = ?`, field)
		if _, err := tx.ExecContext(ctx, q, arg, now, annID); err != nil {
			return nil, err
		}
		if field == "attachment_id" && val != "" && val != oldAttID {
			affectedAtts = append(affectedAtts, val)
		}
	case "rects":
		var rects []model.Rect
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &rects); err != nil {
				return nil, fmt.Errorf("decode annotation.rects: %w", err)
			}
		}
		if rects == nil {
			rects = []model.Rect{}
		}
		rectsJSON, err := json.Marshal(rects)
		if err != nil {
			return nil, fmt.Errorf("encode annotation.rects: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE annotations SET rects = ?, updated_at = ? WHERE id = ?`, string(rectsJSON), now, annID); err != nil {
			return nil, err
		}
	case "page_index":
		var v int
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return nil, fmt.Errorf("decode annotation.page_index: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE annotations SET page_index = ?, updated_at = ? WHERE id = ?`, v, now, annID); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("sync: unsupported annotation conflict field %q", field)
	}
	if paperID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID); err != nil {
			return nil, err
		}
	}
	var removed []int64
	for _, aid := range affectedAtts {
		ids, err := rebuildAttachmentAnnotationChunksTx(ctx, tx, aid, paperID, enq)
		if err != nil {
			return nil, err
		}
		removed = append(removed, ids...)
	}
	return removed, nil
}

func applyCollectionConflictTx(ctx context.Context, tx *sql.Tx, colID, field, rawJSON string) error {
	switch field {
	case "deleted":
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return err
		}
		if s == "deleted" {
			_, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, colID)
			return err
		}
		return nil
	case "name":
		var v string
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE collections SET name = ? WHERE id = ?`, v, colID)
		return err
	case "parent_id", "parent_id_cycle":
		var v string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
				return err
			}
		}
		if err := validateOrDetachParentCycleTx(ctx, tx, "collections", colID, v, field == "parent_id_cycle"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE collections SET parent_id = ? WHERE id = ?`, NullIfEmpty(v), colID)
		return err
	case "position":
		var v int
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE collections SET position = ? WHERE id = ?`, v, colID)
		return err
	default:
		return fmt.Errorf("sync: unsupported collection conflict field %q", field)
	}
}

// validateOrDetachParentCycleTx verifies that setting table(nodeID).parent_id = newParentID
// does not introduce a cycle. When detachOnCycle is true (parent_id_cycle conflict resolution),
// the conflicting edge pointing to nodeID is detached to root so flipping cycle direction
// leaves a valid tree.
func validateOrDetachParentCycleTx(ctx context.Context, tx *sql.Tx, table, nodeID, newParentID string, detachOnCycle bool) error {
	if table != "collections" && table != "smart_filters" {
		return fmt.Errorf("sync: unsupported hierarchy table %q", table)
	}
	if newParentID == "" {
		return nil
	}
	if newParentID == nodeID {
		return fmt.Errorf("%w: %s %s cannot be its own parent", ErrCollectionCycle, table, nodeID)
	}
	visited := map[string]bool{}
	cur := newParentID
	for cur != "" {
		if visited[cur] {
			return fmt.Errorf("%w: existing cycle encountered while checking %s", ErrCollectionCycle, table)
		}
		visited[cur] = true
		var parent sql.NullString
		q := fmt.Sprintf(`SELECT parent_id FROM %s WHERE id = ?`, table)
		err := tx.QueryRowContext(ctx, q, cur).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !parent.Valid || parent.String == "" {
			return nil
		}
		if parent.String == nodeID {
			if detachOnCycle {
				uq := fmt.Sprintf(`UPDATE %s SET parent_id = NULL WHERE id = ?`, table)
				if _, err := tx.ExecContext(ctx, uq, cur); err != nil {
					return err
				}
				return nil
			}
			return fmt.Errorf("%w: setting %s %s parent_id=%s creates a cycle", ErrCollectionCycle, table, nodeID, newParentID)
		}
		cur = parent.String
	}
	return nil
}

func applyTagConflictTx(ctx context.Context, tx *sql.Tx, tagID, field, rawJSON string) error {
	switch field {
	case "deleted":
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return err
		}
		if s == "deleted" {
			rows, err := tx.QueryContext(ctx, `
				SELECT DISTINCT pt.paper_id
				FROM paper_tags pt
				JOIN papers p ON p.id = pt.paper_id
				WHERE pt.tag_id = ? AND p.deleted_at IS NULL
			`, tagID)
			if err != nil {
				return err
			}
			var affectedPaperIDs []string
			for rows.Next() {
				var pid string
				if err := rows.Scan(&pid); err != nil {
					rows.Close()
					return err
				}
				affectedPaperIDs = append(affectedPaperIDs, pid)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID); err != nil {
				return err
			}
			for _, pid := range affectedPaperIDs {
				if err := RefreshPaperFTSTx(ctx, tx, pid); err != nil {
					return err
				}
			}
		}
		return nil
	case "name", "color":
		var v string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
				return err
			}
		}
		var arg any = v
		if field == "color" {
			arg = NullIfEmpty(v)
		}
		q := fmt.Sprintf(`UPDATE tags SET %s = ? WHERE id = ?`, field)
		if _, err := tx.ExecContext(ctx, q, arg, tagID); err != nil {
			return err
		}
		if field == "name" {
			return refreshFTSForRenamedTagsTx(ctx, tx, []string{tagID}, nil)
		}
		return nil
	default:
		return fmt.Errorf("sync: unsupported tag conflict field %q", field)
	}
}

func applySmartFilterConflictTx(ctx context.Context, tx *sql.Tx, filterID, field, rawJSON string) error {
	switch field {
	case "deleted":
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return err
		}
		if s == "deleted" {
			_, err := tx.ExecContext(ctx, `DELETE FROM smart_filters WHERE id = ?`, filterID)
			return err
		}
		return nil
	case "name", "query":
		var v string
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return err
		}
		q := fmt.Sprintf(`UPDATE smart_filters SET %s = ? WHERE id = ?`, field)
		_, err := tx.ExecContext(ctx, q, v, filterID)
		return err
	case "parent_id", "parent_id_cycle":
		var v string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
				return err
			}
		}
		if err := validateOrDetachParentCycleTx(ctx, tx, "smart_filters", filterID, v, field == "parent_id_cycle"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE smart_filters SET parent_id = ? WHERE id = ?`, NullIfEmpty(v), filterID)
		return err
	default:
		return fmt.Errorf("sync: unsupported smart_filter conflict field %q", field)
	}
}

func applyExtractionSchemaConflictTx(ctx context.Context, tx *sql.Tx, schemaID, field, rawJSON string) error {
	switch field {
	case "deleted":
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return err
		}
		if s == "deleted" {
			_, err := tx.ExecContext(ctx, `DELETE FROM extraction_schemas WHERE id = ?`, schemaID)
			return err
		}
		return nil
	case "version":
		var v int
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE extraction_schemas SET version = ? WHERE id = ?`, v, schemaID)
		return err
	case "name", "json_schema", "instructions":
		var v string
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return err
		}
		q := fmt.Sprintf(`UPDATE extraction_schemas SET %s = ? WHERE id = ?`, field)
		_, err := tx.ExecContext(ctx, q, v, schemaID)
		return err
	case "builtin":
		var v bool
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE extraction_schemas SET builtin = ? WHERE id = ?`, BoolToInt(v), schemaID)
		return err
	default:
		return fmt.Errorf("sync: unsupported extraction_schema conflict field %q", field)
	}
}

func resolveAttachmentDeletedTx(ctx context.Context, tx *sql.Tx, attID, rawJSON string, now int64) ([]string, []int64, error) {
	var s string
	if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
		return nil, nil, fmt.Errorf("decode attachment.deleted: %w", err)
	}
	if s != "deleted" {
		return nil, nil, nil
	}
	var paperID, linkMode, relPath string
	err := tx.QueryRowContext(ctx, `
		SELECT paper_id, link_mode, path FROM attachments WHERE id = ?
	`, attID).Scan(&paperID, &linkMode, &relPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	removedChunks, err := deleteChunksFTSOnlyTx(ctx, tx, `attachment_id = ?`, attID)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, attID); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID); err != nil {
		return nil, nil, err
	}
	if linkMode == model.LinkManaged && relPath != "" {
		return []string{relPath}, removedChunks, nil
	}
	return nil, removedChunks, nil
}

func applyAttachmentConflictTx(ctx context.Context, tx *sql.Tx, attID, field, rawJSON string, now int64) error {
	switch field {
	case "role":
		var role string
		if err := json.Unmarshal([]byte(rawJSON), &role); err != nil {
			return fmt.Errorf("decode attachment.role: %w", err)
		}
		var paperID string
		if err := tx.QueryRowContext(ctx, `SELECT paper_id FROM attachments WHERE id = ?`, attID).Scan(&paperID); err != nil {
			return err
		}
		if role == "main" {
			if _, err := tx.ExecContext(ctx, `UPDATE attachments SET role = 'other' WHERE paper_id = ? AND role = 'main' AND id <> ?`, paperID, attID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET role = ? WHERE id = ?`, role, attID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	default:
		return fmt.Errorf("sync: unsupported attachment conflict field %q", field)
	}
}

// resolveSuspectedDuplicateTx resolves an attachment suspected_duplicate conflict (#8):
//   - Kept holds the original attachment path; EntityID is the suffixed duplicate attachment.
//   - choice == "kept": keep the original attachment and delete the suffixed duplicate + its managed file.
//   - choice == "discarded": keep the suffixed duplicate and delete the original attachment + its managed file
//     (promoting the duplicate to role='main' if the original was main).
func resolveSuspectedDuplicateTx(ctx context.Context, tx *sql.Tx, dupAttID, keptJSON, choice string, now int64) ([]string, []int64, error) {
	var paperID, dupLinkMode, dupPath string
	err := tx.QueryRowContext(ctx, `
		SELECT paper_id, link_mode, path FROM attachments WHERE id = ?
	`, dupAttID).Scan(&paperID, &dupLinkMode, &dupPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	var cleanup []string
	var removedChunks []int64
	if choice == "kept" {
		ids, err := deleteChunksFTSOnlyTx(ctx, tx, `attachment_id = ?`, dupAttID)
		if err != nil {
			return nil, nil, err
		}
		removedChunks = append(removedChunks, ids...)
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, dupAttID); err != nil {
			return nil, nil, err
		}
		if dupLinkMode == model.LinkManaged && dupPath != "" {
			cleanup = append(cleanup, dupPath)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID); err != nil {
			return nil, nil, err
		}
		return cleanup, removedChunks, nil
	}

	// choice == "discarded": keep dupAttID, remove the original attachment at keptPath.
	var origPath string
	if keptJSON != "" && keptJSON != "null" {
		if err := json.Unmarshal([]byte(keptJSON), &origPath); err != nil {
			return nil, nil, fmt.Errorf("decode suspected_duplicate kept path: %w", err)
		}
	}
	if origPath != "" {
		var origID, origRole, origLinkMode string
		err := tx.QueryRowContext(ctx, `
			SELECT id, role, link_mode FROM attachments
			WHERE paper_id = ? AND path = ? AND id <> ?
		`, paperID, origPath, dupAttID).Scan(&origID, &origRole, &origLinkMode)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
		if err == nil {
			ids, err := deleteChunksFTSOnlyTx(ctx, tx, `attachment_id = ?`, origID)
			if err != nil {
				return nil, nil, err
			}
			removedChunks = append(removedChunks, ids...)
			if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, origID); err != nil {
				return nil, nil, err
			}
			if origRole == "main" {
				if _, err := tx.ExecContext(ctx, `UPDATE attachments SET role = 'main' WHERE id = ?`, dupAttID); err != nil {
					return nil, nil, err
				}
			}
			if origLinkMode == model.LinkManaged {
				cleanup = append(cleanup, origPath)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID); err != nil {
		return nil, nil, err
	}
	return cleanup, removedChunks, nil
}

func applyExtractionEditConflictTx(ctx context.Context, tx *sql.Tx, entityID, field, rawJSON string, now int64) error {
	parts := strings.SplitN(entityID, ":", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("sync: invalid extraction_edit entity_id %q (want paperId:schemaId:path)", entityID)
	}
	paperID, schemaID, fieldPath := parts[0], parts[1], parts[2]
	switch field {
	case "deleted":
		var s string
		if err := json.Unmarshal([]byte(rawJSON), &s); err != nil {
			return err
		}
		if s == "deleted" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM extraction_edits WHERE paper_id = ? AND schema_id = ? AND path = ?`, paperID, schemaID, fieldPath); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
			return err
		}
		return nil
	case "op", "locator":
		var v string
		if rawJSON != "null" && rawJSON != "" {
			if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
				return err
			}
		}
		var arg any = v
		if field == "locator" {
			arg = NullIfEmpty(v)
		}
		q := fmt.Sprintf(`UPDATE extraction_edits SET %s = ?, updated_at = ? WHERE paper_id = ? AND schema_id = ? AND path = ?`, field)
		if _, err := tx.ExecContext(ctx, q, arg, now, paperID, schemaID, fieldPath); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	case "schema_version":
		var v int
		if err := json.Unmarshal([]byte(rawJSON), &v); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE extraction_edits SET schema_version = ?, updated_at = ? WHERE paper_id = ? AND schema_id = ? AND path = ?`, v, now, paperID, schemaID, fieldPath); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	case "value":
		var valNull sql.NullString
		if rawJSON != "" && rawJSON != "null" {
			valNull = sql.NullString{String: rawJSON, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE extraction_edits SET value = ?, updated_at = ? WHERE paper_id = ? AND schema_id = ? AND path = ?`, valNull, now, paperID, schemaID, fieldPath); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, now, paperID)
		return err
	default:
		return fmt.Errorf("sync: unsupported extraction_edit conflict field %q", field)
	}
}

// RefreshPaperFTSTx rebuilds the full-text index entry of paperID inside tx
// from its current row, creators, and tags (removing it for a trashed paper;
// a no-op for an unknown paper).
func RefreshPaperFTSTx(ctx context.Context, tx *sql.Tx, paperID string) error {
	var (
		seq        int64
		title      string
		abstract   string
		venue      string
		venueShort string
		deletedAt  sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT seq, title, abstract, venue, venue_short, deleted_at
		FROM papers WHERE id = ?
	`, paperID).Scan(&seq, &title, &abstract, &venue, &venueShort, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if deletedAt.Valid {
		return ftsindex.DeletePaper(ctx, tx, seq)
	}

	var creators []string
	cRows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(c.literal, ''), c.given, c.family
		FROM paper_creators pc JOIN creators c ON c.id = pc.creator_id
		WHERE pc.paper_id = ? ORDER BY pc.role, pc.position
	`, paperID)
	if err != nil {
		return err
	}
	for cRows.Next() {
		var lit, given, family string
		if err := cRows.Scan(&lit, &given, &family); err != nil {
			cRows.Close()
			return err
		}
		if name := strings.TrimSpace(lit); name != "" {
			creators = append(creators, name)
		} else if name := strings.TrimSpace(given + " " + family); name != "" {
			creators = append(creators, name)
		}
	}
	cRows.Close()
	if err := cRows.Err(); err != nil {
		return err
	}

	var tagNames []string
	tRows, err := tx.QueryContext(ctx, `
		SELECT t.name FROM paper_tags pt JOIN tags t ON t.id = pt.tag_id
		WHERE pt.paper_id = ? ORDER BY t.name
	`, paperID)
	if err != nil {
		return err
	}
	for tRows.Next() {
		var name string
		if err := tRows.Scan(&name); err != nil {
			tRows.Close()
			return err
		}
		tagNames = append(tagNames, name)
	}
	tRows.Close()
	if err := tRows.Err(); err != nil {
		return err
	}

	var noteBodies []string
	nRows, err := tx.QueryContext(ctx, `SELECT body_md FROM notes WHERE paper_id = ? ORDER BY id`, paperID)
	if err != nil {
		return err
	}
	for nRows.Next() {
		var b string
		if err := nRows.Scan(&b); err != nil {
			nRows.Close()
			return err
		}
		noteBodies = append(noteBodies, b)
	}
	nRows.Close()
	if err := nRows.Err(); err != nil {
		return err
	}

	return ftsindex.ReplacePaper(ctx, tx, seq, ftsindex.PaperDoc{
		Title:    title,
		Creators: strings.Join(creators, " "),
		Abstract: abstract,
		Venue:    strings.TrimSpace(venue + " " + venueShort),
		Tags:     strings.Join(tagNames, " "),
		Notes:    strings.Join(noteBodies, "\n"),
	})
}

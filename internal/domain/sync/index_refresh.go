package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

type paperEmbedEnqueuer interface {
	EnqueuePaperEmbed(ctx context.Context, tx *sql.Tx, paperID string) error
}

func collectChunkIDsWhereTx(ctx context.Context, tx *sql.Tx, whereClause string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM chunks WHERE `+whereClause, args...)
	if err != nil {
		return nil, fmt.Errorf("sync: collect chunk ids: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("sync: scan chunk id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// deleteChunksFTSOnlyTx collects chunk IDs matching whereClause and deletes
// their entries from the contentless chunk_fts table. Call before a cascading
// DELETE on papers or attachments so chunk_fts never retains orphaned rows.
func deleteChunksFTSOnlyTx(ctx context.Context, tx *sql.Tx, whereClause string, args ...any) ([]int64, error) {
	ids, err := collectChunkIDsWhereTx(ctx, tx, whereClause, args...)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := ftsindex.DeleteChunk(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// deleteDerivedAttachmentChunksTx removes all parsed_doc-derived chunks (and
// their chunk_fts rows) for attachmentID, leaving annotation chunks intact.
func deleteDerivedAttachmentChunksTx(ctx context.Context, tx *sql.Tx, attachmentID string) ([]int64, error) {
	ids, err := deleteChunksFTSOnlyTx(ctx, tx, `attachment_id = ? AND doc_id IS NOT NULL`, attachmentID)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE attachment_id = ? AND doc_id IS NOT NULL`, attachmentID); err != nil {
		return nil, fmt.Errorf("sync: delete stale derived chunks for %s: %w", attachmentID, err)
	}
	return ids, nil
}

// clearStaleCurrentParsedDocsTx clears is_current on attachmentID's parsed_docs
// whose attachment_sha256 differs from newSHA.
func clearStaleCurrentParsedDocsTx(ctx context.Context, tx *sql.Tx, attachmentID, newSHA string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE parsed_docs SET is_current = 0
		WHERE attachment_id = ? AND is_current = 1
		  AND LOWER(TRIM(attachment_sha256)) <> LOWER(TRIM(?))
	`, attachmentID, newSHA); err != nil {
		return fmt.Errorf("sync: clear stale current parsed_docs for %s: %w", attachmentID, err)
	}
	return nil
}

func listNotesForChunkingTx(ctx context.Context, tx *sql.Tx, paperID string) ([]model.Note, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, paper_id, body_md, created_at, updated_at
		FROM notes
		WHERE paper_id = ?
		ORDER BY created_at ASC, id ASC
	`, paperID)
	if err != nil {
		return nil, fmt.Errorf("sync: list notes for chunking %s: %w", paperID, err)
	}
	defer rows.Close()
	var notes []model.Note
	for rows.Next() {
		var n model.Note
		if err := rows.Scan(&n.ID, &n.PaperID, &n.BodyMD, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, fmt.Errorf("sync: scan note for chunking: %w", err)
		}
		notes = append(notes, n)
	}
	return notes, rows.Err()
}

func rebuildPaperNoteChunksTx(ctx context.Context, tx *sql.Tx, paperID string, enq PipelineEnqueuer) ([]int64, error) {
	if paperID == "" {
		return nil, nil
	}
	beforeIDs, err := collectChunkIDsWhereTx(ctx, tx, `paper_id = ? AND kind = ?`, paperID, chunk.KindNote)
	if err != nil {
		return nil, err
	}
	notes, err := listNotesForChunkingTx(ctx, tx, paperID)
	if err != nil {
		return nil, err
	}
	newIDs, err := chunk.ReplacePaperNotesTx(ctx, tx, paperID, notes, chunk.Options{})
	if err != nil {
		return nil, fmt.Errorf("sync: replace paper note chunks for %s: %w", paperID, err)
	}
	if len(newIDs) > 0 {
		if pe, ok := enq.(paperEmbedEnqueuer); ok {
			if err := pe.EnqueuePaperEmbed(ctx, tx, paperID); err != nil {
				return nil, fmt.Errorf("sync: enqueue embed after note chunks for %s: %w", paperID, err)
			}
		}
	}
	return beforeIDs, nil
}

func listAnnotationsForChunkingTx(ctx context.Context, tx *sql.Tx, attachmentID string) ([]model.Annotation, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, attachment_id, type, COALESCE(text, ''), COALESCE(comment, ''),
		       COALESCE(color, ''), page_index, COALESCE(page_label, ''),
		       COALESCE(rects, '[]'), sort_index, created_at, updated_at
		FROM annotations
		WHERE attachment_id = ?
		ORDER BY page_index ASC, sort_index ASC, created_at ASC, id ASC
	`, attachmentID)
	if err != nil {
		return nil, fmt.Errorf("sync: list annotations for chunking %s: %w", attachmentID, err)
	}
	defer rows.Close()
	var anns []model.Annotation
	for rows.Next() {
		var a model.Annotation
		var rectsRaw string
		if err := rows.Scan(
			&a.ID, &a.AttachmentID, &a.Type, &a.Text, &a.Comment,
			&a.Color, &a.PageIndex, &a.PageLabel,
			&rectsRaw, &a.SortIndex, &a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("sync: scan annotation for chunking: %w", err)
		}
		if strings.TrimSpace(rectsRaw) != "" {
			if err := json.Unmarshal([]byte(rectsRaw), &a.Rects); err != nil {
				return nil, fmt.Errorf("sync: decode annotation rects %s: %w", a.ID, err)
			}
		}
		anns = append(anns, a)
	}
	return anns, rows.Err()
}

func rebuildAttachmentAnnotationChunksTx(ctx context.Context, tx *sql.Tx, attachmentID, paperID string, enq PipelineEnqueuer) ([]int64, error) {
	if attachmentID == "" {
		return nil, nil
	}
	beforeIDs, err := collectChunkIDsWhereTx(ctx, tx, `attachment_id = ? AND kind = ?`, attachmentID, chunk.KindAnnotation)
	if err != nil {
		return nil, err
	}
	anns, err := listAnnotationsForChunkingTx(ctx, tx, attachmentID)
	if err != nil {
		return nil, err
	}
	newIDs, err := chunk.ReplaceAttachmentAnnotationsTx(ctx, tx, attachmentID, anns, chunk.Options{})
	if err != nil {
		return nil, fmt.Errorf("sync: replace annotation chunks for %s: %w", attachmentID, err)
	}
	if len(newIDs) > 0 && paperID != "" {
		if pe, ok := enq.(paperEmbedEnqueuer); ok {
			if err := pe.EnqueuePaperEmbed(ctx, tx, paperID); err != nil {
				return nil, fmt.Errorf("sync: enqueue embed after annotation chunks for %s: %w", paperID, err)
			}
		}
	}
	return beforeIDs, nil
}

func dedupeInt64s(in []int64) []int64 {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(in))
	out := make([]int64, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

type existingAnnotationSnapshot struct {
	attachmentID string
	text         string
	comment      string
	pageIndex    int
	rectsJSON    string
	sortIndex    string
}

func loadExistingNotesTx(ctx context.Context, tx *sql.Tx, paperID string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, body_md FROM notes WHERE paper_id = ?`, paperID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		out[id] = body
	}
	return out, rows.Err()
}

func loadExistingAnnotationsTx(ctx context.Context, tx *sql.Tx, paperID string) (map[string]existingAnnotationSnapshot, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT an.id, an.attachment_id, COALESCE(an.text, ''), COALESCE(an.comment, ''),
		       an.page_index, COALESCE(an.rects, '[]'), an.sort_index
		FROM annotations an
		JOIN attachments a ON a.id = an.attachment_id
		WHERE a.paper_id = ?
	`, paperID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]existingAnnotationSnapshot)
	for rows.Next() {
		var id string
		var snap existingAnnotationSnapshot
		if err := rows.Scan(&id, &snap.attachmentID, &snap.text, &snap.comment, &snap.pageIndex, &snap.rectsJSON, &snap.sortIndex); err != nil {
			return nil, err
		}
		out[id] = snap
	}
	return out, rows.Err()
}

package sync

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

type paperEmbedEnqueuer interface {
	EnqueuePaperEmbed(ctx context.Context, tx *sql.Tx, paperID string) error
}

// deleteStalePaperDocsTx deletes any paper_docs row for attachmentID whose
// attachment_sha256 differs from newSHA (the AFTER DELETE trigger cleans the
// corresponding paper_body_fts row automatically).
func deleteStalePaperDocsTx(ctx context.Context, tx *sql.Tx, attachmentID, newSHA string) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM paper_docs
		WHERE attachment_id = ?
		  AND LOWER(TRIM(attachment_sha256)) <> LOWER(TRIM(?))
	`, attachmentID, newSHA); err != nil {
		return fmt.Errorf("sync: delete stale paper_docs for %s: %w", attachmentID, err)
	}
	return nil
}

// loadPaperAnnotationTextsTx returns all non-empty annotation quote texts and
// comments belonging to paperID so they are folded into paper_fts.notes.
func loadPaperAnnotationTextsTx(ctx context.Context, tx *sql.Tx, paperID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(an.text, ''), COALESCE(an.comment, '')
		FROM annotations an
		JOIN attachments a ON a.id = an.attachment_id
		WHERE a.paper_id = ?
		ORDER BY an.page_index ASC, an.sort_index ASC, an.created_at ASC, an.id ASC
	`, paperID)
	if err != nil {
		return nil, fmt.Errorf("sync: load annotation texts for %s: %w", paperID, err)
	}
	defer rows.Close()

	var parts []string
	for rows.Next() {
		var text, comment string
		if err := rows.Scan(&text, &comment); err != nil {
			return nil, fmt.Errorf("sync: scan annotation text: %w", err)
		}
		if strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
		if strings.TrimSpace(comment) != "" {
			parts = append(parts, comment)
		}
	}
	return parts, rows.Err()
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

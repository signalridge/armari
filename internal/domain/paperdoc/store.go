package paperdoc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/ftsindex"
)

// Queryer is the minimal read interface satisfied by *sql.DB and *sql.Tx.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// UpsertTx writes prep into paper_docs and atomically updates paper_body_fts.
//
// Invariants enforced:
//   - SelectBest parser-priority guard prevents a lower-priority parser (e.g.,
//     builtin) from overwriting a higher-priority cloud/external parse for the
//     same (attachment_id, attachment_sha256).
//   - Keeps paper_docs.seq stable via ON CONFLICT(attachment_id) DO UPDATE.
//   - Always DELETEs the existing paper_body_fts row before INSERTing so the
//     contentless FTS5 index never accumulates duplicate entries for the same rowid.
func UpsertTx(ctx context.Context, tx *sql.Tx, prep PreparedDoc) (seq int64, replaced bool, err error) {
	if tx == nil {
		return 0, false, errors.New("paperdoc: nil transaction")
	}
	r := prep.Record

	// P2-7: reject stale parse results if the attachment's current SHA-256 in DB
	// has moved on (e.g. a slow parse job finishing after the PDF was relinked).
	if r.AttachmentSHA256 != "" {
		var currentSHA string
		shaErr := tx.QueryRowContext(ctx, `SELECT COALESCE(sha256, '') FROM attachments WHERE id = ?`, r.AttachmentID).Scan(&currentSHA)
		if shaErr == nil && currentSHA != "" && currentSHA != r.AttachmentSHA256 {
			var curSeq int64
			_ = tx.QueryRowContext(ctx, `SELECT seq FROM paper_docs WHERE attachment_id = ?`, r.AttachmentID).Scan(&curSeq)
			return curSeq, false, nil
		}
		if shaErr != nil && !errors.Is(shaErr, sql.ErrNoRows) {
			return 0, false, fmt.Errorf("paperdoc: check attachment sha256 %q: %w", r.AttachmentID, shaErr)
		}
	}

	var existing Record
	var hs, hc, ht int
	scanErr := tx.QueryRowContext(ctx, `
		SELECT seq, attachment_sha256, parser, parser_version, status,
		       has_sections, has_coords, has_tables, text_chars
		FROM paper_docs
		WHERE attachment_id = ?
	`, r.AttachmentID).Scan(
		&existing.Seq, &existing.AttachmentSHA256, &existing.Parser, &existing.ParserVersion,
		&existing.Status, &hs, &hc, &ht, &existing.TextChars,
	)
	if scanErr == nil {
		existing.HasSections = hs != 0
		existing.HasCoords = hc != 0
		existing.HasTables = ht != 0
		if !shouldReplace(existing, r) {
			// If a newer version of the same parser (e.g. builtin 1.1.0 -> 2.0.0)
			// failed or produced empty text on an existing ok row for the exact
			// same SHA, preserve the working ok content/FTS untouched but record
			// the attempted parser_version so 5-minute reconciliation does not loop forever.
			if existing.AttachmentSHA256 == r.AttachmentSHA256 &&
				existing.Status == StatusOK && r.Status != StatusOK &&
				strings.EqualFold(existing.Parser, r.Parser) &&
				existing.ParserVersion != r.ParserVersion {
				if _, upErr := tx.ExecContext(ctx, `
					UPDATE paper_docs
					SET parser_version = ?, error = ?, updated_at = ?
					WHERE seq = ?
				`, r.ParserVersion, r.Error, r.UpdatedAt, existing.Seq); upErr != nil {
					return 0, false, fmt.Errorf("paperdoc: record failed upgrade version %q: %w", r.AttachmentID, upErr)
				}
			}
			return existing.Seq, false, nil
		}
	} else if !errors.Is(scanErr, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("paperdoc: check existing attachment %q: %w", r.AttachmentID, scanErr)
	}

	outlineJSON := r.OutlineJSON
	if outlineJSON == "" {
		outlineJSON = "{}"
	}

	var outSeq int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO paper_docs(
			attachment_id, paper_id, attachment_sha256,
			parser, parser_version, config_hash,
			status, error,
			has_sections, has_coords, has_tables, has_garbled_pages,
			page_count, text_chars, body_hash,
			outline_json, text_z, layout_z, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(attachment_id) DO UPDATE SET
			paper_id          = excluded.paper_id,
			attachment_sha256 = excluded.attachment_sha256,
			parser            = excluded.parser,
			parser_version    = excluded.parser_version,
			config_hash       = excluded.config_hash,
			status            = excluded.status,
			error             = excluded.error,
			has_sections      = excluded.has_sections,
			has_coords        = excluded.has_coords,
			has_tables        = excluded.has_tables,
			has_garbled_pages = excluded.has_garbled_pages,
			page_count        = excluded.page_count,
			text_chars        = excluded.text_chars,
			body_hash         = excluded.body_hash,
			outline_json      = excluded.outline_json,
			text_z            = excluded.text_z,
			layout_z          = excluded.layout_z,
			updated_at        = excluded.updated_at
		RETURNING seq
	`,
		r.AttachmentID, r.PaperID, r.AttachmentSHA256,
		r.Parser, r.ParserVersion, r.ConfigHash,
		r.Status, r.Error,
		boolInt(r.HasSections), boolInt(r.HasCoords), boolInt(r.HasTables), boolInt(r.HasGarbledPages),
		r.PageCount, r.TextChars, r.BodyHash,
		outlineJSON, r.TextZ, r.LayoutZ, r.UpdatedAt,
	).Scan(&outSeq)
	if err != nil {
		return 0, false, fmt.Errorf("paperdoc: upsert paper_docs %q: %w", r.AttachmentID, err)
	}

	// Always DELETE before INSERT into contentless paper_body_fts (via ftsindex
	// with CJK bigram tokenization) so re-parsing never leaves duplicate entries.
	if r.Status == StatusOK && (prep.HeadingsText != "" || prep.BodyText != "") {
		if err := ftsindex.ReplacePaperBody(ctx, tx, outSeq, ftsindex.PaperBodyDoc{
			Headings: prep.HeadingsText,
			Body:     prep.BodyText,
		}); err != nil {
			return 0, false, fmt.Errorf("paperdoc: sync paper_body_fts seq=%d: %w", outSeq, err)
		}
	} else {
		if err := ftsindex.DeletePaperBody(ctx, tx, outSeq); err != nil {
			return 0, false, fmt.Errorf("paperdoc: delete paper_body_fts seq=%d: %w", outSeq, err)
		}
	}

	return outSeq, true, nil
}

// GetByAttachment loads the full paper_docs record for attachmentID.
func GetByAttachment(ctx context.Context, q Queryer, attachmentID string) (Record, error) {
	var r Record
	var hs, hc, ht, hg int
	err := q.QueryRowContext(ctx, `
		SELECT seq, attachment_id, paper_id, attachment_sha256,
		       parser, parser_version, config_hash, status, error,
		       has_sections, has_coords, has_tables, has_garbled_pages,
		       page_count, text_chars, body_hash,
		       outline_json, text_z, layout_z, updated_at
		FROM paper_docs
		WHERE attachment_id = ?
	`, attachmentID).Scan(
		&r.Seq, &r.AttachmentID, &r.PaperID, &r.AttachmentSHA256,
		&r.Parser, &r.ParserVersion, &r.ConfigHash, &r.Status, &r.Error,
		&hs, &hc, &ht, &hg,
		&r.PageCount, &r.TextChars, &r.BodyHash,
		&r.OutlineJSON, &r.TextZ, &r.LayoutZ, &r.UpdatedAt,
	)
	if err != nil {
		return Record{}, err
	}
	r.HasSections = hs != 0
	r.HasCoords = hc != 0
	r.HasTables = ht != 0
	r.HasGarbledPages = hg != 0
	return r, nil
}

// ListByPaper loads all paper_docs rows for paperID ordered with main
// attachments first.
func ListByPaper(ctx context.Context, q Queryer, paperID string) ([]Record, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT d.seq, d.attachment_id, d.paper_id, d.attachment_sha256,
		       d.parser, d.parser_version, d.config_hash, d.status, d.error,
		       d.has_sections, d.has_coords, d.has_tables, d.has_garbled_pages,
		       d.page_count, d.text_chars, d.body_hash,
		       d.outline_json, d.text_z, d.layout_z, d.updated_at
		FROM paper_docs d
		JOIN attachments a ON a.id = d.attachment_id
		WHERE d.paper_id = ?
		ORDER BY CASE a.role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END, d.seq
	`, paperID)
	if err != nil {
		return nil, fmt.Errorf("paperdoc: list by paper %q: %w", paperID, err)
	}
	defer rows.Close()

	var out []Record
	for rows.Next() {
		var r Record
		var hs, hc, ht, hg int
		if err := rows.Scan(
			&r.Seq, &r.AttachmentID, &r.PaperID, &r.AttachmentSHA256,
			&r.Parser, &r.ParserVersion, &r.ConfigHash, &r.Status, &r.Error,
			&hs, &hc, &ht, &hg,
			&r.PageCount, &r.TextChars, &r.BodyHash,
			&r.OutlineJSON, &r.TextZ, &r.LayoutZ, &r.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("paperdoc: scan record: %w", err)
		}
		r.HasSections = hs != 0
		r.HasCoords = hc != 0
		r.HasTables = ht != 0
		r.HasGarbledPages = hg != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("paperdoc: iterate records: %w", err)
	}
	return out, nil
}

// DeleteByAttachmentTx deletes the paper_docs row for attachmentID (the AFTER
// DELETE trigger removes the matching paper_body_fts row).
func DeleteByAttachmentTx(ctx context.Context, tx *sql.Tx, attachmentID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM paper_docs WHERE attachment_id = ?`, attachmentID); err != nil {
		return fmt.Errorf("paperdoc: delete attachment %q: %w", attachmentID, err)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

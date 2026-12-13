package chunk

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

// DefaultChunkerVersion identifies the active chunking algorithm/version written
// into chunks.chunker_version on every chunk insertion.
const DefaultChunkerVersion = "1"

var (
	// ErrNilTx is returned when a nil *sql.Tx is passed to a transactional writer.
	ErrNilTx = errors.New("chunk: nil transaction")
	// ErrDocNotFound is returned when the referenced parsed_docs row does not exist.
	ErrDocNotFound = errors.New("chunk: parsed_doc not found")
	// ErrDocNotCurrent is returned when attempting to chunk a non-current parsed_doc.
	ErrDocNotCurrent = errors.New("chunk: parsed_doc is not current")
	// ErrPaperMismatch is returned when attachment, doc, or note ownership is inconsistent.
	ErrPaperMismatch = errors.New("chunk: paper_id mismatch across attachment/doc/records")
)

// DeleteAttachmentDocChunksTx deletes all parser-derived chunks for attachmentID
// (leaving user annotation chunks intact) along with FTS rows and embeddings.
func DeleteAttachmentDocChunksTx(ctx context.Context, tx *sql.Tx, attachmentID string) error {
	if tx == nil {
		return ErrNilTx
	}
	return deleteChunksWhereTx(ctx, tx, `attachment_id = ? AND doc_id IS NOT NULL`, attachmentID)
}

// ChunkDocTx validates docID (must exist, have is_current = 1, and match
// doc.AttachmentSHA256), deletes any prior parser-derived chunks for that
// attachment, splits doc into chunks, and inserts chunks + chunk_fts in tx.
//
// chunks.paper_id and chunks.attachment_id are derived directly from
// parsed_docs JOIN attachments so paper ownership cannot diverge (spec.md §5.3).
func ChunkDocTx(ctx context.Context, tx *sql.Tx, docID string, doc *docjson.Document, opts Options) ([]int64, error) {
	if tx == nil {
		return nil, ErrNilTx
	}
	if strings.TrimSpace(docID) == "" {
		return nil, errors.New("chunk: docID is required")
	}
	if doc == nil {
		return nil, errors.New("chunk: document is nil")
	}

	var attachmentID, paperID, docSHA string
	var isCurrent int
	err := tx.QueryRowContext(ctx, `
		SELECT pd.attachment_id, a.paper_id, pd.is_current, pd.attachment_sha256
		FROM parsed_docs pd
		JOIN attachments a ON a.id = pd.attachment_id
		WHERE pd.id = ?
	`, docID).Scan(&attachmentID, &paperID, &isCurrent, &docSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrDocNotFound, docID)
	}
	if err != nil {
		return nil, fmt.Errorf("chunk: lookup parsed_doc %q: %w", docID, err)
	}
	if isCurrent == 0 {
		return nil, fmt.Errorf("%w: %s", ErrDocNotCurrent, docID)
	}
	if doc.AttachmentSHA256 != docSHA {
		return nil, fmt.Errorf("%w: doc sha256 %q != parsed_docs sha256 %q", ErrPaperMismatch, doc.AttachmentSHA256, docSHA)
	}

	items, err := SplitDocument(doc, opts)
	if err != nil {
		return nil, err
	}

	if err := DeleteAttachmentDocChunksTx(ctx, tx, attachmentID); err != nil {
		return nil, err
	}

	return insertChunksTx(ctx, tx, paperID, &attachmentID, &docID, items)
}

// ReplacePaperAbstractTx replaces the abstract chunks for paperID in tx,
// removing old abstract chunks, their FTS rows, and their embeddings.
func ReplacePaperAbstractTx(ctx context.Context, tx *sql.Tx, paperID, abstract string, opts Options) ([]int64, error) {
	if tx == nil {
		return nil, ErrNilTx
	}
	if err := ensurePaperExistsTx(ctx, tx, paperID); err != nil {
		return nil, err
	}
	if err := deleteChunksWhereTx(ctx, tx, `paper_id = ? AND kind = ?`, paperID, KindAbstract); err != nil {
		return nil, err
	}
	items := SplitText(KindAbstract, "", abstract, nil, nil, opts)
	if len(items) == 0 {
		return nil, nil
	}
	return insertChunksTx(ctx, tx, paperID, nil, nil, items)
}

// ReplacePaperNotesTx replaces all note chunks for paperID in tx. Every note in
// notes must belong to paperID.
func ReplacePaperNotesTx(ctx context.Context, tx *sql.Tx, paperID string, notes []model.Note, opts Options) ([]int64, error) {
	if tx == nil {
		return nil, ErrNilTx
	}
	if err := ensurePaperExistsTx(ctx, tx, paperID); err != nil {
		return nil, err
	}
	for _, n := range notes {
		if n.PaperID != "" && n.PaperID != paperID {
			return nil, fmt.Errorf("%w: note %q belongs to paper %q, want %q", ErrPaperMismatch, n.ID, n.PaperID, paperID)
		}
	}
	if err := deleteChunksWhereTx(ctx, tx, `paper_id = ? AND kind = ?`, paperID, KindNote); err != nil {
		return nil, err
	}

	var allItems []Item
	for _, n := range notes {
		items := SplitText(KindNote, "", n.BodyMD, nil, nil, opts)
		for _, it := range items {
			it.Ordinal = len(allItems)
			allItems = append(allItems, it)
		}
	}
	if len(allItems) == 0 {
		return nil, nil
	}
	return insertChunksTx(ctx, tx, paperID, nil, nil, allItems)
}

// ReplaceAttachmentAnnotationsTx replaces all annotation chunks for
// attachmentID in tx, deriving paper_id from the attachments table.
func ReplaceAttachmentAnnotationsTx(ctx context.Context, tx *sql.Tx, attachmentID string, anns []model.Annotation, opts Options) ([]int64, error) {
	if tx == nil {
		return nil, ErrNilTx
	}
	var paperID string
	err := tx.QueryRowContext(ctx, `SELECT paper_id FROM attachments WHERE id = ?`, attachmentID).Scan(&paperID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("chunk: attachment %q not found", attachmentID)
	}
	if err != nil {
		return nil, fmt.Errorf("chunk: lookup attachment %q: %w", attachmentID, err)
	}

	for _, a := range anns {
		if a.AttachmentID != "" && a.AttachmentID != attachmentID {
			return nil, fmt.Errorf("%w: annotation %q belongs to attachment %q, want %q", ErrPaperMismatch, a.ID, a.AttachmentID, attachmentID)
		}
	}
	if err := deleteChunksWhereTx(ctx, tx, `attachment_id = ? AND kind = ?`, attachmentID, KindAnnotation); err != nil {
		return nil, err
	}

	var allItems []Item
	for _, a := range anns {
		body := formatAnnotationText(a)
		if body == "" {
			continue
		}
		pageIdx := a.PageIndex
		items := SplitText(KindAnnotation, "", body, &pageIdx, a.Rects, opts)
		for _, it := range items {
			it.Ordinal = len(allItems)
			allItems = append(allItems, it)
		}
	}
	if len(allItems) == 0 {
		return nil, nil
	}
	return insertChunksTx(ctx, tx, paperID, &attachmentID, nil, allItems)
}

func formatAnnotationText(a model.Annotation) string {
	t := strings.TrimSpace(a.Text)
	c := strings.TrimSpace(a.Comment)
	switch {
	case t != "" && c != "":
		return t + "\n" + c
	case t != "":
		return t
	default:
		return c
	}
}

func ensurePaperExistsTx(ctx context.Context, tx *sql.Tx, paperID string) error {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM papers WHERE id = ?`, paperID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("chunk: paper %q not found", paperID)
	}
	if err != nil {
		return fmt.Errorf("chunk: lookup paper %q: %w", paperID, err)
	}
	return nil
}

func insertChunksTx(ctx context.Context, tx *sql.Tx, paperID string, attachmentID, docID *string, items []Item) ([]int64, error) {
	if len(items) == 0 {
		return nil, nil
	}
	var paperTitle string
	_ = tx.QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, paperID).Scan(&paperTitle)

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO chunks(
			paper_id, attachment_id, doc_id, kind, section_path,
			ordinal, text, page_start, page_end, rects, token_count,
			chunker_version, content_hash
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return nil, fmt.Errorf("chunk: prepare insert: %w", err)
	}
	defer stmt.Close()

	ids := make([]int64, 0, len(items))
	for _, it := range items {
		var rectsVal sql.NullString
		if len(it.Spans) > 0 {
			b, err := json.Marshal(it.Spans)
			if err != nil {
				return nil, fmt.Errorf("chunk: marshal rects: %w", err)
			}
			rectsVal = sql.NullString{String: string(b), Valid: true}
		}
		contentHash := ContentHash(paperTitle, it.SectionPath, it.Text)

		res, err := stmt.ExecContext(ctx,
			paperID,
			nullableString(attachmentID),
			nullableString(docID),
			it.Kind,
			it.SectionPath,
			it.Ordinal,
			it.Text,
			nullableInt(it.PageStart),
			nullableInt(it.PageEnd),
			rectsVal,
			it.TokenCount,
			DefaultChunkerVersion,
			contentHash,
		)
		if err != nil {
			return nil, fmt.Errorf("chunk: insert chunk ordinal %d: %w", it.Ordinal, err)
		}
		chunkID, err := res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("chunk: read last insert id: %w", err)
		}
		if err := ftsindex.InsertChunk(ctx, tx, chunkID, it.Text); err != nil {
			return nil, err
		}
		ids = append(ids, chunkID)
	}
	return ids, nil
}

// ContentHash computes the canonical SHA-256 hex digest for a chunk contextualized
// by its paper title, section path, and body text.
func ContentHash(paperTitle, sectionPath, chunkText string) string {
	paperTitle = strings.TrimSpace(paperTitle)
	sectionPath = strings.TrimSpace(sectionPath)

	var formatted string
	switch {
	case paperTitle != "" && sectionPath != "":
		formatted = paperTitle + " > " + sectionPath + "\n" + chunkText
	case paperTitle != "":
		formatted = paperTitle + "\n" + chunkText
	case sectionPath != "":
		formatted = sectionPath + "\n" + chunkText
	default:
		formatted = chunkText
	}
	sum := sha256.Sum256([]byte(formatted))
	return hex.EncodeToString(sum[:])
}

// UpdatePaperTitleContentHashesTx recomputes chunks.content_hash inside tx
// after paperID's title changes so SQL embedding reconciliation sees the exact
// new input hashes without full-corpus text scans.
func UpdatePaperTitleContentHashesTx(ctx context.Context, tx *sql.Tx, paperID, newTitle string) error {
	if tx == nil {
		return ErrNilTx
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, section_path, text FROM chunks WHERE paper_id = ?`, paperID)
	if err != nil {
		return fmt.Errorf("chunk: query chunks for title update: %w", err)
	}
	type chunkRow struct {
		id          int64
		sectionPath string
		text        string
	}
	var list []chunkRow
	for rows.Next() {
		var r chunkRow
		if err := rows.Scan(&r.id, &r.sectionPath, &r.text); err != nil {
			rows.Close()
			return fmt.Errorf("chunk: scan chunk for title update: %w", err)
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("chunk: iterate chunks for title update: %w", err)
	}
	rows.Close()

	for _, r := range list {
		h := ContentHash(newTitle, r.sectionPath, r.text)
		if _, err := tx.ExecContext(ctx, `UPDATE chunks SET content_hash = ? WHERE id = ?`, h, r.id); err != nil {
			return fmt.Errorf("chunk: update content_hash for chunk %d: %w", r.id, err)
		}
	}
	return nil
}

func deleteChunksWhereTx(ctx context.Context, tx *sql.Tx, whereClause string, args ...any) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM chunks WHERE `+whereClause, args...)
	if err != nil {
		return fmt.Errorf("chunk: query chunks to delete: %w", err)
	}
	var chunkIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("chunk: scan chunk id: %w", err)
		}
		chunkIDs = append(chunkIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("chunk: iterate chunk ids: %w", err)
	}
	rows.Close()

	if len(chunkIDs) == 0 {
		return nil
	}

	const batchSize = 500
	for start := 0; start < len(chunkIDs); start += batchSize {
		end := start + batchSize
		if end > len(chunkIDs) {
			end = len(chunkIDs)
		}
		part := chunkIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		inArgs := make([]any, len(part))
		for i, id := range part {
			inArgs[i] = id
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM embeddings WHERE chunk_id IN (%s)`, placeholders),
			inArgs...,
		); err != nil {
			return fmt.Errorf("chunk: delete embeddings: %w", err)
		}

		for _, id := range part {
			if err := ftsindex.DeleteChunk(ctx, tx, id); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM chunks WHERE id IN (%s)`, placeholders),
			inArgs...,
		); err != nil {
			return fmt.Errorf("chunk: delete chunks: %w", err)
		}
	}
	return nil
}

func nullableString(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func nullableInt(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

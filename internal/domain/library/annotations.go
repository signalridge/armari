package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// cleanQuotedText drops C0/C1 control characters (other than tab and newline)
// from text selected in a PDF. Math fonts without a Unicode mapping make
// the PDF text layer return glyph codes such as U+0013 or U+0010, which would
// otherwise be stored in the highlight and leak into notes, exports and
// agent context.
func cleanQuotedText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' {
			return r
		}
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

const annotationExportTemplateSettingKey = "annotation_export_template"

// AnnotationRecord pairs an Annotation with its monotonic SQLite revision.
type AnnotationRecord struct {
	Annotation model.Annotation
	Revision   int64
}

// AnnotationPatch describes a partial RFC 7396 update for an annotation.
type AnnotationPatch struct {
	Text           *string
	ClearText      bool
	Comment        *string
	ClearComment   bool
	Color          *string
	ClearColor     bool
	PageIndex      *int
	PageLabel      *string
	ClearPageLabel bool
	Rects          *[]model.Rect
	SortIndex      *string
	ClearSortIndex bool
}

// GetAnnotationRecordQuery returns a single annotation record with its revision.
func GetAnnotationRecordQuery(ctx context.Context, q rowsQueryer, id string) (AnnotationRecord, error) {
	if strings.TrimSpace(id) == "" {
		return AnnotationRecord{}, ErrNotFound
	}
	items, err := queryAnnotationRecords(ctx, q, `WHERE a.id = ?`, id)
	if err != nil {
		return AnnotationRecord{}, err
	}
	if len(items) == 0 {
		return AnnotationRecord{}, ErrNotFound
	}
	return items[0], nil
}

// ListAnnotationsByAttachmentQuery returns all annotations for attachmentID
// ordered by sort_index, using the provided querier (Reader or *sql.Tx).
func ListAnnotationsByAttachmentQuery(ctx context.Context, q rowsQueryer, attachmentID string) ([]model.Annotation, error) {
	if strings.TrimSpace(attachmentID) == "" {
		return nil, fmt.Errorf("%w: attachmentId is required", ErrInvalidInput)
	}
	return queryAnnotations(ctx, q, `WHERE attachment_id = ? ORDER BY sort_index ASC, created_at ASC, id ASC`, attachmentID)
}

// validateAnnotationRects rejects boxes that cannot be a region of a page: not
// finite, negative, or without area (spec.md §5.6: [x1, y1, x2, y2] in PDF
// points, top-left origin). It cannot tell whether a box covers text, because
// that needs the PDF's text layer.
func validateAnnotationRects(rects []model.Rect) error {
	for i, r := range rects {
		for _, v := range r {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return fmt.Errorf("%w: rects[%d] must be finite numbers", ErrInvalidInput, i)
			}
		}
		if r[0] < 0 || r[1] < 0 {
			return fmt.Errorf("%w: rects[%d] must not have negative coordinates", ErrInvalidInput, i)
		}
		if r[2] <= r[0] || r[3] <= r[1] {
			return fmt.Errorf("%w: rects[%d] must be [x1, y1, x2, y2] with x2 > x1 and y2 > y1", ErrInvalidInput, i)
		}
	}
	return nil
}

// CreateAnnotationTx inserts a new annotation inside tx and returns the created
// annotation alongside the owning paperID.
func CreateAnnotationTx(ctx context.Context, tx *sql.Tx, nowMilli int64, in model.CreateAnnotationInput) (model.Annotation, string, error) {
	if strings.TrimSpace(in.AttachmentID) == "" {
		return model.Annotation{}, "", fmt.Errorf("%w: attachmentId is required", ErrInvalidInput)
	}
	if !ValidAnnotationType(in.Type) {
		return model.Annotation{}, "", fmt.Errorf("%w: invalid type %q", ErrInvalidInput, in.Type)
	}
	if in.PageIndex < 0 {
		return model.Annotation{}, "", fmt.Errorf("%w: pageIndex must be non-negative", ErrInvalidInput)
	}

	if err := validateAnnotationRects(in.Rects); err != nil {
		return model.Annotation{}, "", err
	}

	id, err := newID()
	if err != nil {
		return model.Annotation{}, "", err
	}
	rects := in.Rects
	if rects == nil {
		rects = []model.Rect{}
	}
	rectsJSON, err := json.Marshal(rects)
	if err != nil {
		return model.Annotation{}, "", fmt.Errorf("library: marshal rects: %w", err)
	}
	sortIndex := strings.TrimSpace(in.SortIndex)
	if sortIndex == "" {
		sortIndex = BuildAnnotationSortIndex(in.PageIndex, rects)
	}
	color := strings.TrimSpace(in.Color)
	if color == "" {
		color = "yellow"
	}

	var paperID string
	if err := tx.QueryRowContext(ctx, `SELECT paper_id FROM attachments WHERE id = ?`, in.AttachmentID).Scan(&paperID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Annotation{}, "", fmt.Errorf("attachment %q: %w", in.AttachmentID, ErrNotFound)
		}
		return model.Annotation{}, "", fmt.Errorf("library: lookup attachment %q: %w", in.AttachmentID, err)
	}

	rec := model.Annotation{
		ID:           id,
		AttachmentID: in.AttachmentID,
		Type:         in.Type,
		Text:         cleanQuotedText(in.Text),
		Comment:      in.Comment,
		Color:        color,
		PageIndex:    in.PageIndex,
		PageLabel:    in.PageLabel,
		Rects:        rects,
		SortIndex:    sortIndex,
		CreatedAt:    nowMilli,
		UpdatedAt:    nowMilli,
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO annotations (
			id, attachment_id, type, text, comment, color,
			page_index, page_label, rects, sort_index, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rec.ID, rec.AttachmentID, rec.Type, nullString(rec.Text), nullString(rec.Comment), nullString(rec.Color),
		rec.PageIndex, nullString(rec.PageLabel), string(rectsJSON), rec.SortIndex, rec.CreatedAt, rec.UpdatedAt); err != nil {
		return model.Annotation{}, "", fmt.Errorf("library: insert annotation: %w", err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return model.Annotation{}, "", err
	}
	return rec, paperID, nil
}

// PatchAnnotationTx partially updates an existing annotation inside tx,
// checking expectedRev when non-nil and returning the refreshed AnnotationRecord
// and owning paperID.
func PatchAnnotationTx(ctx context.Context, tx *sql.Tx, nowMilli int64, id string, expectedRev *int64, patch AnnotationPatch) (AnnotationRecord, string, error) {
	if strings.TrimSpace(id) == "" {
		return AnnotationRecord{}, "", ErrNotFound
	}
	curRec, err := GetAnnotationRecordQuery(ctx, tx, id)
	if err != nil {
		return AnnotationRecord{}, "", err
	}
	if expectedRev != nil && curRec.Revision != *expectedRev {
		return AnnotationRecord{}, "", fmt.Errorf("%w: annotation %s expected revision %d, actual %d", ErrRevisionConflict, id, *expectedRev, curRec.Revision)
	}
	cur := curRec.Annotation

	var paperID string
	if err := tx.QueryRowContext(ctx, `SELECT paper_id FROM attachments WHERE id = ?`, cur.AttachmentID).Scan(&paperID); err != nil {
		return AnnotationRecord{}, "", fmt.Errorf("library: lookup attachment %q: %w", cur.AttachmentID, err)
	}

	if patch.ClearText {
		cur.Text = ""
	} else if patch.Text != nil {
		cur.Text = cleanQuotedText(*patch.Text)
	}
	if patch.ClearComment {
		cur.Comment = ""
	} else if patch.Comment != nil {
		cur.Comment = *patch.Comment
	}
	if patch.ClearColor {
		cur.Color = ""
	} else if patch.Color != nil {
		cur.Color = *patch.Color
	}
	if patch.PageIndex != nil {
		if *patch.PageIndex < 0 {
			return AnnotationRecord{}, "", fmt.Errorf("%w: pageIndex must be non-negative", ErrInvalidInput)
		}
		cur.PageIndex = *patch.PageIndex
	}
	if patch.ClearPageLabel {
		cur.PageLabel = ""
	} else if patch.PageLabel != nil {
		cur.PageLabel = *patch.PageLabel
	}
	if patch.Rects != nil {
		if err := validateAnnotationRects(*patch.Rects); err != nil {
			return AnnotationRecord{}, "", err
		}
		cur.Rects = *patch.Rects
		if cur.Rects == nil {
			cur.Rects = []model.Rect{}
		}
	}
	if patch.ClearSortIndex {
		cur.SortIndex = BuildAnnotationSortIndex(cur.PageIndex, cur.Rects)
	} else if patch.SortIndex != nil && strings.TrimSpace(*patch.SortIndex) != "" {
		cur.SortIndex = strings.TrimSpace(*patch.SortIndex)
	} else if patch.PageIndex != nil || patch.Rects != nil {
		cur.SortIndex = BuildAnnotationSortIndex(cur.PageIndex, cur.Rects)
	}
	cur.UpdatedAt = nowMilli

	rectsJSON, err := json.Marshal(cur.Rects)
	if err != nil {
		return AnnotationRecord{}, "", fmt.Errorf("library: marshal rects: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE annotations
		SET text = ?, comment = ?, color = ?, page_index = ?, page_label = ?,
		    rects = ?, sort_index = ?, updated_at = ?
		WHERE id = ?
	`, nullString(cur.Text), nullString(cur.Comment), nullString(cur.Color),
		cur.PageIndex, nullString(cur.PageLabel), string(rectsJSON), cur.SortIndex, cur.UpdatedAt, cur.ID); err != nil {
		return AnnotationRecord{}, "", fmt.Errorf("library: update annotation %q: %w", id, err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return AnnotationRecord{}, "", err
	}
	refreshed, err := GetAnnotationRecordQuery(ctx, tx, cur.ID)
	if err != nil {
		return AnnotationRecord{}, "", err
	}
	return refreshed, paperID, nil
}

// DeleteAnnotationTx deletes an annotation inside tx and returns its
// attachmentID and owning paperID.
func DeleteAnnotationTx(ctx context.Context, tx *sql.Tx, id string) (attachmentID, paperID string, err error) {
	if strings.TrimSpace(id) == "" {
		return "", "", ErrNotFound
	}
	err = tx.QueryRowContext(ctx, `
		SELECT a.attachment_id, att.paper_id
		FROM annotations a
		JOIN attachments att ON att.id = a.attachment_id
		WHERE a.id = ?
	`, id).Scan(&attachmentID, &paperID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("library: lookup annotation %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM annotations WHERE id = ?`, id); err != nil {
		return "", "", fmt.Errorf("library: delete annotation %q: %w", id, err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return "", "", err
	}
	return attachmentID, paperID, nil
}

// GetAnnotationExportTemplateQuery reads the configured annotation export
// Markdown template from settings.
func GetAnnotationExportTemplateQuery(ctx context.Context, q rowQueryer) (string, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, annotationExportTemplateSettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("library: read annotation export template: %w", err)
	}
	var tpl string
	if err := json.Unmarshal([]byte(raw), &tpl); err != nil {
		return "", fmt.Errorf("library: decode annotation export template: %w", err)
	}
	return tpl, nil
}

// SetAnnotationExportTemplateTx saves (or clears when empty) the Markdown header
// template for annotation export inside tx.
func SetAnnotationExportTemplateTx(ctx context.Context, tx *sql.Tx, template string) error {
	if strings.TrimSpace(template) == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, annotationExportTemplateSettingKey); err != nil {
			return fmt.Errorf("library: clear annotation export template: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(template)
	if err != nil {
		return fmt.Errorf("library: encode annotation export template: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, annotationExportTemplateSettingKey, string(encoded)); err != nil {
		return fmt.Errorf("library: save annotation export template: %w", err)
	}
	return nil
}

type annotationExportQueryer interface {
	rowsQueryer
	rowQueryer
}

// ExportAnnotationsMarkdownQuery formats all annotations for attachmentID as
// Markdown ordered by sort_index using the owning paper's metadata and resolved
// template options.
func ExportAnnotationsMarkdownQuery(
	ctx context.Context,
	q annotationExportQueryer,
	attachmentID string,
	opts model.AnnotationExportOptions,
) (string, error) {
	items, err := ListAnnotationsByAttachmentQuery(ctx, q, attachmentID)
	if err != nil {
		return "", err
	}

	var dbTitle, dbCiteKey sql.NullString
	err = q.QueryRowContext(ctx, `
		SELECT p.title, p.citation_key
		FROM attachments att
		JOIN papers p ON p.id = att.paper_id
		WHERE att.id = ?
	`, attachmentID).Scan(&dbTitle, &dbCiteKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("library: lookup paper for annotation export: %w", err)
	}

	title := strings.TrimSpace(dbTitle.String)
	if title == "" {
		title = strings.TrimSpace(opts.Title)
	}
	if title == "" {
		title = "Annotations"
	}
	citeKey := strings.TrimSpace(dbCiteKey.String)
	if citeKey == "" {
		citeKey = strings.TrimSpace(opts.CitationKey)
	}

	tpl := strings.TrimSpace(opts.Template)
	if tpl == "" {
		savedTpl, err := GetAnnotationExportTemplateQuery(ctx, q)
		if err != nil {
			return "", err
		}
		tpl = strings.TrimSpace(savedTpl)
	}

	var lines []string
	if tpl != "" {
		citeDisplay := ""
		if citeKey != "" {
			citeDisplay = "@" + citeKey
		}
		rendered := strings.ReplaceAll(tpl, "{{title}}", title)
		rendered = strings.ReplaceAll(rendered, "{{citationKey}}", citeDisplay)
		lines = append(lines, rendered)
	} else {
		lines = append(lines, "# "+title)
		if citeKey != "" {
			lines = append(lines, fmt.Sprintf("> Citation Key: `@%s`", citeKey))
		}
	}

	if len(items) == 0 {
		lines = append(lines, "", "_No annotations._")
		return strings.Join(lines, "\n"), nil
	}

	for _, a := range items {
		pageTag := formatAnnotationPageTag(a)
		citeSuffix := fmt.Sprintf(" (%s)", pageTag)
		if citeKey != "" {
			citeSuffix = fmt.Sprintf(" [@%s, %s]", citeKey, pageTag)
		}
		lines = append(lines, "")

		switch a.Type {
		case "image":
			box := ""
			if len(a.Rects) > 0 {
				r := a.Rects[0]
				box = fmt.Sprintf(" [%d, %d, %d, %d]",
					int(math.Round(r[0])), int(math.Round(r[1])),
					int(math.Round(r[2])), int(math.Round(r[3])),
				)
			}
			lines = append(lines, fmt.Sprintf("- **[Area%s]**%s", box, citeSuffix))
			if txt := strings.TrimSpace(a.Text); txt != "" {
				lines = append(lines, "  > "+strings.ReplaceAll(txt, "\n", "\n  > "))
			}
		case "note":
			lines = append(lines, fmt.Sprintf("- **[Note]**%s", citeSuffix))
			if txt := strings.TrimSpace(a.Text); txt != "" {
				lines = append(lines, "  > "+strings.ReplaceAll(txt, "\n", "\n  > "))
			}
		default:
			quoteText := strings.TrimSpace(a.Text)
			if quoteText == "" {
				quoteText = "(no text)"
			}
			lines = append(lines, "> "+strings.ReplaceAll(quoteText, "\n", "\n> "))
			lines = append(lines, fmt.Sprintf("— %s%s", a.Type, citeSuffix))
		}

		if comment := strings.TrimSpace(a.Comment); comment != "" {
			lines = append(lines, "", "  **Note:** "+comment)
		}
	}

	return strings.Join(lines, "\n"), nil
}

func formatAnnotationPageTag(a model.Annotation) string {
	physical := fmt.Sprintf("p. %d", a.PageIndex+1)
	if a.PageLabel != "" && a.PageLabel != fmt.Sprintf("%d", a.PageIndex+1) {
		return fmt.Sprintf("%s (%s)", a.PageLabel, physical)
	}
	return physical
}

func queryAnnotations(ctx context.Context, q rowsQueryer, suffix string, args ...any) ([]model.Annotation, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, attachment_id, type, text, comment, color,
		       page_index, page_label, rects, sort_index, created_at, updated_at
		FROM annotations `+suffix, args...)
	if err != nil {
		return nil, fmt.Errorf("library: query annotations: %w", err)
	}
	defer rows.Close()
	return scanAnnotations(rows)
}

func queryAnnotationRecords(ctx context.Context, q rowsQueryer, suffix string, args ...any) ([]AnnotationRecord, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT a.id, a.attachment_id, a.type, a.text, a.comment, a.color,
		       a.page_index, a.page_label, a.rects, a.sort_index, a.created_at, a.updated_at, a.revision
		FROM annotations a `+suffix, args...)
	if err != nil {
		return nil, fmt.Errorf("library: query annotation records: %w", err)
	}
	defer rows.Close()
	return scanAnnotationRecords(rows)
}

func scanAnnotationRecords(rows *sql.Rows) ([]AnnotationRecord, error) {
	out := []AnnotationRecord{}
	for rows.Next() {
		var rec AnnotationRecord
		var a model.Annotation
		var text, comment, color, pageLabel sql.NullString
		var rectsRaw string
		if err := rows.Scan(
			&a.ID, &a.AttachmentID, &a.Type, &text, &comment, &color,
			&a.PageIndex, &pageLabel, &rectsRaw, &a.SortIndex, &a.CreatedAt, &a.UpdatedAt, &rec.Revision,
		); err != nil {
			return nil, fmt.Errorf("library: scan annotation record: %w", err)
		}
		a.Text = text.String
		a.Comment = comment.String
		a.Color = color.String
		a.PageLabel = pageLabel.String
		if rectsRaw != "" {
			if err := json.Unmarshal([]byte(rectsRaw), &a.Rects); err != nil {
				return nil, fmt.Errorf("library: decode annotation rects for %q: %w", a.ID, err)
			}
		}
		if a.Rects == nil {
			a.Rects = []model.Rect{}
		}
		rec.Annotation = a
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate annotation records: %w", err)
	}
	return out, nil
}

func scanAnnotations(rows *sql.Rows) ([]model.Annotation, error) {
	out := []model.Annotation{}
	for rows.Next() {
		var a model.Annotation
		var text, comment, color, pageLabel sql.NullString
		var rectsRaw string
		if err := rows.Scan(
			&a.ID, &a.AttachmentID, &a.Type, &text, &comment, &color,
			&a.PageIndex, &pageLabel, &rectsRaw, &a.SortIndex, &a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("library: scan annotation: %w", err)
		}
		a.Text = text.String
		a.Comment = comment.String
		a.Color = color.String
		a.PageLabel = pageLabel.String
		if rectsRaw != "" {
			if err := json.Unmarshal([]byte(rectsRaw), &a.Rects); err != nil {
				return nil, fmt.Errorf("library: decode annotation rects for %q: %w", a.ID, err)
			}
		}
		if a.Rects == nil {
			a.Rects = []model.Rect{}
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate annotations: %w", err)
	}
	return out, nil
}

// ValidAnnotationType reports whether t is a supported annotation type.
func ValidAnnotationType(t string) bool {
	switch t {
	case "highlight", "underline", "note", "image":
		return true
	default:
		return false
	}
}

// BuildAnnotationSortIndex computes the default lexical sort_index for an annotation.
func BuildAnnotationSortIndex(pageIndex int, rects []model.Rect) string {
	var x, y int
	if len(rects) > 0 {
		x = int(math.Max(0, math.Round(rects[0][0]*10)))
		y = int(math.Max(0, math.Round(rects[0][1]*10)))
	}
	return fmt.Sprintf("%05d.%06d.%06d", pageIndex, y, x)
}

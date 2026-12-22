package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// ErrAlreadyExists is returned when creating a record with a conflicting unique name.
var ErrAlreadyExists = errors.New("library: already exists")

// TagRecord pairs a Tag with its monotonic SQLite revision.
type TagRecord struct {
	Tag      model.Tag
	Revision int64
}

// CollectionRecord pairs a Collection with its monotonic SQLite revision.
type CollectionRecord struct {
	Collection model.Collection
	Revision   int64
}

// SmartFilter is a saved query (spec.md §6.3).
type SmartFilter struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Query string `json:"query"`
}

// SmartFilterRecord pairs a SmartFilter with its optional ParentID and revision.
type SmartFilterRecord struct {
	SmartFilter SmartFilter
	ParentID    string
	Revision    int64
}

// CreateTag creates a new tag with the given name and optional color.
func (s *Store) CreateTag(ctx context.Context, name, color string) (model.Tag, error) {
	var created model.Tag
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		created, txErr = CreateTagTx(ctx, tx, name, color)
		return txErr
	})
	if err != nil {
		return model.Tag{}, err
	}
	return created, nil
}

// FindTagByNameTx looks a tag up by name, ignoring ASCII case: "ML" and "ml" are
// the same tag, as they already are in tag: queries. An exact match wins when a
// library still holds both spellings.
func FindTagByNameTx(ctx context.Context, q rowQueryer, name string) (model.Tag, bool, error) {
	var tag model.Tag
	var color sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT id, name, color FROM tags
		WHERE name = ?1 COLLATE NOCASE
		ORDER BY name = ?1 DESC, name ASC LIMIT 1`, name).Scan(&tag.ID, &tag.Name, &color)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Tag{}, false, nil
	}
	if err != nil {
		return model.Tag{}, false, fmt.Errorf("library: look up tag %q: %w", name, err)
	}
	tag.Color = color.String
	return tag, true, nil
}

// MergeTagTx moves every paper of tag sourceID to tag targetID, deletes the
// source and returns the active papers whose tags changed.
func MergeTagTx(ctx context.Context, tx *sql.Tx, sourceID, targetID string) ([]string, error) {
	if sourceID == "" || targetID == "" || sourceID == targetID {
		return nil, fmt.Errorf("%w: merging needs two different tags", ErrInvalidInput)
	}
	affected, err := activePaperIDsForTagTx(ctx, tx, sourceID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO paper_tags (paper_id, tag_id, source, origin)
		SELECT paper_id, ?, source, origin FROM paper_tags WHERE tag_id = ?
		ON CONFLICT(paper_id, tag_id) DO UPDATE SET
			source = CASE WHEN excluded.source = 'user' THEN 'user' ELSE paper_tags.source END,
			origin = CASE WHEN excluded.source = 'user' THEN excluded.origin ELSE paper_tags.origin END`,
		targetID, sourceID,
	); err != nil {
		return nil, fmt.Errorf("library: merge tag %s into %s: %w", sourceID, targetID, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, sourceID); err != nil {
		return nil, fmt.Errorf("library: delete merged tag %s: %w", sourceID, err)
	}
	for _, pid := range affected {
		if err := syncPaperFTSTx(ctx, tx, pid); err != nil {
			return nil, err
		}
	}
	return affected, nil
}

// CreateTagTx creates a new tag inside an existing transaction.
func CreateTagTx(ctx context.Context, tx *sql.Tx, name, color string) (model.Tag, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return model.Tag{}, fmt.Errorf("%w: tag name is required", ErrInvalidInput)
	}
	id, err := newID()
	if err != nil {
		return model.Tag{}, err
	}

	existing, found, err := FindTagByNameTx(ctx, tx, name)
	if err != nil {
		return model.Tag{}, err
	}
	if found {
		return model.Tag{}, fmt.Errorf("%w: tag %q", ErrAlreadyExists, existing.Name)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tags (id, name, color) VALUES (?, ?, ?)`,
		id, name, nullString(color),
	); err != nil {
		return model.Tag{}, fmt.Errorf("library: insert tag %q: %w", name, err)
	}
	return model.Tag{ID: id, Name: name, Color: color}, nil
}

func getTagRecordBy(ctx context.Context, q rowQueryer, where string, arg any) (TagRecord, error) {
	var rec TagRecord
	var color sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT t.id, t.name, t.color, COUNT(p.id), t.revision
		FROM tags t
		LEFT JOIN paper_tags pt ON pt.tag_id = t.id
		LEFT JOIN papers p ON p.id = pt.paper_id AND p.deleted_at IS NULL
		`+where+`
		GROUP BY t.id
	`, arg).Scan(&rec.Tag.ID, &rec.Tag.Name, &color, &rec.Tag.Count, &rec.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return TagRecord{}, ErrNotFound
	}
	if err != nil {
		return TagRecord{}, fmt.Errorf("library: get tag: %w", err)
	}
	rec.Tag.Color = color.String
	return rec, nil
}

// ListTagRecordsQuery returns all tags ordered by name with active paper counts and revisions.
func ListTagRecordsQuery(ctx context.Context, q rowsQueryer) ([]TagRecord, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT t.id, t.name, t.color, COUNT(p.id), t.revision
		FROM tags t
		LEFT JOIN paper_tags pt ON pt.tag_id = t.id
		LEFT JOIN papers p ON p.id = pt.paper_id AND p.deleted_at IS NULL
		GROUP BY t.id
		ORDER BY t.name COLLATE NOCASE ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("library: list tags: %w", err)
	}
	defer rows.Close()

	var out []TagRecord
	for rows.Next() {
		var rec TagRecord
		var color sql.NullString
		if err := rows.Scan(&rec.Tag.ID, &rec.Tag.Name, &color, &rec.Tag.Count, &rec.Revision); err != nil {
			return nil, fmt.Errorf("library: scan tag: %w", err)
		}
		rec.Tag.Color = color.String
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate tags: %w", err)
	}
	return out, nil
}

// UpdateTag updates a tag's name and color. If the name changes, paper_fts is
// updated in the same transaction for all affected active papers.
func (s *Store) UpdateTag(ctx context.Context, id, name, color string) (model.Tag, error) {
	var (
		updated          model.Tag
		affectedPaperIDs []string
	)
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		updated, affectedPaperIDs, txErr = UpdateTagTx(ctx, tx, id, name, color)
		return txErr
	})
	if err != nil {
		return model.Tag{}, err
	}

	s.notifyPapersChanged(affectedPaperIDs...)
	return updated, nil
}

// UpdateTagTx updates a tag's name and color inside an existing transaction and
// returns the updated tag along with any active paper IDs whose FTS changed.
func UpdateTagTx(ctx context.Context, tx *sql.Tx, id, name, color string) (model.Tag, []string, error) {
	rec, affected, err := PatchTagTx(ctx, tx, id, nil, &name, &color, color == "")
	if err != nil {
		return model.Tag{}, nil, err
	}
	return rec.Tag, affected, nil
}

// PatchTagTx partially updates a tag inside an existing transaction, checking
// expectedRevision when non-nil and returning the refreshed TagRecord and FTS-affected paper IDs.
func PatchTagTx(ctx context.Context, tx *sql.Tx, id string, expectedRev *int64, name *string, color *string, clearColor bool) (TagRecord, []string, error) {
	if id == "" {
		return TagRecord{}, nil, fmt.Errorf("%w: empty tag id", ErrInvalidInput)
	}

	var oldName string
	var oldColor sql.NullString
	var curRev int64
	err := tx.QueryRowContext(ctx, `SELECT name, color, revision FROM tags WHERE id = ?`, id).Scan(&oldName, &oldColor, &curRev)
	if errors.Is(err, sql.ErrNoRows) {
		return TagRecord{}, nil, ErrNotFound
	}
	if err != nil {
		return TagRecord{}, nil, fmt.Errorf("library: load tag %s: %w", id, err)
	}
	if expectedRev != nil && curRev != *expectedRev {
		return TagRecord{}, nil, fmt.Errorf("%w: tag %s expected revision %d, actual %d", ErrRevisionConflict, id, *expectedRev, curRev)
	}

	newName := oldName
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return TagRecord{}, nil, fmt.Errorf("%w: tag name is required", ErrInvalidInput)
		}
		newName = trimmed
	}

	newColor := oldColor.String
	if clearColor {
		newColor = ""
	} else if color != nil {
		newColor = *color
	}

	if oldName != newName {
		var conflictName string
		err := tx.QueryRowContext(ctx, `SELECT name FROM tags WHERE name = ? COLLATE NOCASE AND id <> ? LIMIT 1`, newName, id).Scan(&conflictName)
		if err == nil {
			return TagRecord{}, nil, fmt.Errorf("%w: tag %q", ErrAlreadyExists, conflictName)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return TagRecord{}, nil, fmt.Errorf("library: check tag name conflict: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE tags SET name = ?, color = ? WHERE id = ?`,
		newName, nullString(newColor), id,
	); err != nil {
		return TagRecord{}, nil, fmt.Errorf("library: update tag %s: %w", id, err)
	}

	var affectedPaperIDs []string
	if oldName != newName {
		ids, err := activePaperIDsForTagTx(ctx, tx, id)
		if err != nil {
			return TagRecord{}, nil, err
		}
		for _, pid := range ids {
			if err := syncPaperFTSTx(ctx, tx, pid); err != nil {
				return TagRecord{}, nil, err
			}
		}
		affectedPaperIDs = ids
	}

	updated, err := getTagRecordBy(ctx, tx, `WHERE t.id = ?`, id)
	if err != nil {
		return TagRecord{}, nil, err
	}
	return updated, affectedPaperIDs, nil
}

// DeleteTag deletes a tag and updates paper_fts in the same transaction for all
// active papers that carried it.
func (s *Store) DeleteTag(ctx context.Context, id string) error {
	var affectedPaperIDs []string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		affectedPaperIDs, txErr = DeleteTagTx(ctx, tx, id)
		return txErr
	})
	if err != nil {
		return err
	}

	s.notifyPapersChanged(affectedPaperIDs...)
	return nil
}

// DeleteTagTx deletes a tag and updates paper_fts inside an existing
// transaction, returning the affected active paper IDs.
func DeleteTagTx(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: empty tag id", ErrInvalidInput)
	}

	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM tags WHERE id = ?`, id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("library: check tag %s: %w", id, err)
	}

	ids, err := activePaperIDsForTagTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, id); err != nil {
		return nil, fmt.Errorf("library: delete tag %s: %w", id, err)
	}

	for _, pid := range ids {
		if err := syncPaperFTSTx(ctx, tx, pid); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func activePaperIDsForTagTx(ctx context.Context, tx *sql.Tx, tagID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT pt.paper_id
		FROM paper_tags pt
		JOIN papers p ON p.id = pt.paper_id
		WHERE pt.tag_id = ? AND p.deleted_at IS NULL
	`, tagID)
	if err != nil {
		return nil, fmt.Errorf("library: list papers for tag %s: %w", tagID, err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, fmt.Errorf("library: scan tag paper id: %w", err)
		}
		ids = append(ids, pid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate tag paper ids: %w", err)
	}
	return ids, nil
}

// AddPaperTag attaches a tag (creating it by name if needed) to a paper and updates paper_fts.
func (s *Store) AddPaperTag(ctx context.Context, paperID, tagName, source string) (model.Tag, error) {
	var saved model.Tag
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		saved, txErr = AddPaperTagTx(ctx, tx, s.nowMilli(), paperID, tagName, source)
		return txErr
	})
	if err != nil {
		return model.Tag{}, err
	}

	s.notifyPapersChanged(paperID)
	return saved, nil
}

// AddPaperTagTx attaches a tag (creating it by name if needed) to a paper and
// updates paper_fts inside an existing transaction.
func AddPaperTagTx(ctx context.Context, tx *sql.Tx, nowMilli int64, paperID, tagName, source string) (model.Tag, error) {
	return AddPaperTagWithOriginTx(ctx, tx, nowMilli, paperID, tagName, source, "user")
}

// AddPaperTagWithOriginTx attaches a tag while recording caller provenance origin.
func AddPaperTagWithOriginTx(ctx context.Context, tx *sql.Tx, nowMilli int64, paperID, tagName, source, origin string) (model.Tag, error) {
	if paperID == "" {
		return model.Tag{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	tagName = strings.TrimSpace(tagName)
	if tagName == "" {
		return model.Tag{}, fmt.Errorf("%w: tag name is required", ErrInvalidInput)
	}
	if source == "" {
		source = userSource
	}

	if err := ensurePaperExistsTx(ctx, tx, paperID); err != nil {
		return model.Tag{}, err
	}
	tags, err := attachPaperTagsWithOriginTx(ctx, tx, paperID, []model.Tag{{Name: tagName, Source: source}}, origin)
	if err != nil {
		return model.Tag{}, err
	}
	var saved model.Tag
	if len(tags) > 0 {
		saved = tags[0]
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, nowMilli, paperID); err != nil {
		return model.Tag{}, fmt.Errorf("library: touch paper updated_at: %w", err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return model.Tag{}, err
	}
	return saved, nil
}

// RemovePaperTagTx detaches a tag from a paper and updates paper_fts inside an
// existing transaction, returning whether any association was removed.
func RemovePaperTagTx(ctx context.Context, tx *sql.Tx, nowMilli int64, paperID, tagID string) (bool, error) {
	if paperID == "" || tagID == "" {
		return false, fmt.Errorf("%w: paperID and tagID are required", ErrInvalidInput)
	}

	if err := ensurePaperExistsTx(ctx, tx, paperID); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM paper_tags WHERE paper_id = ? AND tag_id = ?`, paperID, tagID)
	if err != nil {
		return false, fmt.Errorf("library: remove paper tag: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("library: rows affected removing paper tag: %w", err)
	}
	if n > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, nowMilli, paperID); err != nil {
			return false, fmt.Errorf("library: touch paper updated_at: %w", err)
		}
		if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// SetPaperTagsTx replaces all tags on a paper and updates paper_fts inside an
// existing transaction.
func SetPaperTagsTx(ctx context.Context, tx *sql.Tx, nowMilli int64, paperID string, tagNames []string, source string) ([]model.Tag, error) {
	return SetPaperTagsWithOriginTx(ctx, tx, nowMilli, paperID, tagNames, source, "user")
}

// SetPaperTagsWithOriginTx replaces all tags on a paper while recording caller provenance origin.
func SetPaperTagsWithOriginTx(ctx context.Context, tx *sql.Tx, nowMilli int64, paperID string, tagNames []string, source, origin string) ([]model.Tag, error) {
	if paperID == "" {
		return nil, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	if source == "" {
		source = userSource
	}

	if err := ensurePaperExistsTx(ctx, tx, paperID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM paper_tags WHERE paper_id = ?`, paperID); err != nil {
		return nil, fmt.Errorf("library: clear paper_tags: %w", err)
	}
	var toAttach []model.Tag
	for _, name := range tagNames {
		name = strings.TrimSpace(name)
		if name != "" {
			toAttach = append(toAttach, model.Tag{Name: name, Source: source})
		}
	}
	saved, err := attachPaperTagsWithOriginTx(ctx, tx, paperID, toAttach, origin)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, nowMilli, paperID); err != nil {
		return nil, fmt.Errorf("library: touch paper updated_at: %w", err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return nil, err
	}
	return nonNilTags(saved), nil
}

func ensurePaperExistsTx(ctx context.Context, tx *sql.Tx, id string) error {
	var dummy int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM papers WHERE id = ?`, id).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("paper %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("library: check paper %s: %w", id, err)
	}
	return nil
}

func ensureCollectionExistsTx(ctx context.Context, tx *sql.Tx, id string) error {
	var dummy int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM collections WHERE id = ?`, id).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("collection %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("library: check collection %s: %w", id, err)
	}
	return nil
}

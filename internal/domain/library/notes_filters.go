package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/library/query"
	"github.com/signalridge/armari/internal/domain/model"
)

// CreateNote creates a Markdown note on paperID and updates paper_fts in the same transaction.
func (s *Store) CreateNote(ctx context.Context, paperID, bodyMD string) (model.Note, error) {
	var created model.Note
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		created, txErr = CreateNoteTx(ctx, tx, s.nowMilli(), paperID, bodyMD)
		return txErr
	})
	if err != nil {
		return model.Note{}, err
	}

	s.notifyPapersChanged(paperID)
	return created, nil
}

// CreateNoteTx creates a Markdown note on paperID and updates paper_fts inside
// an existing transaction.
func CreateNoteTx(ctx context.Context, tx *sql.Tx, nowMilli int64, paperID, bodyMD string) (model.Note, error) {
	return CreateNoteWithOriginTx(ctx, tx, nowMilli, paperID, bodyMD, "user")
}

// CreateNoteWithOriginTx creates a Markdown note while recording caller origin.
func CreateNoteWithOriginTx(ctx context.Context, tx *sql.Tx, nowMilli int64, paperID, bodyMD, origin string) (model.Note, error) {
	if paperID == "" {
		return model.Note{}, fmt.Errorf("%w: paperID is required", ErrInvalidInput)
	}
	origin = strings.TrimSpace(origin)
	if origin == "" {
		origin = "user"
	}
	id, err := newID()
	if err != nil {
		return model.Note{}, err
	}

	if err := ensurePaperExistsTx(ctx, tx, paperID); err != nil {
		return model.Note{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, paperID, bodyMD, origin, nowMilli, nowMilli,
	); err != nil {
		return model.Note{}, fmt.Errorf("library: insert note: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, nowMilli, paperID); err != nil {
		return model.Note{}, fmt.Errorf("library: touch paper updated_at: %w", err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return model.Note{}, err
	}
	return model.Note{
		ID:        id,
		PaperID:   paperID,
		BodyMD:    bodyMD,
		CreatedAt: nowMilli,
		UpdatedAt: nowMilli,
	}, nil
}

// ListNotesTx returns all notes for paperID inside an active transaction ordered by creation time.
func (s *Store) ListNotesTx(ctx context.Context, tx *sql.Tx, paperID string) ([]model.Note, error) {
	return listNotesWithQuery(ctx, tx, paperID)
}

func getNoteBy(ctx context.Context, q rowQueryer, id string) (model.Note, int64, error) {
	var n model.Note
	var rev int64
	err := q.QueryRowContext(ctx,
		`SELECT id, paper_id, body_md, created_at, updated_at, revision FROM notes WHERE id = ?`, id,
	).Scan(&n.ID, &n.PaperID, &n.BodyMD, &n.CreatedAt, &n.UpdatedAt, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Note{}, 0, ErrNotFound
	}
	if err != nil {
		return model.Note{}, 0, fmt.Errorf("library: get note %s: %w", id, err)
	}
	return n, rev, nil
}

// ListNotes returns all notes for paperID ordered by creation time.
func (s *Store) ListNotes(ctx context.Context, paperID string) ([]model.Note, error) {
	return listNotesWithQuery(ctx, s.db.Reader(), paperID)
}

// ListNotesTx returns all notes for paperID inside an existing transaction.
func ListNotesTx(ctx context.Context, tx *sql.Tx, paperID string) ([]model.Note, error) {
	return listNotesWithQuery(ctx, tx, paperID)
}

type rowsQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listNotesWithQuery(ctx context.Context, q rowsQueryer, paperID string) ([]model.Note, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, paper_id, body_md, created_at, updated_at FROM notes WHERE paper_id = ? ORDER BY created_at ASC, id ASC`,
		paperID,
	)
	if err != nil {
		return nil, fmt.Errorf("library: list notes for %s: %w", paperID, err)
	}
	defer rows.Close()

	var out []model.Note
	for rows.Next() {
		var n model.Note
		if err := rows.Scan(&n.ID, &n.PaperID, &n.BodyMD, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, fmt.Errorf("library: scan note: %w", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate notes: %w", err)
	}
	return out, nil
}

// UpdateNote updates a note's Markdown body and syncs paper_fts in the same transaction.
func (s *Store) UpdateNote(ctx context.Context, id, bodyMD string) (model.Note, error) {
	var updated model.Note
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		updated, txErr = UpdateNoteTx(ctx, tx, s.nowMilli(), id, bodyMD)
		return txErr
	})
	if err != nil {
		return model.Note{}, err
	}

	s.notifyPapersChanged(updated.PaperID)
	return updated, nil
}

// UpdateNoteTx updates a note's Markdown body and syncs paper_fts inside an
// existing transaction.
func UpdateNoteTx(ctx context.Context, tx *sql.Tx, nowMilli int64, id, bodyMD string) (model.Note, error) {
	if id == "" {
		return model.Note{}, fmt.Errorf("%w: note id is required", ErrInvalidInput)
	}
	var paperID string
	err := tx.QueryRowContext(ctx, `SELECT paper_id FROM notes WHERE id = ?`, id).Scan(&paperID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Note{}, ErrNotFound
	}
	if err != nil {
		return model.Note{}, fmt.Errorf("library: load note %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE notes SET body_md = ?, updated_at = ? WHERE id = ?`,
		bodyMD, nowMilli, id,
	); err != nil {
		return model.Note{}, fmt.Errorf("library: update note %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, nowMilli, paperID); err != nil {
		return model.Note{}, fmt.Errorf("library: touch paper updated_at: %w", err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return model.Note{}, err
	}
	n, _, err := getNoteBy(ctx, tx, id)
	return n, err
}

// DeleteNote deletes a note and syncs paper_fts in the same transaction.
func (s *Store) DeleteNote(ctx context.Context, id string) error {
	var paperID string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		paperID, txErr = DeleteNoteTx(ctx, tx, s.nowMilli(), id)
		return txErr
	})
	if err != nil {
		return err
	}

	s.notifyPapersChanged(paperID)
	return nil
}

// DeleteNoteTx deletes a note and syncs paper_fts inside an existing
// transaction, returning the owning paper ID.
func DeleteNoteTx(ctx context.Context, tx *sql.Tx, nowMilli int64, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("%w: note id is required", ErrInvalidInput)
	}
	var paperID string
	err := tx.QueryRowContext(ctx, `SELECT paper_id FROM notes WHERE id = ?`, id).Scan(&paperID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("library: load note %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notes WHERE id = ?`, id); err != nil {
		return "", fmt.Errorf("library: delete note %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, nowMilli, paperID); err != nil {
		return "", fmt.Errorf("library: touch paper updated_at: %w", err)
	}
	if err := syncPaperFTSTx(ctx, tx, paperID); err != nil {
		return "", err
	}
	return paperID, nil
}

// CreateSmartFilter validates queryStr and saves a new smart filter.
func (s *Store) CreateSmartFilter(ctx context.Context, name, queryStr string) (SmartFilter, error) {
	var created SmartFilter
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		created, txErr = CreateSmartFilterTx(ctx, tx, name, queryStr)
		return txErr
	})
	if err != nil {
		return SmartFilter{}, err
	}
	return created, nil
}

// CreateSmartFilterTx validates queryStr and saves a new smart filter inside an
// existing transaction.
func CreateSmartFilterTx(ctx context.Context, tx *sql.Tx, name, queryStr string) (SmartFilter, error) {
	rec, err := CreateSmartFilterWithParentTx(ctx, tx, "", name, queryStr)
	if err != nil {
		return SmartFilter{}, err
	}
	return rec.SmartFilter, nil
}

// CreateSmartFilterWithParentTx validates queryStr (and parentID if provided) and creates a smart filter.
func CreateSmartFilterWithParentTx(ctx context.Context, tx *sql.Tx, parentID, name, queryStr string) (SmartFilterRecord, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return SmartFilterRecord{}, fmt.Errorf("%w: smart filter name is required", ErrInvalidInput)
	}
	if err := validateQueryString(queryStr); err != nil {
		return SmartFilterRecord{}, err
	}
	parentID = strings.TrimSpace(parentID)
	if parentID != "" {
		if _, err := GetSmartFilterRecordQuery(ctx, tx, parentID); err != nil {
			return SmartFilterRecord{}, fmt.Errorf("parent smart filter %s: %w", parentID, err)
		}
	}
	id, err := newID()
	if err != nil {
		return SmartFilterRecord{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO smart_filters (id, parent_id, name, query) VALUES (?, ?, ?, ?)`,
		id, nullString(parentID), name, queryStr,
	); err != nil {
		return SmartFilterRecord{}, fmt.Errorf("library: insert smart filter: %w", err)
	}
	return GetSmartFilterRecordQuery(ctx, tx, id)
}

// GetSmartFilter returns a smart filter by ID.
func (s *Store) GetSmartFilter(ctx context.Context, id string) (SmartFilter, error) {
	rec, err := GetSmartFilterRecordQuery(ctx, s.db.Reader(), id)
	if err != nil {
		return SmartFilter{}, err
	}
	return rec.SmartFilter, nil
}

// GetSmartFilterRecordQuery returns a smart filter with ParentID and Revision.
func GetSmartFilterRecordQuery(ctx context.Context, q rowQueryer, id string) (SmartFilterRecord, error) {
	var rec SmartFilterRecord
	var parent sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT id, parent_id, name, query, revision FROM smart_filters WHERE id = ?`, id,
	).Scan(&rec.SmartFilter.ID, &parent, &rec.SmartFilter.Name, &rec.SmartFilter.Query, &rec.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return SmartFilterRecord{}, ErrNotFound
	}
	if err != nil {
		return SmartFilterRecord{}, fmt.Errorf("library: get smart filter %s: %w", id, err)
	}
	rec.ParentID = parent.String
	return rec, nil
}

// ListSmartFilters returns all smart filters ordered by name.
func (s *Store) ListSmartFilters(ctx context.Context) ([]SmartFilter, error) {
	recs, err := ListSmartFilterRecordsQuery(ctx, s.db.Reader())
	if err != nil {
		return nil, err
	}
	out := make([]SmartFilter, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.SmartFilter)
	}
	return out, nil
}

// ListSmartFilterRecordsQuery returns all smart filters with ParentID and Revision.
func ListSmartFilterRecordsQuery(ctx context.Context, q rowsQueryer) ([]SmartFilterRecord, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, parent_id, name, query, revision FROM smart_filters ORDER BY name COLLATE NOCASE ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("library: list smart filters: %w", err)
	}
	defer rows.Close()

	var out []SmartFilterRecord
	for rows.Next() {
		var rec SmartFilterRecord
		var parent sql.NullString
		if err := rows.Scan(&rec.SmartFilter.ID, &parent, &rec.SmartFilter.Name, &rec.SmartFilter.Query, &rec.Revision); err != nil {
			return nil, fmt.Errorf("library: scan smart filter: %w", err)
		}
		rec.ParentID = parent.String
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate smart filters: %w", err)
	}
	return out, nil
}

// UpdateSmartFilter updates a smart filter's name and query after validating syntax.
func (s *Store) UpdateSmartFilter(ctx context.Context, id, name, queryStr string) (SmartFilter, error) {
	var updated SmartFilter
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		updated, txErr = UpdateSmartFilterTx(ctx, tx, id, name, queryStr)
		return txErr
	})
	if err != nil {
		return SmartFilter{}, err
	}
	return updated, nil
}

// UpdateSmartFilterTx updates a smart filter's name and query inside an
// existing transaction after validating syntax.
func UpdateSmartFilterTx(ctx context.Context, tx *sql.Tx, id, name, queryStr string) (SmartFilter, error) {
	rec, err := PatchSmartFilterTx(ctx, tx, id, nil, &name, &queryStr, nil, false)
	if err != nil {
		return SmartFilter{}, err
	}
	return rec.SmartFilter, nil
}

// PatchSmartFilterTx partially updates a smart filter, enforcing expectedRevision and hierarchy cycles.
func PatchSmartFilterTx(ctx context.Context, tx *sql.Tx, id string, expectedRev *int64, name *string, queryStr *string, parentID *string, clearParent bool) (SmartFilterRecord, error) {
	if id == "" {
		return SmartFilterRecord{}, fmt.Errorf("%w: smart filter id is required", ErrInvalidInput)
	}
	cur, err := GetSmartFilterRecordQuery(ctx, tx, id)
	if err != nil {
		return SmartFilterRecord{}, err
	}
	if expectedRev != nil && cur.Revision != *expectedRev {
		return SmartFilterRecord{}, fmt.Errorf("%w: smart filter %s expected revision %d, actual %d", ErrRevisionConflict, id, *expectedRev, cur.Revision)
	}

	newName := cur.SmartFilter.Name
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return SmartFilterRecord{}, fmt.Errorf("%w: smart filter name is required", ErrInvalidInput)
		}
		newName = trimmed
	}

	newQuery := cur.SmartFilter.Query
	if queryStr != nil {
		if err := validateQueryString(*queryStr); err != nil {
			return SmartFilterRecord{}, err
		}
		newQuery = *queryStr
	}

	newParent := cur.ParentID
	if clearParent {
		newParent = ""
	} else if parentID != nil {
		newParent = strings.TrimSpace(*parentID)
		if newParent != "" {
			if err := checkSmartFilterParentNoCycleTx(ctx, tx, id, newParent); err != nil {
				return SmartFilterRecord{}, err
			}
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE smart_filters SET parent_id = ?, name = ?, query = ? WHERE id = ?`,
		nullString(newParent), newName, newQuery, id,
	); err != nil {
		return SmartFilterRecord{}, fmt.Errorf("library: update smart filter %s: %w", id, err)
	}
	return GetSmartFilterRecordQuery(ctx, tx, id)
}

// ValidateSmartFilterMoveQuery validates a smart filter move without writing to
// the database (existence, optimistic revision, target parent existence, and
// cycle prevention). Used by dry-run move previews (spec.md §6.3, M-I-12, M-I-19).
func ValidateSmartFilterMoveQuery(ctx context.Context, q rowQueryer, id, newParentID string, expectedRev *int64) (SmartFilterRecord, error) {
	if strings.TrimSpace(id) == "" {
		return SmartFilterRecord{}, fmt.Errorf("%w: smart filter id is required", ErrInvalidInput)
	}
	cur, err := GetSmartFilterRecordQuery(ctx, q, id)
	if err != nil {
		return SmartFilterRecord{}, err
	}
	if expectedRev != nil && cur.Revision != *expectedRev {
		return SmartFilterRecord{}, fmt.Errorf("%w: smart filter %s expected revision %d, actual %d", ErrRevisionConflict, id, *expectedRev, cur.Revision)
	}
	newParentID = strings.TrimSpace(newParentID)
	if newParentID != "" {
		if err := checkSmartFilterParentNoCycleTx(ctx, q, id, newParentID); err != nil {
			return SmartFilterRecord{}, err
		}
	}
	return cur, nil
}

// MoveSmartFilterTx moves smart filter id under newParentID ("" for root) with cycle protection.
func MoveSmartFilterTx(ctx context.Context, tx *sql.Tx, id, newParentID string, expectedRev *int64) (SmartFilterRecord, error) {
	newParentID = strings.TrimSpace(newParentID)
	return PatchSmartFilterTx(ctx, tx, id, expectedRev, nil, nil, &newParentID, newParentID == "")
}

func checkSmartFilterParentNoCycleTx(ctx context.Context, q rowQueryer, id, newParentID string) error {
	if newParentID == id {
		return ErrSmartFilterCycle
	}
	visited := map[string]bool{id: true}
	cur := newParentID
	for cur != "" {
		if visited[cur] {
			return ErrSmartFilterCycle
		}
		visited[cur] = true
		var parent sql.NullString
		err := q.QueryRowContext(ctx, `SELECT parent_id FROM smart_filters WHERE id = ?`, cur).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("parent smart filter %s: %w", cur, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("library: walk smart filter parent chain: %w", err)
		}
		cur = parent.String
	}
	return nil
}

// ResolveSmartFilterChainQueriesTx returns the ordered sequence of non-empty queries
// from root ancestor down to id so callers can evaluate parent AND child together.
func ResolveSmartFilterChainQueriesTx(ctx context.Context, q rowQueryer, id string) ([]string, error) {
	var chain []string
	visited := map[string]bool{}
	cur := strings.TrimSpace(id)
	for cur != "" {
		if visited[cur] {
			return nil, ErrSmartFilterCycle
		}
		visited[cur] = true
		var parent sql.NullString
		var qStr string
		err := q.QueryRowContext(ctx, `SELECT parent_id, query FROM smart_filters WHERE id = ?`, cur).Scan(&parent, &qStr)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("smart filter %s: %w", cur, ErrNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("library: resolve smart filter %s: %w", cur, err)
		}
		chain = append(chain, qStr)
		cur = parent.String
	}
	// Reverse root -> child order.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// DeleteSmartFilter deletes a smart filter by ID.
func (s *Store) DeleteSmartFilter(ctx context.Context, id string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return DeleteSmartFilterTx(ctx, tx, id)
	})
}

// DeleteSmartFilterTx deletes a smart filter by ID inside an existing transaction.
func DeleteSmartFilterTx(ctx context.Context, tx *sql.Tx, id string) error {
	if id == "" {
		return fmt.Errorf("%w: smart filter id is required", ErrInvalidInput)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM smart_filters WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("library: delete smart filter %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("library: rows affected deleting smart filter: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func validateQueryString(q string) error {
	ast, err := query.Parse(q)
	if err != nil {
		return err
	}
	filter, _, err := query.Split(ast)
	if err != nil {
		return err
	}
	if !filter.Empty() {
		if _, _, err := query.CompileFilter(filter); err != nil {
			return err
		}
	}
	return nil
}

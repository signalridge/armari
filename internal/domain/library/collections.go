package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// CreateCollection creates a folder, optionally nested under parentID.
func (s *Store) CreateCollection(ctx context.Context, parentID, name string, position int) (model.Collection, error) {
	var created model.Collection
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		created, txErr = CreateCollectionTx(ctx, tx, parentID, name, position)
		return txErr
	})
	if err != nil {
		return model.Collection{}, err
	}
	return created, nil
}

// CreateCollectionTx creates a folder inside an existing transaction.
func CreateCollectionTx(ctx context.Context, tx *sql.Tx, parentID, name string, position int) (model.Collection, error) {
	return CreateCollectionWithDefaultPrivateTx(ctx, tx, parentID, name, position, false)
}

// CreateCollectionWithDefaultPrivateTx creates a folder with default_private inside an existing transaction.
func CreateCollectionWithDefaultPrivateTx(ctx context.Context, tx *sql.Tx, parentID, name string, position int, defaultPrivate bool) (model.Collection, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return model.Collection{}, fmt.Errorf("%w: collection name is required", ErrInvalidInput)
	}
	id, err := newID()
	if err != nil {
		return model.Collection{}, err
	}

	if parentID != "" {
		if err := ensureCollectionExistsTx(ctx, tx, parentID); err != nil {
			return model.Collection{}, err
		}
	}
	defPrivVal := 0
	if defaultPrivate {
		defPrivVal = 1
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO collections (id, parent_id, name, position, default_private) VALUES (?, ?, ?, ?, ?)`,
		id, nullString(parentID), name, position, defPrivVal,
	); err != nil {
		return model.Collection{}, fmt.Errorf("library: insert collection %q: %w", name, err)
	}
	return model.Collection{
		ID:       id,
		ParentID: parentID,
		Name:     name,
		Position: position,
	}, nil
}

// GetCollection returns a collection by ID with its direct active paper count.
func (s *Store) GetCollection(ctx context.Context, id string) (model.Collection, error) {
	return getCollectionBy(ctx, s.db.Reader(), id)
}

func getCollectionBy(ctx context.Context, q rowQueryer, id string) (model.Collection, error) {
	rec, err := GetCollectionRecordQuery(ctx, q, id)
	if err != nil {
		return model.Collection{}, err
	}
	return rec.Collection, nil
}

// GetCollectionRecordQuery returns a collection and its revision.
func GetCollectionRecordQuery(ctx context.Context, q rowQueryer, id string) (CollectionRecord, error) {
	var rec CollectionRecord
	var parent sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT c.id, c.parent_id, c.name, c.position, COUNT(p.id), c.revision
		FROM collections c
		LEFT JOIN collection_papers cp ON cp.collection_id = c.id
		LEFT JOIN papers p ON p.id = cp.paper_id AND p.deleted_at IS NULL
		WHERE c.id = ?
		GROUP BY c.id
	`, id).Scan(&rec.Collection.ID, &parent, &rec.Collection.Name, &rec.Collection.Position, &rec.Collection.Count, &rec.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return CollectionRecord{}, ErrNotFound
	}
	if err != nil {
		return CollectionRecord{}, fmt.Errorf("library: get collection %s: %w", id, err)
	}
	rec.Collection.ParentID = parent.String
	return rec, nil
}

// ListCollectionRecordsQuery returns all collections ordered by position and name, with revisions.
func ListCollectionRecordsQuery(ctx context.Context, q rowsQueryer) ([]CollectionRecord, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT c.id, c.parent_id, c.name, c.position, COUNT(p.id), c.revision
		FROM collections c
		LEFT JOIN collection_papers cp ON cp.collection_id = c.id
		LEFT JOIN papers p ON p.id = cp.paper_id AND p.deleted_at IS NULL
		GROUP BY c.id
		ORDER BY c.position ASC, c.name COLLATE NOCASE ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("library: list collections: %w", err)
	}
	defer rows.Close()

	var out []CollectionRecord
	for rows.Next() {
		var rec CollectionRecord
		var parent sql.NullString
		if err := rows.Scan(&rec.Collection.ID, &parent, &rec.Collection.Name, &rec.Collection.Position, &rec.Collection.Count, &rec.Revision); err != nil {
			return nil, fmt.Errorf("library: scan collection: %w", err)
		}
		rec.Collection.ParentID = parent.String
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate collections: %w", err)
	}
	return out, nil
}

// ListCollections returns all collections ordered by position and name, with active paper counts.
func (s *Store) ListCollections(ctx context.Context) ([]model.Collection, error) {
	rows, err := s.db.Reader().QueryContext(ctx, `
		SELECT c.id, c.parent_id, c.name, c.position, COUNT(p.id)
		FROM collections c
		LEFT JOIN collection_papers cp ON cp.collection_id = c.id
		LEFT JOIN papers p ON p.id = cp.paper_id AND p.deleted_at IS NULL
		GROUP BY c.id
		ORDER BY c.position ASC, c.name COLLATE NOCASE ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("library: list collections: %w", err)
	}
	defer rows.Close()

	var out []model.Collection
	for rows.Next() {
		var c model.Collection
		var parent sql.NullString
		if err := rows.Scan(&c.ID, &parent, &c.Name, &c.Position, &c.Count); err != nil {
			return nil, fmt.Errorf("library: scan collection: %w", err)
		}
		c.ParentID = parent.String
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate collections: %w", err)
	}
	return out, nil
}

// UpdateCollectionTx updates a collection's name and optionally its position
// inside an existing transaction.
func UpdateCollectionTx(ctx context.Context, tx *sql.Tx, id, name string, position *int) (model.Collection, error) {
	rec, err := PatchCollectionTx(ctx, tx, id, nil, &name, position)
	if err != nil {
		return model.Collection{}, err
	}
	return rec.Collection, nil
}

// PatchCollectionTx partially updates a collection inside tx, enforcing
// expectedRevision when non-nil and returning the refreshed CollectionRecord.
func PatchCollectionTx(ctx context.Context, tx *sql.Tx, id string, expectedRev *int64, name *string, position *int) (CollectionRecord, error) {
	return PatchCollectionWithDefaultPrivateTx(ctx, tx, id, expectedRev, name, position, nil)
}

// PatchCollectionWithDefaultPrivateTx partially updates a collection (including default_private)
// in a single UPDATE statement so revision bumps at most once.
func PatchCollectionWithDefaultPrivateTx(ctx context.Context, tx *sql.Tx, id string, expectedRev *int64, name *string, position *int, defaultPrivate *bool) (CollectionRecord, error) {
	if id == "" {
		return CollectionRecord{}, fmt.Errorf("%w: empty collection id", ErrInvalidInput)
	}

	var curName string
	var curPos int
	var curDefPriv int
	var curRev int64
	err := tx.QueryRowContext(ctx, `SELECT name, position, default_private, revision FROM collections WHERE id = ?`, id).Scan(&curName, &curPos, &curDefPriv, &curRev)
	if errors.Is(err, sql.ErrNoRows) {
		return CollectionRecord{}, ErrNotFound
	}
	if err != nil {
		return CollectionRecord{}, fmt.Errorf("library: load collection %s: %w", id, err)
	}
	if expectedRev != nil && curRev != *expectedRev {
		return CollectionRecord{}, fmt.Errorf("%w: collection %s expected revision %d, actual %d", ErrRevisionConflict, id, *expectedRev, curRev)
	}

	newName := curName
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return CollectionRecord{}, fmt.Errorf("%w: collection name is required", ErrInvalidInput)
		}
		newName = trimmed
	}
	pos := curPos
	if position != nil {
		pos = *position
	}
	defPrivVal := curDefPriv
	if defaultPrivate != nil {
		if *defaultPrivate {
			defPrivVal = 1
		} else {
			defPrivVal = 0
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE collections SET name = ?, position = ?, default_private = ? WHERE id = ?`,
		newName, pos, defPrivVal, id,
	); err != nil {
		return CollectionRecord{}, fmt.Errorf("library: update collection %s: %w", id, err)
	}
	return GetCollectionRecordQuery(ctx, tx, id)
}

// MoveCollection moves collection id under newParentID ("" for root) at position.
// It walks the parent chain upward from newParentID and rejects cycles with ErrCollectionCycle.
func (s *Store) MoveCollection(ctx context.Context, id, newParentID string, position int) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return MoveCollectionTx(ctx, tx, id, newParentID, position)
	})
}

// MoveCollectionTx moves collection id under newParentID at position inside an
// existing transaction, rejecting cycles with ErrCollectionCycle.
func MoveCollectionTx(ctx context.Context, tx *sql.Tx, id, newParentID string, position int) error {
	return MoveCollectionWithRevTx(ctx, tx, id, newParentID, position, nil)
}

// MoveCollectionWithRevTx moves collection id under newParentID at position inside tx,
// checking expectedRev when non-nil and rejecting cycles with ErrCollectionCycle.
func MoveCollectionWithRevTx(ctx context.Context, tx *sql.Tx, id, newParentID string, position int, expectedRev *int64) error {
	if id == "" {
		return fmt.Errorf("%w: empty collection id", ErrInvalidInput)
	}

	var curRev int64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM collections WHERE id = ?`, id).Scan(&curRev)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("collection %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("library: check collection %s: %w", id, err)
	}
	if expectedRev != nil && curRev != *expectedRev {
		return fmt.Errorf("%w: collection %s expected revision %d, actual %d", ErrRevisionConflict, id, *expectedRev, curRev)
	}
	if newParentID == id {
		return ErrCollectionCycle
	}
	if newParentID != "" {
		visited := map[string]bool{id: true}
		cur := newParentID
		for cur != "" {
			if visited[cur] {
				return ErrCollectionCycle
			}
			visited[cur] = true
			var parent sql.NullString
			err := tx.QueryRowContext(ctx, `SELECT parent_id FROM collections WHERE id = ?`, cur).Scan(&parent)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("parent collection %s: %w", cur, ErrNotFound)
			}
			if err != nil {
				return fmt.Errorf("library: walk collection parent chain: %w", err)
			}
			cur = parent.String
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE collections SET parent_id = ?, position = ? WHERE id = ?`,
		nullString(newParentID), position, id,
	); err != nil {
		return fmt.Errorf("library: move collection %s: %w", id, err)
	}
	return nil
}

// DeleteCollectionTx removes a collection inside an existing transaction.
func DeleteCollectionTx(ctx context.Context, tx *sql.Tx, id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty collection id", ErrInvalidInput)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("library: delete collection %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("library: rows affected deleting collection: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// AddPaperToCollection adds a single paper to a collection.
func (s *Store) AddPaperToCollection(ctx context.Context, collectionID, paperID string) error {
	return s.AddPapersToCollection(ctx, collectionID, []string{paperID})
}

// AddPapersToCollection adds multiple papers to a collection in one transaction.
func (s *Store) AddPapersToCollection(ctx context.Context, collectionID string, paperIDs []string) error {
	var changed []string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		changed, txErr = AddPapersToCollectionTx(ctx, tx, collectionID, paperIDs)
		return txErr
	})
	if err != nil {
		return err
	}
	s.notifyPapersChanged(changed...)
	return nil
}

// AddPapersToCollectionTx adds multiple papers to a collection inside an
// existing transaction and returns the IDs of newly added papers.
func AddPapersToCollectionTx(ctx context.Context, tx *sql.Tx, collectionID string, paperIDs []string) ([]string, error) {
	return AddPapersToCollectionWithOriginTx(ctx, tx, collectionID, paperIDs, "user")
}

// AddPapersToCollectionWithOriginTx adds multiple papers to a collection while recording caller origin.
func AddPapersToCollectionWithOriginTx(ctx context.Context, tx *sql.Tx, collectionID string, paperIDs []string, origin string) ([]string, error) {
	if collectionID == "" {
		return nil, fmt.Errorf("%w: collectionID is required", ErrInvalidInput)
	}
	if len(paperIDs) == 0 {
		return nil, nil
	}
	origin = strings.TrimSpace(origin)
	if origin == "" {
		origin = "user"
	}

	if err := ensureCollectionExistsTx(ctx, tx, collectionID); err != nil {
		return nil, err
	}
	var changed []string
	for _, pid := range paperIDs {
		if pid == "" {
			continue
		}
		if err := ensurePaperExistsTx(ctx, tx, pid); err != nil {
			return nil, err
		}
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, ?)`,
			collectionID, pid, origin,
		)
		if err != nil {
			return nil, fmt.Errorf("library: add paper %s to collection %s: %w", pid, collectionID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("library: rows affected adding paper to collection: %w", err)
		}
		if n > 0 {
			changed = append(changed, pid)
		}
	}
	return changed, nil
}

// RemovePaperFromCollection removes a single paper from a collection.
func (s *Store) RemovePaperFromCollection(ctx context.Context, collectionID, paperID string) error {
	return s.RemovePapersFromCollection(ctx, collectionID, []string{paperID})
}

// RemovePapersFromCollection removes multiple papers from a collection in one transaction.
func (s *Store) RemovePapersFromCollection(ctx context.Context, collectionID string, paperIDs []string) error {
	var changed []string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		changed, txErr = RemovePapersFromCollectionTx(ctx, tx, collectionID, paperIDs)
		return txErr
	})
	if err != nil {
		return err
	}
	s.notifyPapersChanged(changed...)
	return nil
}

// RemovePapersFromCollectionTx removes multiple papers from a collection inside
// an existing transaction and returns the IDs of papers actually removed.
func RemovePapersFromCollectionTx(ctx context.Context, tx *sql.Tx, collectionID string, paperIDs []string) ([]string, error) {
	if collectionID == "" {
		return nil, fmt.Errorf("%w: collectionID is required", ErrInvalidInput)
	}
	if len(paperIDs) == 0 {
		return nil, nil
	}

	if err := ensureCollectionExistsTx(ctx, tx, collectionID); err != nil {
		return nil, err
	}
	var changed []string
	for _, pid := range paperIDs {
		if pid == "" {
			continue
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM collection_papers WHERE collection_id = ? AND paper_id = ?`,
			collectionID, pid,
		)
		if err != nil {
			return nil, fmt.Errorf("library: remove paper %s from collection %s: %w", pid, collectionID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("library: rows affected removing paper from collection: %w", err)
		}
		if n > 0 {
			changed = append(changed, pid)
		}
	}
	return changed, nil
}

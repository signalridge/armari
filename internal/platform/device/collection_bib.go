package device

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// CollectionBibBinding binds a library collection on this device to a local
// auto-exported .bib file path (spec.md §6.4, §20.3, M-P-25).
type CollectionBibBinding struct {
	ID             string `json:"id"`
	LibraryID      string `json:"libraryId"`
	CollectionID   string `json:"collectionId"`
	TargetPath     string `json:"targetPath"`
	IncludePrivate bool   `json:"includePrivate"`
	LastSHA256     string `json:"lastSha256,omitempty"`
	LastExportedAt *int64 `json:"lastExportedAt,omitempty"`
	Paused         bool   `json:"paused"`
	PauseReason    string `json:"pauseReason,omitempty"`
	CreatedAt      int64  `json:"createdAt"`
	UpdatedAt      int64  `json:"updatedAt"`
}

// UpsertCollectionBibInput creates or explicitly rebinds a collection auto-.bib export.
type UpsertCollectionBibInput struct {
	LibraryID      string
	CollectionID   string
	TargetPath     string
	IncludePrivate bool
	LastSHA256     string
	LastExportedAt *int64
}

// UpsertCollectionBib creates or replaces a collection's auto-.bib binding on this
// device, clearing any paused state and checking target_path collisions.
func (s *Store) UpsertCollectionBib(ctx context.Context, in UpsertCollectionBibInput) (CollectionBibBinding, error) {
	if err := s.requireWritable(); err != nil {
		return CollectionBibBinding{}, err
	}
	libID := strings.TrimSpace(in.LibraryID)
	colID := strings.TrimSpace(in.CollectionID)
	rawPath := strings.TrimSpace(in.TargetPath)
	if libID == "" || colID == "" || rawPath == "" {
		return CollectionBibBinding{}, fmt.Errorf("%w: libraryID, collectionID, and targetPath are required", ErrInvalidArgument)
	}
	if !filepath.IsAbs(rawPath) {
		return CollectionBibBinding{}, fmt.Errorf("%w: targetPath must be an absolute path", ErrInvalidArgument)
	}
	if !strings.EqualFold(filepath.Ext(rawPath), ".bib") {
		return CollectionBibBinding{}, fmt.Errorf("%w: targetPath must have a .bib extension", ErrInvalidArgument)
	}
	canonPath, err := resolveCanonicalPath(rawPath)
	if err != nil {
		return CollectionBibBinding{}, fmt.Errorf("device: resolve targetPath: %w", err)
	}

	now := s.nowMs()
	var out CollectionBibBinding
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM library_bindings WHERE id = ?`, libID).Scan(&exists); err != nil {
			return fmt.Errorf("device: check library %q: %w", libID, err)
		}
		if exists == 0 {
			return fmt.Errorf("%w: library %q", ErrNotFound, libID)
		}

		// Reject if canonPath is already bound to a different (library_id, collection_id).
		var conflictLib, conflictCol string
		err := tx.QueryRowContext(
			ctx,
			`SELECT library_id, collection_id FROM collection_bib_exports WHERE target_path = ?`,
			canonPath,
		).Scan(&conflictLib, &conflictCol)
		if err == nil && (conflictLib != libID || conflictCol != colID) {
			return fmt.Errorf("%w: targetPath %q is already bound to collection %q", ErrAlreadyExists, canonPath, conflictCol)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("device: check targetPath conflict: %w", err)
		}

		var existingID string
		var createdAt int64
		err = tx.QueryRowContext(
			ctx,
			`SELECT id, created_at FROM collection_bib_exports WHERE library_id = ? AND collection_id = ?`,
			libID, colID,
		).Scan(&existingID, &createdAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("device: check existing collection bib binding: %w", err)
		}

		incPriv := 0
		if in.IncludePrivate {
			incPriv = 1
		}
		var exportedAt any
		if in.LastExportedAt != nil {
			exportedAt = *in.LastExportedAt
		}

		if errors.Is(err, sql.ErrNoRows) {
			existingID, err = newID()
			if err != nil {
				return err
			}
			createdAt = now
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO collection_bib_exports(
					id, library_id, collection_id, target_path, include_private,
					last_sha256, last_exported_at, paused, pause_reason, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, 0, '', ?, ?)`,
				existingID, libID, colID, canonPath, incPriv,
				strings.TrimSpace(in.LastSHA256), exportedAt, createdAt, now,
			); err != nil {
				if isSQLiteConstraint(err) {
					return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
				}
				return fmt.Errorf("device: insert collection bib binding: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE collection_bib_exports
				 SET target_path = ?, include_private = ?, last_sha256 = ?, last_exported_at = ?,
				     paused = 0, pause_reason = '', updated_at = ?
				 WHERE id = ?`,
				canonPath, incPriv, strings.TrimSpace(in.LastSHA256), exportedAt, now, existingID,
			); err != nil {
				if isSQLiteConstraint(err) {
					return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
				}
				return fmt.Errorf("device: update collection bib binding: %w", err)
			}
		}

		out = CollectionBibBinding{
			ID:             existingID,
			LibraryID:      libID,
			CollectionID:   colID,
			TargetPath:     canonPath,
			IncludePrivate: in.IncludePrivate,
			LastSHA256:     strings.TrimSpace(in.LastSHA256),
			LastExportedAt: in.LastExportedAt,
			Paused:         false,
			PauseReason:    "",
			CreatedAt:      createdAt,
			UpdatedAt:      now,
		}
		return nil
	})
	if err != nil {
		return CollectionBibBinding{}, err
	}
	return out, nil
}

// GetCollectionBib returns the auto-.bib binding for (libraryID, collectionID).
func (s *Store) GetCollectionBib(ctx context.Context, libraryID, collectionID string) (CollectionBibBinding, error) {
	if err := s.requireReadable(); err != nil {
		return CollectionBibBinding{}, err
	}
	libID := strings.TrimSpace(libraryID)
	colID := strings.TrimSpace(collectionID)
	if libID == "" || colID == "" {
		return CollectionBibBinding{}, fmt.Errorf("%w: libraryID and collectionID are required", ErrInvalidArgument)
	}
	row := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT id, library_id, collection_id, target_path, include_private,
		        last_sha256, last_exported_at, paused, pause_reason, created_at, updated_at
		 FROM collection_bib_exports
		 WHERE library_id = ? AND collection_id = ?`,
		libID, colID,
	)
	b, err := scanCollectionBib(row)
	if errors.Is(err, sql.ErrNoRows) {
		return CollectionBibBinding{}, ErrNotFound
	}
	if err != nil {
		return CollectionBibBinding{}, fmt.Errorf("device: get collection bib binding: %w", err)
	}
	return b, nil
}

// GetCollectionBibByTargetPath returns the auto-.bib binding registered for
// targetPath (resolved canonically), or ErrNotFound if unbound.
func (s *Store) GetCollectionBibByTargetPath(ctx context.Context, targetPath string) (CollectionBibBinding, error) {
	if err := s.requireReadable(); err != nil {
		return CollectionBibBinding{}, err
	}
	rawPath := strings.TrimSpace(targetPath)
	if rawPath == "" {
		return CollectionBibBinding{}, fmt.Errorf("%w: targetPath is required", ErrInvalidArgument)
	}
	canonPath, err := resolveCanonicalPath(rawPath)
	if err != nil {
		return CollectionBibBinding{}, fmt.Errorf("device: resolve targetPath: %w", err)
	}
	row := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT id, library_id, collection_id, target_path, include_private,
		        last_sha256, last_exported_at, paused, pause_reason, created_at, updated_at
		 FROM collection_bib_exports
		 WHERE target_path = ?`,
		canonPath,
	)
	b, err := scanCollectionBib(row)
	if errors.Is(err, sql.ErrNoRows) {
		return CollectionBibBinding{}, ErrNotFound
	}
	if err != nil {
		return CollectionBibBinding{}, fmt.Errorf("device: get collection bib binding by targetPath: %w", err)
	}
	return b, nil
}

// ListCollectionBibs lists all auto-.bib bindings for libraryID (or all libraries if empty).
func (s *Store) ListCollectionBibs(ctx context.Context, libraryID string) ([]CollectionBibBinding, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	q := `SELECT id, library_id, collection_id, target_path, include_private,
	             last_sha256, last_exported_at, paused, pause_reason, created_at, updated_at
	      FROM collection_bib_exports`
	var args []any
	if libID := strings.TrimSpace(libraryID); libID != "" {
		q += ` WHERE library_id = ?`
		args = append(args, libID)
	}
	q += ` ORDER BY created_at ASC, id ASC`

	rows, err := s.db.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("device: list collection bib bindings: %w", err)
	}
	defer rows.Close()

	var out []CollectionBibBinding
	for rows.Next() {
		b, err := scanCollectionBib(rows)
		if err != nil {
			return nil, fmt.Errorf("device: scan collection bib binding: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate collection bib bindings: %w", err)
	}
	return out, nil
}

// UpdateCollectionBibState updates the exported SHA-256 hash, timestamp, and
// paused status for an existing binding.
func (s *Store) UpdateCollectionBibState(ctx context.Context, libraryID, collectionID, lastSHA256 string, exportedAt int64, paused bool, pauseReason string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	libID := strings.TrimSpace(libraryID)
	colID := strings.TrimSpace(collectionID)
	if libID == "" || colID == "" {
		return fmt.Errorf("%w: libraryID and collectionID are required", ErrInvalidArgument)
	}
	pausedInt := 0
	if paused {
		pausedInt = 1
	}
	var expVal any
	if exportedAt > 0 {
		expVal = exportedAt
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE collection_bib_exports
			 SET last_sha256 = ?, last_exported_at = COALESCE(?, last_exported_at),
			     paused = ?, pause_reason = ?, updated_at = ?
			 WHERE library_id = ? AND collection_id = ?`,
			strings.TrimSpace(lastSHA256), expVal, pausedInt, strings.TrimSpace(pauseReason), now, libID, colID,
		)
		if err != nil {
			return fmt.Errorf("device: update collection bib state: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// DeleteCollectionBib removes the auto-.bib binding for (libraryID, collectionID).
// It does not delete the .bib file on disk.
func (s *Store) DeleteCollectionBib(ctx context.Context, libraryID, collectionID string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	libID := strings.TrimSpace(libraryID)
	colID := strings.TrimSpace(collectionID)
	if libID == "" || colID == "" {
		return fmt.Errorf("%w: libraryID and collectionID are required", ErrInvalidArgument)
	}
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`DELETE FROM collection_bib_exports WHERE library_id = ? AND collection_id = ?`,
			libID, colID,
		)
		if err != nil {
			return fmt.Errorf("device: delete collection bib binding: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func scanCollectionBib(s rowScanner) (CollectionBibBinding, error) {
	var b CollectionBibBinding
	var incPriv, paused int
	var exportedAt sql.NullInt64
	if err := s.Scan(
		&b.ID, &b.LibraryID, &b.CollectionID, &b.TargetPath, &incPriv,
		&b.LastSHA256, &exportedAt, &paused, &b.PauseReason, &b.CreatedAt, &b.UpdatedAt,
	); err != nil {
		return CollectionBibBinding{}, err
	}
	b.IncludePrivate = incPriv != 0
	b.Paused = paused != 0
	if exportedAt.Valid {
		v := exportedAt.Int64
		b.LastExportedAt = &v
	}
	return b, nil
}

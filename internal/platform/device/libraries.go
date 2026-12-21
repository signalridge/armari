package device

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/platform/store"
)

// NetworkMode configures per-library outbound and remote publishing policy (M-C-04, M-R-13).
type NetworkMode string

const (
	// NetworkOffline disallows all external outbound requests and remote serving.
	NetworkOffline NetworkMode = "offline"
	// NetworkNoUpstream disallows third-party outbound requests while allowing owner remote read.
	NetworkNoUpstream NetworkMode = "no_upstream"
	// NetworkIdentifiersOnly allows sending paper identifiers (DOI, arXiv ID) and OA PDF fetch.
	NetworkIdentifiersOnly NetworkMode = "identifiers_only"
	// NetworkIdentifiersAndTitle allows identifiers and guessed title queries.
	NetworkIdentifiersAndTitle NetworkMode = "identifiers_and_title"
)

// Valid reports whether m is a recognized NetworkMode.
func (m NetworkMode) Valid() bool {
	switch m {
	case NetworkOffline, NetworkNoUpstream, NetworkIdentifiersOnly, NetworkIdentifiersAndTitle:
		return true
	default:
		return false
	}
}

// LibraryBinding associates a named library on this device with its database
// path, attachment directory, UUID, and local network mode (M-C-08, M-C-13).
type LibraryBinding struct {
	ID            string      `json:"id"`
	Name          string      `json:"name"`
	LibraryUUID   string      `json:"libraryUuid,omitempty"`
	DBPath        string      `json:"dbPath"`
	AttachmentDir string      `json:"attachmentDir"`
	NetworkMode   NetworkMode `json:"networkMode"`
	CreatedAt     int64       `json:"createdAt"`
	UpdatedAt     int64       `json:"updatedAt"`
}

// RegisterLibraryInput describes a new library binding on this device.
type RegisterLibraryInput struct {
	Name          string
	LibraryUUID   string
	DBPath        string
	AttachmentDir string
	NetworkMode   NetworkMode // defaults to NetworkOffline
}

// RegisterLibrary creates a new library binding in device.db, validating that
// name, dbPath (by resolved path and file identity), and attachmentDir (by
// resolved directory identity) do not conflict with existing bindings.
func (s *Store) RegisterLibrary(ctx context.Context, in RegisterLibraryInput) (LibraryBinding, error) {
	if err := s.requireWritable(); err != nil {
		return LibraryBinding{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return LibraryBinding{}, fmt.Errorf("%w: library name is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(in.DBPath) == "" {
		return LibraryBinding{}, fmt.Errorf("%w: library db_path is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(in.AttachmentDir) == "" {
		return LibraryBinding{}, fmt.Errorf("%w: attachment_dir is required", ErrInvalidArgument)
	}
	canonDB, err := resolveCanonicalPath(in.DBPath)
	if err != nil {
		return LibraryBinding{}, fmt.Errorf("device: resolve db_path: %w", err)
	}
	canonAtt, err := resolveCanonicalPath(in.AttachmentDir)
	if err != nil {
		return LibraryBinding{}, fmt.Errorf("device: resolve attachment_dir: %w", err)
	}
	mode := in.NetworkMode
	if mode == "" {
		mode = NetworkOffline
	}
	if !mode.Valid() {
		return LibraryBinding{}, fmt.Errorf("%w: invalid network_mode %q", ErrInvalidArgument, mode)
	}

	id, err := newID()
	if err != nil {
		return LibraryBinding{}, err
	}
	now := s.nowMs()
	libUUID := strings.TrimSpace(in.LibraryUUID)

	var out LibraryBinding
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := listLibrariesTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, cur := range existing {
			if cur.Name == name || cur.ID == name || (cur.LibraryUUID != "" && cur.LibraryUUID == name) {
				return fmt.Errorf("%w: library name %q", ErrAlreadyExists, name)
			}
			sameDB, dbErr := sameFileIdentity(cur.DBPath, canonDB)
			if dbErr != nil {
				return dbErr
			}
			if sameDB {
				return fmt.Errorf("%w: library db_path %q already bound as %q", ErrAlreadyExists, canonDB, cur.Name)
			}
			sameAtt, attErr := sameDirIdentity(cur.AttachmentDir, canonAtt)
			if attErr != nil {
				return attErr
			}
			if sameAtt {
				return fmt.Errorf("%w: attachment_dir %q already bound as %q", ErrAlreadyExists, canonAtt, cur.Name)
			}
		}

		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO library_bindings(id, name, library_uuid, db_path, attachment_dir, network_mode, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, name, libUUID, canonDB, canonAtt, string(mode), now, now,
		); err != nil {
			if isSQLiteConstraint(err) {
				return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
			}
			return fmt.Errorf("device: insert library binding: %w", err)
		}
		if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
			return err
		}
		out = LibraryBinding{
			ID:            id,
			Name:          name,
			LibraryUUID:   libUUID,
			DBPath:        canonDB,
			AttachmentDir: canonAtt,
			NetworkMode:   mode,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		return nil
	})
	if err != nil {
		return LibraryBinding{}, err
	}
	return out, nil
}

// GetLibrary returns a library binding by its ID (checked first) or unique name.
func (s *Store) GetLibrary(ctx context.Context, idOrName string) (LibraryBinding, error) {
	if err := s.requireReadable(); err != nil {
		return LibraryBinding{}, err
	}
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return LibraryBinding{}, fmt.Errorf("%w: empty library selector", ErrInvalidArgument)
	}
	row := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT id, name, library_uuid, db_path, attachment_dir, network_mode, created_at, updated_at
		 FROM library_bindings
		 WHERE id = ? OR name = ?
		 ORDER BY CASE WHEN id = ? THEN 0 ELSE 1 END
		 LIMIT 1`,
		key, key, key,
	)
	b, err := scanLibraryBinding(row)
	if errors.Is(err, sql.ErrNoRows) {
		return LibraryBinding{}, ErrNotFound
	}
	if err != nil {
		return LibraryBinding{}, fmt.Errorf("device: get library %q: %w", key, err)
	}
	return b, nil
}

// ListLibraries returns all library bindings ordered by creation time and name.
func (s *Store) ListLibraries(ctx context.Context) ([]LibraryBinding, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	return listLibrariesQuery(ctx, s.db.Reader())
}

// UpdateLibraryAttachmentDir updates the attachment directory for library id
// (used by `library relocate`, M-C-14), rejecting collisions with another
// library's attachment directory.
func (s *Store) UpdateLibraryAttachmentDir(ctx context.Context, id, attachmentDir string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" || strings.TrimSpace(attachmentDir) == "" {
		return fmt.Errorf("%w: id and attachment_dir are required", ErrInvalidArgument)
	}
	canonAtt, err := resolveCanonicalPath(attachmentDir)
	if err != nil {
		return fmt.Errorf("device: resolve attachment_dir: %w", err)
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := listLibrariesTx(ctx, tx)
		if err != nil {
			return err
		}
		found := false
		for _, cur := range existing {
			if cur.ID == id {
				found = true
				continue
			}
			sameAtt, attErr := sameDirIdentity(cur.AttachmentDir, canonAtt)
			if attErr != nil {
				return attErr
			}
			if sameAtt {
				return fmt.Errorf("%w: attachment_dir %q already bound as %q", ErrAlreadyExists, canonAtt, cur.Name)
			}
		}
		if !found {
			return ErrNotFound
		}

		if _, err := tx.ExecContext(
			ctx,
			`UPDATE library_bindings SET attachment_dir = ?, updated_at = ? WHERE id = ?`,
			canonAtt, now, id,
		); err != nil {
			return fmt.Errorf("device: update library attachment_dir: %w", err)
		}
		return nil
	})
}

// AdoptLibraryUUID records libraryUUID for the binding id only while the
// binding has none (a binding registered without a UUID). A binding that
// already has a UUID is never changed: it reports false and the caller decides
// whether the database still matches it (spec §20.3).
func (s *Store) AdoptLibraryUUID(ctx context.Context, id, libraryUUID string) (bool, error) {
	if err := s.requireWritable(); err != nil {
		return false, err
	}
	id = strings.TrimSpace(id)
	libraryUUID = strings.TrimSpace(libraryUUID)
	if id == "" || libraryUUID == "" {
		return false, fmt.Errorf("%w: library id and uuid are required", ErrInvalidArgument)
	}
	adopted := false
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE library_bindings SET library_uuid = ?, updated_at = ? WHERE id = ? AND library_uuid = ''`,
			libraryUUID, s.nowMs(), id)
		if err != nil {
			return fmt.Errorf("device: adopt library uuid: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: adopt library uuid: %w", err)
		}
		adopted = n > 0
		if adopted {
			if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
	return adopted, err
}

// UpdateLibraryNetworkMode updates the device-local network mode for library id
// and bumps policy_revision.
func (s *Store) UpdateLibraryNetworkMode(ctx context.Context, id string, mode NetworkMode) error {
	_, err := s.UpdateLibraryNetworkModeChecked(ctx, id, mode, nil)
	return err
}

// UpdateLibraryNetworkModeChecked atomically verifies expectedPolicyRevision (when non-nil),
// updates the device-local network mode for library id, and bumps policy_revision.
func (s *Store) UpdateLibraryNetworkModeChecked(ctx context.Context, id string, mode NetworkMode, expectedPolicyRevision *int64) (int64, error) {
	if err := s.requireWritable(); err != nil {
		return 0, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return 0, fmt.Errorf("%w: library id is required", ErrInvalidArgument)
	}
	if !mode.Valid() {
		return 0, fmt.Errorf("%w: invalid network_mode %q", ErrInvalidArgument, mode)
	}
	now := s.nowMs()
	var nextRev int64
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if expectedPolicyRevision != nil {
			var curRev int64
			var raw string
			err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyPolicyRevision).Scan(&raw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("device: read policy_revision: %w", err)
			}
			if raw != "" {
				parsed, perr := strconv.ParseInt(raw, 10, 64)
				if perr != nil {
					return fmt.Errorf("device: parse policy_revision: %w", perr)
				}
				curRev = parsed
			}
			if curRev != *expectedPolicyRevision {
				return fmt.Errorf("%w: expected %d, actual %d", ErrRevisionConflict, *expectedPolicyRevision, curRev)
			}
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE library_bindings SET network_mode = ?, updated_at = ? WHERE id = ?`,
			string(mode), now, id,
		)
		if err != nil {
			return fmt.Errorf("device: update network_mode: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if n == 0 {
			return ErrNotFound
		}
		bumped, err := bumpPolicyRevisionTx(ctx, tx)
		nextRev = bumped
		return err
	})
	return nextRev, err
}

// RenameLibrary changes the unique name of library id and bumps policy_revision.
// Renaming to the library's current name is a no-op and returns the existing binding.
func (s *Store) RenameLibrary(ctx context.Context, id, newName string) (LibraryBinding, error) {
	if err := s.requireWritable(); err != nil {
		return LibraryBinding{}, err
	}
	id = strings.TrimSpace(id)
	newName = strings.TrimSpace(newName)
	if id == "" || newName == "" {
		return LibraryBinding{}, fmt.Errorf("%w: library id and name are required", ErrInvalidArgument)
	}
	now := s.nowMs()
	var out LibraryBinding
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := listLibrariesTx(ctx, tx)
		if err != nil {
			return err
		}
		var target *LibraryBinding
		for i := range existing {
			cur := existing[i]
			if cur.ID == id {
				copyCur := cur
				target = &copyCur
				continue
			}
			if cur.Name == newName || cur.ID == newName || (cur.LibraryUUID != "" && cur.LibraryUUID == newName) {
				return fmt.Errorf("%w: library name %q conflicts with existing library", ErrAlreadyExists, newName)
			}
		}
		if target == nil {
			return ErrNotFound
		}
		if target.Name == newName {
			out = *target
			return nil
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE library_bindings SET name = ?, updated_at = ? WHERE id = ?`,
			newName, now, id,
		); err != nil {
			if isSQLiteConstraint(err) {
				return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
			}
			return fmt.Errorf("device: rename library binding: %w", err)
		}
		if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
			return err
		}
		target.Name = newName
		target.UpdatedAt = now
		out = *target
		return nil
	})
	if err != nil {
		return LibraryBinding{}, err
	}
	return out, nil
}

// DeleteLibrary removes a library binding and cascades its approvals and tokens.
func (s *Store) DeleteLibrary(ctx context.Context, id string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: library id is required", ErrInvalidArgument)
	}
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM library_bindings WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("device: delete library binding: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if n == 0 {
			return ErrNotFound
		}
		_, err = bumpPolicyRevisionTx(ctx, tx)
		return err
	})
}

// resolveCanonicalPath returns an absolute path with any existing symlink
// prefixes resolved via filepath.EvalSymlinks.
// ResolveCanonicalPath returns a cleaned, symlink-resolved absolute path for raw,
// resolving parent directories even when the final leaf file does not exist yet.
func ResolveCanonicalPath(raw string) (string, error) {
	return resolveCanonicalPath(raw)
}

func resolveCanonicalPath(raw string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return clean, nil
}

func sameFileIdentity(a, b string) (bool, error) {
	canonA, err := resolveCanonicalPath(a)
	if err != nil {
		return false, fmt.Errorf("device: resolve path %q: %w", a, err)
	}
	canonB, err := resolveCanonicalPath(b)
	if err != nil {
		return false, fmt.Errorf("device: resolve path %q: %w", b, err)
	}
	if canonA == canonB {
		return true, nil
	}

	fiA, errA := os.Stat(canonA)
	if errA != nil && !errors.Is(errA, os.ErrNotExist) {
		return false, fmt.Errorf("device: stat %q: %w", canonA, errA)
	}
	fiB, errB := os.Stat(canonB)
	if errB != nil && !errors.Is(errB, os.ErrNotExist) {
		return false, fmt.Errorf("device: stat %q: %w", canonB, errB)
	}
	if errA == nil && errB == nil {
		return os.SameFile(fiA, fiB), nil
	}
	if (errA == nil) != (errB == nil) {
		return false, nil
	}

	sameDir, known, err := store.SameDirectoryStatus(filepath.Dir(canonA), filepath.Dir(canonB))
	if err != nil {
		return false, err
	}
	if !known {
		return false, store.ErrDirectoryIdentityUnknown
	}
	if !sameDir {
		return false, nil
	}
	baseA := filepath.Base(canonA)
	baseB := filepath.Base(canonB)
	if baseA == baseB {
		return true, nil
	}
	if strings.EqualFold(baseA, baseB) {
		// Check case sensitivity of parent dir using SameDirectoryStatus on hypothetical subpaths.
		sameCase, caseKnown, caseErr := store.SameDirectoryStatus(canonA, canonB)
		if caseErr != nil {
			return false, caseErr
		}
		if !caseKnown {
			return false, store.ErrDirectoryIdentityUnknown
		}
		return sameCase, nil
	}
	return false, nil
}

func sameDirIdentity(a, b string) (bool, error) {
	canonA, err := resolveCanonicalPath(a)
	if err != nil {
		return false, fmt.Errorf("device: resolve directory %q: %w", a, err)
	}
	canonB, err := resolveCanonicalPath(b)
	if err != nil {
		return false, fmt.Errorf("device: resolve directory %q: %w", b, err)
	}
	if canonA == canonB {
		return true, nil
	}
	return store.SameDirectory(canonA, canonB)
}

type rowScanner interface {
	Scan(dest ...any) error
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listLibrariesTx(ctx context.Context, tx *sql.Tx) ([]LibraryBinding, error) {
	return listLibrariesQuery(ctx, tx)
}

func listLibrariesQuery(ctx context.Context, q rowQuerier) ([]LibraryBinding, error) {
	rows, err := q.QueryContext(
		ctx,
		`SELECT id, name, library_uuid, db_path, attachment_dir, network_mode, created_at, updated_at
		 FROM library_bindings
		 ORDER BY created_at ASC, name ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("device: list libraries: %w", err)
	}
	defer rows.Close()

	var out []LibraryBinding
	for rows.Next() {
		b, err := scanLibraryBinding(rows)
		if err != nil {
			return nil, fmt.Errorf("device: scan library binding: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate library bindings: %w", err)
	}
	return out, nil
}

func scanLibraryBinding(s rowScanner) (LibraryBinding, error) {
	var b LibraryBinding
	var mode string
	if err := s.Scan(
		&b.ID,
		&b.Name,
		&b.LibraryUUID,
		&b.DBPath,
		&b.AttachmentDir,
		&mode,
		&b.CreatedAt,
		&b.UpdatedAt,
	); err != nil {
		return LibraryBinding{}, err
	}
	b.NetworkMode = NetworkMode(mode)
	return b, nil
}

func isSQLiteConstraint(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "FOREIGN KEY constraint failed") ||
		strings.Contains(msg, "CHECK constraint failed")
}

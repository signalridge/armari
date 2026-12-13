package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

const metaKeyLibraryUUID = "library_uuid"

// ErrLibraryMismatch is returned by CheckLibraryUUID when the library database
// carries a different library UUID than the device.db binding that points at
// it (spec §20.3, M-C-13). The usual cause is a database file swapped or
// copied over a bound library's path.
var ErrLibraryMismatch = errors.New("store: library database does not match its device binding")

// newLibraryUUID returns the UUIDv7 recorded in meta.library_uuid when a
// library database is first created.
func newLibraryUUID() (string, error) {
	u, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("generate library uuid: %w", err)
	}
	return u.String(), nil
}

// LibraryUUID returns the library UUID stored in the database's meta table. A
// database without one predates the check; it reports ErrSchemaMismatch so the
// usual "delete the data directory and rebuild" path applies (pre-1.0 policy).
func (db *DB) LibraryUUID(ctx context.Context) (string, error) {
	var raw string
	err := db.Reader().QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaKeyLibraryUUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: database in %s has no %s; manually delete the data directory or choose another data directory to rebuild", ErrSchemaMismatch, db.DataDir(), metaKeyLibraryUUID)
	}
	if err != nil {
		return "", fmt.Errorf("read meta.%s: %w", metaKeyLibraryUUID, err)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: database in %s has an empty %s", ErrSchemaMismatch, db.DataDir(), metaKeyLibraryUUID)
	}
	return raw, nil
}

// CheckLibraryUUID verifies that the database's library UUID equals want, the
// UUID device.db recorded for the binding. It only reads. An empty want is a
// mismatch: a binding without a UUID cannot vouch for the database.
func (db *DB) CheckLibraryUUID(ctx context.Context, want string) error {
	got, err := db.LibraryUUID(ctx)
	if err != nil {
		return err
	}
	want = strings.TrimSpace(want)
	if want == "" || want != got {
		return fmt.Errorf("%w: database %s has library uuid %s but the device binding has %q", ErrLibraryMismatch, db.DBPath(), got, want)
	}
	return nil
}

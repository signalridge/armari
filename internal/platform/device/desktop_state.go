package device

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const metaKeyDesktopLastLibrary = "desktop_last_library"

// DesktopLastLibraryID returns the binding ID of the library the desktop UI
// last showed on this device, or "" when none was recorded. Only the desktop
// shell reads it; CLI and MCP never follow it (M-I-35).
func (s *Store) DesktopLastLibraryID(ctx context.Context) (string, error) {
	if err := s.requireReadable(); err != nil {
		return "", err
	}
	var raw string
	err := s.db.Reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyDesktopLastLibrary).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("device: read desktop last library: %w", err)
	}
	return strings.TrimSpace(raw), nil
}

// SetDesktopLastLibraryID records the library the desktop UI is showing so the
// next launch can reopen it.
func (s *Store) SetDesktopLastLibraryID(ctx context.Context, libraryID string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	libraryID = strings.TrimSpace(libraryID)
	if libraryID == "" {
		return fmt.Errorf("%w: empty library id", ErrInvalidArgument)
	}
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			metaKeyDesktopLastLibrary, libraryID,
		); err != nil {
			return fmt.Errorf("device: save desktop last library: %w", err)
		}
		return nil
	})
}

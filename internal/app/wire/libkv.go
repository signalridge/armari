package wire

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	// Library-scoped data keys stored in the library SQLite settings table (M-C-04, M-C-05).
	libKeyLinkMode         = "attachment_link_mode"
	libKeyFilenameTemplate = "filename_template"
	libKeyCitekeyTemplate  = "citekey_template"

	// DefaultFilenameTemplate is the default template for managed attachment filenames (spec.md §5.4).
	DefaultFilenameTemplate = "{author}{year}-{title}"

	// DefaultCitekeyTemplate is the default template for citation keys (spec.md §6.4).
	DefaultCitekeyTemplate = "{author}{year}{title}"
)

type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func dbSettingGet[T any](ctx context.Context, q sqlQuerier, key string) (T, bool, error) {
	var zero T
	if q == nil || strings.TrimSpace(key) == "" {
		return zero, false, nil
	}
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, fmt.Errorf("wire: query library setting %q: %w", key, err)
	}
	var val T
	if err := json.Unmarshal([]byte(raw), &val); err != nil {
		return zero, false, fmt.Errorf("wire: decode library setting %q: %w", key, err)
	}
	return val, true, nil
}

func dbSettingSet[T any](ctx context.Context, e sqlExecer, key string, val T) error {
	if e == nil {
		return errors.New("wire: nil sql execer")
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("wire: empty library setting key")
	}
	data, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("wire: encode library setting %q: %w", key, err)
	}
	if _, err := e.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, string(data),
	); err != nil {
		return fmt.Errorf("wire: write library setting %q: %w", key, err)
	}
	return nil
}

func dbSettingDelete(ctx context.Context, e sqlExecer, key string) error {
	if e == nil {
		return errors.New("wire: nil sql execer")
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("wire: empty library setting key")
	}
	if _, err := e.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key); err != nil {
		return fmt.Errorf("wire: delete library setting %q: %w", key, err)
	}
	return nil
}

func bumpMetaGenTx(ctx context.Context, e sqlExecer, key string) error {
	return pipeline.BumpMetaGenTx(ctx, e, key)
}

// LibraryLinkMode returns the library's default attachment link mode ("managed" when unset).
func LibraryLinkMode(ctx context.Context, db *store.DB) (string, error) {
	if db == nil {
		return model.LinkManaged, nil
	}
	v, ok, err := dbSettingGet[string](ctx, db.Reader(), libKeyLinkMode)
	if err != nil {
		return "", err
	}
	if !ok || strings.TrimSpace(v) == "" {
		return model.LinkManaged, nil
	}
	if v != model.LinkManaged && v != model.LinkLinked {
		return "", fmt.Errorf("wire: invalid attachment_link_mode %q", v)
	}
	return v, nil
}

// SetLibraryLinkMode persists the library's default attachment link mode.
func SetLibraryLinkMode(ctx context.Context, db *store.DB, mode string) error {
	if db == nil {
		return errors.New("wire: nil store")
	}
	if mode != model.LinkManaged && mode != model.LinkLinked {
		return fmt.Errorf("wire: invalid attachment_link_mode %q", mode)
	}
	return dbSettingSet(ctx, db.Writer(), libKeyLinkMode, mode)
}

// LibraryFilenameTemplate returns the library's managed attachment filename template.
func LibraryFilenameTemplate(ctx context.Context, db *store.DB) (string, error) {
	if db == nil {
		return DefaultFilenameTemplate, nil
	}
	v, ok, err := dbSettingGet[string](ctx, db.Reader(), libKeyFilenameTemplate)
	if err != nil {
		return "", err
	}
	if !ok || strings.TrimSpace(v) == "" {
		return DefaultFilenameTemplate, nil
	}
	return v, nil
}

// LibraryCitekeyTemplate returns the library's citation key template.
func LibraryCitekeyTemplate(ctx context.Context, db *store.DB) (string, error) {
	if db == nil {
		return DefaultCitekeyTemplate, nil
	}
	v, ok, err := dbSettingGet[string](ctx, db.Reader(), libKeyCitekeyTemplate)
	if err != nil {
		return "", err
	}
	if !ok || strings.TrimSpace(v) == "" {
		return DefaultCitekeyTemplate, nil
	}
	return v, nil
}

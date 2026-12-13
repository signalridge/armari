package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// sqlExecer is the write surface shared by *sql.DB and *sql.Tx.
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// BumpMetaGenTx increments the integer generation counter stored under key in
// the meta table; derived-data caches compare it to detect rebuilds.
func BumpMetaGenTx(ctx context.Context, e sqlExecer, key string) error {
	if e == nil {
		return errors.New("pipeline: nil sql execer")
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("pipeline: empty meta generation key")
	}
	if _, err := e.ExecContext(ctx, `
		INSERT INTO meta(key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(meta.value AS INTEGER) + 1 AS TEXT)
	`, key); err != nil {
		return fmt.Errorf("pipeline: bump meta.%s: %w", key, err)
	}
	return nil
}

package store

import (
	"context"
	"path/filepath"
	"testing"
)

// Issue 2 (store side): Backup and Restore must strip scheduler.state.* keys so
// restored databases do not carry future next_due_ms watermarks from the source DB.
func TestIssue2BackupAndRestoreClearSchedulerState(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := filepath.Join(t.TempDir(), "src-lib")

	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES ('scheduler.state.check_restore_rebuild', '{"last_run_ms":9999999999999,"next_due_ms":9999999999999}')`,
	); err != nil {
		t.Fatalf("insert scheduler state: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES ('custom_setting', '"keep-me"')`,
	); err != nil {
		t.Fatalf("insert custom setting: %v", err)
	}

	bakDir := filepath.Join(t.TempDir(), "bak")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	_ = db.Close()

	restoredData := filepath.Join(t.TempDir(), "restored-data")
	restoredLib := filepath.Join(t.TempDir(), "restored-lib")
	if err := Restore(ctx, bakDir, restoredData, RestoreOptions{LibraryDir: restoredLib}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	rdb, err := Open(ctx, restoredData, Options{})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	defer rdb.Close()

	var schedCount int
	if err := rdb.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM settings WHERE key LIKE 'scheduler.state.%'`,
	).Scan(&schedCount); err != nil {
		t.Fatalf("count scheduler state: %v", err)
	}
	if schedCount != 0 {
		t.Fatalf("expected 0 scheduler.state.* keys after restore, got %d", schedCount)
	}

	var kept string
	if err := rdb.Reader().QueryRowContext(ctx,
		`SELECT value FROM settings WHERE key = 'custom_setting'`,
	).Scan(&kept); err != nil {
		t.Fatalf("read custom_setting: %v", err)
	}
	if kept != `"keep-me"` {
		t.Fatalf("custom_setting = %q, want %q", kept, `"keep-me"`)
	}
}

package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestLibraryUUIDCreatedOnceAndStableAcrossOpens(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	db, err := Open(ctx, dir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	first, err := db.LibraryUUID(ctx)
	if err != nil || first == "" {
		t.Fatalf("LibraryUUID = %q, %v", first, err)
	}
	if err := db.CheckLibraryUUID(ctx, first); err != nil {
		t.Fatalf("CheckLibraryUUID(own uuid): %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db, err = Open(ctx, dir, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	second, err := db.LibraryUUID(ctx)
	if err != nil || second != first {
		t.Fatalf("uuid after reopen = %q, %v; want %q", second, err, first)
	}
}

func TestCheckLibraryUUIDRefusesOtherAndEmptyBinding(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	other, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open other: %v", err)
	}
	defer other.Close()
	otherUUID, _ := other.LibraryUUID(ctx)

	for _, want := range []string{otherUUID, "", "  "} {
		if err := db.CheckLibraryUUID(ctx, want); !errors.Is(err, ErrLibraryMismatch) {
			t.Errorf("CheckLibraryUUID(%q) = %v, want ErrLibraryMismatch", want, err)
		}
	}
}

func TestLibraryUUIDMissingIsSchemaMismatch(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Writer().ExecContext(ctx, "DELETE FROM meta WHERE key = ?", metaKeyLibraryUUID); err != nil {
		t.Fatalf("delete library_uuid: %v", err)
	}
	if _, err := db.LibraryUUID(ctx); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("LibraryUUID without row = %v, want ErrSchemaMismatch", err)
	}
}

// A restored copy keeps the UUID of the library it was backed up from.
func TestRestoreKeepsLibraryUUID(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backup")
	newDataDir := filepath.Join(t.TempDir(), "restored-data")

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	want, _ := db.LibraryUUID(ctx)
	if _, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	_ = db.Close()

	if err := Restore(ctx, backupDir, newDataDir, RestoreOptions{LibraryDir: filepath.Join(t.TempDir(), "lib")}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := Open(ctx, newDataDir, Options{})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	defer restored.Close()
	got, err := restored.LibraryUUID(ctx)
	if err != nil || got != want {
		t.Fatalf("restored uuid = %q, %v; want %q", got, err, want)
	}
}

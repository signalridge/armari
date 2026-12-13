package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestB1RestoreUpdatesSettingsLibraryDir(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := filepath.Join(t.TempDir(), "src-lib")
	if err := os.MkdirAll(srcLib, 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	rawSrcLib, _ := json.Marshal(srcLib)
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('library_dir', ?)`, string(rawSrcLib)); err != nil {
		t.Fatalf("insert settings.library_dir: %v", err)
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

	var rawGot string
	if err := rdb.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'library_dir'`).Scan(&rawGot); err != nil {
		t.Fatalf("query library_dir: %v", err)
	}
	var gotLib string
	if err := json.Unmarshal([]byte(rawGot), &gotLib); err != nil {
		t.Fatalf("unmarshal library_dir %q: %v", rawGot, err)
	}
	if gotLib != restoredLib {
		t.Fatalf("restored settings.library_dir = %q, want %q", gotLib, restoredLib)
	}
}

func TestI12BackupAndPurgeLockBarrierAcrossDBHandles(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := filepath.Join(t.TempDir(), "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	dbDesktop, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open desktop: %v", err)
	}
	defer dbDesktop.Close()

	pID := "0193a7c2-0000-7000-8000-000000000101"
	aID := "0193a7c2-0000-7000-8000-000000000102"
	relPath := "papers/01/" + pID + "/paper.pdf"
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("%PDF-1.4\n% test\n")
	if err := os.WriteFile(absPath, content, 0o644); err != nil {
		t.Fatal(err)
	}
	sha, sz, err := fileSHA256AndSize(absPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbDesktop.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, added_at, updated_at, deleted_at)
			VALUES (?, 1, 'ok', 'article', 'Locked Paper', 1000, 1000, 1000)
		`, pID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, aID, pID, relPath, sha, sz)
		return err
	}); err != nil {
		t.Fatalf("seed paper: %v", err)
	}

	// Open a separate read-only handle (simulating `armari backup` CLI).
	dbCLI, err := OpenExisting(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting cli: %v", err)
	}
	defer dbCLI.Close()

	// Barrier inside Backup between snapshot and attachment copy.
	enteredCopy := make(chan struct{})
	releaseCopy := make(chan struct{})
	prevHook := backupStageHook
	backupStageHook = func(stage string) error {
		if stage == "after_snapshot" {
			close(enteredCopy)
			<-releaseCopy
		}
		return nil
	}
	defer func() { backupStageHook = prevHook }()

	bakDir := filepath.Join(t.TempDir(), "bak-cli")
	bakDone := make(chan error, 1)
	go func() {
		m, err := dbCLI.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: libDir})
		if err == nil && !m.Verification.OK {
			err = errors.New("backup verification failed")
		}
		bakDone <- err
	}()

	<-enteredCopy
	// While CLI backup is between snapshot and copy, desktop trash purge MUST be blocked.
	if lk, err := dbDesktop.AcquireTrashPurgeLock(); err == nil {
		_ = lk.Close()
		close(releaseCopy)
		t.Fatal("expected AcquireTrashPurgeLock to fail with ErrLockBusy while CLI backup is active")
	} else if !errors.Is(err, ErrLockBusy) {
		close(releaseCopy)
		t.Fatalf("expected ErrLockBusy, got %v", err)
	}

	close(releaseCopy)
	if err := <-bakDone; err != nil {
		t.Fatalf("CLI Backup failed: %v", err)
	}

	// Once backup finishes, AcquireTrashPurgeLock succeeds, and blocks a new Backup until closed.
	purgeLock, err := dbDesktop.AcquireTrashPurgeLock()
	if err != nil {
		t.Fatalf("AcquireTrashPurgeLock after backup: %v", err)
	}
	bakDir2 := filepath.Join(t.TempDir(), "bak-blocked")
	if _, err := dbCLI.Backup(ctx, BackupOptions{DestDir: bakDir2, LibraryDir: libDir}); !errors.Is(err, ErrLockBusy) {
		_ = purgeLock.Close()
		t.Fatalf("expected CLI Backup to fail with ErrLockBusy while purge lock is held, got %v", err)
	}
	if err := purgeLock.Close(); err != nil {
		t.Fatalf("close purgeLock: %v", err)
	}
}

func TestBackupLockConcurrentAcquireReleaseIsBackupActive(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				lease, err := db.AcquireBackupLock()
				if err != nil {
					errCh <- err
					return
				}
				if !db.IsBackupActive() {
					_ = lease.Close()
					errCh <- errors.New("IsBackupActive returned false while holding backup lease")
					return
				}
				if err := lease.Close(); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent backup lock failure: %v", err)
	}
	if db.IsBackupActive() {
		t.Fatal("IsBackupActive returned true after all leases closed")
	}
}

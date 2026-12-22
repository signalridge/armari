package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestConcurrentBackupAndRestore(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backup")
	newDataDir := filepath.Join(t.TempDir(), "restored-data")
	newLibDir := filepath.Join(t.TempDir(), "restored-lib")

	db, err := Open(ctx, dataDir, Options{AppVersion: "0.1.0-test"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Seed one linked attachment (which will become missing before restore) so we
	// verify linked-handling alongside continuous concurrent managed writes.
	linkedSrc := filepath.Join(t.TempDir(), "external.pdf")
	linkedBytes := []byte("%PDF-1.4\nexternal linked paper\n")
	if err := os.WriteFile(linkedSrc, linkedBytes, 0o644); err != nil {
		t.Fatalf("write linked file: %v", err)
	}
	linkedSum := sha256.Sum256(linkedBytes)
	linkedSHA := hex.EncodeToString(linkedSum[:])

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES ('0193a7c2-0000-7000-9000-0000000000aa', 1, 'Linked Paper', 1000, 1000)
		`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-linked', '0193a7c2-0000-7000-9000-0000000000aa', 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, linkedSrc, linkedSHA, len(linkedBytes))
		return err
	}); err != nil {
		t.Fatalf("seed linked paper: %v", err)
	}

	var seq atomic.Int64
	seq.Store(1)
	stopWrite := make(chan struct{})
	firstBatchReady := make(chan struct{})
	var writerErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopWrite:
				return
			default:
			}
			n := seq.Add(1)
			paperID := fmt.Sprintf("0193a7c2-0000-7000-8000-%012x", n)
			attID := fmt.Sprintf("att-%06d", n)
			shard := paperShard(paperID)
			relPath := fmt.Sprintf("papers/%s/%s/paper-%d.pdf", shard, paperID, n)
			absFile := filepath.Join(libDir, filepath.FromSlash(relPath))
			if err := os.MkdirAll(filepath.Dir(absFile), 0o755); err != nil {
				writerErr = err
				return
			}
			content := []byte(fmt.Sprintf("%%PDF-1.4\npaper-%d\n", n))
			if err := os.WriteFile(absFile, content, 0o644); err != nil {
				writerErr = err
				return
			}
			sum := sha256.Sum256(content)
			sha := hex.EncodeToString(sum[:])

			err := db.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO papers(id, seq, title, added_at, updated_at)
					VALUES (?, ?, ?, 2000, 2000)
				`, paperID, n, fmt.Sprintf("Paper %d", n)); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `
					INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
					VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 2000, 'ok', 2000)
				`, attID, paperID, relPath, sha, len(content))
				return err
			})
			if err != nil {
				writerErr = err
				return
			}
			if n == 15 {
				close(firstBatchReady)
			}
		}
	}()

	<-firstBatchReady

	manifest, err := db.Backup(ctx, BackupOptions{
		DestDir:    backupDir,
		LibraryDir: libDir,
	})
	// Let the writer commit a few more entries after backup snapshot before stopping.
	time.Sleep(25 * time.Millisecond)
	close(stopWrite)
	wg.Wait()

	if writerErr != nil {
		t.Fatalf("background writer failed: %v", writerErr)
	}
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !manifest.Verification.OK {
		t.Fatalf("manifest.Verification not OK: %+v", manifest.Verification)
	}
	if manifest.ArmariVersion != "0.1.0-test" {
		t.Fatalf("ArmariVersion = %q, want 0.1.0-test", manifest.ArmariVersion)
	}
	if manifest.SchemaVersion != db.SchemaVersion() {
		t.Fatalf("SchemaVersion = %d, want %d", manifest.SchemaVersion, db.SchemaVersion())
	}

	// Count rows inside the backup snapshot itself.
	snapDB, err := sql.Open("sqlite", buildDSN(filepath.Join(backupDir, dbFileName), dsnModeReadOnlyRaw))
	if err != nil {
		t.Fatalf("open backup snapshot: %v", err)
	}
	var snapPapers int
	if err := snapDB.QueryRowContext(ctx, "SELECT count(*) FROM papers").Scan(&snapPapers); err != nil {
		snapDB.Close()
		t.Fatalf("count snapshot papers: %v", err)
	}
	snapDB.Close()
	if snapPapers < 15 {
		t.Fatalf("snapshot papers = %d, want >= 15", snapPapers)
	}

	// Remove the external linked file before restoring so Restore marks it missing.
	if err := os.Remove(linkedSrc); err != nil {
		t.Fatalf("remove linked file: %v", err)
	}

	if err := Restore(ctx, backupDir, newDataDir, RestoreOptions{
		LibraryDir: newLibDir,
	}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	restoredDB, err := Open(ctx, newDataDir, Options{})
	if err != nil {
		t.Fatalf("Open restored db: %v", err)
	}
	defer restoredDB.Close()

	var restoredPapers int
	if err := restoredDB.Reader().QueryRowContext(ctx, "SELECT count(*) FROM papers").Scan(&restoredPapers); err != nil {
		t.Fatalf("count restored papers: %v", err)
	}
	if restoredPapers != snapPapers {
		t.Fatalf("restored papers = %d, want %d (snapshot count)", restoredPapers, snapPapers)
	}

	// Verify linked attachment state became 'missing'.
	var linkedState string
	if err := restoredDB.Reader().QueryRowContext(ctx, "SELECT state FROM attachments WHERE id = 'att-linked'").Scan(&linkedState); err != nil {
		t.Fatalf("query linked attachment state: %v", err)
	}
	if linkedState != "missing" {
		t.Fatalf("linked attachment state = %q, want missing", linkedState)
	}

	// Verify every managed attachment exists in newLibDir and matches its SHA-256.
	rows, err := restoredDB.Reader().QueryContext(ctx, "SELECT id, path, sha256 FROM attachments WHERE link_mode = 'managed'")
	if err != nil {
		t.Fatalf("query managed attachments: %v", err)
	}
	defer rows.Close()

	managedCount := 0
	for rows.Next() {
		var id, relPath, wantSHA string
		if err := rows.Scan(&id, &relPath, &wantSHA); err != nil {
			t.Fatalf("scan attachment: %v", err)
		}
		managedCount++
		gotSHA, _, err := fileSHA256AndSize(filepath.Join(newLibDir, filepath.FromSlash(relPath)))
		if err != nil {
			t.Fatalf("hash restored attachment %s (%s): %v", id, relPath, err)
		}
		if !strings.EqualFold(gotSHA, wantSHA) {
			t.Fatalf("attachment %s sha256 = %s, want %s", id, gotSHA, wantSHA)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows error: %v", err)
	}
	if managedCount != snapPapers-1 {
		t.Fatalf("managedCount = %d, want %d", managedCount, snapPapers-1)
	}
}

func TestBackupIncludeLinkedRestoresAsManaged(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "linked-backup")
	restoredDataDir := filepath.Join(t.TempDir(), "linked-restored-data")
	restoredLibDir := filepath.Join(t.TempDir(), "linked-restored-lib")

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	linkedSrc := filepath.Join(t.TempDir(), "linked-include.pdf")
	linkedData := []byte("%PDF-1.4\ninclude linked test\n")
	if err := os.WriteFile(linkedSrc, linkedData, 0o644); err != nil {
		t.Fatalf("write linked file: %v", err)
	}
	sum := sha256.Sum256(linkedData)
	sha := hex.EncodeToString(sum[:])

	paperID := "0193a7c2-0000-7000-8000-0000000000ef"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Linked Included', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-inc', ?, 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, linkedSrc, sha, len(linkedData))
		return err
	}); err != nil {
		t.Fatalf("seed linked attachment: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO meta(key, value) VALUES ('sync_device_id', 'original-device')`); err != nil {
		t.Fatalf("seed device id: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	existing, err := OpenExisting(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	manifest, err := existing.Backup(ctx, BackupOptions{
		DestDir:       backupDir,
		LibraryDir:    libDir,
		IncludeLinked: true,
	})
	if cerr := existing.Close(); cerr != nil {
		t.Fatalf("Close existing: %v", cerr)
	}
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !manifest.Verification.OK {
		t.Fatalf("expected OK verification, got %+v", manifest.Verification)
	}

	// Remove original linked file; since it was included, restore converts it to managed.
	if err := os.Remove(linkedSrc); err != nil {
		t.Fatalf("remove linkedSrc: %v", err)
	}

	if err := Restore(ctx, backupDir, restoredDataDir, RestoreOptions{LibraryDir: restoredLibDir}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	restoredDB, err := Open(ctx, restoredDataDir, Options{})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	defer restoredDB.Close()

	// A restored copy is a new sync device: two libraries sharing one device ID
	// would overwrite each other's state on the remote.
	var deviceIDs int
	if err := restoredDB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM meta WHERE key = 'sync_device_id'`).Scan(&deviceIDs); err != nil || deviceIDs != 0 {
		t.Fatalf("restored library kept the sync device id (n=%d, err=%v)", deviceIDs, err)
	}

	var linkMode, relPath, state string
	if err := restoredDB.Reader().QueryRowContext(ctx, `
		SELECT link_mode, path, state FROM attachments WHERE id = 'att-inc'
	`).Scan(&linkMode, &relPath, &state); err != nil {
		t.Fatalf("query converted attachment: %v", err)
	}
	if linkMode != "managed" || state != "ok" {
		t.Fatalf("got link_mode=%q state=%q, want managed/ok", linkMode, state)
	}
	if !strings.HasPrefix(relPath, "papers/ef/"+paperID+"/") {
		t.Fatalf("unexpected managed path %q", relPath)
	}
	gotSHA, _, err := fileSHA256AndSize(filepath.Join(restoredLibDir, filepath.FromSlash(relPath)))
	if err != nil {
		t.Fatalf("hash restored managed file: %v", err)
	}
	if gotSHA != sha {
		t.Fatalf("sha256 = %s, want %s", gotSHA, sha)
	}
}

func TestBackupVerificationMismatchAndTamperRejection(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Create a valid managed attachment, then corrupt its file on disk before Backup.
	paperID := "0193a7c2-0000-7000-8000-000000000012"
	relPath := "papers/12/" + paperID + "/bad.pdf"
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	orig := []byte("%PDF-1.4\noriginal\n")
	origSum := sha256.Sum256(orig)
	origSHA := hex.EncodeToString(origSum[:])

	if err := os.WriteFile(absPath, []byte("%PDF-1.4\ncorrupted!\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Corrupt Attachment', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-bad', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, relPath, origSHA, len(orig))
		return err
	}); err != nil {
		t.Fatalf("seed corrupt attachment: %v", err)
	}

	badBackupDir := filepath.Join(t.TempDir(), "bad-backup")
	manifest, err := db.Backup(ctx, BackupOptions{
		DestDir:    badBackupDir,
		LibraryDir: libDir,
	})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !manifest.Verification.OK || manifest.Verification.Changed != 1 {
		t.Fatalf("expected a changed file reported without failing, got %+v", manifest.Verification)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].Status != "changed" || !manifest.Files[0].Copied {
		t.Fatalf("expected file status changed, got %+v", manifest.Files)
	}

	// A changed file restores (as state changed), but tampering with the
	// copied bytes afterwards is refused.
	changedBackup := filepath.Join(t.TempDir(), "changed-copy")
	if err := os.CopyFS(changedBackup, os.DirFS(badBackupDir)); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, badBackupDir, filepath.Join(t.TempDir(), "new-data"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "new-lib"),
	}); err != nil {
		t.Fatalf("Restore of a backup with a changed file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(changedBackup, filepath.FromSlash(manifest.Files[0].BackupPath)), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, changedBackup, filepath.Join(t.TempDir(), "new-data-t"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "new-lib-t"),
	}); err == nil {
		t.Fatal("expected Restore to reject tampered copy of a changed file")
	}

	// Now fix the file on disk, make a clean backup, tamper with the backed-up file, and verify Restore catches it.
	if err := os.WriteFile(absPath, orig, 0o644); err != nil {
		t.Fatalf("WriteFile orig: %v", err)
	}
	goodBackupDir := filepath.Join(t.TempDir(), "good-backup")
	goodManifest, err := db.Backup(ctx, BackupOptions{
		DestDir:    goodBackupDir,
		LibraryDir: libDir,
	})
	if err != nil {
		t.Fatalf("Backup good: %v", err)
	}
	if !goodManifest.Verification.OK {
		t.Fatalf("expected OK verification, got %+v", goodManifest.Verification)
	}

	backedUpFile := filepath.Join(goodBackupDir, filepath.FromSlash(goodManifest.Files[0].BackupPath))
	if err := os.WriteFile(backedUpFile, []byte("tampered"), 0o644); err != nil {
		t.Fatalf("tamper backedUpFile: %v", err)
	}
	if err := Restore(ctx, goodBackupDir, filepath.Join(t.TempDir(), "new-data2"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "new-lib2"),
	}); err == nil {
		t.Fatal("expected Restore to detect tampered backup file")
	}
}

func TestOpenExistingAndBackupRequireInitializedStore(t *testing.T) {
	libDir := t.TempDir()

	// Case 1: misspelled / non-existent data directory must fail and must not be created.
	missingDataDir := filepath.Join(t.TempDir(), "typo-data-dir")
	if _, err := OpenExisting(context.Background(), missingDataDir, Options{}); !errors.Is(err, ErrStoreNotFound) {
		t.Fatalf("OpenExisting on non-existent data dir = %v, want ErrStoreNotFound", err)
	}
	if _, err := os.Stat(missingDataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("misspelled data dir was created (stat err = %v)", err)
	}

	// Case 2: existing empty data directory (no armari.db) must fail and leave dir empty.
	emptyDataDir := t.TempDir()
	if _, err := OpenExisting(context.Background(), emptyDataDir, Options{}); !errors.Is(err, ErrStoreNotFound) {
		t.Fatalf("OpenExisting on empty data dir = %v, want ErrStoreNotFound", err)
	}
	entries, err := os.ReadDir(emptyDataDir)
	if err != nil {
		t.Fatalf("ReadDir emptyDataDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("emptyDataDir should remain untouched, got entries: %v", entries)
	}

	// Case 3: existing 0-byte armari.db must fail without initializing schema.
	zeroDBDir := t.TempDir()
	zeroDBPath := filepath.Join(zeroDBDir, dbFileName)
	if err := os.WriteFile(zeroDBPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile zeroDB: %v", err)
	}
	if _, err := OpenExisting(context.Background(), zeroDBDir, Options{}); err == nil {
		t.Fatal("expected OpenExisting on uninitialized 0-byte armari.db to fail, got nil")
	}
	info, err := os.Stat(zeroDBPath)
	if err != nil {
		t.Fatalf("Stat zeroDBPath: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("uninitialized armari.db was modified: size = %d, want 0", info.Size())
	}

	// Case 4: OpenExisting reads and backs up an initialized store without modifying it,
	// and rejects schema mismatch without touching source bytes.
	v1Dir := t.TempDir()
	dbV1, err := Open(context.Background(), v1Dir, Options{})
	if err != nil {
		t.Fatalf("Open v1Dir: %v", err)
	}
	if _, err := dbV1.Writer().ExecContext(context.Background(), `
		INSERT INTO papers(id, seq, title, added_at, updated_at)
		VALUES ('p-v1-only', 1, 'V1 Paper', 1000, 1000)
	`); err != nil {
		dbV1.Close()
		t.Fatalf("insert v1 paper: %v", err)
	}
	expectedFP := dbV1.SchemaFingerprint()
	if err := dbV1.Close(); err != nil {
		t.Fatalf("Close v1Dir: %v", err)
	}

	changedSQL := defaultInitSQL(t) + "\nCREATE TABLE should_not_exist (id INTEGER PRIMARY KEY);\n"
	if _, err := OpenExisting(context.Background(), v1Dir, Options{Migrations: initSQLWithBody(changedSQL)}); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("OpenExisting with mismatched schema: err = %v, want ErrSchemaMismatch", err)
	}

	existingDB, err := OpenExisting(context.Background(), v1Dir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	dest4 := filepath.Join(t.TempDir(), "backup4")
	manifest4, err := existingDB.Backup(context.Background(), BackupOptions{
		DestDir:    dest4,
		LibraryDir: libDir,
	})
	if err != nil {
		existingDB.Close()
		t.Fatalf("Backup via OpenExisting: %v", err)
	}
	if err := existingDB.Close(); err != nil {
		t.Fatalf("Close existingDB: %v", err)
	}
	if manifest4.SchemaFingerprint != expectedFP {
		t.Fatalf("manifest4.SchemaFingerprint = %q, want %q", manifest4.SchemaFingerprint, expectedFP)
	}
	if _, err := os.Stat(filepath.Join(v1Dir, "backups")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source v1Dir should not have backups/ created (stat err = %v)", err)
	}

	// Case 5: OpenExisting + Backup succeeds on an existing store even while another handle holds shared lock.
	liveDir := t.TempDir()
	liveDB, err := Open(context.Background(), liveDir, Options{})
	if err != nil {
		t.Fatalf("Open liveDir: %v", err)
	}
	defer liveDB.Close()
	if _, err := liveDB.Writer().ExecContext(context.Background(), `
		INSERT INTO papers(id, seq, title, added_at, updated_at)
		VALUES ('p-live', 1, 'Live Paper', 1000, 1000)
	`); err != nil {
		t.Fatalf("insert live paper: %v", err)
	}
	dest5 := filepath.Join(t.TempDir(), "backup5")
	backupDB5, err := OpenExisting(context.Background(), liveDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting on live store: %v", err)
	}
	manifest5, err := backupDB5.Backup(context.Background(), BackupOptions{
		DestDir:    dest5,
		LibraryDir: libDir,
	})
	if cerr := backupDB5.Close(); cerr != nil {
		t.Fatalf("Close backupDB5: %v", cerr)
	}
	if err != nil {
		t.Fatalf("Backup on live store: %v", err)
	}
	if !manifest5.Verification.OK {
		t.Fatalf("expected OK verification on live store, got %+v", manifest5.Verification)
	}
	snap5, err := sql.Open("sqlite", buildDSN(filepath.Join(dest5, dbFileName), dsnModeReadOnlyRaw))
	if err != nil {
		t.Fatalf("open backup5 db: %v", err)
	}
	defer snap5.Close()
	var title5 string
	if err := snap5.QueryRowContext(context.Background(), "SELECT title FROM papers WHERE id = 'p-live'").Scan(&title5); err != nil {
		t.Fatalf("query p-live in backup5: %v", err)
	}
	if title5 != "Live Paper" {
		t.Fatalf("backup5 paper title = %q, want Live Paper", title5)
	}
}

func TestRestoreDoesNotOverwriteOrDeleteExistingAttachments(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	paperID := "0193a7c2-0000-7000-8000-0000000000b1"
	relPath := "papers/b1/" + paperID + "/paper.pdf"
	absSrc := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absSrc), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	origBytes := []byte("%PDF-1.4\nbackup-version\n")
	if err := os.WriteFile(absSrc, origBytes, 0o644); err != nil {
		t.Fatalf("WriteFile orig: %v", err)
	}
	origSum := sha256.Sum256(origBytes)
	origSHA := hex.EncodeToString(origSum[:])

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'B1 Paper', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-b1', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, relPath, origSHA, len(origBytes))
		return err
	}); err != nil {
		db.Close()
		t.Fatalf("seed paper: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Open again and create backup.
	bdb, err := OpenExisting(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "backup")
	if _, err := bdb.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir}); err != nil {
		bdb.Close()
		t.Fatalf("Backup: %v", err)
	}
	_ = bdb.Close()

	// Case 1: Target LibraryDir already has a conflicting file at relPath.
	// Restore must fail and leave the existing file byte-for-byte untouched.
	targetLib1 := t.TempDir()
	conflictDst := filepath.Join(targetLib1, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(conflictDst), 0o755); err != nil {
		t.Fatalf("MkdirAll conflictDst: %v", err)
	}
	existingBytes := []byte("%PDF-1.4\npre-existing-different-content\n")
	if err := os.WriteFile(conflictDst, existingBytes, 0o644); err != nil {
		t.Fatalf("WriteFile conflictDst: %v", err)
	}

	if err := Restore(ctx, backupDir, filepath.Join(t.TempDir(), "data1"), RestoreOptions{
		LibraryDir: targetLib1,
	}); err == nil {
		t.Fatal("expected Restore to fail on conflicting existing attachment, got nil")
	}
	gotAfterConflict, err := os.ReadFile(conflictDst)
	if err != nil {
		t.Fatalf("pre-existing attachment was deleted or unreadable after conflict: %v", err)
	}
	if !bytes.Equal(gotAfterConflict, existingBytes) {
		t.Fatalf("pre-existing attachment was modified: got %q, want %q", gotAfterConflict, existingBytes)
	}

	// Case 2: copyFileVerified fails (missing src and checksum mismatch) when dst already exists;
	// dst must remain byte-for-byte unchanged and must not be deleted.
	directDir := t.TempDir()
	directDst := filepath.Join(directDir, "existing.pdf")
	if err := os.WriteFile(directDst, existingBytes, 0o644); err != nil {
		t.Fatalf("WriteFile directDst: %v", err)
	}
	if _, _, err := copyFileVerified(filepath.Join(directDir, "missing-src.pdf"), directDst, origSHA, int64(len(origBytes))); err == nil {
		t.Fatal("expected copyFileVerified with missing src to fail")
	}
	gotAfterMissing, err := os.ReadFile(directDst)
	if err != nil {
		t.Fatalf("existing file was deleted after copyFileVerified missing src: %v", err)
	}
	if !bytes.Equal(gotAfterMissing, existingBytes) {
		t.Fatalf("existing file changed after missing src: got %q, want %q", gotAfterMissing, existingBytes)
	}

	badSrc := filepath.Join(directDir, "bad-src.pdf")
	if err := os.WriteFile(badSrc, []byte("wrong bytes"), 0o644); err != nil {
		t.Fatalf("WriteFile badSrc: %v", err)
	}
	if _, _, err := copyFileVerified(badSrc, directDst, origSHA, int64(len(origBytes))); err == nil {
		t.Fatal("expected copyFileVerified with checksum mismatch to fail")
	}
	gotAfterMismatch, err := os.ReadFile(directDst)
	if err != nil {
		t.Fatalf("existing file was deleted after copyFileVerified mismatch: %v", err)
	}
	if !bytes.Equal(gotAfterMismatch, existingBytes) {
		t.Fatalf("existing file changed after mismatch: got %q, want %q", gotAfterMismatch, existingBytes)
	}

	// Case 3: Target LibraryDir already has a file with identical SHA-256 and size;
	// Restore must reuse it and succeed.
	targetLib3 := t.TempDir()
	reuseDst := filepath.Join(targetLib3, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(reuseDst), 0o755); err != nil {
		t.Fatalf("MkdirAll reuseDst: %v", err)
	}
	if err := os.WriteFile(reuseDst, origBytes, 0o644); err != nil {
		t.Fatalf("WriteFile reuseDst: %v", err)
	}
	if err := Restore(ctx, backupDir, filepath.Join(t.TempDir(), "data3"), RestoreOptions{
		LibraryDir: targetLib3,
	}); err != nil {
		t.Fatalf("Restore reusing identical existing attachment failed: %v", err)
	}
	gotReused, err := os.ReadFile(reuseDst)
	if err != nil {
		t.Fatalf("ReadFile reused: %v", err)
	}
	if !bytes.Equal(gotReused, origBytes) {
		t.Fatalf("reused file changed: got %q, want %q", gotReused, origBytes)
	}
}

func TestSanitizeFileNamePreservesValidUTF8(t *testing.T) {
	cases := []string{
		strings.Repeat("论", 50) + ".pdf",
		"a." + strings.Repeat("文", 50),
		strings.Repeat("😀", 40) + ".pdf",
	}
	for _, in := range cases {
		got := sanitizeFileName(in)
		if !utf8.ValidString(got) {
			t.Fatalf("sanitizeFileName(%q) produced invalid UTF-8: %q", in, got)
		}
		if len(got) > 120 {
			t.Fatalf("sanitizeFileName(%q) length = %d, want <= 120", in, len(got))
		}
	}
	gotPDF := sanitizeFileName(strings.Repeat("论", 50) + ".pdf")
	if !strings.HasSuffix(gotPDF, ".pdf") {
		t.Fatalf("sanitizeFileName lost .pdf extension: %q", gotPDF)
	}
	for _, reserved := range []string{"CON.pdf", "PRN", "NUL.txt", "COM1.pdf", "LPT9.pdf"} {
		got := sanitizeFileName(reserved)
		if strings.EqualFold(strings.Split(got, ".")[0], strings.Split(reserved, ".")[0]) {
			t.Fatalf("sanitizeFileName(%q) = %q did not neutralize Windows reserved name", reserved, got)
		}
	}
	ctrl := sanitizeFileName("bad\x07\x1fname.pdf")
	for _, r := range ctrl {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("sanitizeFileName retained control character %U in %q", r, ctrl)
		}
	}
}

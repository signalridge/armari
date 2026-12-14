package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
)

// K-03 (store side): Restore must bind its resume journal to target library
// identity, and reject restoring when target LibraryDir aliases the active library.
func TestB1_K03_JournalResetsWhenTargetLibraryChanges(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()

	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	paperID := "0193a7c2-0000-7000-8000-000000000c01"
	linkedSrc := filepath.Join(t.TempDir(), "ext.pdf")
	data := []byte("%PDF-1.4\n% linked k03\n")
	if err := os.WriteFile(linkedSrc, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'K03 Journal', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-k03', ?, 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, linkedSrc, sha, len(data))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak")
	if _, err := db.Backup(ctx, BackupOptions{
		DestDir:       bakDir,
		LibraryDir:    srcLib,
		IncludeLinked: true,
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Interrupt restore while targeting libA, which already has ext.pdf so
	// restore allocates ext-2.pdf in libA's journal.
	dstData := filepath.Join(t.TempDir(), "dst-data")
	libA := filepath.Join(t.TempDir(), "lib-a")
	preallocDir := filepath.Join(libA, "papers", paperShard(paperID), paperID)
	if err := os.MkdirAll(preallocDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(preallocDir, "ext.pdf"), []byte("other paper"), 0o644); err != nil {
		t.Fatal(err)
	}
	restoreStageHook = func(stage string) error {
		if stage == "after_attachment:1" {
			return fmt.Errorf("stop after 1")
		}
		return nil
	}
	err = Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: libA})
	restoreStageHook = nil
	if err == nil {
		t.Fatal("expected injected interruption")
	}

	// Retry targeting a DIFFERENT, empty library dir libB: Restore must reset the
	// journal bound to libA and allocate the clean path ext.pdf in libB (not ext-2.pdf).
	libB := filepath.Join(t.TempDir(), "lib-b")
	if err := Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: libB}); err != nil {
		t.Fatalf("Restore to libB after interrupted libA: %v", err)
	}
	rdb, err := Open(ctx, dstData, Options{})
	if err != nil {
		t.Fatalf("Open dstData: %v", err)
	}
	defer rdb.Close()
	var rel string
	if err := rdb.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = 'att-k03'`).Scan(&rel); err != nil {
		t.Fatal(err)
	}
	wantRel := "papers/" + paperShard(paperID) + "/" + paperID + "/ext.pdf"
	if rel != wantRel {
		t.Fatalf("restored path in libB = %q, want %q (leaked allocation from libA journal)", rel, wantRel)
	}
	if _, err := os.Stat(filepath.Join(libB, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("expected file in libB at %q, got %v", rel, err)
	}
}

// I-04 (part 1): Backup and Restore must detect foreign-key violations and
// integrity issues instead of reporting OK=true and restoring broken relations.
func TestB1_I04_BackupAndRestoreDetectForeignKeyViolations(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Inject an orphaned note with foreign_keys disabled (simulating historical corruption).
	rawDB, err := sql.Open("sqlite", buildDSN(filepath.Join(dataDir, dbFileName), dsnModeReadOnlyRaw))
	if err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	rwRaw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dataDir, dbFileName)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rwRaw.ExecContext(ctx, `PRAGMA foreign_keys = OFF; INSERT INTO notes(id, paper_id, body_md, created_at, updated_at) VALUES ('orphan-note', 'missing-paper', 'orphan', 1000, 1000);`); err != nil {
		_ = rwRaw.Close()
		t.Fatalf("inject orphan note: %v", err)
	}
	_ = rwRaw.Close()

	db2, err := OpenExisting(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-fk")
	manifest, err := db2.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: libDir})
	_ = db2.Close()
	if err != nil {
		t.Fatalf("Backup should write rescue copy and report Verification.OK=false, got err=%v", err)
	}
	if manifest.Verification.OK {
		t.Fatalf("expected Backup Verification.OK=false when snapshot has foreign key violation, got %+v", manifest.Verification)
	}
	if err := Restore(ctx, bakDir, filepath.Join(t.TempDir(), "restored"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "restored-lib"),
	}); err == nil {
		t.Fatal("expected Restore to reject backup containing foreign key violation")
	}
}

// I-04 (part 2): Un-copied linked attachments replaced with different content
// between Backup and Restore must be marked 'changed', not left 'ok'.
func TestB1_I04_RestoreChecksUncopiedLinkedSHA256AndSize(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	linkedSrc := filepath.Join(t.TempDir(), "linked.pdf")
	orig := []byte("%PDF-1.4\n% original linked file\n")
	if err := os.WriteFile(linkedSrc, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(orig)
	sha := hex.EncodeToString(sum[:])

	paperID := "0193a7c2-0000-7000-8000-000000000a12"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Linked Changed', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-lchg', ?, 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, linkedSrc, sha, len(orig))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	bakDir := filepath.Join(t.TempDir(), "bak")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: libDir, IncludeLinked: false}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Replace the external linked file with a different PDF before restoring.
	if err := os.WriteFile(linkedSrc, []byte("%PDF-1.4\n% REPLACED DIFFERENT PDF CONTENT!\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dstData := filepath.Join(t.TempDir(), "dst-data")
	dstLib := filepath.Join(t.TempDir(), "dst-lib")
	if err := Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: dstLib}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	rdb, err := Open(ctx, dstData, Options{})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	defer rdb.Close()

	var state string
	if err := rdb.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = 'att-lchg'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "changed" {
		t.Fatalf("replaced un-copied linked attachment state = %q, want %q", state, "changed")
	}
}

// I-04 (part 3): Schema initialization must fail and roll back if foreign_key_check fails.
func TestB1_I04_InitSchemaChecksForeignKeysBeforeCommit(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	baseSQL := defaultInitSQL(t)
	brokenSQL := baseSQL + "\nINSERT INTO notes(id, paper_id, body_md, created_at, updated_at) VALUES ('bad-note', 'nonexistent-paper', 'broken fk', 1000, 1000);\n"

	if _, err := Open(ctx, dataDir, Options{Migrations: initSQLWithBody(brokenSQL)}); err == nil {
		t.Fatal("expected schema initialization with foreign key violation to fail")
	}

	// Ensure rollback left no initialized tables in armari.db.
	if _, err := OpenExisting(ctx, dataDir, Options{Migrations: initSQLWithBody(brokenSQL)}); !errors.Is(err, ErrStoreNotFound) {
		t.Fatalf("expected rolled-back database to remain uninitialized (ErrStoreNotFound), got %v", err)
	}
}

// O-02: Restore progress logging must scale linearly O(N) with attachment count,
// not quadratically O(N^2).
func TestB1_O02_RestoreJournalWriteVolumeIsLinear(t *testing.T) {
	measureJournalBytes := func(count int) int64 {
		ctx := context.Background()
		srcData := t.TempDir()
		srcLib := t.TempDir()

		db, err := Open(ctx, srcData, Options{})
		if err != nil {
			t.Fatalf("Open(%d): %v", count, err)
		}
		paperID := "0193a7c2-0000-7000-8000-000000000f02"
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers(id, seq, title, added_at, updated_at)
				VALUES (?, 1, 'Journal Scale', 1000, 1000)
			`, paperID); err != nil {
				return err
			}
			for i := 0; i < count; i++ {
				attID := fmt.Sprintf("att-%04d", i)
				rel := fmt.Sprintf("papers/02/%s/supp-%04d.pdf", paperID, i)
				abs := filepath.Join(srcLib, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
					return err
				}
				payload := []byte(fmt.Sprintf("%%PDF-1.4\n%% item %d\n", i))
				if err := os.WriteFile(abs, payload, 0o644); err != nil {
					return err
				}
				sum := sha256.Sum256(payload)
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
					VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
				`, attID, paperID, rel, hex.EncodeToString(sum[:]), len(payload)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed(%d): %v", count, err)
		}

		bakDir := filepath.Join(t.TempDir(), fmt.Sprintf("bak-%d", count))
		if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
			t.Fatalf("Backup(%d): %v", count, err)
		}
		_ = db.Close()

		dstData := filepath.Join(t.TempDir(), fmt.Sprintf("dst-data-%d", count))
		dstLib := filepath.Join(t.TempDir(), fmt.Sprintf("dst-lib-%d", count))

		var totalBytes int64
		prevObs := restoreJournalWriteObserver
		restoreJournalWriteObserver = func(n int) {
			totalBytes += int64(n)
		}
		err = Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: dstLib})
		restoreJournalWriteObserver = prevObs
		if err != nil {
			t.Fatalf("Restore(%d): %v", count, err)
		}
		return totalBytes
	}

	b64 := measureJournalBytes(64)
	b256 := measureJournalBytes(256)
	t.Logf("journal bytes written: n=64 -> %d B, n=256 -> %d B (ratio=%.2f)", b64, b256, float64(b256)/float64(max(1, b64)))
	if b64 == 0 || b256 > b64*6 {
		t.Fatalf("journal write volume grew super-linearly: n=64 wrote %d B, n=256 wrote %d B (ratio %.2fx > 6x)", b64, b256, float64(b256)/float64(max(1, b64)))
	}
}

// M-02 (part 1): OpenExisting + Backup and Restore must support restoring into
// default library layout under <new-data-dir>/library.
func TestB1_M02_OpenExistingBackupAndRestoreDefaultLibrary(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	paperID := "0193a7c2-0000-7000-8000-000000000d02"
	relPath := "papers/02/" + paperID + "/cli.pdf"
	absPDF := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPDF), 0o755); err != nil {
		t.Fatal(err)
	}
	pdfBytes := []byte("%PDF-1.4\n% cli default test\n")
	if err := os.WriteFile(absPDF, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pdfBytes)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('library_dir', ?)`, fmt.Sprintf("%q", libDir)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'CLI Paper', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-cli', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, relPath, hex.EncodeToString(sum[:]), len(pdfBytes))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	bakDir := filepath.Join(t.TempDir(), "bak-cli")
	existingDB, err := OpenExisting(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	manifest, err := existingDB.Backup(ctx, BackupOptions{
		DestDir:    bakDir,
		LibraryDir: libDir,
	})
	if cerr := existingDB.Close(); cerr != nil {
		t.Fatalf("Close existingDB: %v", cerr)
	}
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !manifest.Verification.OK {
		t.Fatalf("expected OK verification, got %+v", manifest.Verification)
	}

	restoredData := filepath.Join(t.TempDir(), "restored-cli-data")
	// Same defaults the CLI applies: library under <new-data-dir>/library.
	if err := Restore(ctx, bakDir, restoredData, RestoreOptions{LibraryDir: filepath.Join(restoredData, "library")}); err != nil {
		t.Fatalf("Restore with default library failed: %v", err)
	}

	expectedLib := filepath.Join(restoredData, "library")
	if _, err := os.Stat(filepath.Join(expectedLib, filepath.FromSlash(relPath))); err != nil {
		t.Fatalf("expected restored file in default library %q: %v", expectedLib, err)
	}
}

// M-02 (part 2): loadMigrations must reject missing 0001_init.sql, gaps, duplicates, and invalid filenames.
func TestB1_M02_LoadInitSchemaRejectsInvalidFiles(t *testing.T) {
	fsGap := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte("CREATE TABLE t1 (id INTEGER PRIMARY KEY);")},
		"0003_gap.sql":  &fstest.MapFile{Data: []byte("CREATE TABLE t3 (id INTEGER PRIMARY KEY);")},
	}
	if _, err := loadMigrations(fsGap); err == nil {
		t.Fatal("expected loadMigrations to reject non-contiguous sql file 0003_gap.sql")
	}

	fsMissing := fstest.MapFS{
		"0002_start.sql": &fstest.MapFile{Data: []byte("CREATE TABLE t2 (id INTEGER PRIMARY KEY);")},
	}
	if _, err := loadMigrations(fsMissing); err == nil {
		t.Fatal("expected loadMigrations to reject migrations FS without 0001_init.sql")
	}

	fsBadName := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte("CREATE TABLE t1 (id INTEGER PRIMARY KEY);")},
		"notes.sql":     &fstest.MapFile{Data: []byte("CREATE TABLE t2 (id INTEGER PRIMARY KEY);")},
	}
	if _, err := loadMigrations(fsBadName); err == nil {
		t.Fatal("expected loadMigrations to reject unnumbered sql file notes.sql")
	}

	fsDup := fstest.MapFS{
		"0001_init.sql":  &fstest.MapFile{Data: []byte("CREATE TABLE t1 (id INTEGER PRIMARY KEY);")},
		"0002_first.sql": &fstest.MapFile{Data: []byte("CREATE TABLE t2 (id INTEGER PRIMARY KEY);")},
		"0002_other.sql": &fstest.MapFile{Data: []byte("CREATE TABLE t3 (id INTEGER PRIMARY KEY);")},
	}
	if _, err := loadMigrations(fsDup); err == nil {
		t.Fatal("expected loadMigrations to reject duplicate version 0002")
	}
}

// K-03: RestoreOptions directory identity verification rejects case aliases
// (on case-insensitive volumes) and symlink aliases of active library/data dirs.
func TestB1_K03_RestoreRejectsActiveLibraryAndDataAliases(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	srcData := filepath.Join(parent, "src-data")
	srcLib := filepath.Join(parent, "src-lib")
	if err := os.MkdirAll(srcLib, 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 1. Symlink alias rejection (cross-platform on macOS/Linux).
	if runtime.GOOS != "windows" {
		symLib := filepath.Join(parent, "sym-lib")
		if err := os.Symlink(srcLib, symLib); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		targetData := filepath.Join(t.TempDir(), "new-data-sym")
		err := Restore(ctx, bakDir, targetData, RestoreOptions{
			LibraryDir:       symLib,
			ActiveLibraryDir: srcLib,
			ActiveDataDir:    srcData,
		})
		if !errors.Is(err, ErrSameLibraryDir) {
			t.Fatalf("Restore to symlink alias of ActiveLibraryDir = %v, want ErrSameLibraryDir", err)
		}
		if _, statErr := os.Stat(targetData); !os.IsNotExist(statErr) {
			t.Fatalf("newDataDir %q should not be created when library identity check fails", targetData)
		}

		symData := filepath.Join(parent, "sym-data")
		if err := os.Symlink(srcData, symData); err != nil {
			t.Fatalf("Symlink data: %v", err)
		}
		err = Restore(ctx, bakDir, symData, RestoreOptions{
			LibraryDir:       filepath.Join(t.TempDir(), "independent-lib"),
			ActiveLibraryDir: srcLib,
			ActiveDataDir:    srcData,
		})
		if !errors.Is(err, ErrSameDataDir) {
			t.Fatalf("Restore to symlink alias of ActiveDataDir = %v, want ErrSameDataDir", err)
		}
	}

	// 2. RejectLibraryDirs also enforces identity check.
	if err := Restore(ctx, bakDir, filepath.Join(t.TempDir(), "new-data-rej"), RestoreOptions{
		LibraryDir:        srcLib,
		RejectLibraryDirs: []string{srcLib},
	}); !errors.Is(err, ErrSameLibraryDir) {
		t.Fatalf("Restore with RejectLibraryDirs = %v, want ErrSameLibraryDir", err)
	}

	// 3. Case-alias rejection on case-insensitive volumes (macOS APFS / Windows).
	upperLib := filepath.Join(parent, "SRC-LIB")
	same, err := SameDirectory(srcLib, upperLib)
	if err != nil {
		t.Fatalf("SameDirectory: %v", err)
	}
	if !same {
		t.Skipf("filesystem is case-sensitive (%s): %q and %q are distinct", runtime.GOOS, srcLib, upperLib)
	}
	err = Restore(ctx, bakDir, filepath.Join(t.TempDir(), "new-data-case"), RestoreOptions{
		LibraryDir:       upperLib,
		ActiveLibraryDir: srcLib,
		ActiveDataDir:    srcData,
	})
	if !errors.Is(err, ErrSameLibraryDir) {
		t.Fatalf("Restore to case-alias %q of %q = %v, want ErrSameLibraryDir", upperLib, srcLib, err)
	}
}

// I-04 (forged manifest & business invariant): Even if manifest Verification.OK
// is true, Restore rejects a snapshot with FK violations or collection cycles.
func TestB1_I04_RestoreRejectsForgedManifestAndCollectionCycles(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections(id, name, position) VALUES ('c1', 'C1', 0), ('c2', 'C2', 1)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE collections SET parent_id = 'c2' WHERE id = 'c1'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE collections SET parent_id = 'c1' WHERE id = 'c2'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	bakDir := filepath.Join(t.TempDir(), "bak-cycle")
	m, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: libDir})
	_ = db.Close()
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if m.Verification.OK || len(m.Verification.Diagnostics) == 0 {
		t.Fatalf("expected Backup to detect collection cycle, got %+v", m.Verification)
	}

	// Forge manifest.json to claim OK=true, Errors=0, Diagnostics=nil.
	raw, err := os.ReadFile(filepath.Join(bakDir, manifestFileName))
	if err != nil {
		t.Fatal(err)
	}
	var forged Manifest
	if err := json.Unmarshal(raw, &forged); err != nil {
		t.Fatal(err)
	}
	forged.Verification.OK = true
	forged.Verification.Errors = 0
	forged.Verification.Diagnostics = nil
	out, _ := json.MarshalIndent(&forged, "", "  ")
	if err := os.WriteFile(filepath.Join(bakDir, manifestFileName), out, 0o644); err != nil {
		t.Fatal(err)
	}

	err = Restore(ctx, bakDir, filepath.Join(t.TempDir(), "r-cycle"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "r-cycle-lib"),
	})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected Restore to reject forged backup with collection cycle, got %v", err)
	}
}

// O-02: Resuming Restore tolerates a truncated trailing line in journal.jsonl.
func TestB1_O02_RestoreJournalToleratesTruncatedTrailingLine(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()
	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	paperID := "0193a7c2-0000-7000-8000-000000000f99"
	rel := "papers/99/" + paperID + "/paper.pdf"
	abs := filepath.Join(srcLib, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("%PDF-1.4\n% truncated line recovery\n")
	if err := os.WriteFile(abs, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'Trunc', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('att-t', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`, paperID, rel, hex.EncodeToString(sum[:]), len(payload))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-trunc")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	dstData := filepath.Join(t.TempDir(), "dst-trunc")
	dstLib := filepath.Join(t.TempDir(), "dst-trunc-lib")
	restoreStageHook = func(stage string) error {
		if stage == "before_metadata_commit" {
			return errors.New("stop before commit")
		}
		return nil
	}
	_ = Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: dstLib})
	restoreStageHook = nil

	logPath := filepath.Join(dstData, restoreStagingDirName, restoreJournalLogName)
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open journal.jsonl: %v", err)
	}
	if _, err := f.WriteString(`{"type":"entry","attachment_id":"partial`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	if err := Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: dstLib}); err != nil {
		t.Fatalf("Restore after truncated trailing journal line failed: %v", err)
	}
}

// M-02: OpenExisting + Backup succeeds on a valid store, and Restore rejects
// restoring into the active library directory.
func TestB1_M02_BackupAndActiveLibraryProtection(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := filepath.Join(t.TempDir(), "active-lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rawLib, _ := json.Marshal(libDir)
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('library_dir', ?)`, string(rawLib)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	bakDir := filepath.Join(t.TempDir(), "bak-ok")
	existingDB, err := OpenExisting(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	if _, err := existingDB.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: libDir}); err != nil {
		_ = existingDB.Close()
		t.Fatalf("Backup: %v", err)
	}
	if err := existingDB.Close(); err != nil {
		t.Fatalf("Close existingDB: %v", err)
	}

	err = Restore(ctx, bakDir, filepath.Join(t.TempDir(), "r-data"), RestoreOptions{LibraryDir: libDir, ActiveDataDir: dataDir, ActiveLibraryDir: libDir})
	if !errors.Is(err, ErrSameLibraryDir) {
		t.Fatalf("Restore into active library = %v, want ErrSameLibraryDir", err)
	}
}

// F1: OpenExisting + Backup preserves library data, and Restore must reject
// restoring into the custom active library while allowing an independent target.
func TestF1_OpenExistingBackupAndActiveLibraryProtection(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	customLib := filepath.Join(t.TempDir(), "custom-active-lib")
	if err := os.MkdirAll(customLib, 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open dataDir: %v", err)
	}
	rawLib, _ := json.Marshal(customLib)
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('library_dir', ?)`, string(rawLib)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	bakDir := filepath.Join(t.TempDir(), "bak-f1")
	existingDB, err := OpenExisting(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	if _, err := existingDB.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: customLib}); err != nil {
		_ = existingDB.Close()
		t.Fatalf("Backup: %v", err)
	}
	if err := existingDB.Close(); err != nil {
		t.Fatalf("Close existingDB: %v", err)
	}

	// Restoring into the active custom library must be rejected.
	err = Restore(ctx, bakDir, filepath.Join(t.TempDir(), "r-data-same"), RestoreOptions{LibraryDir: customLib, ActiveDataDir: dataDir, ActiveLibraryDir: customLib})
	if !errors.Is(err, ErrSameLibraryDir) {
		t.Fatalf("Restore into custom active library = %v, want ErrSameLibraryDir", err)
	}

	// Restoring into an independent library must succeed.
	okData := filepath.Join(t.TempDir(), "r-data-ok")
	if err := Restore(ctx, bakDir, okData, RestoreOptions{LibraryDir: filepath.Join(okData, "library"), ActiveDataDir: dataDir, ActiveLibraryDir: customLib}); err != nil {
		t.Fatalf("Restore into independent directory: %v", err)
	}
}

// SameDirectory / K-03: On an empty directory (or case-sensitive volume),
// SameDirectory must not guess case-insensitivity from runtime.GOOS when paths
// do not exist on disk yet; and cross-role conflicts in Restore must be rejected.
func TestSameDirectory_NoGOOSGuessingAndCrossRole(t *testing.T) {
	// Empty parent directory: neither "lib" nor "LIB" exists yet.
	// SameDirectory must not guess EqualFold solely from runtime.GOOS when there
	// is no disk evidence that the directory is case-insensitive.
	emptyParent := t.TempDir()
	pLower := filepath.Join(emptyParent, "lib")
	pUpper := filepath.Join(emptyParent, "LIB")
	same, err := SameDirectory(pLower, pUpper)
	if !errors.Is(err, ErrDirectoryIdentityUnknown) {
		t.Fatalf("SameDirectory on empty parent: got (%v, %v), want ErrDirectoryIdentityUnknown", same, err)
	}
	sameStatus, known, err := SameDirectoryStatus(pLower, pUpper)
	if err != nil {
		t.Fatalf("SameDirectoryStatus on empty parent: %v", err)
	}
	if sameStatus || known {
		t.Fatalf("SameDirectoryStatus(%q, %q) = (%v, %v), want (false, false)", pLower, pUpper, sameStatus, known)
	}

	// Non-empty parent with a cased entry lets SameDirectory probe the actual
	// volume case-sensitivity read-only without guessing from GOOS.
	probedParent := t.TempDir()
	probeMarker := filepath.Join(probedParent, "ProbeMarker")
	if err := os.MkdirAll(probeMarker, 0o755); err != nil {
		t.Fatal(err)
	}
	fi1, _ := os.Stat(probeMarker)
	fi2, err2 := os.Stat(filepath.Join(probedParent, "probemarker"))
	expectCaseInsensitive := err2 == nil && os.SameFile(fi1, fi2)
	sameProbed, err := SameDirectory(filepath.Join(probedParent, "future"), filepath.Join(probedParent, "FUTURE"))
	if err != nil {
		t.Fatalf("SameDirectory probed: %v", err)
	}
	if sameProbed != expectCaseInsensitive {
		t.Fatalf("SameDirectory probed = %v, want %v", sameProbed, expectCaseInsensitive)
	}

	// Regular file path returns an explicit error instead of silently returning false.
	regFile := filepath.Join(emptyParent, "not-a-dir")
	if err := os.WriteFile(regFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SameDirectory(regFile, emptyParent); err == nil {
		t.Fatal("expected SameDirectory on regular file path to return error")
	}

	// Cross-role: Restore must reject LibraryDir == ActiveDataDir and newDataDir == ActiveLibraryDir.
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()
	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-cross")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if err := Restore(ctx, bakDir, filepath.Join(t.TempDir(), "new-data"), RestoreOptions{
		LibraryDir:       srcData,
		ActiveDataDir:    srcData,
		ActiveLibraryDir: srcLib,
	}); !errors.Is(err, ErrSameDataDir) {
		t.Fatalf("expected ErrSameDataDir when LibraryDir == ActiveDataDir, got %v", err)
	}
	if err := Restore(ctx, bakDir, srcLib, RestoreOptions{
		LibraryDir:       filepath.Join(t.TempDir(), "new-lib"),
		ActiveDataDir:    srcData,
		ActiveLibraryDir: srcLib,
	}); !errors.Is(err, ErrSameLibraryDir) {
		t.Fatalf("expected ErrSameLibraryDir when newDataDir == ActiveLibraryDir, got %v", err)
	}
}

// F3 (store.Restore side): When hardlinks are unsupported, Restore must still
// publish atomically via O_CREATE|O_EXCL without overwriting concurrent files,
// and non-unsupported errors (e.g. ErrPermission) must not fall back.
func TestF3_RestorePublishWithoutHardlinkNeverOverwrites(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()
	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	paperID := "0193a7c2-0000-7000-8000-00000000f301"
	rel := "papers/01/" + paperID + "/paper.pdf"
	absSrc := filepath.Join(srcLib, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(absSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("%PDF-1.4\n% restore f3 orig\n")
	if err := os.WriteFile(absSrc, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(origBytes)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'F3', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('att-f3', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`, paperID, rel, hex.EncodeToString(sum[:]), len(origBytes))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-f3")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 1. Hardlink unsupported + concurrent conflicting file created during publish -> must fail without overwriting.
	dstLib1 := t.TempDir()
	concurrentBytes := []byte("%PDF-1.4\n% CONCURRENT DIFFERENT BYTES\n")
	prevLinkFn := testBackupPublishLinkFn
	targetNative := filepath.FromSlash(rel)
	testBackupPublishLinkFn = func(root *os.Root, oldname, newname string) error {
		if newname == targetNative {
			if err := root.WriteFile(newname, concurrentBytes, 0o644); err != nil {
				return err
			}
			return errors.ErrUnsupported
		}
		return root.Link(oldname, newname)
	}
	err = Restore(ctx, bakDir, filepath.Join(t.TempDir(), "r-f3-1"), RestoreOptions{LibraryDir: dstLib1})
	testBackupPublishLinkFn = prevLinkFn
	if !errors.Is(err, ErrAttachmentConflict) {
		t.Fatalf("expected ErrAttachmentConflict on concurrent publish without hardlink, got %v", err)
	}
	got1, readErr := os.ReadFile(filepath.Join(dstLib1, targetNative))
	if readErr != nil || string(got1) != string(concurrentBytes) {
		t.Fatalf("concurrent file was overwritten or deleted: err=%v, got=%q", readErr, got1)
	}

	// 2. Non-unsupported link error (ErrPermission) must fail without falling back.
	dstLib2 := t.TempDir()
	testBackupPublishLinkFn = func(root *os.Root, oldname, newname string) error {
		if newname == targetNative {
			return os.ErrPermission
		}
		return root.Link(oldname, newname)
	}
	err = Restore(ctx, bakDir, filepath.Join(t.TempDir(), "r-f3-2"), RestoreOptions{LibraryDir: dstLib2})
	testBackupPublishLinkFn = prevLinkFn
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected ErrPermission without fallback, got %v", err)
	}

	// 3. Clean hardlink-unsupported publish succeeds via O_CREATE|O_EXCL.
	dstLib3 := t.TempDir()
	testBackupPublishLinkFn = func(root *os.Root, oldname, newname string) error {
		return errors.ErrUnsupported
	}
	err = Restore(ctx, bakDir, filepath.Join(t.TempDir(), "r-f3-3"), RestoreOptions{LibraryDir: dstLib3})
	testBackupPublishLinkFn = prevLinkFn
	if err != nil {
		t.Fatalf("Restore with O_CREATE|O_EXCL fallback failed: %v", err)
	}
	got3, readErr := os.ReadFile(filepath.Join(dstLib3, filepath.FromSlash(rel)))
	if readErr != nil || string(got3) != string(origBytes) {
		t.Fatalf("restored bytes mismatch: err=%v, got=%q", readErr, got3)
	}
}

// T3: Deep collection hierarchy check must run in linear time and detect cycles at depth.
func TestDeepCollectionHierarchyAndCycleCheck(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	const depth = 2000
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO collections(id, parent_id, name, position) VALUES (?, ?, ?, 0)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < depth; i++ {
			id := fmt.Sprintf("col-%04d", i)
			var pid any
			if i > 0 {
				pid = fmt.Sprintf("col-%04d", i-1)
			}
			if _, err := stmt.ExecContext(ctx, id, pid, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	bakDir := filepath.Join(t.TempDir(), "bak-deep")
	m, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Backup deep hierarchy: %v", err)
	}
	if !m.Verification.OK {
		t.Fatalf("expected valid deep hierarchy to verify OK, got %+v", m.Verification)
	}

	// Introduce a cycle from root col-0000 -> deepest node.
	if _, err := db.Writer().ExecContext(ctx, `UPDATE collections SET parent_id = ? WHERE id = 'col-0000'`, fmt.Sprintf("col-%04d", depth-1)); err != nil {
		t.Fatal(err)
	}
	bakCycle := filepath.Join(t.TempDir(), "bak-deep-cycle")
	mCycle, err := db.Backup(ctx, BackupOptions{DestDir: bakCycle, LibraryDir: t.TempDir()})
	_ = db.Close()
	if err != nil {
		t.Fatalf("Backup deep cycle: %v", err)
	}
	if mCycle.Verification.OK || len(mCycle.Verification.Diagnostics) == 0 {
		t.Fatalf("expected deep cycle to be detected, got %+v", mCycle.Verification)
	}
}

// Review-2 (Empty ancestor identity): SameDirectory on an empty parent must not
// falsely report distinct when creating one directory on disk reveals a case-insensitive alias,
// and Restore must re-verify directory identity after creating target directories.
func TestEmptyAncestorIdentityAndRestoreRecheck(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "Custom"), filepath.Join(root, "CUSTOM")

	same, err := SameDirectory(a, b)
	if err != nil {
		// Expected when explicitly reporting ErrDirectoryIdentityUnknown, or check below.
	}
	if err == nil {
		// If no error was returned, compare against actual filesystem truth after mkdir.
		if mkErr := os.Mkdir(a, 0o755); mkErr != nil {
			t.Fatal(mkErr)
		}
		aa, _ := os.Stat(a)
		bb, statErr := os.Stat(b)
		if statErr == nil && same != os.SameFile(aa, bb) {
			t.Fatalf("before mkdir SameDirectory(%q, %q) = (%v, %v), after mkdir os.SameFile = %v", a, b, same, err, os.SameFile(aa, bb))
		}
	}

	// Also verify Restore on an empty parent where ActiveLibraryDir and LibraryDir
	// are non-existent case-aliases: Restore must reject on case-insensitive volumes
	// without leaving files or DB behind, and allow distinct dirs on case-sensitive volumes.
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()
	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-empty-anc")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	emptyParent := t.TempDir()
	activeAlias := filepath.Join(emptyParent, "CustomLib")
	targetAlias := filepath.Join(emptyParent, "CUSTOMLIB")
	probeDir := filepath.Join(t.TempDir(), "ProbeDir")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p1, _ := os.Stat(probeDir)
	p2, pErr := os.Stat(filepath.Join(filepath.Dir(probeDir), "probedir"))
	isCaseInsensitive := pErr == nil && os.SameFile(p1, p2)

	dstData := filepath.Join(t.TempDir(), "dst-empty-anc")
	err = Restore(ctx, bakDir, dstData, RestoreOptions{
		LibraryDir:       targetAlias,
		ActiveLibraryDir: activeAlias,
	})
	if isCaseInsensitive {
		if !errors.Is(err, ErrSameLibraryDir) {
			t.Fatalf("Restore into empty-ancestor case-alias on case-insensitive volume = %v, want ErrSameLibraryDir", err)
		}
		if _, statErr := os.Stat(filepath.Join(dstData, dbFileName)); !os.IsNotExist(statErr) {
			t.Fatalf("restored DB must not exist when empty-ancestor alias is rejected")
		}
	} else if err != nil {
		t.Fatalf("Restore on case-sensitive volume should allow distinct case paths, got %v", err)
	}
}

// Review-2 (F3 interrupted publish): When hardlinks are unsupported and a process
// is killed after O_CREATE|O_EXCL creates the destination file (0 bytes) before
// copying completes, resuming the same Restore must recover and succeed.
func TestInterruptedPublishWithoutHardlinkResumes(t *testing.T) {
	ctx := context.Background()
	if os.Getenv("ARMARI_REVIEW2_FAULT_CHILD") == "stop" {
		// Simulate hardlink unsupported + partial 0-byte file left at destination before copy completes.
		bakFrom := os.Getenv("ARMARI_REVIEW2_FROM")
		dstTo := os.Getenv("ARMARI_REVIEW2_TO")
		libTo := os.Getenv("ARMARI_REVIEW2_LIB")
		relTarget := os.Getenv("ARMARI_REVIEW2_REL")
		testBackupPublishLinkFn = func(root *os.Root, oldname, newname string) error {
			if newname == filepath.FromSlash(relTarget) {
				return errors.ErrUnsupported
			}
			return root.Link(oldname, newname)
		}
		testBackupAfterPublishClaimFn = func(dstRel string) error {
			if dstRel == relTarget {
				os.Exit(73)
			}
			return nil
		}
		_ = Restore(ctx, bakFrom, dstTo, RestoreOptions{LibraryDir: libTo})
		os.Exit(1)
	}

	srcData := t.TempDir()
	srcLib := t.TempDir()
	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	paperID := "0193a7c2-0000-7000-8000-00000000f302"
	rel := "papers/02/" + paperID + "/paper.pdf"
	absSrc := filepath.Join(srcLib, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(absSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("%PDF-1.4\n% restore interrupted publish\n")
	if err := os.WriteFile(absSrc, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(origBytes)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'F3 Resume', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('att-f3-res', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`, paperID, rel, hex.EncodeToString(sum[:]), len(origBytes))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-f3-res")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	dst := t.TempDir()
	lib := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptedPublishWithoutHardlinkResumes$")
	cmd.Env = append(os.Environ(),
		"ARMARI_REVIEW2_FAULT_CHILD=stop",
		"ARMARI_REVIEW2_FROM="+bakDir,
		"ARMARI_REVIEW2_TO="+dst,
		"ARMARI_REVIEW2_LIB="+lib,
		"ARMARI_REVIEW2_REL="+rel,
	)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 73 {
		t.Fatalf("child did not stop at publish point (err=%v, out=%s)", err, out)
	}

	st, err := os.Stat(filepath.Join(lib, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("expected 0-byte partial file on disk: %v", err)
	}
	t.Logf("partial file bytes=%d", st.Size())

	if err := Restore(ctx, bakDir, dst, RestoreOptions{LibraryDir: lib}); err != nil {
		t.Fatalf("resume same target after interrupted non-hardlink publish failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(lib, filepath.FromSlash(rel)))
	if err != nil || string(got) != string(origBytes) {
		t.Fatalf("resumed file mismatch: err=%v, got=%q", err, got)
	}
}

// Review-3 (F3 claim proof in Restore): When an interrupted O_CREATE|O_EXCL target
// file is replaced with an independent file before resuming Restore, Restore must
// preserve the independent file intact and fail with ErrAttachmentConflict.
func TestResumeChangedTargetPreservesIndependentFile(t *testing.T) {
	ctx := context.Background()
	if os.Getenv("ARMARI_REVIEW3_FAULT_CHILD") == "stop" {
		relTarget := os.Getenv("ARMARI_REVIEW3_REL")
		testBackupAfterPublishClaimFn = func(rel string) error {
			if rel == relTarget {
				os.Exit(73)
			}
			return nil
		}
		testBackupPublishLinkFn = func(root *os.Root, src, dst string) error {
			if dst == filepath.FromSlash(relTarget) {
				return errors.ErrUnsupported
			}
			return root.Link(src, dst)
		}
		t.Fatal(Restore(ctx, os.Getenv("ARMARI_REVIEW3_FROM"), os.Getenv("ARMARI_REVIEW3_TO"), RestoreOptions{LibraryDir: os.Getenv("ARMARI_REVIEW3_LIB")}))
	}

	srcData := t.TempDir()
	srcLib := t.TempDir()
	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	paperID := "0193a7c2-0000-7000-8000-00000000f303"
	rel := "papers/03/" + paperID + "/paper.pdf"
	absSrc := filepath.Join(srcLib, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(absSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("%PDF-1.4\n% restore review-3 claim proof\n")
	if err := os.WriteFile(absSrc, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(origBytes)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'Resume paper', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('att-f3-r3', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`, paperID, rel, hex.EncodeToString(sum[:]), len(origBytes))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-f3-r3")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	dst, lib := t.TempDir(), t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestResumeChangedTargetPreservesIndependentFile$")
	cmd.Env = append(os.Environ(),
		"ARMARI_REVIEW3_FAULT_CHILD=stop",
		"ARMARI_REVIEW3_FROM="+bakDir,
		"ARMARI_REVIEW3_TO="+dst,
		"ARMARI_REVIEW3_LIB="+lib,
		"ARMARI_REVIEW3_REL="+rel,
	)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 73 {
		t.Fatalf("child did not stop at publish point (err=%v, out=%s)", err, out)
	}

	targetPath := filepath.Join(lib, filepath.FromSlash(rel))
	replacement := filepath.Join(lib, "independent.pdf")
	independentContent := []byte("user-restored copy")
	if err := os.WriteFile(replacement, independentContent, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, targetPath); err != nil {
		t.Fatal(err)
	}

	resumeErr := Restore(ctx, bakDir, dst, RestoreOptions{LibraryDir: lib})
	got, rErr := os.ReadFile(targetPath)
	if rErr != nil {
		t.Fatal(rErr)
	}
	if !errors.Is(resumeErr, ErrAttachmentConflict) || string(got) != string(independentContent) {
		t.Fatalf("expected ErrAttachmentConflict preserving independent bytes, got err=%v bytes=%q", resumeErr, got)
	}
}

func TestRestoreReservesManagedPathsBeforeLinkedAllocation(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()

	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}

	paperID := "0193a7c2-0000-7000-8000-000000000d01"
	shard := paperShard(paperID)
	managedRel := "papers/" + shard + "/" + paperID + "/paper.pdf"
	managedAbs := filepath.Join(srcLib, filepath.FromSlash(managedRel))
	if err := os.MkdirAll(filepath.Dir(managedAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	managedBytes := []byte("%PDF-1.4\n% managed copy\n")
	if err := os.WriteFile(managedAbs, managedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	managedSum := sha256.Sum256(managedBytes)
	managedSHA := hex.EncodeToString(managedSum[:])

	linkedSrc := filepath.Join(t.TempDir(), "paper.pdf")
	linkedBytes := []byte("%PDF-1.4\n% linked supplement with same basename\n")
	if err := os.WriteFile(linkedSrc, linkedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	linkedSum := sha256.Sum256(linkedBytes)
	linkedSHA := hex.EncodeToString(linkedSum[:])

	// Attachment IDs are ordered by id in backup manifest: give the linked
	// attachment an ID that sorts before the managed attachment, plus a second
	// missing managed attachment whose path is absent on disk.
	missingRel := "papers/" + shard + "/" + paperID + "/missing.pdf"
	linkedMissingCollision := filepath.Join(t.TempDir(), "missing.pdf")
	linkedBytes2 := []byte("%PDF-1.4\n% linked matching missing managed name\n")
	if err := os.WriteFile(linkedMissingCollision, linkedBytes2, 0o644); err != nil {
		t.Fatal(err)
	}
	linkedSum2 := sha256.Sum256(linkedBytes2)
	linkedSHA2 := hex.EncodeToString(linkedSum2[:])

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Collision Test', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-01-linked', ?, 'supplement', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, linkedSrc, linkedSHA, len(linkedBytes)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-02-linked-vs-missing', ?, 'supplement', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, linkedMissingCollision, linkedSHA2, len(linkedBytes2)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-03-managed', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID, managedRel, managedSHA, len(managedBytes)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-04-managed-missing', ?, 'supplement', 'managed', ?, 'application/pdf', ?, 12, 1000, 'ok', 1000)
		`, paperID, missingRel, managedSHA)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	bakDir := filepath.Join(t.TempDir(), "bak-collision")
	if _, err := db.Backup(ctx, BackupOptions{
		DestDir:       bakDir,
		LibraryDir:    srcLib,
		IncludeLinked: true,
	}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	_ = db.Close()

	dstData := filepath.Join(t.TempDir(), "dst-data")
	dstLib := filepath.Join(t.TempDir(), "dst-lib")
	if err := Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: dstLib}); err != nil {
		t.Fatalf("Restore failed on managed/linked name collision: %v", err)
	}

	rdb, err := Open(ctx, dstData, Options{})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	defer rdb.Close()

	var pLinked1, pLinked2, pManaged, pMissing string
	if err := rdb.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = 'att-01-linked'`).Scan(&pLinked1); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = 'att-02-linked-vs-missing'`).Scan(&pLinked2); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = 'att-03-managed'`).Scan(&pManaged); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = 'att-04-managed-missing'`).Scan(&pMissing); err != nil {
		t.Fatal(err)
	}

	if pManaged != managedRel {
		t.Fatalf("managed path = %q, want %q", pManaged, managedRel)
	}
	if pLinked1 == managedRel {
		t.Fatalf("linked-as-managed collided with managed path %q", managedRel)
	}
	if pLinked2 == missingRel {
		t.Fatalf("linked-as-managed collided with missing managed path %q", missingRel)
	}
	if pMissing != missingRel {
		t.Fatalf("missing managed path = %q, want %q", pMissing, missingRel)
	}
}

func TestRestoreRejectsStaleDatabaseSidecarFiles(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()

	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	bakDir := filepath.Join(t.TempDir(), "bak-sidecar")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: bakDir, LibraryDir: srcLib}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	_ = db.Close()

	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		t.Run("stale"+suffix, func(t *testing.T) {
			dstData := t.TempDir()
			dstLib := filepath.Join(t.TempDir(), "lib")
			sidecar := filepath.Join(dstData, dbFileName+suffix)
			if err := os.WriteFile(sidecar, []byte("stale-sidecar"), 0o644); err != nil {
				t.Fatal(err)
			}
			err := Restore(ctx, bakDir, dstData, RestoreOptions{LibraryDir: dstLib})
			if err == nil {
				t.Fatalf("expected Restore to reject destination with leftover %s", dbFileName+suffix)
			}
			if !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("unexpected error for %s: %v", suffix, err)
			}
		})
	}
}

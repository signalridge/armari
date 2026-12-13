package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// seedManagedFile writes a managed file into libDir and its attachment row.
func seedManagedFile(t *testing.T, ctx context.Context, db *DB, libDir string, n int, content string) (attID, abs string) {
	t.Helper()
	paperID := "0193a7c2-0000-7000-8000-0000000000" + string(rune('a'+n)) + "0"
	attID = "att-m" + string(rune('a'+n))
	rel := "papers/" + paperShard(paperID) + "/" + paperID + "/p.pdf"
	abs = filepath.Join(libDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, ?, 'P', 1000, 1000)`, paperID, n+1); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`,
			attID, paperID, rel, hex.EncodeToString(sum[:]), len(content))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return attID, abs
}

// A managed file deleted before the backup is reported, not fatal, and the
// backup restores with the row marked missing (spec §13.2).
func TestBackupMissingManagedFileIsReportedAndRestores(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libDir := t.TempDir()
	goneID, goneAbs := seedManagedFile(t, ctx, db, libDir, 1, "%PDF-1.4 gone")
	keepID, _ := seedManagedFile(t, ctx, db, libDir, 2, "%PDF-1.4 keep")
	if err := os.Remove(goneAbs); err != nil {
		t.Fatal(err)
	}

	backupDir := filepath.Join(t.TempDir(), "bak")
	m, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !m.Verification.OK || m.Verification.Missing != 1 || m.Verification.Verified != 1 {
		t.Fatalf("verification = %+v, want OK with missing=1 verified=1", m.Verification)
	}
	var gone *BackupFile
	for i := range m.Files {
		if m.Files[i].AttachmentID == goneID {
			gone = &m.Files[i]
		}
	}
	if gone == nil || gone.Status != "missing" || gone.Copied {
		t.Fatalf("missing file entry = %+v", gone)
	}

	newData := filepath.Join(t.TempDir(), "data")
	newLib := filepath.Join(t.TempDir(), "lib")
	if err := Restore(ctx, backupDir, newData, RestoreOptions{LibraryDir: newLib}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rdb, err := Open(ctx, newData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	for id, want := range map[string]string{goneID: "missing", keepID: "ok"} {
		var st string
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT state FROM attachments WHERE id = ?", id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != want {
			t.Fatalf("restored %s state = %q, want %q", id, st, want)
		}
	}
}

// A file that is present in the backup but corrupted afterwards is still
// refused by Restore.
func TestRestoreRefusesCorruptedFileInBackupWithMissingEntries(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libDir := t.TempDir()
	_, goneAbs := seedManagedFile(t, ctx, db, libDir, 1, "%PDF-1.4 gone")
	keepID, _ := seedManagedFile(t, ctx, db, libDir, 2, "%PDF-1.4 keep")
	_ = os.Remove(goneAbs)

	backupDir := filepath.Join(t.TempDir(), "bak")
	m, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir})
	if err != nil || !m.Verification.OK {
		t.Fatalf("Backup = %+v, %v", m, err)
	}
	for _, f := range m.Files {
		if f.AttachmentID == keepID {
			if err := os.WriteFile(filepath.Join(backupDir, filepath.FromSlash(f.BackupPath)), []byte("tampered"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := Restore(ctx, backupDir, filepath.Join(t.TempDir(), "d"), RestoreOptions{LibraryDir: filepath.Join(t.TempDir(), "l")}); err == nil {
		t.Fatal("Restore accepted a corrupted present file")
	}
}

// A failure partway through a backup removes the folder this run created.
func TestBackupFailureRemovesCreatedFolder(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libDir := t.TempDir()
	seedManagedFile(t, ctx, db, libDir, 1, "%PDF-1.4 a")

	prev := backupStageHook
	backupStageHook = func(stage string) error {
		if stage == "after_snapshot" {
			return errors.New("injected failure")
		}
		return nil
	}
	defer func() { backupStageHook = prev }()

	parent := t.TempDir()
	dest := filepath.Join(parent, "armari-backup-x")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: dest, LibraryDir: libDir}); err == nil {
		t.Fatal("expected injected failure")
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial backup folder still exists: %v", err)
	}

	// A pre-existing destination is kept, only our output is removed.
	pre := filepath.Join(parent, "pre")
	if err := os.MkdirAll(pre, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(pre, "note.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Backup(ctx, BackupOptions{DestDir: pre, LibraryDir: libDir}); err == nil {
		t.Fatal("expected injected failure")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("pre-existing file removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pre, dbFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot left behind: %v", err)
	}
}

// An unusable destination (already holds a backup) is rejected without
// touching it.
func TestBackupRejectedDestinationIsNotCleaned(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dest := filepath.Join(t.TempDir(), "bak")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: dest, LibraryDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Backup(ctx, BackupOptions{DestDir: dest, LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("second backup into the same folder should fail")
	}
	if _, err := os.Stat(filepath.Join(dest, manifestFileName)); err != nil {
		t.Fatalf("existing backup was damaged: %v", err)
	}
}

// A file whose bytes changed on disk is copied and reported as changed; the
// backup succeeds and restore sets the row to changed, keeping the copied bytes.
func TestBackupChangedFileIsReportedAndRestores(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libDir := t.TempDir()
	id, abs := seedManagedFile(t, ctx, db, libDir, 1, "%PDF-1.4 orig")
	if err := os.WriteFile(abs, []byte("%PDF-1.4 edited by user"), 0o644); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(t.TempDir(), "bak")
	m, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	f := m.Files[0]
	if !m.Verification.OK || m.Verification.Changed != 1 || f.Status != "changed" || f.ActualSHA256 == "" || f.ActualSHA256 == f.ExpectedSHA256 {
		t.Fatalf("manifest = %+v / %+v", m.Verification, f)
	}
	newData := filepath.Join(t.TempDir(), "data")
	newLib := filepath.Join(t.TempDir(), "lib")
	if err := Restore(ctx, backupDir, newData, RestoreOptions{LibraryDir: newLib}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rdb, err := Open(ctx, newData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	var st, rel string
	if err := rdb.Reader().QueryRowContext(ctx, "SELECT state, path FROM attachments WHERE id = ?", id).Scan(&st, &rel); err != nil {
		t.Fatal(err)
	}
	if st != "changed" {
		t.Fatalf("state = %q, want changed", st)
	}
	got, err := os.ReadFile(filepath.Join(newLib, filepath.FromSlash(rel)))
	if err != nil || string(got) != "%PDF-1.4 edited by user" {
		t.Fatalf("restored bytes = %q, %v", got, err)
	}
}

func seedLinkedFile(t *testing.T, ctx context.Context, db *DB, n int, content string) (id, abs string) {
	t.Helper()
	paperID := "0193a7c2-0000-7000-8000-0000000001" + string(rune('a'+n)) + "0"
	id = "att-l" + string(rune('a'+n))
	abs = filepath.Join(t.TempDir(), "ext.pdf")
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, ?, 'L', 1000, 1000)`, paperID, 50+n); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`,
			id, paperID, abs, hex.EncodeToString(sum[:]), len(content))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id, abs
}

// Destination-side errors (even ENOENT) are real errors, never "missing".
func TestBackupDestinationErrorIsNotMissing(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libDir := t.TempDir()
	seedManagedFile(t, ctx, db, libDir, 1, "%PDF-1.4 a")
	prev := testBackupCopyFn
	testBackupCopyFn = func(string) error { return &fs.PathError{Op: "rename", Path: "dest", Err: fs.ErrNotExist} }
	defer func() { testBackupCopyFn = prev }()

	m, err := db.Backup(ctx, BackupOptions{DestDir: filepath.Join(t.TempDir(), "bak"), LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	if m.Verification.OK || m.Verification.Errors != 1 || m.Verification.Missing != 0 || m.Files[0].Status != "error" {
		t.Fatalf("verification = %+v files = %+v, want one error and no missing", m.Verification, m.Files)
	}
}

// When every managed file is missing the backup fails and its folder is removed.
func TestBackupAllManagedFilesMissingFails(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, a := seedManagedFile(t, ctx, db, t.TempDir(), 1, "%PDF-1.4 a")
	_ = a
	dest := filepath.Join(t.TempDir(), "bak")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: dest, LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("expected failure when every managed file is missing")
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("folder left behind: %v", err)
	}
}

// An existing destination is refused and left untouched; a backup that fails
// after creating its folder removes it.
func TestBackupRefusesExistingDestinationUntouched(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dest := t.TempDir()
	keep := filepath.Join(dest, "files", "mine.txt")
	if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Backup(ctx, BackupOptions{DestDir: dest, LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("expected refusal of an existing destination")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("existing folder touched: %v", err)
	}
}

// A library whose only managed file is already marked missing backs up fine;
// when every file expected to be present fails to open, the backup fails.
func TestBackupAllMissingRule(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, abs := seedManagedFile(t, ctx, db, t.TempDir(), 1, "%PDF-1.4 a")
	_ = os.Remove(abs)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE attachments SET state = 'missing' WHERE id = ?", id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	m, err := db.Backup(ctx, BackupOptions{DestDir: filepath.Join(t.TempDir(), "bak"), LibraryDir: t.TempDir()})
	if err != nil || !m.Verification.OK || m.Verification.Missing != 1 {
		t.Fatalf("already-missing-only library: %+v, %v", m, err)
	}

	// Add an expected-present file that also fails to open: now it must fail.
	seedManagedFile(t, ctx, db, t.TempDir(), 2, "%PDF-1.4 b")
	dest := filepath.Join(t.TempDir(), "bak2")
	if _, err := db.Backup(ctx, BackupOptions{DestDir: dest, LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("expected failure when every expected-present file is unreachable")
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("folder left behind: %v", err)
	}
}

// Linked files (IncludeLinked) that are missing or changed are reported and
// restore sets the matching row states; a manifest whose counts disagree with
// its entries is refused.
func TestBackupLinkedMissingAndChangedRestore(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libDir := t.TempDir()
	seedManagedFile(t, ctx, db, libDir, 1, "%PDF-1.4 m")
	goneID, goneAbs := seedLinkedFile(t, ctx, db, 1, "%PDF-1.4 gone")
	chgID, chgAbs := seedLinkedFile(t, ctx, db, 2, "%PDF-1.4 chg")
	if err := os.Remove(goneAbs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chgAbs, []byte("%PDF-1.4 chg edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(t.TempDir(), "bak")
	m, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir, IncludeLinked: true})
	if err != nil || !m.Verification.OK || m.Verification.Missing != 1 || m.Verification.Changed != 1 {
		t.Fatalf("Backup = %+v, %v", m, err)
	}
	newData := filepath.Join(t.TempDir(), "data")
	if err := Restore(ctx, backupDir, newData, RestoreOptions{LibraryDir: filepath.Join(t.TempDir(), "lib")}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rdb, err := Open(ctx, newData, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	for id, want := range map[string]string{goneID: "missing", chgID: "changed"} {
		var st string
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT state FROM attachments WHERE id = ?", id).Scan(&st); err != nil || st != want {
			t.Fatalf("%s state = %q (%v), want %q", id, st, err, want)
		}
	}

	for name, mutate := range map[string]func(*Manifest){
		"missing count": func(m *Manifest) { m.Verification.Missing = 0 },
		"changed count": func(m *Manifest) { m.Verification.Changed = 0 },
	} {
		bad := cloneBackupManifest(t, backupDir, mutate)
		if err := Restore(ctx, bad, filepath.Join(t.TempDir(), "d"), RestoreOptions{LibraryDir: filepath.Join(t.TempDir(), "l")}); err == nil {
			t.Fatalf("%s: Restore accepted a manifest whose counts disagree with its entries", name)
		}
	}
}

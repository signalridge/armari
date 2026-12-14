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
	"path/filepath"
	"testing"
)

func TestBackupAndRestoreConfinePathsWithRootAndValidateIDs(t *testing.T) {
	ctx := context.Background()

	// 1. Symlink inside LibraryDir pointing outside LibraryDir must be rejected by Backup.
	outsideDir := t.TempDir()
	secretBytes := []byte("%PDF-1.4\nsecret-outside-library\n")
	secretFile := filepath.Join(outsideDir, "secret.pdf")
	if err := os.WriteFile(secretFile, secretBytes, 0o644); err != nil {
		t.Fatalf("WriteFile secret: %v", err)
	}
	secretSum := sha256.Sum256(secretBytes)
	secretSHA := hex.EncodeToString(secretSum[:])

	dataDir1 := t.TempDir()
	libDir1 := t.TempDir()
	paperID1 := "0193a7c2-0000-7000-8000-000000000014"
	relEscape := "papers/14/" + paperID1 + "/escape.pdf"
	escapePath := filepath.Join(libDir1, filepath.FromSlash(relEscape))
	if err := os.MkdirAll(filepath.Dir(escapePath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Symlink(secretFile, escapePath); err != nil {
		t.Skipf("symlinks not supported in test environment: %v", err)
	}

	db1, err := Open(ctx, dataDir1, Options{})
	if err != nil {
		t.Fatalf("Open db1: %v", err)
	}
	if err := db1.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Symlink Escape', 1000, 1000)
		`, paperID1); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-esc', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID1, relEscape, secretSHA, len(secretBytes))
		return err
	}); err != nil {
		db1.Close()
		t.Fatalf("seed db1: %v", err)
	}
	backupDir1 := filepath.Join(t.TempDir(), "backup1")
	m1, err := db1.Backup(ctx, BackupOptions{DestDir: backupDir1, LibraryDir: libDir1})
	_ = db1.Close()
	if err != nil {
		t.Fatalf("Backup db1: %v", err)
	}
	if m1.Verification.OK || m1.Verification.Errors == 0 {
		t.Fatalf("expected Backup to reject symlink escaping LibraryDir, got %+v", m1.Verification)
	}
	if _, err := os.Stat(filepath.Join(backupDir1, "files", "managed", filepath.FromSlash(relEscape))); err == nil {
		t.Fatalf("escaped file should not have been copied into backup")
	}

	// 2. Malicious attachments.id on linked + IncludeLinked must be rejected and not escape files/linked/.
	dataDir2 := t.TempDir()
	libDir2 := t.TempDir()
	externalPDF := filepath.Join(t.TempDir(), "ext-valid.pdf")
	extBytes := []byte("%PDF-1.4\nvalid-external-linked\n")
	if err := os.WriteFile(externalPDF, extBytes, 0o644); err != nil {
		t.Fatalf("WriteFile ext: %v", err)
	}
	extSum := sha256.Sum256(extBytes)
	extSHA := hex.EncodeToString(extSum[:])

	db2, err := Open(ctx, dataDir2, Options{})
	if err != nil {
		t.Fatalf("Open db2: %v", err)
	}
	if err := db2.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES ('0193a7c2-0000-7000-8000-000000000024', 1, 'Bad Att ID', 1000, 1000)
		`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('../../escaped-id', '0193a7c2-0000-7000-8000-000000000024', 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, externalPDF, extSHA, len(extBytes))
		return err
	}); err != nil {
		db2.Close()
		t.Fatalf("seed db2: %v", err)
	}
	backupDir2 := filepath.Join(t.TempDir(), "backup2")
	m2, err := db2.Backup(ctx, BackupOptions{DestDir: backupDir2, LibraryDir: libDir2, IncludeLinked: true})
	_ = db2.Close()
	if err != nil {
		t.Fatalf("Backup db2: %v", err)
	}
	if m2.Verification.OK || m2.Verification.Errors == 0 {
		t.Fatalf("expected Backup to reject path-traversal attachment ID, got %+v", m2.Verification)
	}
	if _, err := os.Stat(filepath.Join(backupDir2, "escaped-id")); err == nil {
		t.Fatalf("path-traversal attachment ID wrote outside files/linked")
	}

	// 3. Valid backup -> Restore must reject symlink escaping target LibraryDir and symlink escaping backupDir.
	dataDir3 := t.TempDir()
	libDir3 := t.TempDir()
	paperID3 := "0193a7c2-0000-7000-8000-000000000015"
	relValid := "papers/15/" + paperID3 + "/paper.pdf"
	absValid := filepath.Join(libDir3, filepath.FromSlash(relValid))
	if err := os.MkdirAll(filepath.Dir(absValid), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(absValid, extBytes, 0o644); err != nil {
		t.Fatalf("WriteFile absValid: %v", err)
	}
	db3, err := Open(ctx, dataDir3, Options{})
	if err != nil {
		t.Fatalf("Open db3: %v", err)
	}
	if err := db3.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Valid Paper', 1000, 1000)
		`, paperID3); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-valid', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, paperID3, relValid, extSHA, len(extBytes))
		return err
	}); err != nil {
		db3.Close()
		t.Fatalf("seed db3: %v", err)
	}
	backupDir3 := filepath.Join(t.TempDir(), "backup3")
	m3, err := db3.Backup(ctx, BackupOptions{DestDir: backupDir3, LibraryDir: libDir3})
	_ = db3.Close()
	if err != nil || !m3.Verification.OK {
		t.Fatalf("Backup db3 failed: err=%v verification=%+v", err, m3.Verification)
	}

	// 3a. Target LibraryDir contains symlink "papers/15" pointing to outsideTargetDir.
	targetLibEsc := t.TempDir()
	outsideTargetDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(targetLibEsc, "papers"), 0o755); err != nil {
		t.Fatalf("MkdirAll papers: %v", err)
	}
	if err := os.Symlink(outsideTargetDir, filepath.Join(targetLibEsc, "papers", "15")); err != nil {
		t.Fatalf("Symlink targetLibEsc: %v", err)
	}
	if err := Restore(ctx, backupDir3, filepath.Join(t.TempDir(), "restored-esc-lib"), RestoreOptions{
		LibraryDir: targetLibEsc,
	}); err == nil {
		t.Fatal("expected Restore to reject symlink escaping target LibraryDir")
	}
	outsideEntries, err := os.ReadDir(outsideTargetDir)
	if err != nil {
		t.Fatalf("ReadDir outsideTargetDir: %v", err)
	}
	if len(outsideEntries) != 0 {
		t.Fatalf("Restore wrote outside target LibraryDir through symlink: %v", outsideEntries)
	}

	// 3b. BackupDir contains symlink pointing outside BackupDir to matching bytes.
	backedFile := filepath.Join(backupDir3, "files", "managed", filepath.FromSlash(relValid))
	if err := os.Remove(backedFile); err != nil {
		t.Fatalf("Remove backedFile: %v", err)
	}
	outsideBackupSrc := filepath.Join(t.TempDir(), "outside-backup.pdf")
	if err := os.WriteFile(outsideBackupSrc, extBytes, 0o644); err != nil {
		t.Fatalf("WriteFile outsideBackupSrc: %v", err)
	}
	if err := os.Symlink(outsideBackupSrc, backedFile); err != nil {
		t.Fatalf("Symlink backedFile: %v", err)
	}
	if err := Restore(ctx, backupDir3, filepath.Join(t.TempDir(), "restored-esc-bkp"), RestoreOptions{
		LibraryDir: t.TempDir(),
	}); err == nil {
		t.Fatal("expected Restore to reject symlink escaping backupDir")
	}

	// 3c. Path-component validation on paper_id in allocateManagedPathInRoot.
	badLibRoot, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer badLibRoot.Close()
	for _, badID := range []string{"", ".", "..", "../evil", "a/b", `a\b`, "bad:id"} {
		if _, err := allocateManagedPathInRoot(badLibRoot, badID, "paper.pdf"); err == nil {
			t.Fatalf("expected allocateManagedPathInRoot to reject %q", badID)
		}
	}
}

func TestRestoreVerifiesManifestAgainstSnapshotDB(t *testing.T) {
	ctx := context.Background()

	// Helper to clone a backup directory and mutate its manifest.json.
	cloneBackupWithManifest := func(t *testing.T, srcDir string, mutate func(*Manifest)) string {
		t.Helper()
		dstDir := filepath.Join(t.TempDir(), "backup-clone")
		if err := os.CopyFS(dstDir, os.DirFS(srcDir)); err != nil {
			t.Fatalf("CopyFS: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dstDir, manifestFileName))
		if err != nil {
			t.Fatalf("ReadFile manifest: %v", err)
		}
		var m Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("Unmarshal manifest: %v", err)
		}
		mutate(&m)
		out, err := json.MarshalIndent(&m, "", "  ")
		if err != nil {
			t.Fatalf("MarshalIndent manifest: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dstDir, manifestFileName), out, 0o644); err != nil {
			t.Fatalf("WriteFile manifest: %v", err)
		}
		return dstDir
	}

	// Build a clean backup with 2 managed attachments + 2 remote attachments (managed + linked).
	dataDir := t.TempDir()
	libDir := t.TempDir()
	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	p1 := "0193a7c2-0000-7000-8000-000000000031"
	p2 := "0193a7c2-0000-7000-8000-000000000032"
	p3 := "0193a7c2-0000-7000-8000-000000000033"
	p4 := "0193a7c2-0000-7000-8000-000000000034"

	writeManaged := func(paperID, name string, data []byte) (string, string) {
		rel := "papers/" + paperShard(paperID) + "/" + paperID + "/" + name
		abs := filepath.Join(libDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		sum := sha256.Sum256(data)
		return rel, hex.EncodeToString(sum[:])
	}

	b1 := []byte("%PDF-1.4\nmanaged-1\n")
	b2 := []byte("%PDF-1.4\nmanaged-2\n")
	rel1, sha1 := writeManaged(p1, "a1.pdf", b1)
	rel2, sha2 := writeManaged(p2, "a2.pdf", b2)
	remoteSum := sha256.Sum256([]byte("%PDF-1.4\nremote\n"))
	remoteSHA := hex.EncodeToString(remoteSum[:])

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for i, pid := range []string{p1, p2, p3, p4} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers(id, seq, title, added_at, updated_at)
				VALUES (?, ?, ?, 1000, 1000)
			`, pid, i+1, fmt.Sprintf("Paper %d", i+1)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES
				('att-1', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000),
				('att-2', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000),
				('att-remote-m', ?, 'main', 'managed', ?, 'application/pdf', ?, 16, 1000, 'remote', 1000),
				('att-remote-l', ?, 'main', 'linked', '/nonexistent/remote.pdf', 'application/pdf', ?, 16, 1000, 'remote', 1000)
		`, p1, rel1, sha1, len(b1), p2, rel2, sha2, len(b2), p3, "papers/33/"+p3+"/remote.pdf", remoteSHA, p4, remoteSHA); err != nil {
			return err
		}
		return nil
	}); err != nil {
		db.Close()
		t.Fatalf("seed db: %v", err)
	}

	backupDir := filepath.Join(t.TempDir(), "backup-valid")
	manifest, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir})
	_ = db.Close()
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !manifest.Verification.OK || manifest.Verification.Verified != 2 || manifest.Verification.RecordedOnly != 2 {
		t.Fatalf("unexpected verification summary: %+v", manifest.Verification)
	}

	// 1. Valid backup with remote attachments must restore and preserve state='remote'.
	restoredRemoteData := filepath.Join(t.TempDir(), "restored-remote-data")
	restoredRemoteLib := filepath.Join(t.TempDir(), "restored-remote-lib")
	if err := Restore(ctx, backupDir, restoredRemoteData, RestoreOptions{LibraryDir: restoredRemoteLib}); err != nil {
		t.Fatalf("Restore valid backup with remote attachments: %v", err)
	}
	rdb, err := Open(ctx, restoredRemoteData, Options{})
	if err != nil {
		t.Fatalf("Open restoredRemoteData: %v", err)
	}
	for _, id := range []string{"att-remote-m", "att-remote-l"} {
		var st string
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT state FROM attachments WHERE id = ?", id).Scan(&st); err != nil {
			rdb.Close()
			t.Fatalf("query %s state: %v", id, err)
		}
		if st != "remote" {
			rdb.Close()
			t.Fatalf("%s state after restore = %q, want remote", id, st)
		}
	}
	_ = rdb.Close()

	// 2. Omitted attachment in manifest.Files must be rejected.
	omittedDir := cloneBackupWithManifest(t, backupDir, func(m *Manifest) {
		var kept []BackupFile
		for _, f := range m.Files {
			if f.AttachmentID != "att-2" {
				kept = append(kept, f)
			}
		}
		m.Files = kept
		m.Verification.Total = len(kept)
		m.Verification.Verified = 1
		m.Verification.RecordedOnly = 2
		m.Verification.OK = true
	})
	if err := Restore(ctx, omittedDir, filepath.Join(t.TempDir(), "d-omit"), RestoreOptions{LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("expected Restore to reject manifest omitting an attachment present in snapshot DB")
	}

	// 3. Duplicate attachment ID in manifest.Files must be rejected.
	dupDir := cloneBackupWithManifest(t, backupDir, func(m *Manifest) {
		var first BackupFile
		for _, f := range m.Files {
			if f.AttachmentID == "att-1" {
				first = f
				break
			}
		}
		m.Files = append(m.Files, first)
		m.Verification.Total = len(m.Files)
		m.Verification.Verified = 3
		m.Verification.OK = true
	})
	if err := Restore(ctx, dupDir, filepath.Join(t.TempDir(), "d-dup"), RestoreOptions{LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("expected Restore to reject manifest with duplicate attachment ID")
	}

	// 4. Tampered attachment metadata (size/sha/path/copied=false on managed) must be rejected.
	mismatchPathDir := cloneBackupWithManifest(t, backupDir, func(m *Manifest) {
		for i := range m.Files {
			if m.Files[i].AttachmentID == "att-1" {
				m.Files[i].Copied = false
				m.Files[i].Status = "recorded_only"
				m.Files[i].BackupPath = ""
				m.Verification.Verified = 1
				m.Verification.RecordedOnly = 3
			}
		}
	})
	if err := Restore(ctx, mismatchPathDir, filepath.Join(t.TempDir(), "d-notcopied"), RestoreOptions{LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("expected Restore to reject non-remote managed attachment marked Copied=false")
	}

	mismatchSizeDir := cloneBackupWithManifest(t, backupDir, func(m *Manifest) {
		for i := range m.Files {
			if m.Files[i].AttachmentID == "att-1" {
				m.Files[i].ExpectedSize++
			}
		}
	})
	if err := Restore(ctx, mismatchSizeDir, filepath.Join(t.TempDir(), "d-size"), RestoreOptions{LibraryDir: t.TempDir()}); err == nil {
		t.Fatal("expected Restore to reject attachment size mismatch between manifest and snapshot DB")
	}

	// 5. Schema fingerprint / version mismatch between manifest and snapshot DB must be rejected.
	nextSQL := defaultInitSQL(t) + "\nCREATE TABLE next_check (id INTEGER PRIMARY KEY);\n"
	fsNext := initSQLWithBody(nextSQL)
	nextDataDir := t.TempDir()
	dbNext, err := Open(ctx, nextDataDir, Options{Migrations: fsNext})
	if err != nil {
		t.Fatalf("Open next schema: %v", err)
	}
	nextBackupDir := filepath.Join(t.TempDir(), "next-bkp")
	if _, err := dbNext.Backup(ctx, BackupOptions{DestDir: nextBackupDir, LibraryDir: t.TempDir()}); err != nil {
		dbNext.Close()
		t.Fatalf("Backup next schema: %v", err)
	}
	_ = dbNext.Close()

	baseFP, err := InitSchemaFingerprint()
	if err != nil {
		t.Fatalf("InitSchemaFingerprint: %v", err)
	}

	// 5a. Manifest claims baseFP while snapshot DB has nextFP (with fsNext Migrations) -> ErrSchemaMismatch.
	spoofedFPDir := cloneBackupWithManifest(t, nextBackupDir, func(m *Manifest) {
		m.SchemaFingerprint = baseFP
	})
	if err := Restore(ctx, spoofedFPDir, filepath.Join(t.TempDir(), "d-fp-mismatch"), RestoreOptions{
		LibraryDir: t.TempDir(),
		Migrations: fsNext,
	}); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("expected ErrSchemaMismatch for manifest vs expected/snapshot fingerprint, got %v", err)
	}

	// 5b. Manifest claims baseFP while snapshot DB has nextFP (with default binary) -> ErrSchemaMismatch
	// (even though manifest.SchemaFingerprint matches default binary!).
	if err := Restore(ctx, spoofedFPDir, filepath.Join(t.TempDir(), "d-fp-spoofed"), RestoreOptions{
		LibraryDir: t.TempDir(),
	}); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("expected ErrSchemaMismatch when snapshot DB fingerprint != expected despite spoofed manifest, got %v", err)
	}
}

func TestRestoreStagingAndRetryAfterInterruptions(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()

	db, err := Open(ctx, srcData, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	p1 := "0193a7c2-0000-7000-8000-000000000041"
	p2 := "0193a7c2-0000-7000-8000-000000000042"
	p3 := "0193a7c2-0000-7000-8000-000000000043"
	b1 := []byte("%PDF-1.4\nmanaged-b2-1\n")
	b2 := []byte("%PDF-1.4\nmanaged-b2-2\n")
	b3 := []byte("%PDF-1.4\nlinked-b2-3\n")

	rel1 := "papers/41/" + p1 + "/m1.pdf"
	rel2 := "papers/42/" + p2 + "/m2.pdf"
	for _, item := range []struct {
		rel  string
		data []byte
	}{{rel1, b1}, {rel2, b2}} {
		abs := filepath.Join(srcLib, filepath.FromSlash(item.rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(abs, item.data, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	linkedSrc := filepath.Join(t.TempDir(), "ext-b2.pdf")
	if err := os.WriteFile(linkedSrc, b3, 0o644); err != nil {
		t.Fatalf("WriteFile linkedSrc: %v", err)
	}
	sumHex := func(d []byte) string {
		s := sha256.Sum256(d)
		return hex.EncodeToString(s[:])
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for i, pid := range []string{p1, p2, p3} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers(id, seq, title, added_at, updated_at)
				VALUES (?, ?, ?, 1000, 1000)
			`, pid, i+1, fmt.Sprintf("B2 Paper %d", i+1)); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES
				('att-b2-1', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000),
				('att-b2-2', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000),
				('att-b2-3', ?, 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, p1, rel1, sumHex(b1), len(b1), p2, rel2, sumHex(b2), len(b2), p3, linkedSrc, sumHex(b3), len(b3))
		return err
	}); err != nil {
		db.Close()
		t.Fatalf("seed db: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "b2-backup")
	if _, err := db.Backup(ctx, BackupOptions{
		DestDir:       backupDir,
		LibraryDir:    srcLib,
		IncludeLinked: true,
	}); err != nil {
		db.Close()
		t.Fatalf("Backup: %v", err)
	}
	_ = db.Close()

	// Interrupt mid-attachment by temporarily blocking rel2's destination, then clear block and retry.
	dstData := filepath.Join(t.TempDir(), "dst-data")
	dstLib := filepath.Join(t.TempDir(), "dst-lib")
	t.Setenv("ARMARI_DATA_DIR", filepath.Join(t.TempDir(), "unused-active-data"))
	t.Setenv("ARMARI_LIBRARY_DIR", "")
	blocker := filepath.Join(dstLib, filepath.FromSlash(rel2))
	if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
		t.Fatalf("MkdirAll blocker: %v", err)
	}
	if err := os.WriteFile(blocker, []byte("temporary-blocker"), 0o644); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	if err := Restore(ctx, backupDir, dstData, RestoreOptions{LibraryDir: dstLib}); err == nil {
		t.Fatal("expected Restore to fail when att-b2-2 destination has conflicting file")
	}
	if _, err := os.Stat(filepath.Join(dstData, dbFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("half-restored armari.db must not be published at final path after failure (stat err=%v)", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatalf("Remove blocker: %v", err)
	}
	if err := Restore(ctx, backupDir, dstData, RestoreOptions{LibraryDir: dstLib}); err != nil {
		t.Fatalf("retry Restore failed: %v", err)
	}

	// Deterministic interruption at each stage: after DB staged, mid-attachment copy, before metadata commit.
	for _, stopStage := range []string{"after_db_staged", "after_attachment:1", "before_metadata_commit"} {
		t.Run(stopStage, func(t *testing.T) {
			dData := filepath.Join(t.TempDir(), "data")
			dLib := filepath.Join(t.TempDir(), "lib")

			restoreStageHook = func(stage string) error {
				if stage == stopStage {
					return fmt.Errorf("injected interruption at %s", stage)
				}
				return nil
			}
			err := Restore(ctx, backupDir, dData, RestoreOptions{LibraryDir: dLib})
			restoreStageHook = nil
			if err == nil {
				t.Fatalf("expected interrupted restore at %s to return error", stopStage)
			}
			if _, err := os.Stat(filepath.Join(dData, dbFileName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("armari.db must not exist after interruption at %s (stat err=%v)", stopStage, err)
			}

			// Retry the exact same command without hooks.
			if err := Restore(ctx, backupDir, dData, RestoreOptions{LibraryDir: dLib}); err != nil {
				t.Fatalf("retry after %s failed: %v", stopStage, err)
			}
			if _, err := os.Stat(filepath.Join(dData, restoreStagingDirName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staging dir should be removed after successful retry, got err=%v", err)
			}

			rdb, err := Open(ctx, dData, Options{})
			if err != nil {
				t.Fatalf("Open restored db after %s: %v", stopStage, err)
			}
			defer rdb.Close()

			var count int
			if err := rdb.Reader().QueryRowContext(ctx, "SELECT count(*) FROM attachments WHERE state = 'ok' AND link_mode = 'managed'").Scan(&count); err != nil {
				t.Fatalf("count attachments: %v", err)
			}
			if count != 3 {
				t.Fatalf("managed ok attachments = %d, want 3", count)
			}

			// Verify linked attachment converted to managed has no duplicate -2 file in dLib.
			var linkedRel string
			if err := rdb.Reader().QueryRowContext(ctx, "SELECT path FROM attachments WHERE id = 'att-b2-3'").Scan(&linkedRel); err != nil {
				t.Fatalf("query att-b2-3 path: %v", err)
			}
			entries, err := os.ReadDir(filepath.Dir(filepath.Join(dLib, filepath.FromSlash(linkedRel))))
			if err != nil {
				t.Fatalf("ReadDir converted linked paper dir: %v", err)
			}
			if len(entries) != 1 {
				t.Fatalf("expected exactly 1 file in converted linked dir (no duplicate -2 file), got %d", len(entries))
			}
		})
	}
}

package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

func b1SamplePDFBytes() []byte {
	return []byte("%PDF-1.7\n% B1 test PDF\n1 0 obj <<>> endobj\ntrailer <<>>\n%%EOF\n")
}

func b1SeedManagedPaper(t *testing.T, ctx context.Context, db *store.DB, libDir string, pdfBytes []byte) (string, *model.Attachment, string) {
	t.Helper()
	u, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	paperID := u.String()
	insertTestPaper(t, db, paperID, 1, nil)

	srcDir := t.TempDir()
	srcPDF := writeSampleFile(t, srcDir, "paper.pdf", pdfBytes)
	att, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: srcPDF,
		Meta: NameMeta{
			Creators: []model.Creator{{Family: "Ada", Role: "author"}},
			Year:     intPtr(2025),
			Title:    "Migration Safety",
		},
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	absPath, err := ResolvePath(*att, libDir)
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	return paperID, att, absPath
}

// K-01: Migrating to a case-alias of the same directory on a case-insensitive
// volume must not delete the sole managed PDF.
func TestB1_K01_MigrateToCaseAliasPreservesFile(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	baseDir := t.TempDir()
	oldLib := filepath.Join(baseDir, "library")
	newLib := filepath.Join(baseDir, "LIBRARY")
	if err := os.MkdirAll(oldLib, 0o755); err != nil {
		t.Fatal(err)
	}

	oldInfo, err := os.Stat(oldLib)
	if err != nil {
		t.Fatal(err)
	}
	newInfo, newStatErr := os.Stat(newLib)
	if newStatErr != nil || !os.SameFile(oldInfo, newInfo) {
		t.Skipf("filesystem is case-sensitive (%s): old/new are not aliases (stat err=%v)", runtime.GOOS, newStatErr)
	}

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	_, att, absOld := b1SeedManagedPaper(t, ctx, db, oldLib, b1SamplePDFBytes())

	committed := false
	if err := MigrateManagedLibraryFiles(ctx, db, oldLib, newLib, func() error {
		committed = true
		return nil
	}); err != nil {
		t.Fatalf("MigrateManagedLibraryFiles(alias): %v", err)
	}
	if !committed {
		t.Fatal("expected commitFn to be called")
	}

	absNew, err := ResolvePath(*att, newLib)
	if err != nil {
		t.Fatalf("ResolvePath(newLib): %v", err)
	}
	if _, err := os.Stat(absOld); err != nil {
		t.Fatalf("managed PDF missing at old path %q after case-alias migration: %v", absOld, err)
	}
	if _, err := os.Stat(absNew); err != nil {
		t.Fatalf("managed PDF missing at new path %q after case-alias migration: %v", absNew, err)
	}
}

// K-02: Migrating to a target library that already contains a different file at
// the same relative path must fail without overwriting it, and rollback (including
// commitFn failure) must never delete pre-existing target files.
func TestB1_K02_MigrateDoesNotOverwriteOrDeletePreexistingTargetFile(t *testing.T) {
	ctx := context.Background()
	db, oldLib := openTestDB(t)

	origBytes := b1SamplePDFBytes()
	_, att, absOld := b1SeedManagedPaper(t, ctx, db, oldLib, origBytes)

	newLib := t.TempDir()
	dstPath := filepath.Join(newLib, filepath.FromSlash(att.Path))
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		t.Fatal(err)
	}
	preexisting := []byte("%PDF-1.7\n% DIFFERENT PRE-EXISTING FILE\n")
	if err := os.WriteFile(dstPath, preexisting, 0o644); err != nil {
		t.Fatal(err)
	}

	// Case 1: Normal commitFn -> must refuse to overwrite pre-existing different file.
	err := MigrateManagedLibraryFiles(ctx, db, oldLib, newLib, func() error {
		t.Fatal("commitFn must not be called when target has conflicting file")
		return nil
	})
	if err == nil {
		t.Fatal("expected MigrateManagedLibraryFiles to fail when destination has different content")
	}

	gotDst, readErr := os.ReadFile(dstPath)
	if readErr != nil {
		t.Fatalf("pre-existing target file missing/unreadable after migration conflict: %v", readErr)
	}
	if !bytes.Equal(gotDst, preexisting) {
		t.Fatalf("pre-existing target file was overwritten: got %q, want %q", gotDst, preexisting)
	}
	if _, err := os.Stat(absOld); err != nil {
		t.Fatalf("source file %q missing after failed migration: %v", absOld, err)
	}

	// Case 2: Identical file already present in target + commitFn fails -> rollback must preserve pre-existing file.
	newLibReuse := t.TempDir()
	reuseDst := filepath.Join(newLibReuse, filepath.FromSlash(att.Path))
	if err := os.MkdirAll(filepath.Dir(reuseDst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reuseDst, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	commitErr := errors.New("injected settings save error")
	if err := MigrateManagedLibraryFiles(ctx, db, oldLib, newLibReuse, func() error {
		return commitErr
	}); !errors.Is(err, commitErr) {
		t.Fatalf("expected commitErr, got %v", err)
	}
	if gotReuse, err := os.ReadFile(reuseDst); err != nil || !bytes.Equal(gotReuse, origBytes) {
		t.Fatalf("pre-existing identical target file was damaged/deleted on rollback: err=%v", err)
	}
}

// I-02: While a backup holds the shared backup lock (after snapshot, before
// copying attachments), RenameByTemplate and RelinkAttachment must preserve the
// snapshot's source bytes until the backup releases, and clean up afterwards.
func TestB1_I02_RenameAndRelinkPreserveBytesDuringActiveBackup(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)

	pdf1 := b1SamplePDFBytes()
	_, att1, oldAbs1 := b1SeedManagedPaper(t, ctx, db, libDir, pdf1)
	oldRel1 := att1.Path

	u2, _ := uuid.NewV7()
	p2 := u2.String()
	insertTestPaper(t, db, p2, 2, nil)
	srcDir := t.TempDir()
	pdf2 := []byte("%PDF-1.7\n% Second PDF for relink\n")
	srcPDF2 := writeSampleFile(t, srcDir, "second.pdf", pdf2)
	att2, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    p2,
		Role:       RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: srcPDF2,
		Meta: NameMeta{
			Creators: []model.Creator{{Family: "Hopper", Role: "author"}},
			Year:     intPtr(2024),
			Title:    "Relink Target",
		},
	})
	if err != nil {
		t.Fatalf("Import att2: %v", err)
	}
	oldRel2 := att2.Path
	oldAbs2, err := ResolvePath(*att2, libDir)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an active backup holding the shared backup lock after taking its snapshot.
	bakLock, err := db.AcquireBackupLock()
	if err != nil {
		t.Fatalf("AcquireBackupLock: %v", err)
	}
	lockHeld := true
	defer func() {
		if lockHeld {
			_ = bakLock.Close()
		}
	}()

	renamed, err := RenameByTemplate(ctx, db, libDir, att1.ID, NameMeta{
		Creators: []model.Creator{{Family: "Turing", Role: "author"}},
		Year:     intPtr(1950),
		Title:    "Renamed During Backup",
	}, "")
	if err != nil {
		t.Fatalf("RenameByTemplate during backup: %v", err)
	}
	if renamed.Path == oldRel1 {
		t.Fatalf("expected renamed path to differ from %q", oldRel1)
	}
	newAbs1, err := ResolvePath(*renamed, libDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newAbs1); err != nil {
		t.Fatalf("new renamed file %q missing: %v", newAbs1, err)
	}
	if _, err := os.Stat(oldAbs1); err != nil {
		t.Fatalf("snapshot source file %q was removed during active backup: %v", oldAbs1, err)
	}

	newSrc2 := writeSampleFile(t, srcDir, "replacement.pdf", []byte("%PDF-1.7\n% Replacement content\n"))
	relinked, err := RelinkAttachment(ctx, db, libDir, att2.ID, newSrc2)
	if err != nil {
		t.Fatalf("RelinkAttachment during backup: %v", err)
	}
	if relinked.Path == oldRel2 {
		t.Fatalf("expected relinked path to differ from %q", oldRel2)
	}
	if _, err := os.Stat(oldAbs2); err != nil {
		t.Fatalf("snapshot relink source %q was removed during active backup: %v", oldAbs2, err)
	}

	// Release the backup lock and flush pending deletes; old paths must now be cleaned up,
	// while the new renamed/relinked files stay intact with valid SHA-256.
	if err := bakLock.Close(); err != nil {
		t.Fatalf("close backup lock: %v", err)
	}
	lockHeld = false

	if err := FlushPendingDeletes(ctx, db, libDir); err != nil {
		t.Fatalf("FlushPendingDeletes after backup: %v", err)
	}
	if _, err := os.Stat(oldAbs1); !os.IsNotExist(err) {
		t.Fatalf("expected old renamed file %q to be deleted after flush, stat err=%v", oldAbs1, err)
	}
	if _, err := os.Stat(oldAbs2); !os.IsNotExist(err) {
		t.Fatalf("expected old relinked file %q to be deleted after flush, stat err=%v", oldAbs2, err)
	}

	got1, err := os.ReadFile(newAbs1)
	if err != nil {
		t.Fatalf("ReadFile newAbs1: %v", err)
	}
	sum1 := sha256.Sum256(got1)
	if hex.EncodeToString(sum1[:]) != renamed.SHA256 {
		t.Fatalf("renamed file hash mismatch after old file cleanup")
	}
	newAbs2, err := ResolvePath(*relinked, libDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newAbs2); err != nil {
		t.Fatalf("relinked file %q missing after flush: %v", newAbs2, err)
	}
}

// K-01 (symlink alias, cross-platform): Migrating to a symlink pointing to the
// same directory must also be detected via os.SameFile and preserve files.
func TestB1_K01_MigrateSymlinkAliasPreservesFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks may require elevated privileges on Windows")
	}
	ctx := context.Background()
	dataDir := t.TempDir()
	parentDir := t.TempDir()
	oldLib := filepath.Join(parentDir, "real-lib")
	if err := os.MkdirAll(oldLib, 0o755); err != nil {
		t.Fatal(err)
	}
	linkLib := filepath.Join(parentDir, "alias-lib")
	if err := os.Symlink(oldLib, linkLib); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, _, absOld := b1SeedManagedPaper(t, ctx, db, oldLib, b1SamplePDFBytes())

	committed := false
	if err := MigrateManagedLibraryFiles(ctx, db, oldLib, linkLib, func() error {
		committed = true
		return nil
	}); err != nil {
		t.Fatalf("MigrateManagedLibraryFiles(symlink): %v", err)
	}
	if !committed {
		t.Fatal("expected commitFn to be called")
	}
	if _, err := os.Stat(absOld); err != nil {
		t.Fatalf("managed PDF missing at %q after symlink-alias migration: %v", absOld, err)
	}
}

// I-02: Case-only rename on a case-insensitive filesystem during backup must not
// queue the old-cased path in pending_file_deletes and delete the file on flush.
func TestB1_I02_CaseOnlyRenameDuringBackupDoesNotDeleteFileOnFlush(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)

	u, _ := uuid.NewV7()
	paperID := u.String()
	insertTestPaper(t, db, paperID, 1, nil)
	srcDir := t.TempDir()
	srcPDF := writeSampleFile(t, srcDir, "Paper.pdf", b1SamplePDFBytes())
	att, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: srcPDF,
		Meta: NameMeta{
			Creators: []model.Creator{{Family: "UpperCase", Role: "author"}},
			Year:     intPtr(2025),
			Title:    "CaseRename",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	bakLock, err := db.AcquireBackupLock()
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := RenameByTemplate(ctx, db, libDir, att.ID, NameMeta{
		Creators: []model.Creator{{Family: "uppercase", Role: "author"}},
		Year:     intPtr(2025),
		Title:    "caserename",
	}, "")
	if err != nil {
		_ = bakLock.Close()
		t.Fatalf("RenameByTemplate case-only: %v", err)
	}
	_ = bakLock.Close()

	if err := FlushPendingDeletes(ctx, db, libDir); err != nil {
		t.Fatalf("FlushPendingDeletes: %v", err)
	}
	absRenamed, err := ResolvePath(*renamed, libDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(absRenamed); err != nil {
		t.Fatalf("file %q was unexpectedly deleted after case-only rename + flush: %v", absRenamed, err)
	}
}

// I-02: PurgePaperAttachments participates in the maintenance lock protocol and
// refuses to delete rows or files while an active backup holds the shared lock.
func TestB1_I02_PurgePaperAttachmentsRespectsBackupLock(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)
	paperID, att, absPath := b1SeedManagedPaper(t, ctx, db, libDir, b1SamplePDFBytes())

	bakLock, err := db.AcquireBackupLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := PurgePaperAttachments(ctx, db, libDir, paperID); !errors.Is(err, store.ErrLockBusy) {
		_ = bakLock.Close()
		t.Fatalf("expected ErrLockBusy from PurgePaperAttachments during backup, got %v", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		_ = bakLock.Close()
		t.Fatalf("managed file %q was removed during active backup: %v", absPath, err)
	}
	if _, err := GetAttachment(ctx, db, att.ID); err != nil {
		_ = bakLock.Close()
		t.Fatalf("attachment row %q was deleted during active backup: %v", att.ID, err)
	}
	_ = bakLock.Close()

	if err := PurgePaperAttachments(ctx, db, libDir, paperID); err != nil {
		t.Fatalf("PurgePaperAttachments after backup released: %v", err)
	}
	if _, err := os.Stat(absPath); !os.IsNotExist(err) {
		t.Fatalf("expected managed file %q to be deleted after purge, stat err=%v", absPath, err)
	}
}

// F2: Pending deletes queued under oldRoot (e.g. from RenameByTemplate during
// backup) must be flushed against oldRoot and never carried over to delete an
// independent file at the same relative path in newRoot (both migrate & manual switch).
func TestF2_PendingDeletesDoNotLeakAcrossRootSwitch(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	oldRoot, newRoot := t.TempDir(), t.TempDir()
	_, att, oldAbs := b1SeedManagedPaper(t, ctx, db, oldRoot, b1SamplePDFBytes())
	oldRel := att.Path

	lock, err := db.AcquireBackupLock()
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := RenameByTemplate(ctx, db, oldRoot, att.ID, NameMeta{Title: "New title"}, "{title}")
	_ = lock.Close()
	if err != nil {
		t.Fatalf("RenameByTemplate during backup: %v", err)
	}

	// Place an unrelated independent file in newRoot at the old relative path.
	independentInNew := filepath.Join(newRoot, filepath.FromSlash(oldRel))
	if err := os.MkdirAll(filepath.Dir(independentInNew), 0o755); err != nil {
		t.Fatal(err)
	}
	independentBytes := []byte("%PDF-1.7\n% KEEP ME IN NEW ROOT\n")
	if err := os.WriteFile(independentInNew, independentBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := MigrateManagedLibraryFiles(ctx, db, oldRoot, newRoot, func() error { return nil }); err != nil {
		t.Fatalf("MigrateManagedLibraryFiles: %v", err)
	}

	// Old root's queued path must have been cleaned up and pending_file_deletes emptied.
	if _, err := os.Stat(oldAbs); !os.IsNotExist(err) {
		t.Fatalf("expected stale file in oldRoot %q to be removed, stat err=%v", oldAbs, err)
	}
	var n int
	if err := db.Reader().QueryRowContext(ctx, "SELECT count(*) FROM pending_file_deletes WHERE rel_path = ?", oldRel).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("old-root deletes carried into new root: %d", n)
	}

	// Flushing on newRoot afterwards must leave newRoot's independent file intact.
	if err := FlushPendingDeletes(ctx, db, newRoot); err != nil {
		t.Fatalf("FlushPendingDeletes(newRoot): %v", err)
	}
	got, err := os.ReadFile(independentInNew)
	if err != nil || !bytes.Equal(got, independentBytes) {
		t.Fatalf("independent file in newRoot was damaged/deleted: err=%v, bytes=%q", err, got)
	}
	// Migrated renamed file must exist in newRoot.
	newRenamedAbs, err := ResolvePath(*renamed, newRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newRenamedAbs); err != nil {
		t.Fatalf("migrated file missing in newRoot %q: %v", newRenamedAbs, err)
	}
}

// F2 (manual root switch): SwitchManagedLibraryFiles flushes oldRoot's
// pending_file_deletes against explicit oldRoot before verifying newRoot, leaving
// newRoot's independent files untouched, while VerifyManagedLibraryFiles refuses
// when pending_file_deletes is non-empty.
func TestF2_VerifyManagedLibraryFilesFlushesOldPendingDeletes(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	oldRoot, newRoot := t.TempDir(), t.TempDir()
	rawOld, _ := json.Marshal(oldRoot)
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('library_dir', ?)`, string(rawOld)); err != nil {
		t.Fatal(err)
	}

	_, att, oldAbs := b1SeedManagedPaper(t, ctx, db, oldRoot, b1SamplePDFBytes())
	oldRel := att.Path

	lock, err := db.AcquireBackupLock()
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := RenameByTemplate(ctx, db, oldRoot, att.ID, NameMeta{Title: "ManualSwitch"}, "{title}")
	_ = lock.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Manually copy renamed file to newRoot, plus an independent file at oldRel in newRoot.
	newRenamedAbs, err := ResolvePath(*renamed, newRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(newRenamedAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newRenamedAbs, b1SamplePDFBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	independentBytes := []byte("%PDF-1.7\n% KEEP INDEPENDENT FILE\n")
	independentInNew := filepath.Join(newRoot, filepath.FromSlash(oldRel))
	if err := os.WriteFile(independentInNew, independentBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := VerifyManagedLibraryFiles(ctx, db, newRoot); err == nil {
		t.Fatal("expected VerifyManagedLibraryFiles to refuse while pending_file_deletes is non-empty")
	}
	if err := SwitchManagedLibraryFiles(ctx, db, oldRoot, newRoot, LibraryMigrationHooks{}); err != nil {
		t.Fatalf("SwitchManagedLibraryFiles: %v", err)
	}
	if _, err := os.Stat(oldAbs); !os.IsNotExist(err) {
		t.Fatalf("expected oldRoot stale file %q to be deleted before manual switch, stat err=%v", oldAbs, err)
	}
	var n int
	if err := db.Reader().QueryRowContext(ctx, "SELECT count(*) FROM pending_file_deletes").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expected 0 pending_file_deletes after VerifyManagedLibraryFiles, got %d", n)
	}
	if err := FlushPendingDeletes(ctx, db, newRoot); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(independentInNew)
	if err != nil || !bytes.Equal(got, independentBytes) {
		t.Fatalf("independent file in newRoot was damaged: err=%v, bytes=%q", err, got)
	}
}

// F3 (files.MigrateManagedLibraryFiles side): When hardlinks are unsupported,
// publish must use atomic O_CREATE|O_EXCL without overwriting concurrent files,
// preserve rollback ownership, and reject non-unsupported errors directly.
func TestF3_MigrateWithoutHardlinkNeverOverwritesAndPreservesRollback(t *testing.T) {
	ctx := context.Background()
	db, oldRoot := openTestDB(t)
	origBytes := b1SamplePDFBytes()
	_, att, absOld := b1SeedManagedPaper(t, ctx, db, oldRoot, origBytes)

	prevLinkFn := testFilesPublishLinkFn
	defer func() { testFilesPublishLinkFn = prevLinkFn }()

	// 1. Concurrent conflicting file created when hardlink returns ErrUnsupported -> ErrAttachmentConflict, bytes preserved.
	newRoot1 := t.TempDir()
	concurrentDiff := []byte("%PDF-1.7\n% CONCURRENT DIFFERENT FILE\n")
	testFilesPublishLinkFn = func(root *os.Root, oldname, newname string) error {
		_ = root.WriteFile(newname, concurrentDiff, 0o644)
		return errors.ErrUnsupported
	}
	err := MigrateManagedLibraryFiles(ctx, db, oldRoot, newRoot1, func() error {
		t.Fatal("commitFn must not run on conflict")
		return nil
	})
	if !errors.Is(err, store.ErrAttachmentConflict) {
		t.Fatalf("expected ErrAttachmentConflict, got %v", err)
	}
	got1, rErr := os.ReadFile(filepath.Join(newRoot1, filepath.FromSlash(att.Path)))
	if rErr != nil || !bytes.Equal(got1, concurrentDiff) {
		t.Fatalf("concurrent conflicting file was overwritten or deleted: err=%v, got=%q", rErr, got1)
	}
	if _, statErr := os.Stat(absOld); statErr != nil {
		t.Fatalf("source file missing after failed migration: %v", statErr)
	}

	// 2. Concurrent identical file created during publish -> reused (not owned by rollback), so Commit error preserves it.
	newRoot2 := t.TempDir()
	testFilesPublishLinkFn = func(root *os.Root, oldname, newname string) error {
		_ = root.WriteFile(newname, origBytes, 0o644)
		return errors.ErrUnsupported
	}
	commitErr := errors.New("pre-commit abort")
	err = MigrateManagedLibraryFiles(ctx, db, oldRoot, newRoot2, func() error {
		return commitErr
	})
	if !errors.Is(err, commitErr) {
		t.Fatalf("expected commitErr, got %v", err)
	}
	if got2, rErr := os.ReadFile(filepath.Join(newRoot2, filepath.FromSlash(att.Path))); rErr != nil || !bytes.Equal(got2, origBytes) {
		t.Fatalf("reused concurrent identical file should NOT be deleted by rollback: err=%v", rErr)
	}

	// 3. Clean publish via O_CREATE|O_EXCL + pre-commit abort -> newly created file IS rolled back.
	newRoot3 := t.TempDir()
	testFilesPublishLinkFn = func(root *os.Root, oldname, newname string) error {
		return errors.ErrUnsupported
	}
	err = MigrateManagedLibraryFiles(ctx, db, oldRoot, newRoot3, func() error {
		return commitErr
	})
	if !errors.Is(err, commitErr) {
		t.Fatalf("expected commitErr, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(newRoot3, filepath.FromSlash(att.Path))); !os.IsNotExist(statErr) {
		t.Fatalf("newly created file should be rolled back on pre-commit failure, stat err=%v", statErr)
	}

	// 4. Non-unsupported link error (ErrPermission) must fail without falling back.
	newRoot4 := t.TempDir()
	testFilesPublishLinkFn = func(root *os.Root, oldname, newname string) error {
		return os.ErrPermission
	}
	err = MigrateManagedLibraryFiles(ctx, db, oldRoot, newRoot4, func() error { return nil })
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected ErrPermission without fallback, got %v", err)
	}
}

// F4: MigrateManagedLibraryFilesWithHooks separates Commit from VerifyEffectiveRoot
// and AfterCommit so post-commit failures never roll back target files, and
// old-root cleanup only occurs after effective root verification succeeds.
func TestF4_MigrationCommitAndPostCommitBoundaries(t *testing.T) {
	ctx := context.Background()
	db, oldRoot := openTestDB(t)
	origBytes := b1SamplePDFBytes()
	_, att, absOld := b1SeedManagedPaper(t, ctx, db, oldRoot, origBytes)

	// 1. Pre-commit failure: rolls back newly created files in newRoot and preserves oldRoot.
	newRootPre := t.TempDir()
	preErr := errors.New("db commit failed")
	afterCalled := false
	err := MigrateManagedLibraryFilesWithHooks(ctx, db, oldRoot, newRootPre, LibraryMigrationHooks{
		Commit: func() error { return preErr },
		AfterCommit: func() error {
			afterCalled = true
			return nil
		},
	})
	if !errors.Is(err, preErr) {
		t.Fatalf("pre-commit error = %v, want preErr", err)
	}
	if afterCalled {
		t.Fatal("AfterCommit must not run when Commit failed")
	}
	if _, statErr := os.Stat(filepath.Join(newRootPre, filepath.FromSlash(att.Path))); !os.IsNotExist(statErr) {
		t.Fatalf("expected newRootPre file to be rolled back on Commit error, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(absOld); statErr != nil {
		t.Fatalf("oldRoot file missing after Commit error: %v", statErr)
	}

	// 2. VerifyEffectiveRoot mismatch (e.g. env override still points to oldRoot):
	// both oldRoot and newRoot keep their copies, and AfterCommit is not run.
	newRootVerify := t.TempDir()
	err = MigrateManagedLibraryFilesWithHooks(ctx, db, oldRoot, newRootVerify, LibraryMigrationHooks{
		Commit: func() error { return nil },
		VerifyEffectiveRoot: func() (string, error) {
			return oldRoot, nil
		},
		AfterCommit: func() error {
			afterCalled = true
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "effective library directory") {
		t.Fatalf("expected effective root mismatch error, got %v", err)
	}
	if afterCalled {
		t.Fatal("AfterCommit must not run when VerifyEffectiveRoot fails")
	}
	if _, statErr := os.Stat(absOld); statErr != nil {
		t.Fatalf("oldRoot file must be retained when effective root mismatches: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(newRootVerify, filepath.FromSlash(att.Path))); statErr != nil {
		t.Fatalf("newRootVerify file must be preserved after Commit: %v", statErr)
	}

	// 3. Post-commit AfterCommit failure (e.g. searcher rebuild gets context.Canceled):
	// newRoot files MUST remain intact (never rolled back!) and oldRoot is cleaned up.
	newRootPost := t.TempDir()
	err = MigrateManagedLibraryFilesWithHooks(ctx, db, oldRoot, newRootPost, LibraryMigrationHooks{
		Commit: func() error { return nil },
		VerifyEffectiveRoot: func() (string, error) {
			return newRootPost, nil
		},
		AfterCommit: func() error {
			return context.Canceled
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from AfterCommit, got %v", err)
	}
	gotPost, rErr := os.ReadFile(filepath.Join(newRootPost, filepath.FromSlash(att.Path)))
	if rErr != nil || !bytes.Equal(gotPost, origBytes) {
		t.Fatalf("newRootPost file was rolled back/damaged on post-commit error: err=%v", rErr)
	}
	if _, statErr := os.Stat(absOld); !os.IsNotExist(statErr) {
		t.Fatalf("expected oldRoot file to be cleaned up after VerifyEffectiveRoot passed, stat err=%v", statErr)
	}
}

// Review-2 (Manual switch): When runtime effective oldRoot differs from DB
// settings.library_dir (e.g. oldRoot set via override while DB held newRoot),
// VerifyManagedLibraryFiles must not delete an independent file in newRoot.
func TestManualSwitchWithDivergentDBLibraryDir(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	oldRoot, newRoot := t.TempDir(), t.TempDir()
	rawTarget, _ := json.Marshal(newRoot)
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('library_dir', ?)`, string(rawTarget)); err != nil {
		t.Fatal(err)
	}

	_, att, _ := b1SeedManagedPaper(t, ctx, db, oldRoot, b1SamplePDFBytes())
	oldRel := att.Path

	lock, err := db.AcquireBackupLock()
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := RenameByTemplate(ctx, db, oldRoot, att.ID, NameMeta{Title: "ManualOverride"}, "{title}")
	_ = lock.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Manually place renamed file in newRoot, plus an independent file at oldRel in newRoot.
	newRenamedAbs, err := ResolvePath(*renamed, newRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(newRenamedAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newRenamedAbs, b1SamplePDFBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	independentBytes := []byte("%PDF-1.7\n% KEEP INDEPENDENT TARGET FILE\n")
	independentInNew := filepath.Join(newRoot, filepath.FromSlash(oldRel))
	if err := os.WriteFile(independentInNew, independentBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Calling VerifyManagedLibraryFiles without explicit oldRoot must refuse
	// rather than deleting independentInNew on newRoot.
	if err := VerifyManagedLibraryFiles(ctx, db, newRoot); err == nil {
		t.Fatal("expected VerifyManagedLibraryFiles to refuse when pending_file_deletes is non-empty")
	}

	got, rErr := os.ReadFile(independentInNew)
	if rErr != nil || !bytes.Equal(got, independentBytes) {
		t.Fatalf("manual switch removed/damaged pre-existing target file %q: err=%v, got=%q", independentInNew, rErr, got)
	}

	// Now run SwitchManagedLibraryFiles with the explicit oldRoot; it must hold
	// the trash purge lock across flushing oldRoot, verifying newRoot, Commit,
	// VerifyEffectiveRoot, and AfterCommit, while leaving independentInNew untouched.
	var steps []string
	err = SwitchManagedLibraryFiles(ctx, db, oldRoot, newRoot, LibraryMigrationHooks{
		Commit: func() error {
			steps = append(steps, "commit")
			// Trash purge lock is already held by SwitchManagedLibraryFiles;
			// FlushPendingDeletesLocked would block if called concurrently from outside,
			// and pending_file_deletes has already been flushed on oldRoot.
			var n int
			if qErr := db.Reader().QueryRowContext(ctx, "SELECT count(*) FROM pending_file_deletes").Scan(&n); qErr != nil {
				return qErr
			}
			if n != 0 {
				t.Fatalf("pending_file_deletes count before Commit = %d, want 0", n)
			}
			return nil
		},
		VerifyEffectiveRoot: func() (string, error) {
			steps = append(steps, "verify_effective")
			return newRoot, nil
		},
		AfterCommit: func() error {
			steps = append(steps, "after_commit")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("SwitchManagedLibraryFiles: %v", err)
	}
	if strings.Join(steps, ",") != "commit,verify_effective,after_commit" {
		t.Fatalf("hook call order = %v, want [commit verify_effective after_commit]", steps)
	}
	got, rErr = os.ReadFile(independentInNew)
	if rErr != nil || !bytes.Equal(got, independentBytes) {
		t.Fatalf("SwitchManagedLibraryFiles damaged independent target file %q: err=%v, got=%q", independentInNew, rErr, got)
	}
}

// Review-2 (F3 non-hardlink crash resume in MigrateManagedLibraryFilesWithHooks):
// When hardlinks fail with an unsupported error and publish claims an empty destination
// file via O_CREATE|O_EXCL before crashing prior to copying bytes, a resumed
// MigrateManagedLibraryFilesWithHooks must recognize its persisted publish claim,
// overwrite that partial target cleanly, and still reject unrelated conflicting targets.
func TestMigrateWithoutHardlinkInterruptedPublishResumes(t *testing.T) {
	ctx := context.Background()
	db, oldRoot := openTestDB(t)
	origBytes := b1SamplePDFBytes()
	_, att, absOld := b1SeedManagedPaper(t, ctx, db, oldRoot, origBytes)

	newRoot := t.TempDir()
	dstAbs := filepath.Join(newRoot, filepath.FromSlash(att.Path))

	prevLinkFn := testFilesPublishLinkFn
	defer func() { testFilesPublishLinkFn = prevLinkFn }()

	// Crash hook: after O_CREATE|O_EXCL creates an empty target file and persists
	// files.migrate_publish_claim, simulate a process crash by returning a sentinel error.
	sentinelCrash := errors.New("simulated crash after O_CREATE|O_EXCL claim")
	prevAfterClaim := testFilesAfterPublishClaimFn
	testFilesAfterPublishClaimFn = func() error {
		return sentinelCrash
	}
	testFilesPublishLinkFn = func(_ *os.Root, _, _ string) error {
		return errors.ErrUnsupported
	}

	err := MigrateManagedLibraryFilesWithHooks(ctx, db, oldRoot, newRoot, LibraryMigrationHooks{})
	testFilesAfterPublishClaimFn = prevAfterClaim
	if !errors.Is(err, sentinelCrash) {
		t.Fatalf("expected simulated crash error, got %v", err)
	}

	// Partial 0-byte target and persisted claim exist, oldRoot still intact.
	fi, statErr := os.Stat(dstAbs)
	if statErr != nil || fi.Size() != 0 {
		t.Fatalf("expected 0-byte claimed target after crash, statErr=%v size=%v", statErr, fi)
	}
	if _, statErr := os.Stat(absOld); statErr != nil {
		t.Fatalf("oldRoot file should still exist after crash: %v", statErr)
	}

	// Resume migration cleanly.
	if err := MigrateManagedLibraryFilesWithHooks(ctx, db, oldRoot, newRoot, LibraryMigrationHooks{}); err != nil {
		t.Fatalf("resumed MigrateManagedLibraryFilesWithHooks failed: %v", err)
	}
	got, rErr := os.ReadFile(dstAbs)
	if rErr != nil || !bytes.Equal(got, origBytes) {
		t.Fatalf("resumed destination mismatch: err=%v", rErr)
	}
	var claimCount int
	if qErr := db.Reader().QueryRowContext(ctx, `SELECT count(*) FROM settings WHERE key = ?`, settingMigratePublishClaim).Scan(&claimCount); qErr != nil {
		t.Fatal(qErr)
	}
	if claimCount != 0 {
		t.Fatalf("expected publish claim to be cleared after migration, count=%d", claimCount)
	}

	// Negative check: an unrelated pre-existing 0-byte file at a NEW target without a matching
	// claim (different root/path) must still fail rather than being overwritten.
	conflictRoot := t.TempDir()
	conflictDst := filepath.Join(conflictRoot, filepath.FromSlash(att.Path))
	if err := os.MkdirAll(filepath.Dir(conflictDst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conflictDst, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MigrateManagedLibraryFilesWithHooks(ctx, db, newRoot, conflictRoot, LibraryMigrationHooks{}); err == nil {
		t.Fatal("expected unrelated pre-existing 0-byte conflict in conflictRoot to be rejected")
	}
}

// Review-3 (F3 claim proof in MigrateManagedLibraryFilesWithHooks): Replacing
// or modifying the interrupted 0-byte target file with an independent file must
// preserve the independent bytes and fail with ErrAttachmentConflict instead of
// deleting by path alone, while an authentic partial prefix of our source still resumes.
func TestMigrateChangedTargetPreservesIndependentFile(t *testing.T) {
	for _, replaceVia := range []string{"rename", "inplace"} {
		t.Run(replaceVia, func(t *testing.T) {
			ctx := context.Background()
			db, oldRoot := openTestDB(t)
			origBytes := b1SamplePDFBytes()
			_, att, _ := b1SeedManagedPaper(t, ctx, db, oldRoot, origBytes)

			newRoot := t.TempDir()
			dstAbs := filepath.Join(newRoot, filepath.FromSlash(att.Path))

			prevLinkFn := testFilesPublishLinkFn
			prevAfterClaim := testFilesAfterPublishClaimFn
			defer func() {
				testFilesPublishLinkFn = prevLinkFn
				testFilesAfterPublishClaimFn = prevAfterClaim
			}()

			sentinelCrash := errors.New("simulated crash after O_CREATE|O_EXCL claim")
			testFilesAfterPublishClaimFn = func() error { return sentinelCrash }
			testFilesPublishLinkFn = func(_ *os.Root, _, _ string) error { return errors.ErrUnsupported }

			err := MigrateManagedLibraryFilesWithHooks(ctx, db, oldRoot, newRoot, LibraryMigrationHooks{})
			testFilesAfterPublishClaimFn = nil
			if !errors.Is(err, sentinelCrash) {
				t.Fatalf("expected simulated crash error, got %v", err)
			}

			marker := []byte("independent file")
			if replaceVia == "rename" {
				replacement := filepath.Join(newRoot, "replacement.pdf")
				if err := os.WriteFile(replacement, marker, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, dstAbs); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(dstAbs, marker, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			err = MigrateManagedLibraryFilesWithHooks(ctx, db, oldRoot, newRoot, LibraryMigrationHooks{})
			got, rErr := os.ReadFile(dstAbs)
			if rErr != nil {
				t.Fatal(rErr)
			}
			if !errors.Is(err, store.ErrAttachmentConflict) || !bytes.Equal(got, marker) {
				t.Fatalf("expected ErrAttachmentConflict preserving independent bytes, got err=%v bytes=%q", err, got)
			}
		})
	}
}

// Review-3 (SwitchManagedLibraryFiles missing DB sha256): SwitchManagedLibraryFiles
// must compute expected SHA-256 from readable oldRoot bytes before Commit, and
// reject switching when neither DB sha256 nor a readable oldRoot source exists.
func TestSwitchUnknownHashUsesSourceOrRejects(t *testing.T) {
	ctx := context.Background()
	data := b1SamplePDFBytes()

	t.Run("detects_tampered_same_size_target_from_oldRoot", func(t *testing.T) {
		db, oldRoot := openTestDB(t)
		_, att, _ := b1SeedManagedPaper(t, ctx, db, oldRoot, data)
		if _, err := db.Writer().ExecContext(ctx, `UPDATE attachments SET sha256 = '' WHERE id = ?`, att.ID); err != nil {
			t.Fatal(err)
		}

		target := t.TempDir()
		dst := filepath.Join(target, filepath.FromSlash(att.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		changed := append([]byte(nil), data...)
		changed[10] ^= 1
		if err := os.WriteFile(dst, changed, 0o644); err != nil {
			t.Fatal(err)
		}

		committed := false
		err := SwitchManagedLibraryFiles(ctx, db, oldRoot, target, LibraryMigrationHooks{
			Commit: func() error {
				committed = true
				return nil
			},
		})
		if committed || err == nil {
			t.Fatalf("wrong same-size target: committed=%v err=%v", committed, err)
		}

		// Valid copy matching oldRoot source succeeds.
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SwitchManagedLibraryFiles(ctx, db, oldRoot, target, LibraryMigrationHooks{
			Commit: func() error {
				committed = true
				return nil
			},
		}); err != nil || !committed {
			t.Fatalf("expected matching copy with source-derived checksum to commit, committed=%v err=%v", committed, err)
		}
	})

	t.Run("rejects_when_oldRoot_removed_and_sha256_empty", func(t *testing.T) {
		db, oldRoot := openTestDB(t)
		_, att, absOld := b1SeedManagedPaper(t, ctx, db, oldRoot, data)
		if _, err := db.Writer().ExecContext(ctx, `UPDATE attachments SET sha256 = '' WHERE id = ?`, att.ID); err != nil {
			t.Fatal(err)
		}

		target := t.TempDir()
		dst := filepath.Join(target, filepath.FromSlash(att.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(absOld, dst); err != nil {
			t.Fatal(err)
		}

		committed := false
		err := SwitchManagedLibraryFiles(ctx, db, oldRoot, target, LibraryMigrationHooks{
			Commit: func() error {
				committed = true
				return nil
			},
		})
		if committed || err == nil {
			t.Fatalf("expected refusal when both DB sha256 and oldRoot file are absent: committed=%v err=%v", committed, err)
		}
	})
}

// Review-3 (SwitchManagedLibraryFiles lock and phase boundaries): AcquireTrashPurgeLock
// remains held across Commit, VerifyEffectiveRoot, and AfterCommit, and post-commit
// errors retain both old and new files without rolling back DB commit.
func TestManualSwitchLockAndHookPhases(t *testing.T) {
	ctx := context.Background()
	for _, failAt := range []string{"commit", "verify", "after", "none"} {
		t.Run(failAt, func(t *testing.T) {
			db, oldRoot := openTestDB(t)
			_, att, _ := b1SeedManagedPaper(t, ctx, db, oldRoot, b1SamplePDFBytes())
			target := t.TempDir()
			dst := filepath.Join(target, filepath.FromSlash(att.Path))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, b1SamplePDFBytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			var steps []string
			active := oldRoot
			injected := errors.New("phase fault")
			step := func(s string) error {
				steps = append(steps, s)
				lk, err := db.AcquireBackupLock()
				if err == nil {
					_ = lk.Close()
					t.Fatalf("backup lock succeeded during %s", s)
				}
				if !errors.Is(err, store.ErrLockBusy) {
					return err
				}
				if s == failAt {
					return injected
				}
				return nil
			}
			err := SwitchManagedLibraryFiles(ctx, db, oldRoot, target, LibraryMigrationHooks{
				Commit: func() error {
					if e := step("commit"); e != nil {
						return e
					}
					active = target
					return nil
				},
				VerifyEffectiveRoot: func() (string, error) {
					return active, step("verify")
				},
				AfterCommit: func() error {
					return step("after")
				},
			})
			if (failAt == "none") != (err == nil) {
				t.Fatalf("steps=%v err=%v", steps, err)
			}
			if (failAt == "commit") != (active == oldRoot) {
				t.Fatalf("unexpected active root %q at failAt=%s", active, failAt)
			}
			for _, p := range []string{dst, filepath.Join(oldRoot, filepath.FromSlash(att.Path))} {
				v, rErr := os.ReadFile(p)
				if rErr != nil || !bytes.Equal(v, b1SamplePDFBytes()) {
					t.Fatalf("file %q damaged: err=%v", p, rErr)
				}
			}
		})
	}
}

// Library move must carry derived/ along and leave no emptied directories
// (paper and shard dirs) behind in the old tree, without touching user files.
func TestMigrateMovesDerivedAndPrunesEmptyDirs(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()
	base := t.TempDir()
	oldLib := filepath.Join(base, "old")
	newLib := filepath.Join(base, "new")
	_, _, absOld := b1SeedManagedPaper(t, ctx, db, oldLib, b1SamplePDFBytes())

	derivedRel := filepath.Join("derived", "abc", "builtin-1-cfg", "doc.json")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(oldLib, derivedRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldLib, derivedRel), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(oldLib, "notes.txt")
	if err := os.WriteFile(userFile, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := MigrateManagedLibraryFiles(ctx, db, oldLib, newLib, func() error { return nil }); err != nil {
		t.Fatalf("MigrateManagedLibraryFiles: %v", err)
	}
	if _, err := os.Stat(filepath.Join(newLib, derivedRel)); err != nil {
		t.Fatalf("derived doc.json not moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldLib, "derived")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old derived/ should be gone, stat err=%v", err)
	}
	shard := filepath.Dir(filepath.Dir(absOld))
	if _, err := os.Stat(shard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("emptied shard dir %q should be removed, stat err=%v", shard, err)
	}
	if _, err := os.Stat(filepath.Join(oldLib, "papers")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("emptied papers/ should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("user file must be untouched: %v", err)
	}
}

func TestMigrateMovesDerivedWithoutManagedItems(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()
	base := t.TempDir()
	oldLib := filepath.Join(base, "old")
	newLib := filepath.Join(base, "new")
	derivedRel := filepath.Join("derived", "abc", "builtin-1-cfg", "doc.json")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(oldLib, derivedRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldLib, derivedRel), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MigrateManagedLibraryFiles(ctx, db, oldLib, newLib, func() error { return nil }); err != nil {
		t.Fatalf("MigrateManagedLibraryFiles: %v", err)
	}
	if _, err := os.Stat(filepath.Join(newLib, derivedRel)); err != nil {
		t.Fatalf("derived doc.json not moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldLib, "derived")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old derived/ should be gone, stat err=%v", err)
	}
}

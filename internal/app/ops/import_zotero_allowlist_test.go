package ops

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestImportZotero_AttachmentAllowlistEnforcedInDryRunAndExec(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	allowedDir := filepath.Join(root, "allowed")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{libDir, allowedDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	db, err := store.Open(ctx, root, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	papers, err := library.New(db)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}

	okPDF := filepath.Join(allowedDir, "allowed.pdf")
	if err := os.WriteFile(okPDF, []byte("%PDF-1.4\nallowed-pdf\n%%EOF\n"), 0o600); err != nil {
		t.Fatalf("write ok.pdf: %v", err)
	}
	secretFile := filepath.Join(outsideDir, "secret.txt")
	secretBytes := []byte("super-secret-outside-allowlist")
	if err := os.WriteFile(secretFile, secretBytes, 0o600); err != nil {
		t.Fatalf("write secret.txt: %v", err)
	}
	sum := sha256.Sum256(secretBytes)
	secretSHA := hex.EncodeToString(sum[:])

	// Seed an existing paper whose attachment has secretSHA so dry-run hashing
	// secretFile would trigger a duplicate_sha256 match.
	seedPaperID := "paper-seed-1"
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, read_status, added_at, updated_at)
		VALUES (?, 1, 'ok', 'article', 'Existing Seed Paper', 'unread', 1, 1)
	`, seedPaperID); err != nil {
		t.Fatalf("seed paper: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('att-seed-1', ?, 'supplement', 'managed', 'papers/seed/secret.txt', 'text/plain', ?, ?, 1, 'ok', 1)
	`, seedPaperID, secretSHA, len(secretBytes)); err != nil {
		t.Fatalf("seed attachment: %v", err)
	}

	// Build a Zotero CSV inside allowedDir that points to both allowed.pdf and outside/secret.txt.
	csvPath := filepath.Join(allowedDir, "zotero.csv")
	csvBody := fmt.Sprintf(
		"Key,Item Type,Publication Year,Author,Title,File Attachments\n"+
			"K1,journalArticle,2025,\"Doe, Jane\",Test Paper,\"%s; %s\"\n",
		okPDF, secretFile,
	)
	if err := os.WriteFile(csvPath, []byte(csvBody), 0o600); err != nil {
		t.Fatalf("write csv: %v", err)
	}

	deps := ImportDeps{
		CommonDeps: CommonDeps{
			DB:         db,
			LibraryDir: libDir,
		},
		Papers:            papers,
		AllowedImportDirs: []string{allowedDir},
	}

	caller := op.Caller{
		Transport:     op.TransportMCPStdio,
		Locality:      op.LocalityLocal,
		Scopes:        map[op.AuthScope]bool{op.ScopeRead: true, op.ScopeWrite: true},
		MCPImportDirs: []string{allowedDir},
		Host:          op.HostCapabilities{Paths: true, ReadLocalFiles: true},
	}

	// 1. Dry-run must NOT hash secretFile or count it as an existing attachment.
	dryOut, err := handleImportZotero(ctx, deps, caller, ImportZoteroIn{
		Path:   csvPath,
		Format: "csv",
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("handleImportZotero dry-run: %v", err)
	}
	if dryOut.Result.Counts.Attachments != 1 {
		t.Fatalf("dry-run Attachments = %d, want 1 (outside attachment must not be allowed)", dryOut.Result.Counts.Attachments)
	}
	if dryOut.Result.Counts.Conflicts != 0 {
		t.Fatalf("dry-run Conflicts = %d, want 0 (outside attachment must not be hashed)", dryOut.Result.Counts.Conflicts)
	}

	// 2. Execution (with allowlist carried via job args, as in the River worker where deps.AllowedImportDirs is empty)
	// must NOT copy secretFile into libraryDir or store its path in attachments.
	workerDeps := deps
	workerDeps.AllowedImportDirs = nil
	execOut, err := ExecuteZoteroImport(ctx, workerDeps, pipeline.ImportZoteroJobArgs{
		Path:               csvPath,
		DataDir:            allowedDir,
		Format:             "csv",
		LinkMode:           model.LinkManaged,
		ConflictPolicy:     zoteroConflictSkip,
		RestrictImportDirs: true,
		AllowedImportDirs:  []string{allowedDir},
	}, nil)
	if err != nil {
		t.Fatalf("ExecuteZoteroImport: %v", err)
	}
	if execOut.Counts.Imported != 1 {
		t.Fatalf("Imported = %d, want 1", execOut.Counts.Imported)
	}

	rows, err := db.Reader().QueryContext(ctx, `SELECT path, sha256, state FROM attachments WHERE paper_id <> ?`, seedPaperID)
	if err != nil {
		t.Fatalf("query imported attachments: %v", err)
	}
	defer rows.Close()
	var okCount int
	for rows.Next() {
		var p, sha, st string
		if err := rows.Scan(&p, &sha, &st); err != nil {
			t.Fatalf("scan attachment: %v", err)
		}
		if sha == secretSHA || strings.Contains(p, "secret.txt") && st == model.StateOK {
			t.Fatalf("unauthorized outside file was copied/imported: path=%q sha=%q state=%q", p, sha, st)
		}
		if st == model.StateOK {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("imported state=ok attachment count = %d, want 1 (only allowed.pdf)", okCount)
	}
}

type interceptingTxDB struct {
	*store.DB
	onTx func(ctx context.Context, fn func(*sql.Tx) error) error
}

func (d *interceptingTxDB) WithTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if d.onTx != nil {
		return d.onTx(ctx, fn)
	}
	return d.DB.WithTx(ctx, fn)
}

func TestExecuteZoteroImportRespectsLibraryRootLock(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	srcDir := filepath.Join(root, "src")
	for _, d := range []string{libDir, srcDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, root, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	papers, err := library.New(db)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}
	csvPath := filepath.Join(srcDir, "z.csv")
	if err := os.WriteFile(csvPath, []byte("Key,Item Type,Publication Year,Author,Title\nK1,journalArticle,2025,\"Doe, Jane\",Locked Zotero\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := ImportDeps{
		CommonDeps: CommonDeps{DB: db, LibraryDir: libDir},
		Papers:     papers,
	}

	unlock := db.LockLibraryRoot()
	done := make(chan error, 1)
	go func() {
		_, err := ExecuteZoteroImport(ctx, deps, pipeline.ImportZoteroJobArgs{
			Path:     csvPath,
			Format:   "csv",
			LinkMode: model.LinkManaged,
		}, nil)
		done <- err
	}()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("ExecuteZoteroImport finished while LockLibraryRoot was held (err=%v)", err)
	case <-time.After(40 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ExecuteZoteroImport after unlock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecuteZoteroImport did not complete after unlock")
	}
}

func TestExecuteZoteroImportFallbackCancelCleansRemainingFiles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	srcDir := filepath.Join(root, "src")
	for _, d := range []string{libDir, srcDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, root, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	papers, err := library.New(db)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}

	pdf1 := filepath.Join(srcDir, "one.pdf")
	pdf2 := filepath.Join(srcDir, "two.pdf")
	pdf3 := filepath.Join(srcDir, "three.pdf")
	for i, p := range []string{pdf1, pdf2, pdf3} {
		if err := os.WriteFile(p, []byte(fmt.Sprintf("%%PDF-1.4\npaper-%d\n%%%%EOF\n", i+1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	csvPath := filepath.Join(srcDir, "zotero.csv")
	csvBody := fmt.Sprintf(
		"Key,Item Type,Publication Year,Author,Title,File Attachments\n"+
			"K1,journalArticle,2025,\"Doe, Jane\",Paper One,\"%s\"\n"+
			"K2,journalArticle,2025,\"Doe, Jane\",Paper Two,\"%s\"\n"+
			"K3,journalArticle,2025,\"Doe, Jane\",Paper Three,\"%s\"\n",
		pdf1, pdf2, pdf3,
	)
	if err := os.WriteFile(csvPath, []byte(csvBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var txCount atomic.Int32
	wrapped := &interceptingTxDB{
		DB: db,
		onTx: func(txCtx context.Context, fn func(*sql.Tx) error) error {
			n := txCount.Add(1)
			// tx 1: Step 1 collections/tags.
			// tx 2: batch commit -> force non-cancel error to enter fallback loop.
			// tx 3: first fallback item -> cancel ctx and fail.
			if n == 2 {
				return errors.New("synthetic batch failure")
			}
			if n == 3 {
				cancel()
				return context.Canceled
			}
			return db.WithTx(txCtx, fn)
		},
	}

	deps := ImportDeps{
		CommonDeps: CommonDeps{DB: db, LibraryDir: libDir, txRunnerOverride: wrapped},
		Papers:     papers,
	}
	_, execErr := ExecuteZoteroImport(ctx, deps, pipeline.ImportZoteroJobArgs{
		Path:     csvPath,
		Format:   "csv",
		LinkMode: model.LinkManaged,
	}, nil)
	if !errors.Is(execErr, context.Canceled) {
		t.Fatalf("ExecuteZoteroImport err = %v, want context.Canceled", execErr)
	}

	var leftover []string
	if err := filepath.WalkDir(libDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			leftover = append(leftover, p)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk libDir: %v", err)
	}
	if len(leftover) != 0 {
		t.Fatalf("expected all staged files in remaining batch to be cleaned up on fallback cancel, found: %v", leftover)
	}
}

func TestExecuteZoteroImportFailedItemDoesNotPolluteDedupeLookup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	srcDir := filepath.Join(root, "src")
	for _, d := range []string{libDir, srcDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, root, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	papers, err := library.New(db)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}

	csvPath := filepath.Join(srcDir, "zotero-dup.csv")
	csvBody := "Key,Item Type,Publication Year,Author,Title,DOI\n" +
		"K1,journalArticle,2025,\"Doe, Jane\",First Copy,10.1234/shared-doi\n" +
		"K2,journalArticle,2025,\"Doe, Jane\",Second Copy,10.1234/shared-doi\n"
	if err := os.WriteFile(csvPath, []byte(csvBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var txCount atomic.Int32
	wrapped := &interceptingTxDB{
		DB: db,
		onTx: func(txCtx context.Context, fn func(*sql.Tx) error) error {
			n := txCount.Add(1)
			// tx 1: Step 1 collections/tags.
			// tx 2 & tx 3: batch + fallback commit for K1 fail; K2 succeeds.
			if n == 2 || n == 3 {
				return errors.New("synthetic K1 commit failure")
			}
			return db.WithTx(txCtx, fn)
		},
	}

	deps := ImportDeps{
		CommonDeps: CommonDeps{DB: db, LibraryDir: libDir, txRunnerOverride: wrapped},
		Papers:     papers,
	}
	out, execErr := ExecuteZoteroImport(ctx, deps, pipeline.ImportZoteroJobArgs{
		Path:           csvPath,
		Format:         "csv",
		LinkMode:       model.LinkManaged,
		ConflictPolicy: zoteroConflictSkip,
	}, nil)
	if execErr != nil {
		t.Fatalf("ExecuteZoteroImport: %v", execErr)
	}
	if out.Counts.Failed != 1 || out.Counts.Imported != 1 || out.Counts.Skipped != 0 {
		t.Fatalf("unexpected counts after failed duplicate predecessor: %+v (want Failed=1, Imported=1, Skipped=0)", out.Counts)
	}
}

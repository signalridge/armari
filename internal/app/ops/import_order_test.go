package ops_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
)

// managedFiles lists every regular file under libDir/papers (relative, slash separated).
func managedFiles(t *testing.T, libDir string) []string {
	t.Helper()
	var out []string
	root := filepath.Join(libDir, "papers")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(libDir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func countRows(t *testing.T, h *fullHarness, table string) int {
	t.Helper()
	var n int
	if err := h.DB.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func sha256File(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestMoveImportFaultInjectionAtEachStep injects one failure at each of the four
// steps spec.md section 6.1 names (staging copy, read-back, DB commit, publish)
// and checks the source survives, no row dangles and no file is orphaned.
func TestMoveImportFaultInjectionAtEachStep(t *testing.T) {
	injected := errors.New("injected failure")
	steps := []struct {
		name      string
		set       func(*ops.ImportTestHooks)
		committed bool
	}{
		{"stage-copy", func(h *ops.ImportTestHooks) { h.AfterStageCopy = func() error { return injected } }, false},
		{"readback", func(h *ops.ImportTestHooks) { h.AfterReadback = func() error { return injected } }, false},
		{"commit", func(h *ops.ImportTestHooks) { h.BeforeCommit = func() error { return injected } }, false},
		{"publish", func(h *ops.ImportTestHooks) { h.BeforePublish = func() error { return injected } }, true},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			hooks := &ops.ImportTestHooks{}
			step.set(hooks)
			h := newFullHarness(t, harnessOpts{ImportHooks: hooks})
			src := writeSamplePDFFile(t, t.TempDir(), "move-"+step.name+".pdf", "order-"+step.name)
			wantSHA := sha256File(t, src)
			owner := localOwnerCaller()

			_, err := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.file", ops.ImportFileIn{Path: src, MoveSource: true})
			if err == nil {
				t.Fatal("expected the injected failure to surface")
			}
			if _, statErr := os.Stat(src); statErr != nil {
				t.Fatalf("source lost after failure at %s: %v", step.name, statErr)
			}
			if got := sha256File(t, src); got != wantSHA {
				t.Fatalf("source content changed after failure at %s", step.name)
			}

			if !step.committed {
				if p, a, j := countRows(t, h, "papers"), countRows(t, h, "attachments"), countRows(t, h, "river_job"); p+a+j != 0 {
					t.Fatalf("dangling rows after %s failure: papers=%d attachments=%d jobs=%d", step.name, p, a, j)
				}
				if left := managedFiles(t, h.LibDir); len(left) != 0 {
					t.Fatalf("orphan files after %s failure: %v", step.name, left)
				}
				return
			}

			// Publish failed after the commit: the row exists, the verified copy is
			// still pending, and the source was kept. The file check completes it.
			if a := countRows(t, h, "attachments"); a != 1 {
				t.Fatalf("attachments=%d after publish failure, want 1", a)
			}
			left := managedFiles(t, h.LibDir)
			if len(left) != 1 || !strings.HasSuffix(left[0], files.PendingSuffix) {
				t.Fatalf("expected exactly one pending file, got %v", left)
			}
			if _, err := files.CheckAllStates(context.Background(), h.DB, h.LibDir); err != nil {
				t.Fatalf("CheckAllStates: %v", err)
			}
			left = managedFiles(t, h.LibDir)
			if len(left) != 1 || strings.HasSuffix(left[0], files.PendingSuffix) {
				t.Fatalf("file check did not publish the pending copy: %v", left)
			}
			if got := sha256File(t, filepath.Join(h.LibDir, filepath.FromSlash(left[0]))); got != wantSHA {
				t.Fatalf("published copy hash %s != source %s", got, wantSHA)
			}
			var state string
			if err := h.DB.Reader().QueryRowContext(context.Background(), `SELECT state FROM attachments`).Scan(&state); err != nil || state != model.StateOK {
				t.Fatalf("attachment state=%q err=%v, want ok", state, err)
			}
		})
	}
}

// TestMoveImportPublishesBeforeDeletingSource checks the final order: when the
// source is removed the managed copy is already published and hash-correct.
func TestMoveImportPublishesBeforeDeletingSource(t *testing.T) {
	var h *fullHarness
	var published []string
	hooks := &ops.ImportTestHooks{}
	h = newFullHarness(t, harnessOpts{ImportHooks: hooks})
	src := writeSamplePDFFile(t, t.TempDir(), "order-ok.pdf", "order-ok")
	wantSHA := sha256File(t, src)
	// BeforePublish observes the state right after commit: row present, source still there.
	hooks.BeforePublish = func() error {
		if _, err := os.Stat(src); err != nil {
			return errors.New("source already gone before publish")
		}
		if countRows(t, h, "attachments") != 1 {
			return errors.New("attachment row not committed before publish")
		}
		published = managedFiles(t, h.LibDir)
		return nil
	}
	if _, err := invokeOp[ops.ImportResultOut](t, h.Reg, localOwnerCaller(), "import.file", ops.ImportFileIn{Path: src, MoveSource: true}); err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(published) != 1 || !strings.HasSuffix(published[0], files.PendingSuffix) {
		t.Fatalf("before publish expected one pending file, got %v", published)
	}
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source should be deleted after success: %v", err)
	}
	final := managedFiles(t, h.LibDir)
	if len(final) != 1 || strings.HasSuffix(final[0], files.PendingSuffix) {
		t.Fatalf("expected one published file, got %v", final)
	}
	if got := sha256File(t, filepath.Join(h.LibDir, filepath.FromSlash(final[0]))); got != wantSHA {
		t.Fatalf("managed copy hash mismatch")
	}
}

// TestConcurrentFirstImportsOfSameFile races several first imports of one file:
// exactly one paper and attachment must result, with one published file.
func TestConcurrentFirstImportsOfSameFile(t *testing.T) {
	for _, move := range []bool{false, true} {
		name := "copy"
		if move {
			name = "move"
		}
		t.Run(name, func(t *testing.T) {
			h := newFullHarness(t, harnessOpts{})
			src := writeSamplePDFFile(t, t.TempDir(), "race-"+name+".pdf", "race-"+name)
			wantSHA := sha256File(t, src)
			const workers = 6
			var wg sync.WaitGroup
			start := make(chan struct{})
			outs := make([]ops.ImportResultOut, workers)
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					o, err := invokeOp[ops.ImportResultOut](t, h.Reg, localOwnerCaller(), "import.file", ops.ImportFileIn{Path: src, MoveSource: move})
					if err == nil {
						outs[i] = o
					}
				}(i)
			}
			close(start)
			wg.Wait()

			created := 0
			for _, o := range outs {
				created += o.Imported
			}
			if created != 1 {
				t.Fatalf("created=%d, want exactly 1", created)
			}
			if p, a := countRows(t, h, "papers"), countRows(t, h, "attachments"); p != 1 || a != 1 {
				t.Fatalf("papers=%d attachments=%d, want 1 and 1", p, a)
			}
			left := managedFiles(t, h.LibDir)
			if len(left) != 1 || strings.HasSuffix(left[0], files.PendingSuffix) {
				t.Fatalf("expected exactly one published file, got %v", left)
			}
			if got := sha256File(t, filepath.Join(h.LibDir, filepath.FromSlash(left[0]))); got != wantSHA {
				t.Fatalf("managed copy hash mismatch")
			}
			if !move {
				if _, err := os.Stat(src); err != nil {
					t.Fatalf("copy import must keep the source: %v", err)
				}
			}
		})
	}
}

// attachment.import with moveSource follows the same stage, commit, publish,
// delete order, and a publish failure keeps the source.
func TestAttachmentImportMoveSourceOrder(t *testing.T) {
	hooks := &ops.ImportTestHooks{}
	h := newFullHarness(t, harnessOpts{ImportHooks: hooks})
	owner := localOwnerOnlineCaller()
	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Host"})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	src := writeSamplePDFFile(t, t.TempDir(), "att-move.pdf", "att-move")
	wantSHA := sha256File(t, src)
	in := ops.AttachmentImportIn{Selector: op.Selector{ID: p.ID}, Path: src, Role: files.RoleMain, LinkMode: model.LinkManaged, MoveSource: true}

	var seen []string
	hooks.BeforePublish = func() error {
		if _, statErr := os.Stat(src); statErr != nil {
			return errors.New("source deleted before publish")
		}
		if countRows(t, h, "attachments") != 1 {
			return errors.New("row not committed before publish")
		}
		seen = managedFiles(t, h.LibDir)
		return errors.New("injected publish failure")
	}
	if _, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", in); err == nil {
		t.Fatal("expected publish failure")
	}
	if len(seen) != 1 || !strings.HasSuffix(seen[0], files.PendingSuffix) {
		t.Fatalf("before publish expected one pending file, got %v", seen)
	}
	if _, statErr := os.Stat(src); statErr != nil {
		t.Fatalf("source lost after publish failure: %v", statErr)
	}
	if _, err := files.CheckAllStates(context.Background(), h.DB, h.LibDir); err != nil {
		t.Fatalf("CheckAllStates: %v", err)
	}
	left := managedFiles(t, h.LibDir)
	if len(left) != 1 || strings.HasSuffix(left[0], files.PendingSuffix) || sha256File(t, filepath.Join(h.LibDir, filepath.FromSlash(left[0]))) != wantSHA {
		t.Fatalf("file check did not publish the verified copy: %v", left)
	}
}

// TestImportWaitsForConcurrentLibraryRootMigration starts a root migration while
// an import is between staging and publishing. The migration must wait for the
// import, then carry the imported file to the new root (no stranded copy).
func TestImportWaitsForConcurrentLibraryRootMigration(t *testing.T) {
	var h *fullHarness
	newRoot := t.TempDir()
	migrated := make(chan error, 1)
	hooks := &ops.ImportTestHooks{}
	hooks.AfterStageCopy = func() error {
		go func() {
			migrated <- files.MigrateManagedLibraryFiles(context.Background(), h.DB, h.LibDir, newRoot, func() error { return nil })
		}()
		// Without the guard the migration finishes here, before the import commits.
		select {
		case err := <-migrated:
			migrated <- err
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}
	h = newFullHarness(t, harnessOpts{ImportHooks: hooks})
	src := writeSamplePDFFile(t, t.TempDir(), "root-race.pdf", "root-race")

	if _, err := invokeOp[ops.ImportResultOut](t, h.Reg, localOwnerCaller(), "import.file", ops.ImportFileIn{Path: src, MoveSource: true}); err != nil {
		t.Fatalf("import.file: %v", err)
	}
	select {
	case err := <-migrated:
		if err != nil {
			t.Fatalf("migration: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("migration did not finish after the import")
	}
	if left := managedFiles(t, newRoot); len(left) != 1 {
		t.Fatalf("new root files = %v, want the imported attachment", left)
	}
	if left := managedFiles(t, h.LibDir); len(left) != 0 {
		t.Fatalf("old root still holds %v after migration", left)
	}
}

package gitremote

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_ResolveCitationKeyDuplicateConflict verifies:
// deduplicateCitationKeys must store valid JSON strings in sync_conflicts, and
// ResolveConflict(discarded) must swap/re-suffix the previous holder cleanly
// without tripping UNIQUE(citation_key) or blanking either paper's key.
func TestSync_ResolveCitationKeyDuplicateConflict(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "r3-ck-A")
	devB := newTestDevice(t, "r3-ck-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	t1 := time.Now().UTC().UnixMilli() + 1000
	pEarly := "01900000-0000-7000-8000-000000000110"
	pLate := "01900000-0000-7000-8000-000000000120"
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, citation_key, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Late Paper', 'vaswani2017', ?, ?)
		`, pLate, t1+500, t1+500)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, citation_key, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Early Paper', 'vaswani2017', ?, ?)
		`, pEarly, t1, t1)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	conflicts, err := devB.Engine.ListConflicts(ctx, remB.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var ckConflict *armsync.SyncConflict
	for i := range conflicts {
		if conflicts[i].Entity == "paper" && conflicts[i].EntityID == pLate && conflicts[i].Field == "citation_key" {
			ckConflict = &conflicts[i]
			break
		}
	}
	if ckConflict == nil {
		t.Fatalf("expected citation_key conflict on B, got %+v", conflicts)
	}
	if !json.Valid([]byte(ckConflict.Kept)) || !json.Valid([]byte(ckConflict.Discarded)) {
		t.Fatalf("conflict values must be valid JSON: kept=%q discarded=%q", ckConflict.Kept, ckConflict.Discarded)
	}

	// Resolve with "discarded": pLate gets "vaswani2017", pEarly gets a fresh non-colliding key.
	if err := devB.Engine.ResolveConflict(ctx, ckConflict.ID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(discarded) on citation_key conflict failed: %v", err)
	}

	var lateKey, earlyKey sql.NullString
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, pLate).Scan(&lateKey)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, pEarly).Scan(&earlyKey)
	if !lateKey.Valid || lateKey.String != "vaswani2017" {
		t.Fatalf("expected pLate citation_key='vaswani2017', got %+v", lateKey)
	}
	if !earlyKey.Valid || earlyKey.String == "" || earlyKey.String == "vaswani2017" {
		t.Fatalf("expected pEarly to receive fresh non-colliding citation_key, got %+v", earlyKey)
	}

	// Sync B -> A and verify both devices converge cleanly.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B after citation_key resolve: %v", err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A after citation_key resolve: %v", err)
	}
	var aLate, aEarly string
	_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(citation_key,'') FROM papers WHERE id = ?`, pLate).Scan(&aLate)
	_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(citation_key,'') FROM papers WHERE id = ?`, pEarly).Scan(&aEarly)
	if aLate != lateKey.String || aEarly != earlyKey.String {
		t.Fatalf("devices diverged after citation_key resolve: A=(%q,%q) B=(%q,%q)", aLate, aEarly, lateKey.String, earlyKey.String)
	}
}

// TestSync_GitCrashDeletedPDFRecoveryAndMidMergeIsolation verifies:
//  1. Crashing after Git HEAD advances past a remote purge (deleting a tracked
//     PDF via --diff-filter=D) restores the deleted PDF from sync:git_imported_rev
//     (even after pruneLFSCache), so if the user restores/edits the paper locally
//     before recovery sync, both the paper and its full PDF survive on both devices.
//  2. 3-way merge staging happens in a temporary GIT_INDEX_FILE, so crashing at
//     after_merge_tree_before_ref never mutates libraryDir or creates MERGE_HEAD;
//     and even if dirty tracked files + MERGE_HEAD exist while HEAD == importedRev,
//     recovery hard-resets to importedRev and forces full Export so newer peer
//     edits are never overwritten by stale aborted merge state.
func TestSync_GitCrashDeletedPDFRecoveryAndMidMergeIsolation(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	t.Run("diff_filter_D_restores_deleted_pdf_after_ff_crash_and_lfs_prune", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "r3-diffD-A")
		devB := newTestDevice(t, "r3-diffD-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		// Baseline R0 with p0 + paper.pdf synced to both devices.
		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdfP0 := []byte("%PDF-1.4\nimportant-paper-body-r3\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "Restorable Paper", t0, false, pdfP0)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		// Explicitly prune B's LFS cache in its state-dir git repo to verify recovery smudges from origin.
		_ = pruneLFSCache(ctx, synctest.GitRepoDir(devB, remB.ID))

		// Device A purges p0 completely and pushes R1 (deleting p0/paper.pdf).
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Device B (no local changes -> fast-forward) crashes after checkout of R1
		// before Import commits; p0/paper.pdf is now deleted from devB.LibDir.
		injectedErr := errors.New("simulated crash after ff checkout deleting pdf")
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_ff_before_import" {
				return injectedErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, injectedErr) {
			t.Fatalf("expected injected ff crash, got %v", err)
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)

		// Verify: pre-Import crash NEVER deleted p0/paper.pdf from libraryDir.
		pdfRel := path.Join(armsync.PaperRelDir(p0), "paper.pdf")
		if gotBefore, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(pdfRel))); err != nil || !bytes.Equal(gotBefore, pdfP0) {
			t.Fatalf("expected %s to remain untouched on B after pre-Import crash, err=%v len=%d", pdfRel, err, len(gotBefore))
		}

		// Also simulate an externally advanced HEAD inside B's state-dir git repo
		// while sync:git_imported_rev is still R0 (verifying recoverGitRepo resets
		// state-dir HEAD cleanly without touching libraryDir).
		gSim := &gitRunner{repoDir: synctest.GitRepoDir(devB, remB.ID), skipLFS: true}
		if _, err := gSim.run(ctx, "checkout", "-B", armsync.DefaultBranch, "refs/remotes/origin/"+armsync.DefaultBranch); err != nil {
			t.Fatalf("simulate diverged HEAD in git state repo: %v", err)
		}

		// Before recovery sync, user on Device B edits p0 locally (modify vs delete -> keepLocal).
		t1 := max(t0+3000, time.Now().UTC().UnixMilli()+1000)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'RestoredVenue', updated_at = ? WHERE id = ?`, t1, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Recovery sync on B, then sync on A.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery sync B: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("post-recovery sync A: %v", err)
		}

		for _, dev := range []*testDevice{devA, devB} {
			synctest.AssertSQLiteIntegrityOK(t, ctx, dev)
			var venue string
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue,'') FROM papers WHERE id = ? AND deleted_at IS NULL`, p0).Scan(&venue); err != nil {
				t.Fatalf("%s: DATA LOSS — p0 missing after recovery: %v", dev.Name, err)
			}
			if venue != "RestoredVenue" {
				t.Fatalf("%s: p0.venue = %q, want RestoredVenue", dev.Name, venue)
			}
			var state string
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE paper_id = ?`, p0).Scan(&state); err != nil {
				t.Fatalf("%s: missing attachment row for p0: %v", dev.Name, err)
			}
			if state != "ok" {
				t.Fatalf("%s: p0 attachment state = %q, want ok", dev.Name, state)
			}
			gotPDF, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(pdfRel)))
			if err != nil || !bytes.Equal(gotPDF, pdfP0) {
				t.Fatalf("%s: DATA LOSS — p0 PDF missing/corrupt after recovery: err=%v len=%d", dev.Name, err, len(gotPDF))
			}
		}
	})

	t.Run("mid_merge_temp_index_crash_and_dirty_merge_head_isolation", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "r3-midmerge-A")
		devB := newTestDevice(t, "r3-midmerge-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		// Baseline R0 with p0 (venue='Base').
		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdfP0 := []byte("%PDF-1.4\nmidmerge-base\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "MidMerge Paper", t0, false, pdfP0)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'Base', updated_at = ? WHERE id = ?`, t0, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// A updates p0.venue='OSDI' and pushes R1; B updates p0.abstract='B abstract'.
		t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'OSDI', updated_at = ? WHERE id = ?`, t1, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET abstract = 'B abstract', updated_at = ? WHERE id = ?`, t1+100, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Inject crash right after building the temp-index merge commit, BEFORE ref/worktree update.
		injectedErr := errors.New("simulated crash at after_merge_tree_before_ref")
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_merge_tree_before_ref" {
				return injectedErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, injectedErr) {
			t.Fatalf("expected injected crash at after_merge_tree_before_ref, got %v", err)
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)

		// Verify temp-index staging NEVER touched libraryDir or created .git/MERGE_HEAD.
		gitRepoB := synctest.GitRepoDir(devB, remB.ID)
		if _, err := os.Stat(filepath.Join(devB.LibDir, ".git")); !os.IsNotExist(err) {
			t.Fatalf("expected no .git inside libraryDir (R1)")
		}
		if _, err := os.Stat(filepath.Join(gitRepoB, ".git", "MERGE_HEAD")); !os.IsNotExist(err) {
			t.Fatalf("expected no .git/MERGE_HEAD with temp-index staging")
		}
		paperJSONPath := filepath.Join(gitRepoB, filepath.FromSlash(armsync.PaperRelDir(p0)), "paper.json")
		rawBefore, err := os.ReadFile(paperJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawBefore), `"OSDI"`) {
			t.Fatalf("temp-index merge staging leaked remote venue OSDI into gitRepoDir before ref update: %s", string(rawBefore))
		}

		// Also simulate dirty tracked state + leftover MERGE_HEAD in gitRepoB while HEAD == importedRev,
		// while A moves venue -> 'ICML'.
		dirtyJSON := strings.ReplaceAll(string(rawBefore), `"Base"`, `"OSDI"`)
		if err := os.WriteFile(paperJSONPath, []byte(dirtyJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitRepoB, ".git", "MERGE_HEAD"), []byte("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		t2 := t1 + 2000
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'ICML', updated_at = ? WHERE id = ?`, t2, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Device B recovers cleanly and syncs; Device A pulls.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery sync B: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("post-recovery sync A: %v", err)
		}

		for _, dev := range []*testDevice{devA, devB} {
			synctest.AssertSQLiteIntegrityOK(t, ctx, dev)
			var venue, abstract string
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue,''), COALESCE(abstract,'') FROM papers WHERE id = ?`, p0).Scan(&venue, &abstract); err != nil {
				t.Fatal(err)
			}
			if venue != "ICML" || abstract != "B abstract" {
				t.Fatalf("%s: expected venue=ICML abstract='B abstract', got venue=%q abstract=%q", dev.Name, venue, abstract)
			}
		}
	})
}

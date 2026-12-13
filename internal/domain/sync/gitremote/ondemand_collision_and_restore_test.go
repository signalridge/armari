package gitremote

import (
	"bytes"
	"context"
	"database/sql"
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

// TestSync_Git_OnDemandPDF_CollisionAndRecovery_NeverReplacesOKPDFWithLFSPointer
// verifies:
// Git OnDemandPDF=true merge and recovery operate on pointers in git only and
// NEVER replace a state='ok' local PDF with a 130-byte LFS pointer.
func TestSync_Git_OnDemandPDF_CollisionAndRecovery_NeverReplacesOKPDFWithLFSPointer(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	t.Run("local_unpushed_pdf_preserved_on_ondemand_collision_and_crash", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "r4-git-od3a-A")
		devB := newTestDevice(t, "r4-git-od3a-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Git OnDemand Collision", t0, false, []byte("%PDF-1.4\nmain-git-r4\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Offline: A adds earlier supp.pdf (pdfA); OnDemandPDF=true B adds later supp.pdf (pdfB, state='ok').
		t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
		attA := synctest.NewUUIDv7(t)
		attB := synctest.NewUUIDv7(t)
		pdfA := []byte("%PDF-1.4\ngit-remote-earlier-A\n%%EOF\n")
		pdfB := []byte("%PDF-1.4\ngit-local-later-B-must-stay-real\n%%EOF\n")
		suppRel := path.Join(armsync.PaperRelDir(p0), "supp.pdf")

		addSupp := func(dev *testDevice, attID string, data []byte, addedAt int64) {
			full := filepath.Join(dev.LibDir, filepath.FromSlash(suppRel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, data, 0o644); err != nil {
				t.Fatal(err)
			}
			sha, sz, err := armsync.FileSHA256AndSize(full)
			if err != nil {
				t.Fatal(err)
			}
			if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
					VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
				`, attID, p0, suppRel, sha, sz, addedAt, addedAt)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}

		addSupp(devA, attA, pdfA, t1)
		addSupp(devB, attB, pdfB, t1+500)

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Crash 1: after_merge_before_import -> even while offline immediately after
		// crash, B's working-tree supp.pdf MUST still be real pdfB (NOT a 130-byte LFS pointer!).
		preImportErr := errors.New("simulated crash at after_merge_before_import")
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_merge_before_import" {
				return preImportErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, preImportErr) {
			t.Fatalf("expected after_merge_before_import crash, got %v", err)
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)

		suppFullB := filepath.Join(devB.LibDir, filepath.FromSlash(suppRel))
		if isPtr, err := armsync.FileIsLFSPointer(suppFullB); err != nil || isPtr {
			t.Fatalf("DATA CORRUPTION — B's local state='ok' PDF became LFS pointer after pre-Import crash: err=%v isPtr=%v", err, isPtr)
		}
		if gotB, err := os.ReadFile(suppFullB); err != nil || !bytes.Equal(gotB, pdfB) {
			t.Fatalf("DATA CORRUPTION — B's local supp.pdf altered before Import commit: err=%v got=%q", err, string(gotB))
		}

		// Crash 2: after_import_before_checkout -> SQLite committed M1 before checkout.
		postImportErr := errors.New("simulated crash at after_import_before_checkout")
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_import_before_checkout" {
				return postImportErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, postImportErr) {
			t.Fatalf("expected after_import_before_checkout crash, got %v", err)
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)

		// Recovery sync on B, then sync on A.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery sync B: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("post-recovery sync A: %v", err)
		}

		// Verify B's own locally-created attB stayed state='ok' with real pdfB bytes (never an LFS pointer)!
		synctest.AssertSQLiteIntegrityOK(t, ctx, devA)
		synctest.AssertSQLiteIntegrityOK(t, ctx, devB)

		var pathBOnB, stateBOnB string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, attB).Scan(&pathBOnB, &stateBOnB); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pathBOnB, "-conflict-") || stateBOnB != "ok" {
			t.Fatalf("B's attB = (%q, %q), want conflict path with state='ok'", pathBOnB, stateBOnB)
		}
		fullBOnB := filepath.Join(devB.LibDir, filepath.FromSlash(pathBOnB))
		if isPtr, err := armsync.FileIsLFSPointer(fullBOnB); err != nil || isPtr {
			t.Fatalf("DATA CORRUPTION — B's conflict-renamed local PDF was replaced with LFS pointer: err=%v isPtr=%v", err, isPtr)
		}
		if gotB, err := os.ReadFile(fullBOnB); err != nil || !bytes.Equal(gotB, pdfB) {
			t.Fatalf("B's conflict-renamed local PDF mismatch: err=%v got=%q", err, string(gotB))
		}

		// attA on OnDemandPDF=true B is state='remote' and downloads cleanly.
		var stateAOnB string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attA).Scan(&stateAOnB); err != nil {
			t.Fatal(err)
		}
		if stateAOnB != "remote" {
			t.Fatalf("B's attA state = %q, want remote", stateAOnB)
		}
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attA); err != nil {
			t.Fatalf("DownloadAttachment attA on B: %v", err)
		}
		if gotA, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(suppRel))); err != nil || !bytes.Equal(gotA, pdfA) {
			t.Fatalf("downloaded attA mismatch on B: err=%v got=%q", err, string(gotA))
		}

		// A has both full PDFs.
		if gotBOnA, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(pathBOnB))); err != nil || !bytes.Equal(gotBOnA, pdfB) {
			t.Fatalf("attB mismatch on A: err=%v got=%q", err, string(gotBOnA))
		}
	})

	t.Run("downloaded_state_ok_pdf_preserved_after_ff_crash_recovery_on_ondemand", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "r4-git-od3b-A")
		devB := newTestDevice(t, "r4-git-od3b-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		// Baseline R0 with p0 + paper.pdf synced to A and OnDemandPDF=true B.
		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdfP0 := []byte("%PDF-1.4\ndownloaded-ondemand-must-stay-ok\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "Downloaded OnDemand Paper", t0, false, pdfP0)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// B downloads p0/paper.pdf -> state='ok' (and DownloadAttachment prunes .git/lfs/objects).
		var attID string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&attID); err != nil {
			t.Fatal(err)
		}
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attID); err != nil {
			t.Fatalf("DownloadAttachment p0 on B: %v", err)
		}

		// A purges p0 and pushes R1.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Fetch R1 into B's state-dir git repo and simulate an externally diverged HEAD
		// while sync:git_imported_rev is still R0 and SQLite has p0/paper.pdf state='ok'.
		gitRepoB := synctest.GitRepoDir(devB, remB.ID)
		if _, _, err := fetchRemoteBranch(ctx, gitRepoB, armsync.DefaultBranch, armsync.Credentials{}, true); err != nil {
			t.Fatal(err)
		}
		gSim := &gitRunner{repoDir: gitRepoB, skipLFS: true}
		if _, err := gSim.run(ctx, "reset", "--hard", "refs/remotes/origin/"+armsync.DefaultBranch); err != nil {
			t.Fatal(err)
		}

		// User edits p0 locally on B before recovery Sync.
		t1 := max(t0+3000, time.Now().UTC().UnixMilli()+1000)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'RestoredOK', updated_at = ? WHERE id = ?`, t1, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery sync B: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("post-recovery sync A: %v", err)
		}

		pdfRel := path.Join(armsync.PaperRelDir(p0), "paper.pdf")
		for _, dev := range []*testDevice{devA, devB} {
			synctest.AssertSQLiteIntegrityOK(t, ctx, dev)
			var state string
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE paper_id = ?`, p0).Scan(&state); err != nil {
				t.Fatalf("%s missing p0 attachment: %v", dev.Name, err)
			}
			if state != "ok" {
				t.Fatalf("%s DATA LOSS / REGRESSION — previously downloaded state='ok' PDF regressed to state=%q", dev.Name, state)
			}
			full := filepath.Join(dev.LibDir, filepath.FromSlash(pdfRel))
			if isPtr, err := armsync.FileIsLFSPointer(full); err != nil || isPtr {
				t.Fatalf("%s p0/paper.pdf replaced with LFS pointer: err=%v isPtr=%v", dev.Name, err, isPtr)
			}
			gotPDF, err := os.ReadFile(full)
			if err != nil || !bytes.Equal(gotPDF, pdfP0) {
				t.Fatalf("%s p0/paper.pdf bytes mismatch: err=%v len=%d", dev.Name, err, len(gotPDF))
			}
		}
	})
}

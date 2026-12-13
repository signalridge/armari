package gitremote

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func paperCount(t *testing.T, dev *testDevice, id string) int {
	t.Helper()
	var n int
	if err := dev.DB.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM papers WHERE id = ? AND deleted_at IS NULL`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func switchBranch(t *testing.T, dev *testDevice, remoteID, branch string) {
	t.Helper()
	ctx := context.Background()
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := dev.Engine.UpdateRemoteTx(ctx, tx, remoteID, armsync.RemoteUpdatePatch{Branch: &branch}, nil)
		return err
	}); err != nil {
		t.Fatalf("switch branch to %s: %v", branch, err)
	}
}

// TestSync_GitBranchSwitchNeverDeletesPapersAddedOnOtherBranch reproduces the
// stale merge base after switching a remote's branch: papers added on the
// other branch must survive switching back, never be deleted silently.
func TestSync_GitBranchSwitchNeverDeletesPapersAddedOnOtherBranch(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	for _, mode := range []string{"update_clears_base", "stale_base_forced", "stale_base_and_key_forced"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			bareURL := synctest.NewBareGitRemote(t)
			devA := newTestDevice(t, "bs-A-"+mode)
			devX := newTestDevice(t, "bs-X-"+mode)
			opts := armsync.RemoteOptions{ConfirmedNotPublic: true}
			remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
			if err != nil {
				t.Fatal(err)
			}
			remX, err := devX.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
			if err != nil {
				t.Fatal(err)
			}

			t0 := time.Now().UTC().UnixMilli()
			p0 := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devA, p0, "Main Paper", t0, false, []byte("%PDF-1.4\nbs-main\n%%EOF\n"))
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatal(err)
			}

			// Switch to branch "test" and add a paper there.
			switchBranch(t, devA, remA.ID, "test")
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("sync on test: %v", err)
			}
			pT := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devA, pT, "Test Branch Paper", t0+10, false, []byte("%PDF-1.4\nbs-test\n%%EOF\n"))
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("second sync on test: %v", err)
			}
			cur, err := devA.Engine.GetRemote(ctx, remA.ID)
			if err != nil || cur.LastSyncRev == "" {
				t.Fatalf("remote after test syncs: %+v err=%v", cur, err)
			}
			staleRev := cur.LastSyncRev

			// Another device advances origin/main.
			if _, err := devX.Engine.Sync(ctx, remX.ID); err != nil {
				t.Fatal(err)
			}
			pX := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devX, pX, "Advanced Main Paper", t0+20, false, []byte("%PDF-1.4\nbs-x\n%%EOF\n"))
			if _, err := devX.Engine.Sync(ctx, remX.ID); err != nil {
				t.Fatal(err)
			}

			// Switch back to main.
			switchBranch(t, devA, remA.ID, armsync.DefaultBranch)
			cur, err = devA.Engine.GetRemote(ctx, remA.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "update_clears_base" {
				if cur.LastSyncRev != "" {
					t.Fatalf("last_sync_rev after branch change = %q, want cleared", cur.LastSyncRev)
				}
				var n int
				_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM meta WHERE key = ?`, armsync.MetaKeyGitImportedRev(remA.ID)).Scan(&n)
				if n != 0 {
					t.Fatalf("imported revision key survived branch change")
				}
			} else {
				// Simulate a stale base (e.g. state written by an older build).
				if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `UPDATE remotes SET last_sync_rev = ? WHERE id = ?`, staleRev, remA.ID); err != nil {
						return err
					}
					if mode == "stale_base_and_key_forced" {
						_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
							armsync.MetaKeyGitImportedRev(remA.ID), staleRev)
						return err
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("sync after switching back: %v", err)
			}
			if paperCount(t, devA, pT) != 1 {
				t.Fatalf("paper added on the other branch was deleted after switching back")
			}
			if paperCount(t, devA, p0) != 1 || paperCount(t, devA, pX) != 1 {
				t.Fatalf("expected main papers present (p0=%d pX=%d)", paperCount(t, devA, p0), paperCount(t, devA, pX))
			}
		})
	}
}

// TestSync_GitImportedRevisionIsPerRemote verifies that syncing one git remote
// never changes which revision on-demand downloads read for another remote.
func TestSync_GitImportedRevisionIsPerRemote(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareA := synctest.NewBareGitRemote(t)
	bareB := synctest.NewBareGitRemote(t)
	srcA := newTestDevice(t, "pr-srcA")
	srcB := newTestDevice(t, "pr-srcB")
	dev := newTestDevice(t, "pr-dev")
	opts := armsync.RemoteOptions{ConfirmedNotPublic: true}

	sA, err := srcA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareA, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
	if err != nil {
		t.Fatal(err)
	}
	sB, err := srcB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareB, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC().UnixMilli()
	pA := synctest.NewUUIDv7(t)
	pB := synctest.NewUUIDv7(t)
	pdfB := []byte("%PDF-1.4\nper-remote-B\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, srcA, pA, "Paper On A", t0, false, []byte("%PDF-1.4\nper-remote-A\n%%EOF\n"))
	attB := synctest.SeedPaperWithPDF(t, srcB, pB, "Paper On B", t0+1, false, pdfB)
	if _, err := srcA.Engine.Sync(ctx, sA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := srcB.Engine.Sync(ctx, sB.ID); err != nil {
		t.Fatal(err)
	}

	onDemand := armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true}
	remB, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareB, Branch: armsync.DefaultBranch, Enabled: true, Options: onDemand}, "")
	if err != nil {
		t.Fatal(err)
	}
	remA, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareA, Branch: armsync.DefaultBranch, Enabled: true, Options: onDemand}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dev.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	revA, err := readGitImportedRev(ctx, dev.DB.Reader(), remA.ID)
	if err != nil {
		t.Fatal(err)
	}
	revB, err := readGitImportedRev(ctx, dev.DB.Reader(), remB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if revA == "" || revB == "" || revA == revB {
		t.Fatalf("expected distinct per-remote imported revisions, got A=%q B=%q", revA, revB)
	}

	var state, relPath string
	if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT state, path FROM attachments WHERE id = ?`, attB).Scan(&state, &relPath); err != nil {
		t.Fatal(err)
	}
	if state != "remote" {
		t.Fatalf("attachment from B state = %q, want remote", state)
	}
	if err := dev.Engine.DownloadAttachment(ctx, remB.ID, attB); err != nil {
		t.Fatalf("on-demand download from B after syncing A: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(relPath)))
	if err != nil || !bytes.Equal(got, pdfB) {
		t.Fatalf("downloaded PDF mismatch: err=%v got=%q", err, got)
	}
}

// TestSync_OtherRemotesPendingJournalDoesNotFailSync verifies that a sync never
// replays another remote's materialization journal while that remote's lock is
// held (its holder owns the replay): a broken journal behind a busy lock must
// not fail this remote's sync nor be touched by it.
func TestSync_OtherRemotesPendingJournalDoesNotFailSync(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bare1 := synctest.NewBareGitRemote(t)
	bare2 := synctest.NewBareGitRemote(t)
	dev := newTestDevice(t, "jr-dev")
	opts := armsync.RemoteOptions{ConfirmedNotPublic: true}
	rem1, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bare1, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
	if err != nil {
		t.Fatal(err)
	}
	rem2, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bare2, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
	if err != nil {
		t.Fatal(err)
	}
	// A journal for rem2 whose staged file is missing: replaying it fails.
	plan := `{"copies":[{"target_rel":"papers/zz/missing.pdf","staged_rel":"missing.pdf"}]}`
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sync_materialization_journal (remote_id, revision, stage_dir, plan_json, created_at) VALUES (?, 'r', ?, ?, 1)`,
			rem2.ID, filepath.Join(t.TempDir(), "stage"), plan)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	unlock := dev.Engine.LockRemote(rem2.ID)
	defer unlock()
	synctest.SeedPaperWithPDF(t, dev, synctest.NewUUIDv7(t), "Paper", time.Now().UTC().UnixMilli(), false, []byte("%PDF-1.4\njr\n%%EOF\n"))
	if _, err := dev.Engine.Sync(ctx, rem1.ID); err != nil {
		t.Fatalf("sync of remote 1 failed because of remote 2's pending journal: %v", err)
	}
	var n int
	if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_materialization_journal WHERE remote_id = ?`, rem2.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("remote 2's journal row was touched by remote 1's sync: n=%d err=%v", n, err)
	}
}

// TestSync_GitMissingImportedRevKeepsBaseAndDeletions verifies that when the
// state repo is re-rooted (the per-remote imported-revision key is missing, as
// on the first sync after upgrading), the recorded last_sync_rev still serves
// as merge base: a collection another device deleted stays deleted and no
// conflicts are raised.
func TestSync_GitMissingImportedRevKeepsBaseAndDeletions(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "mk-A")
	devX := newTestDevice(t, "mk-X")
	opts := armsync.RemoteOptions{ConfirmedNotPublic: true}
	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
	if err != nil {
		t.Fatal(err)
	}
	remX, err := devX.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: opts}, "")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC().UnixMilli()
	synctest.SeedPaperWithPDF(t, devA, synctest.NewUUIDv7(t), "Paper", t0, false, []byte("%PDF-1.4\nmk\n%%EOF\n"))
	colID := synctest.NewUUIDv7(t)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO collections (id, name, position) VALUES (?, 'Doomed', 0)`, colID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devX.Engine.Sync(ctx, remX.ID); err != nil {
		t.Fatal(err)
	}
	if err := devX.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, colID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devX.Engine.Sync(ctx, remX.ID); err != nil {
		t.Fatal(err)
	}

	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, armsync.MetaKeyGitImportedRev(remA.ID))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("sync after clearing imported rev key: %v", err)
	}
	var n int
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM collections WHERE id = ?`, colID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("collection deleted on another device was resurrected (n=%d err=%v)", n, err)
	}
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE remote_id = ?`, remA.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expected no conflicts, got %d (err=%v)", n, err)
	}
}

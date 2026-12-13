package gitremote

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func assertZeroGitRemoteTrace(t *testing.T, bareURL, secretPID, secretSHA string) {
	t.Helper()
	bareDir := strings.TrimPrefix(bareURL, "file://")
	out, err := exec.Command("git", "-C", bareDir, "log", "--all", "--name-only", "--pretty=format:").Output()
	if err != nil {
		revs, _ := exec.Command("git", "-C", bareDir, "rev-list", "--all").Output()
		if strings.TrimSpace(string(revs)) != "" {
			t.Fatalf("git log --all failed on non-empty bare repo: %v", err)
		}
	} else if strings.Contains(string(out), armsync.PaperRelDir(secretPID)) {
		t.Fatalf("PRIVACY LEAK: %s found in bare remote git log --all:\n%s", secretPID, string(out))
	}
	objs, _ := exec.Command("git", "-C", bareDir, "rev-list", "--all", "--objects").Output()
	if strings.Contains(string(objs), armsync.PaperRelDir(secretPID)) {
		t.Fatalf("PRIVACY LEAK: %s found in bare remote rev-list --all --objects:\n%s", secretPID, string(objs))
	}
	lfsObj := filepath.Join(bareDir, "lfs", "objects", secretSHA[:2], secretSHA[2:4], secretSHA)
	if _, err := os.Stat(lfsObj); err == nil {
		t.Fatalf("PRIVACY LEAK: secret LFS object %s uploaded to bare remote", lfsObj)
	}
}

// TestSync_GitRemoteKnownParentAdversarialSequences verifies resolveRemoteKnownGitParent
// across empty-remote post-merge tombstones, sole-paper privatisation rewinding
// HEAD cleanly, and peer force-push orphan histories.
func TestSync_GitRemoteKnownParentAdversarialSequences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable || !ProbeTools(ctx).LFSAvailable {
		t.Skip("git or git-lfs unavailable")
	}

	t.Run("first_sync_empty_remote_postmerge_tombstone_then_privatise", func(t *testing.T) {
		t.Parallel()
		for _, failPush := range []bool{false, true} {
			remoteURL := synctest.NewBareGitRemote(t)
			devB := newTestDevice(t, "l3-empty-B")
			remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
				Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
				Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: false},
			}, "")

			t0 := time.Now().UTC().UnixMilli()
			pTomb := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devB, pTomb, "Expired Tombstone", t0, false, []byte("%PDF-1.4\ntomb\n%%EOF\n"))
			expiredAt := t0 - 40*24*int64(time.Hour/time.Millisecond)
			if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, expiredAt, expiredAt, pTomb)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			pSecret := synctest.NewUUIDv7(t)
			secretPDF := []byte("%PDF-1.4\nempty-remote-secret-pdf\n%%EOF\n")
			sum := sha256.Sum256(secretPDF)
			secretSHA := hex.EncodeToString(sum[:])
			synctest.SeedPaperWithPDF(t, devB, pSecret, "Secret On Empty Remote", t0+100, false, secretPDF)

			pPub := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devB, pPub, "Public On Empty Remote", t0+200, false, []byte("%PDF-1.4\nempty-pub\n%%EOF\n"))

			if !failPush {
				toggled := false
				devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
					if phase == "after_import_before_push" && !toggled {
						toggled = true
						return devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
							_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+1000, pSecret)
							return err
						})
					}
					return nil
				})
				if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
					t.Fatalf("Sync failed: %v", err)
				}
				devB.Engine.SetGitSyncPhaseHookForTest(nil)
			} else {
				boom := errors.New("push failed on empty remote")
				devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
					if phase == "after_import_before_push" {
						return boom
					}
					return nil
				})
				if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, boom) {
					t.Fatalf("expected boom, got %v", err)
				}
				devB.Engine.SetGitSyncPhaseHookForTest(nil)
				if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+1000, pSecret)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
					t.Fatalf("follow-up Sync failed: %v", err)
				}
			}

			assertZeroGitRemoteTrace(t, remoteURL, pSecret, secretSHA)
		}
	})

	t.Run("sole_new_paper_privatised_rewinds_head_cleanly", func(t *testing.T) {
		t.Parallel()
		remoteURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "l3-sole-A")
		devB := newTestDevice(t, "l3-sole-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
		}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
		}, "")

		t0 := time.Now().UTC().UnixMilli()
		pBase := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pBase, "Base", t0, false, []byte("%PDF-1.4\nbase\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		pPeer := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPeer, "Peer", t0+500, false, []byte("%PDF-1.4\npeer\n%%EOF\n"))
		resA, err := devA.Engine.Sync(ctx, remA.ID)
		if err != nil {
			t.Fatal(err)
		}

		pSecret := synctest.NewUUIDv7(t)
		secretPDF := []byte("%PDF-1.4\nsole-secret-pdf\n%%EOF\n")
		sum := sha256.Sum256(secretPDF)
		secretSHA := hex.EncodeToString(sum[:])
		synctest.SeedPaperWithPDF(t, devB, pSecret, "Sole Secret", t0+600, false, secretPDF)

		toggled := false
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_import_before_push" && !toggled {
				toggled = true
				return devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+2000, pSecret)
					return err
				})
			}
			return nil
		})
		resB, err := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetGitSyncPhaseHookForTest(nil)
		if err != nil {
			t.Fatalf("devB Sync failed: %v", err)
		}
		if resB.Pushed {
			t.Fatalf("expected Pushed=false when sole local paper became private, got Pushed=true")
		}
		if resB.Revision != resA.Revision {
			t.Fatalf("expected Revision=%s (R1), got %s", resA.Revision, resB.Revision)
		}
		assertZeroGitRemoteTrace(t, remoteURL, pSecret, secretSHA)
	})

	t.Run("peer_force_push_after_failed_push_and_privatise", func(t *testing.T) {
		t.Parallel()
		remoteURL := synctest.NewBareGitRemote(t)
		bareDir := strings.TrimPrefix(remoteURL, "file://")
		devA := newTestDevice(t, "l3-fp-A")
		devB := newTestDevice(t, "l3-fp-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
		}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
		}, "")

		t0 := time.Now().UTC().UnixMilli()
		pBase := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pBase, "Base", t0, false, []byte("%PDF-1.4\nfp-base\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		pPeer := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPeer, "Peer", t0+500, false, []byte("%PDF-1.4\nfp-peer\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		pSecret := synctest.NewUUIDv7(t)
		secretPDF := []byte("%PDF-1.4\nfp-secret-pdf\n%%EOF\n")
		sum := sha256.Sum256(secretPDF)
		secretSHA := hex.EncodeToString(sum[:])
		synctest.SeedPaperWithPDF(t, devB, pSecret, "FP Secret", t0+600, false, secretPDF)
		pPubB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pPubB, "FP Public B", t0+700, false, []byte("%PDF-1.4\nfp-pub-b\n%%EOF\n"))

		boom := errors.New("push failed before force-push")
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_import_before_push" {
				return boom
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, boom) {
			t.Fatalf("expected boom, got %v", err)
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)

		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+2000, pSecret)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		orphanRepo := t.TempDir()
		for _, args := range [][]string{
			{"init", "-b", armsync.DefaultBranch},
			{"config", "user.name", "force-peer"},
			{"config", "user.email", "force@peer.local"},
		} {
			if out, err := exec.Command("git", append([]string{"-C", orphanRepo}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %s (%v)", args, string(out), err)
			}
		}
		_ = os.WriteFile(filepath.Join(orphanRepo, ".gitattributes"), []byte("*.pdf filter=lfs diff=lfs merge=lfs -text\n"), 0o644)
		for _, args := range [][]string{
			{"add", ".gitattributes"},
			{"commit", "-m", "orphan"},
			{"push", "--force", bareDir, "HEAD:refs/heads/" + armsync.DefaultBranch},
		} {
			if out, err := exec.Command("git", append([]string{"-C", orphanRepo}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %s (%v)", args, string(out), err)
			}
		}

		_, _ = devB.Engine.Sync(ctx, remB.ID)
		assertZeroGitRemoteTrace(t, remoteURL, pSecret, secretSHA)
	})
}

// TestSync_ResolveRemoteKnownGitParentFailsClosedOnRefResetError verifies N1:
// if resetting the unpushed local branch fails (e.g. locked ref),
// resolveRemoteKnownGitParent returns an error rather than silently leaving
// HEAD at an unpushed commit — on both the unborn reset (update-ref -d) and
// merge-base rewind (updateGitRepoHead) paths.
func TestSync_ResolveRemoteKnownGitParentFailsClosedOnRefResetError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable {
		t.Skip("git unavailable")
	}

	t.Run("unborn_reset_update_ref_delete", func(t *testing.T) {
		t.Parallel()
		repoDir := filepath.Join(t.TempDir(), "git-repo")
		remoteURL := synctest.NewBareGitRemote(t)
		if err := ensureGitRepo(ctx, repoDir, remoteURL, armsync.DefaultBranch); err != nil {
			t.Fatal(err)
		}
		g := &gitRunner{repoDir: repoDir, skipLFS: true}
		if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := g.run(ctx, "add", "a.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := g.run(ctx, "commit", "-m", "unpushed"); err != nil {
			t.Fatal(err)
		}
		revOut, err := g.run(ctx, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		unpushedRev := strings.TrimSpace(revOut)

		// Place a lock file on refs/heads/main so `git update-ref -d refs/heads/main` fails.
		lockPath := filepath.Join(repoDir, ".git", "refs", "heads", armsync.DefaultBranch+".lock")
		if err := os.WriteFile(lockPath, []byte("locked"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := resolveRemoteKnownGitParent(ctx, repoDir, armsync.DefaultBranch, unpushedRev, ""); err == nil {
			t.Fatalf("expected resolveRemoteKnownGitParent to fail closed when refs/heads/%s.lock blocks reset", armsync.DefaultBranch)
		}
	})

	t.Run("merge_base_rewind_update_git_repo_head", func(t *testing.T) {
		t.Parallel()
		repoDir := filepath.Join(t.TempDir(), "git-repo")
		remoteURL := synctest.NewBareGitRemote(t)
		if err := ensureGitRepo(ctx, repoDir, remoteURL, armsync.DefaultBranch); err != nil {
			t.Fatal(err)
		}
		g := &gitRunner{repoDir: repoDir, skipLFS: true}
		if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := g.run(ctx, "add", "a.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := g.run(ctx, "commit", "-m", "base"); err != nil {
			t.Fatal(err)
		}
		knownOut, err := g.run(ctx, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		knownRev := strings.TrimSpace(knownOut)

		if err := os.WriteFile(filepath.Join(repoDir, "b.txt"), []byte("unpushed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := g.run(ctx, "add", "b.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := g.run(ctx, "commit", "-m", "unpushed"); err != nil {
			t.Fatal(err)
		}
		unpushedOut, err := g.run(ctx, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		unpushedRev := strings.TrimSpace(unpushedOut)

		// Place a lock file on refs/heads/main so updateGitRepoHead fails when rewinding to knownRev.
		lockPath := filepath.Join(repoDir, ".git", "refs", "heads", armsync.DefaultBranch+".lock")
		if err := os.WriteFile(lockPath, []byte("locked"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := resolveRemoteKnownGitParent(ctx, repoDir, armsync.DefaultBranch, unpushedRev, knownRev); err == nil {
			t.Fatalf("expected resolveRemoteKnownGitParent to fail closed when refs/heads/%s.lock blocks updateGitRepoHead", armsync.DefaultBranch)
		}
	})
}

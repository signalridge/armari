package gitremote

import (
	"bytes"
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

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_GitUnpushedMergeNeverLeaksPrivatizedPaperToRemoteHistoryOrLFS
// verifies that neither (a) marking a paper private
// mid-sync at after_import_before_push nor (b) a failed push followed by
// marking a paper private before the next normal sync may leak that paper's
// metadata into remote Git history or its PDF into remote LFS storage.
func TestSync_GitUnpushedMergeNeverLeaksPrivatizedPaperToRemoteHistoryOrLFS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable || !ProbeTools(ctx).LFSAvailable {
		t.Skip("git or git-lfs unavailable")
	}

	assertNoRemoteLeak := func(t *testing.T, bareURL, secretPID, secretSHA string) {
		t.Helper()
		bareDir := strings.TrimPrefix(bareURL, "file://")
		out, err := exec.Command("git", "-C", bareDir, "log", "--all", "--name-only", "--pretty=format:").Output()
		if err != nil {
			t.Fatalf("git log --all on bare remote: %v", err)
		}
		if strings.Contains(string(out), armsync.PaperRelDir(secretPID)) {
			t.Fatalf("PRIVACY BREACH: privatized paper %s appeared in remote Git history:\n%s", secretPID, string(out))
		}
		lfsObj := filepath.Join(bareDir, "lfs", "objects", secretSHA[:2], secretSHA[2:4], secretSHA)
		if _, err := os.Stat(lfsObj); err == nil {
			t.Fatalf("PRIVACY BREACH: privatized PDF LFS object %s was uploaded to bare remote", lfsObj)
		}
	}

	run := func(t *testing.T, failPushFirst bool) {
		remoteURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "l3-A")
		devB := newTestDevice(t, "l3-B")

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: false},
		}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: false},
		}, "")

		t0 := time.Now().UTC().UnixMilli()
		pBase := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pBase, "Base Paper", t0, false, []byte("%PDF-1.4\nl3-base\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A pushes pPeer (R1) so Peer B creates an unpushed merge commit M0.
		pPeer := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPeer, "Peer Paper", t0+1000, false, []byte("%PDF-1.4\nl3-peer\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B has pSecret (initially private=0) AND pPublicB (stays public so push runs!).
		pSecret := synctest.NewUUIDv7(t)
		secretPDF := []byte("%PDF-1.4\nl3-top-secret-unpushed-pdf\n%%EOF\n")
		secretSum := sha256.Sum256(secretPDF)
		secretSHA := hex.EncodeToString(secretSum[:])
		synctest.SeedPaperWithPDF(t, devB, pSecret, "Secret Paper", t0+1500, false, secretPDF)

		pPublicB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pPublicB, "Public B Paper", t0+1600, false, []byte("%PDF-1.4\nl3-pub-b\n%%EOF\n"))

		if !failPushFirst {
			// (a) Mid-sync privatise right at after_import_before_push.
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
				t.Fatalf("devB Sync (mid-sync privatise) failed: %v", err)
			}
			if !toggled || resB.Retries < 1 {
				t.Fatalf("expected hook to toggle and trigger retry: toggled=%v retries=%d", toggled, resB.Retries)
			}
		} else {
			// (b) Push fails after Import (e.g. network error), then user marks
			// pSecret private=1 at leisure, then runs a normal Sync.
			netErr := errors.New("simulated network error before push")
			devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
				if phase == "after_import_before_push" {
					return netErr
				}
				return nil
			})
			if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, netErr) {
				t.Fatalf("expected simulated push failure, got %v", err)
			}
			devB.Engine.SetGitSyncPhaseHookForTest(nil)

			if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+3000, pSecret)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
				t.Fatalf("devB follow-up normal Sync failed: %v", err)
			}
		}

		// Bare remote MUST NOT contain pSecret anywhere in Git history or LFS objects.
		assertNoRemoteLeak(t, remoteURL, pSecret, secretSHA)

		// Peer B still has pPeer imported AND its local private pSecret.
		var bHasPeer, bHasSecret int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pPeer).Scan(&bHasPeer)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ? AND private = 1`, pSecret).Scan(&bHasSecret)
		if bHasPeer != 1 || bHasSecret != 1 {
			t.Fatalf("expected B to keep pPeer (%d) and private pSecret (%d)", bHasPeer, bHasSecret)
		}

		// Peer A syncs: receives pPublicB and NEVER receives pSecret.
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA follow-up Sync: %v", err)
		}
		var aHasPubB, aHasSecret int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pPublicB).Scan(&aHasPubB)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pSecret).Scan(&aHasSecret)
		if aHasPubB != 1 || aHasSecret != 0 {
			t.Fatalf("expected A to have pPublicB (%d) and NOT pSecret (%d)", aHasPubB, aHasSecret)
		}
	}

	t.Run("mid_sync_privatise_after_import_before_push", func(t *testing.T) { run(t, false) })
	t.Run("failed_push_then_privatise_then_normal_sync", func(t *testing.T) { run(t, true) })
}

// TestSync_GitPushRetryReExportsFreshVersions covers:
// when Git attempt=0 commits Import and hits non-fast-forward on push,
// attempt=1 MUST re-export fresh PaperVersions so papers imported on attempt=0
// are NOT falsely flagged as occSkippedPapers and R2's updates + push succeed.
func TestSync_GitPushRetryReExportsFreshVersions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable || !ProbeTools(ctx).LFSAvailable {
		t.Skip("git or git-lfs unavailable")
	}

	remoteURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "r8-j2-A")
	devB := newTestDevice(t, "r8-j2-B")
	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")

	t0 := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, p1, "P1 v1", t0, false, []byte("%PDF-1.4\nj2-p1\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Device B has its own local paper p2 (not yet synced).
	p2 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devB, p2, "P2 Local", t0+1000, false, []byte("%PDF-1.4\nj2-p2\n%%EOF\n"))

	// On Device B's attempt=0 right before push (after Import committed p1!),
	// Device A updates p1.Title to "P1 v2", adds p3, and pushes R2 so B's push
	// is rejected (non-fast-forward) and B retries attempt=1!
	p3 := synctest.NewUUIDv7(t)
	racedOnce := false
	devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_import_before_push" && !racedOnce {
			racedOnce = true
			if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'P1 v2', updated_at = ? WHERE id = ?`, t0+5000, p1)
				return err
			}); err != nil {
				return err
			}
			synctest.SeedPaperWithPDF(t, devA, p3, "P3 R2", t0+5000, false, []byte("%PDF-1.4\nj2-p3\n%%EOF\n"))
			_, err := devA.Engine.Sync(ctx, remA.ID)
			return err
		}
		return nil
	})
	resB, err := devB.Engine.Sync(ctx, remB.ID)
	devB.Engine.SetGitSyncPhaseHookForTest(nil)
	if err != nil {
		t.Fatalf("devB Sync with push-retry failed: %v", err)
	}
	if !racedOnce {
		t.Fatalf("expected after_import_before_push hook to fire")
	}
	if !resB.Pushed || resB.Retries == 0 {
		t.Fatalf("expected push retry to succeed and push (retries=%d pushed=%v)", resB.Retries, resB.Pushed)
	}

	var titleP1 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, p1).Scan(&titleP1); err != nil {
		t.Fatal(err)
	}
	if titleP1 != "P1 v2" {
		t.Fatalf("p1 title on B after retry = %q, want 'P1 v2' (stale expRep falsely skipped p1!)", titleP1)
	}
	var countP3 int
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, p3).Scan(&countP3)
	if countP3 != 1 {
		t.Fatalf("expected p3 on B after retry, got %d", countP3)
	}
	// Verify GitImportedRev matches the pushed HEAD!
	importedRev, err := readGitImportedRev(ctx, devB.DB.Reader(), remB.ID)
	if err != nil || importedRev != resB.Revision {
		t.Fatalf("GitImportedRev %q != pushed Revision %q (err=%v)", importedRev, resB.Revision, err)
	}
}

// TestSync_PublicMetadataOnlyGitConflictKeepsVerifiedLocalPDFAsOK
// covers the case of a public
// metadata-only Git remote (skipPDFs=true), skipPDFs only controls what is
// uploaded, NEVER local disk staging of conflict-renamed verified PDFs.
func TestSync_PublicMetadataOnlyGitConflictKeepsVerifiedLocalPDFAsOK(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable || !ProbeTools(ctx).LFSAvailable {
		t.Skip("git or git-lfs unavailable")
	}

	remoteURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "r8-j5-A")
	devB := newTestDevice(t, "r8-j5-B")
	devA.Engine.SetVisibilityCheckerForTest(synctest.StaticVisibility{Vis: armsync.VisibilityPublic})
	devB.Engine.SetVisibilityCheckerForTest(synctest.StaticVisibility{Vis: armsync.VisibilityPublic})

	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true,
		Options: armsync.RemoteOptions{AllowPublicMetadataOnly: true},
	}, "")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true,
		Options: armsync.RemoteOptions{AllowPublicMetadataOnly: true},
	}, "")

	t0 := time.Now().UTC().UnixMilli()
	p0 := synctest.NewUUIDv7(t)
	pdfBase := []byte("%PDF-1.4\nr8-j5-base\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p0, "J5 Public Meta Paper", t0, false, pdfBase)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	var att0ID, att0Rel string
	_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT id, path FROM attachments WHERE paper_id = ?`, p0).Scan(&att0ID, &att0Rel)

	// Device A replaces att0 on disk & SQLite with verified pdfA (t0+2000, state='ok').
	pdfA := []byte("%PDF-1.4\nr8-j5-local-verified-A\n%%EOF\n")
	sumA := sha256.Sum256(pdfA)
	shaA := hex.EncodeToString(sumA[:])
	if err := os.WriteFile(filepath.Join(devA.LibDir, filepath.FromSlash(att0Rel)), pdfA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ?, state = 'ok' WHERE id = ?`, shaA, len(pdfA), att0ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+2000, p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Device B updates att0 metadata to shaB (t0+5000) and pushes R1.
	pdfB := []byte("%PDF-1.4\nr8-j5-peer-B\n%%EOF\n")
	sumB := sha256.Sum256(pdfB)
	shaB := hex.EncodeToString(sumB[:])
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE id = ?`, shaB, len(pdfB), att0ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+5000, p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Device A syncs: ThreeWayMerge creates conflict copy for A's pdfA at paper-conflict-<shaA8>.pdf!
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("devA Sync on public metadata-only remote failed: %v", err)
	}

	// Assert Device A's verified pdfA conflict attachment is state='ok' AND exists on disk!
	var conflictPath, conflictState string
	err := devA.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE paper_id = ? AND sha256 = ?`, p0, shaA).Scan(&conflictPath, &conflictState)
	if err != nil {
		t.Fatalf("query pdfA attachment on A: %v", err)
	}
	if conflictState != model.StateOK {
		t.Fatalf("verified local pdfA downgraded to state=%q on public metadata-only remote, want ok (path=%s)", conflictState, conflictPath)
	}
	gotA, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(conflictPath)))
	if err != nil || !bytes.Equal(gotA, pdfA) {
		t.Fatalf("conflict-renamed pdfA missing/mismatch at %s: err=%v len=%d", conflictPath, err, len(gotA))
	}

	// Also verify ZERO .pdf files were uploaded to the public bare Git remote!
	bareDir := strings.TrimPrefix(remoteURL, "file://")
	out, err := exec.Command("git", "-C", bareDir, "ls-tree", "-r", "--name-only", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.HasSuffix(strings.ToLower(line), ".pdf") {
			t.Fatalf("public metadata-only remote contains uploaded PDF %q!", line)
		}
	}
}

// TestSync_GitIsolationPortableEmptyConfigAndNoDevNull covers:
// (a) gitRunner env/args NEVER contain os.DevNull (breaks Windows Git/git-lfs);
//
//	instead GIT_CONFIG_GLOBAL and core.hooksPath point to an absolute 0-byte
//	regular file with GIT_CONFIG_NOSYSTEM=1;
//
// (b) ProbeTools and batchCatFiles use the same isolated environment so a
//
//	malformed ~/.gitconfig in HOME never breaks ProbeTools or Git Sync.
func TestSync_GitIsolationPortableEmptyConfigAndNoDevNull(t *testing.T) {
	ctx := context.Background()

	t.Run("git_runner_env_and_args_contain_no_devnull", func(t *testing.T) {
		g := &gitRunner{repoDir: t.TempDir()}
		args, env, err := g.commandArgsAndEnv()
		if err != nil {
			t.Fatalf("commandArgsAndEnv: %v", err)
		}
		for _, a := range args {
			if strings.Contains(a, os.DevNull) || strings.Contains(a, "/dev/null") || strings.EqualFold(a, "NUL") {
				t.Fatalf("gitRunner args must not contain os.DevNull, got %q", a)
			}
		}
		hasNoSystem := false
		var cfgGlobal string
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			if strings.Contains(v, os.DevNull) || strings.Contains(v, "/dev/null") {
				t.Fatalf("gitRunner env %s=%q must not contain os.DevNull", k, v)
			}
			if k == "GIT_CONFIG_SYSTEM" {
				t.Fatalf("gitRunner env must not set GIT_CONFIG_SYSTEM (use GIT_CONFIG_NOSYSTEM=1 only), got %q", kv)
			}
			if k == "GIT_CONFIG_NOSYSTEM" && v == "1" {
				hasNoSystem = true
			}
			if k == "GIT_CONFIG_GLOBAL" {
				cfgGlobal = v
			}
		}
		if !hasNoSystem {
			t.Fatalf("expected GIT_CONFIG_NOSYSTEM=1 in gitRunner env")
		}
		if cfgGlobal == "" || !filepath.IsAbs(cfgGlobal) {
			t.Fatalf("expected absolute regular file path for GIT_CONFIG_GLOBAL, got %q", cfgGlobal)
		}
		info, err := os.Stat(cfgGlobal)
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
			t.Fatalf("expected 0-byte regular file at GIT_CONFIG_GLOBAL=%q, stat err=%v info=%v", cfgGlobal, err, info)
		}
	})

	t.Run("broken_global_gitconfig_ignored_by_probe_tools_and_batch_cat_files", func(t *testing.T) {
		baselineTools := ProbeTools(ctx)
		if !baselineTools.GitAvailable || !baselineTools.LFSAvailable {
			t.Skip("git or git-lfs unavailable")
		}
		remoteURL := synctest.NewBareGitRemote(t)

		brokenHome := t.TempDir()
		if err := os.WriteFile(filepath.Join(brokenHome, ".gitconfig"), []byte("[broken syntax\n\tbad = \n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", brokenHome)
		t.Setenv("USERPROFILE", brokenHome)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(brokenHome, "xdg"))

		tools := ProbeTools(ctx)
		if !tools.GitAvailable || !tools.LFSAvailable {
			t.Fatalf("ProbeTools must succeed under broken ~/.gitconfig: got %+v", tools)
		}

		devA := newTestDevice(t, "r8-j6-A")
		devB := newTestDevice(t, "r8-j6-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")

		p0 := synctest.NewUUIDv7(t)
		nowMS := time.Now().UTC().UnixMilli()
		if _, err := devA.DB.Writer().ExecContext(ctx, `
			INSERT INTO papers (id, seq, title, year, added_at, updated_at, private)
			VALUES (?, 1, ?, 2026, ?, ?, 0)
		`, p0, "J6 Broken Global Config Paper", nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync failed under broken ~/.gitconfig: %v", err)
		}
		// devB exercises newGitTreeReader -> batchCatFiles under broken ~/.gitconfig!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync (batchCatFiles) failed under broken ~/.gitconfig: %v", err)
		}
	})
}

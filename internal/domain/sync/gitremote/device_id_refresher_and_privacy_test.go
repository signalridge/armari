package gitremote

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_GitIsolatedFromUserConfigAndEmptyHome verifies that internal
// state-dir Git + Git LFS sync works with HOME pointing at an empty directory
// (no ~/.gitconfig / no global user.name or user.email, as on Linux CI runners)
// AND ignores hostile global git config (gpgsign, autocrlf, custom hooksPath).
func TestSync_GitIsolatedFromUserConfigAndEmptyHome(t *testing.T) {
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable || !ProbeTools(ctx).LFSAvailable {
		t.Skip("git or git-lfs unavailable")
	}

	t.Run("empty_home_no_global_gitconfig", func(t *testing.T) {
		emptyHome := t.TempDir()
		t.Setenv("HOME", emptyHome)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(emptyHome, "xdg"))
		t.Setenv("USERPROFILE", emptyHome)
		t.Setenv("GIT_AUTHOR_NAME", "")
		t.Setenv("GIT_AUTHOR_EMAIL", "")
		t.Setenv("GIT_COMMITTER_NAME", "")
		t.Setenv("GIT_COMMITTER_EMAIL", "")

		remoteURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "ci-empty-home-A")
		devB := newTestDevice(t, "ci-empty-home-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
		}, "")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nempty-home-lfs-payload\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "Empty Home Paper", t0, false, pdf0)

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync with empty HOME failed: %v", err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync with empty HOME failed: %v", err)
		}

		// Also exercise a 3-way merge commit under empty HOME.
		pB := synctest.NewUUIDv7(t)
		pdfB := []byte("%PDF-1.4\nempty-home-merge-B\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devB, pB, "Empty Home Merge B", t0+1000, false, pdfB)
		pA2 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pA2, "Empty Home Merge A2", t0+2000, false, []byte("%PDF-1.4\nempty-home-merge-A2\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA second Sync with empty HOME failed: %v", err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB merge Sync with empty HOME failed: %v", err)
		}

		var rel0 string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p0).Scan(&rel0); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel0)))
		if err != nil || !bytes.Equal(got, pdf0) {
			t.Fatalf("expected verified PDF on devB under empty HOME: err=%v len=%d", err, len(got))
		}
	})

	t.Run("ignores_hostile_global_gitconfig_hooks_and_gpgsign", func(t *testing.T) {
		hostileHome := t.TempDir()
		hooksDir := filepath.Join(hostileHome, "bad-hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, hookName := range []string{"pre-commit", "pre-push", "post-checkout", "post-merge"} {
			hookPath := filepath.Join(hooksDir, hookName)
			if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho hostile hook ran >&2\nexit 99\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		hostileCfg := "[user]\n\tname = HostileUser\n\temail = hostile@example.com\n" +
			"[commit]\n\tgpgsign = true\n" +
			"[gpg]\n\tprogram = /nonexistent/gpg-must-not-run\n" +
			"[core]\n\tautocrlf = true\n\thooksPath = " + filepath.ToSlash(hooksDir) + "\n"
		if err := os.WriteFile(filepath.Join(hostileHome, ".gitconfig"), []byte(hostileCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", hostileHome)
		t.Setenv("USERPROFILE", hostileHome)

		remoteURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "ci-hostile-cfg-A")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Hostile Config Paper", time.Now().UTC().UnixMilli(), false, []byte("%PDF-1.4\nhostile-cfg\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("Sync failed under hostile global .gitconfig: %v", err)
		}
	})
}

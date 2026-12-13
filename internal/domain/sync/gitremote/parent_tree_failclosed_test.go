package gitremote

import (
	"context"
	"database/sql"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestCommitLocalGitSnapshot_FailsClosedOnUnreadableParentTree(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	repoDir := t.TempDir()
	g := &gitRunner{repoDir: repoDir, skipLFS: true}
	if _, err := g.run(ctx, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}

	exportDir := t.TempDir()
	libDir := t.TempDir()
	// Passing a bogus/unreadable parentRev must fail closed rather than silently
	// clearing parentEntries and dropping preserved/on-demand entries.
	_, _, err := commitLocalGitSnapshot(
		ctx, repoDir, libDir, exportDir, "main", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		nil, nil, nil, "test", "test@local", "msg", false,
	)
	if err == nil {
		t.Fatal("commitLocalGitSnapshot succeeded with unreadable parentRev, want fail-closed error")
	}
	if !strings.Contains(err.Error(), "list parent git tree") {
		t.Fatalf("commitLocalGitSnapshot failed late (%v) instead of failing closed on listGitTreeEntries", err)
	}
}

func TestGitSync_FailsClosedWhenParentSnapshotUnparsable(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareDir := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "dev-a")
	devB := newTestDevice(t, "dev-b")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     bareDir,
		Branch:  "main",
		Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: true},
	}, "")
	if err != nil {
		t.Fatalf("AddRemote A: %v", err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     bareDir,
		Branch:  "main",
		Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: false},
	}, "")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	// Device A pushes a private paper + a public paper.
	now := time.Now().UTC().UnixMilli()
	privID := synctest.NewUUIDv7(t)
	pubID := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, privID, "Peer A Private Paper", now, true, []byte("%PDF-1.4\npriv\n%%EOF\n"))
	synctest.SeedPaperWithPDF(t, devA, pubID, "Peer A Public Paper", now+1, false, []byte("%PDF-1.4\npub\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}

	// Device B (IncludePrivate=false) syncs so its local parentRev has both papers
	// (with Peer A's private paper preserved as opaque).
	resB1, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("Sync B1: %v", err)
	}

	// Now corrupt a paper.json in a commit that becomes both remote HEAD and B's
	// local parentRev, while keeping Peer A's private paper present in that commit.
	// When B syncs with !remoteChanged, ParseSnapshot on parentTree fails and B
	// MUST fail closed instead of pushing a commit that drops Peer A's private paper.
	workDir := filepath.Join(t.TempDir(), "work")
	gClone := &gitRunner{repoDir: filepath.Dir(workDir), skipLFS: true}
	if _, err := gClone.run(ctx, "clone", "--branch", "main", bareDir, workDir); err != nil {
		t.Fatalf("git clone: %v", err)
	}
	gWork := &gitRunner{repoDir: workDir, skipLFS: true}
	if _, err := gWork.run(ctx, "config", "user.name", "corruptor"); err != nil {
		t.Fatalf("git config name: %v", err)
	}
	if _, err := gWork.run(ctx, "config", "user.email", "corruptor@local"); err != nil {
		t.Fatalf("git config email: %v", err)
	}
	corruptPaperPath := filepath.Join(workDir, filepath.FromSlash(path.Join(armsync.PaperRelDir(pubID), "paper.json")))
	if err := os.WriteFile(corruptPaperPath, []byte("{corrupted json"), 0o600); err != nil {
		t.Fatalf("write corrupt paper.json: %v", err)
	}
	if _, err := gWork.run(ctx, "add", "."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := gWork.run(ctx, "commit", "-m", "corrupt public paper.json"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	corruptRev, err := gWork.run(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse: %v", err)
	}
	corruptRev = strings.TrimSpace(corruptRev)
	if _, err := gWork.run(ctx, "push", "origin", "main"); err != nil {
		t.Fatalf("git push: %v", err)
	}

	// Fast-forward B's internal git repo and DB cursor to corruptRev so B's
	// parentRev == remoteRev (!remoteChanged).
	bGitDir := synctest.GitRepoDir(devB, remB.ID)
	gB := &gitRunner{repoDir: bGitDir, skipLFS: true}
	if _, err := gB.run(ctx, "fetch", "origin", "main"); err != nil {
		t.Fatalf("git fetch B: %v", err)
	}
	if _, err := gB.run(ctx, "update-ref", "refs/heads/main", corruptRev); err != nil {
		t.Fatalf("update-ref B: %v", err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE remotes SET last_sync_rev = ? WHERE id = ?`, corruptRev, remB.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`, armsync.MetaKeyGitImportedRev(remB.ID), corruptRev)
		return err
	}); err != nil {
		t.Fatalf("update B cursor: %v", err)
	}
	_ = resB1

	// B makes a local edit so it would want to push if it didn't fail closed.
	newLocalID := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devB, newLocalID, "Local B Paper", now+1000, false, []byte("%PDF-1.4\nlocal-b\n%%EOF\n"))

	if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
		t.Fatal("Sync B2 succeeded despite unparsable parent snapshot, risking silent deletion of opaque remote private papers")
	}

	// Verify bare remote HEAD was NOT overwritten to delete Peer A's private paper.
	barePath := strings.TrimPrefix(bareDir, "file://")
	gBare := &gitRunner{repoDir: barePath, skipLFS: true}
	headAfter, err := gBare.run(ctx, "rev-parse", "refs/heads/main")
	if err != nil {
		t.Fatalf("bare rev-parse: %v", err)
	}
	headAfter = strings.TrimSpace(headAfter)
	if headAfter != corruptRev {
		t.Fatalf("remote HEAD moved from %s to %s on unparsable parent snapshot", corruptRev, headAfter)
	}
	entries, err := listGitTreeEntries(ctx, barePath, headAfter)
	if err != nil {
		t.Fatalf("listGitTreeEntries bare: %v", err)
	}
	privRel := path.Join(armsync.PaperRelDir(privID), "paper.json")
	if _, ok := entries[privRel]; !ok {
		t.Fatalf("Peer A's private paper %s was deleted from remote!", privRel)
	}
}

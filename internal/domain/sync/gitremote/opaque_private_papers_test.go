package gitremote

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_GitUnchangedRemoteOpaquePrivateDoesNotPushHybridTreeOrLeakLFS
// verifies that when a Git user previously synced a private paper with
// IncludePrivate=true and then toggles IncludePrivate=false, flips the local
// paper to private=0, and adds local notes and a supplemental PDF, commitLocalGitSnapshot
// strips all local paths for parent-opaque-private papers before restoring
// preserveEntries — never pushing a hybrid tree or leaking local notes/LFS PDFs.
func TestSync_GitUnchangedRemoteOpaquePrivateDoesNotPushHybridTreeOrLeakLFS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable || !ProbeTools(ctx).LFSAvailable {
		t.Skip("git or git-lfs unavailable")
	}

	remoteURL := synctest.NewBareGitRemote(t)
	dev := newTestDevice(t, "git-opaque-hybrid")
	rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	pPriv := synctest.NewUUIDv7(t)
	pPub := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, dev, pPriv, "Originally Private Paper", t0, true, []byte("%PDF-1.4\ngit-hybrid-priv\n%%EOF\n"))
	synctest.SeedPaperWithPDF(t, dev, pPub, "Public Paper", t0+10, false, []byte("%PDF-1.4\ngit-hybrid-pub\n%%EOF\n"))

	res1, err := dev.Engine.Sync(ctx, rem.ID)
	if err != nil {
		t.Fatalf("Sync #1: %v", err)
	}

	// Toggle IncludePrivate=false, flip pPriv to private=0, add a local note and
	// a new supplemental managed PDF on pPriv.
	incPriv := false
	if _, err := dev.Engine.UpdateRemote(ctx, rem.ID, armsync.RemoteUpdatePatch{IncludePrivate: &incPriv}); err != nil {
		t.Fatal(err)
	}
	noteID := synctest.NewUUIDv7(t)
	suppAttID := synctest.NewUUIDv7(t)
	suppBytes := []byte("%PDF-1.4\nsupplement-secret-local-pdf\n%%EOF\n")
	suppSum := sha256.Sum256(suppBytes)
	suppSHA := hex.EncodeToString(suppSum[:])
	suppRel := path.Join(armsync.PaperRelDir(pPriv), "supplement.pdf")
	suppDisk := filepath.Join(dev.LibDir, filepath.FromSlash(suppRel))
	if err := os.MkdirAll(filepath.Dir(suppDisk), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(suppDisk, suppBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET private = 0, updated_at = ? WHERE id = ?`, t0+2000, pPriv); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'Local note that must not leak', 'user', ?, ?)`, noteID, pPriv, t0+2100, t0+2100); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, suppAttID, pPriv, suppRel, suppSHA, len(suppBytes), t0+2200, t0+2200)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Sync #2 with only pPriv changed must NOT create or push a hybrid commit.
	res2, err := dev.Engine.Sync(ctx, rem.ID)
	if err != nil {
		t.Fatalf("Sync #2: %v", err)
	}
	if res2.Pushed {
		t.Fatalf("Sync #2 unexpectedly pushed a commit (%s vs %s) when only parent-opaque-private paper changed", res2.Revision, res1.Revision)
	}

	// Even when an unrelated public paper forces a new commit & push on Sync #3,
	// pPriv's directory in the pushed Git tree must contain ONLY the verbatim R1
	// entries (paper.json + paper.pdf) and NEVER the local note or supplement.pdf.
	pPub2 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, dev, pPub2, "Second Public Paper", t0+3000, false, []byte("%PDF-1.4\ngit-hybrid-pub2\n%%EOF\n"))
	res3, err := dev.Engine.Sync(ctx, rem.ID)
	if err != nil {
		t.Fatalf("Sync #3: %v", err)
	}
	if !res3.Pushed {
		t.Fatalf("expected Sync #3 to push new public paper %s", pPub2)
	}

	gitRepoDir := synctest.GitRepoDir(dev, rem.ID)
	entries, err := listGitTreeEntries(ctx, gitRepoDir, res3.Revision)
	if err != nil {
		t.Fatal(err)
	}
	privPfx := armsync.PaperRelDir(pPriv) + "/"
	var privPaths []string
	for rel := range entries {
		if strings.HasPrefix(rel, privPfx) {
			privPaths = append(privPaths, rel)
		}
	}
	if len(privPaths) != 2 {
		t.Fatalf("pushed Git tree for opaque-private paper %s has unexpected hybrid entries: %v (want only paper.json + paper.pdf)", pPriv, privPaths)
	}
	for _, rel := range privPaths {
		if strings.HasSuffix(rel, ".md") || strings.HasSuffix(rel, "supplement.pdf") {
			t.Fatalf("leaked local file %q into pushed Git tree for opaque-private paper %s", rel, pPriv)
		}
	}
	// Verify supplement.pdf was never uploaded to the bare remote's LFS store.
	remoteBareDir := strings.TrimPrefix(remoteURL, "file://")
	lfsObjPath := filepath.Join(remoteBareDir, "lfs", "objects", suppSHA[:2], suppSHA[2:4], suppSHA)
	if _, err := os.Stat(lfsObjPath); err == nil {
		t.Fatalf("leaked supplemental PDF %s into remote Git LFS object store at %s", suppSHA, lfsObjPath)
	}
}

// TestSync_OpaquePrivatePreservedWhenUnrelatedRemotePaperChanges verifies on Git
// that when pPriv remains private=true on the remote while Peer A pushes an
// unrelated public paper R2, Device B (having toggled IncludePrivate=false and
// locally flipped pPriv to private=0 with edits/notes) imports the unrelated
// paper without silently deleting pPriv locally.
func TestSync_OpaquePrivatePreservedWhenUnrelatedRemotePaperChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !ProbeTools(ctx).GitAvailable || !ProbeTools(ctx).LFSAvailable {
		t.Skip("git or git-lfs unavailable")
	}

	remoteURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "opaque-unrelated-A")
	devB := newTestDevice(t, "opaque-unrelated-B")
	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	pPriv := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, pPriv, "Still Private On Remote", t0, true, []byte("%PDF-1.4\nopaque-unrelated\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Peer A adds an unrelated public paper while pPriv stays private=true on remote.
	pOther := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, pOther, "Unrelated Remote Paper", t0+1000, false, []byte("%PDF-1.4\nopaque-unrelated-other\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Device B toggles IncludePrivate=false and flips pPriv to private=0 locally with edits.
	incPriv := false
	if _, err := devB.Engine.UpdateRemote(ctx, remB.ID, armsync.RemoteUpdatePatch{IncludePrivate: &incPriv}); err != nil {
		t.Fatal(err)
	}
	noteID := synctest.NewUUIDv7(t)
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET private = 0, title = 'DevB Local Toggled Edit', updated_at = ? WHERE id = ?`, t0+2000, pPriv); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'DevB local note', 'user', ?, ?)`, noteID, pPriv, t0+2100, t0+2100)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("devB Sync: %v", err)
	}

	var bOtherCount, bPrivCount, bNoteCount int
	var bTitle string
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pOther).Scan(&bOtherCount)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pPriv).Scan(&bPrivCount)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pPriv).Scan(&bTitle)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ? AND paper_id = ?`, noteID, pPriv).Scan(&bNoteCount)
	if bOtherCount != 1 || bPrivCount != 1 || bTitle != "DevB Local Toggled Edit" || bNoteCount != 1 {
		t.Fatalf("expected unrelated paper imported and still-private local toggled paper preserved: other=%d priv=%d title=%q notes=%d",
			bOtherCount, bPrivCount, bTitle, bNoteCount)
	}
}

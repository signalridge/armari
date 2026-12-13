package sync_test

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_RemoteDeletedTagRefreshesPaperFTS verifies across both Git and WebDAV
// that when a peer deletes a tag attached to an otherwise-unchanged paper,
// Import refreshes paper_fts even though importTags removes the paper_tags row
// before importOnePaper checks bundlesEqual — covering clean tag deletion,
// private-retained tag deletion (IncludePrivate=false), and IncludePrivate=true.
func TestSync_RemoteDeletedTagRefreshesPaperFTS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, kind string, includePrivate bool, withPrivateHolder bool) {
		t.Parallel()
		var remoteURL, user, tok string
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav := synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		devA := newTestDevice(t, "del-tag-fts-A")
		devB := newTestDevice(t, "del-tag-fts-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: includePrivate},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: includePrivate},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pPub := synctest.NewUUIDv7(t)
		tagID := synctest.NewUUIDv7(t)
		const tagToken = "xylophoneephemeraltag"

		synctest.SeedPaperWithPDF(t, devA, pPub, "Unchanged Public Paper", t0, false, []byte("%PDF-1.4\ndel-tag-pub\n%%EOF\n"))
		var pSyncedPriv string
		if includePrivate {
			pSyncedPriv = synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devA, pSyncedPriv, "Unchanged Synced Private Paper", t0+10, true, []byte("%PDF-1.4\ndel-tag-spriv\n%%EOF\n"))
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, ?)`, tagID, tagToken); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pPub, tagID); err != nil {
				return err
			}
			if pSyncedPriv != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pSyncedPriv, tagID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Optionally attach the same tag to a local private=1 paper on Peer B
		// (so !includePrivate keeps the tag row in tags while clearing paper_tags for private=0).
		var pLocalPriv string
		if withPrivateHolder {
			pLocalPriv = synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devB, pLocalPriv, "Local Private Holder", t0+500, true, []byte("%PDF-1.4\ndel-tag-lpriv\n%%EOF\n"))
			if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pLocalPriv, tagID); err != nil {
					return err
				}
				return armsync.RefreshPaperFTSTx(ctx, tx, pLocalPriv)
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Sanity check: paper_fts on B matches tagToken before deletion.
		var beforeHits int
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE paper_fts MATCH ?`, tagToken).Scan(&beforeHits); err != nil {
			t.Fatal(err)
		}
		wantBefore := 1
		if includePrivate || withPrivateHolder {
			wantBefore = 2
		}
		if beforeHits != wantBefore {
			t.Fatalf("before tag deletion: paper_fts MATCH %q = %d, want %d", tagToken, beforeHits, wantBefore)
		}

		// Peer A deletes ONLY the tag (papers rows remain completely untouched!).
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B syncs the tag deletion.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync after remote tag delete: %v", err)
		}

		// Verify paper_fts on B: pPub (and pSyncedPriv if IncludePrivate=true) must no
		// longer match tagToken, while pLocalPriv (when IncludePrivate=false) must still match.
		var pubSeq int64
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT seq FROM papers WHERE id = ?`, pPub).Scan(&pubSeq); err != nil {
			t.Fatal(err)
		}
		var pubHits int
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE rowid = ? AND paper_fts MATCH ?`, pubSeq, tagToken).Scan(&pubHits); err != nil {
			t.Fatal(err)
		}
		if pubHits != 0 {
			t.Fatalf("stale paper_fts on public paper %s after remote tag delete: hits=%d, want 0", pPub, pubHits)
		}

		if pSyncedPriv != "" {
			var spSeq int64
			if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT seq FROM papers WHERE id = ?`, pSyncedPriv).Scan(&spSeq); err != nil {
				t.Fatal(err)
			}
			var spHits int
			if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE rowid = ? AND paper_fts MATCH ?`, spSeq, tagToken).Scan(&spHits); err != nil {
				t.Fatal(err)
			}
			if spHits != 0 {
				t.Fatalf("stale paper_fts on synced private paper %s (IncludePrivate=true) after remote tag delete: hits=%d, want 0", pSyncedPriv, spHits)
			}
		}

		if pLocalPriv != "" {
			var lpSeq int64
			if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT seq FROM papers WHERE id = ?`, pLocalPriv).Scan(&lpSeq); err != nil {
				t.Fatal(err)
			}
			var lpHits int
			if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE rowid = ? AND paper_fts MATCH ?`, lpSeq, tagToken).Scan(&lpHits); err != nil {
				t.Fatal(err)
			}
			if lpHits != 1 {
				t.Fatalf("local private paper %s lost paper_fts tag match when IncludePrivate=false: hits=%d, want 1", pLocalPriv, lpHits)
			}
		}
	}

	t.Run("webdav_clean_delete_exclude_private", func(t *testing.T) { runCase(t, armsync.KindWebDAV, false, false) })
	t.Run("git_clean_delete_exclude_private", func(t *testing.T) { runCase(t, armsync.KindGit, false, false) })
	t.Run("webdav_private_retained_tag_exclude_private", func(t *testing.T) { runCase(t, armsync.KindWebDAV, false, true) })
	t.Run("git_private_retained_tag_exclude_private", func(t *testing.T) { runCase(t, armsync.KindGit, false, true) })
	t.Run("webdav_delete_include_private", func(t *testing.T) { runCase(t, armsync.KindWebDAV, true, false) })
	t.Run("git_delete_include_private", func(t *testing.T) { runCase(t, armsync.KindGit, true, false) })
}

// TestSync_OpaqueRemotePrivatePreservedOnUnchangedRemotePostMergeMutation
// verifies across WebDAV and Git that when a paper previously synced with
// IncludePrivate=true is treated as opaque remote-private on !remoteChanged
// (after toggling IncludePrivate=false and flipping the local paper to
// private=0 with local edits/notes), a concurrent post-merge mutation (e.g., an
// unrelated expired 30-day tombstone purge) NEVER causes Import's
// pruneMissingPapers to silently destroy the local paper, its edits, its notes,
// or its PDFs.
func TestSync_OpaqueRemotePrivatePreservedOnUnchangedRemotePostMergeMutation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, kind string) {
		t.Parallel()
		var remoteURL, user, tok string
		var dav *synctest.FakeWebDAVServer
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav = synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		dev := newTestDevice(t, "opaque-pm-"+kind)
		rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: true},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pPriv := synctest.NewUUIDv7(t)
		pPub := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, dev, pPriv, "Originally Private Paper", t0, true, []byte("%PDF-1.4\nopaque-pm-priv\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, dev, pPub, "Public Paper", t0+10, false, []byte("%PDF-1.4\nopaque-pm-pub\n%%EOF\n"))

		if _, err := dev.Engine.Sync(ctx, rem.ID); err != nil {
			t.Fatalf("[%s] Sync #1 (IncludePrivate=true): %v", kind, err)
		}

		var privPDFRel string
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, pPriv).Scan(&privPDFRel); err != nil {
			t.Fatal(err)
		}

		// Toggle IncludePrivate=false on the remote, flip pPriv to private=0 locally
		// with offline edits + note, AND add an unrelated expired 35-day tombstone so
		// hasPostMergeMutations == true on the !remoteChanged sync.
		incPriv := false
		if _, err := dev.Engine.UpdateRemote(ctx, rem.ID, armsync.RemoteUpdatePatch{IncludePrivate: &incPriv}); err != nil {
			t.Fatal(err)
		}
		noteID := synctest.NewUUIDv7(t)
		pExpired := synctest.NewUUIDv7(t)
		expiredAt := t0 - int64(35*24*time.Hour/time.Millisecond)
		synctest.SeedPaperWithPDF(t, dev, pExpired, "Expired Tombstone Paper", expiredAt-1000, false, []byte("%PDF-1.4\nexpired-tombstone\n%%EOF\n"))
		if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET private = 0, title = 'Edited Locally After Toggling Private', updated_at = ? WHERE id = ?`, t0+2000, pPriv); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'Offline local note on toggled paper', 'user', ?, ?)`, noteID, pPriv, t0+2100, t0+2100); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, expiredAt, expiredAt, pExpired)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := dev.Engine.Sync(ctx, rem.ID); err != nil {
			t.Fatalf("[%s] Sync #2 (!remoteChanged + post-merge tombstone purge): %v", kind, err)
		}

		// Expired tombstone must have been purged, proving Import ran with PruneMissing=true.
		var expCount int
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pExpired).Scan(&expCount); err != nil {
			t.Fatal(err)
		}
		if expCount != 0 {
			t.Fatalf("[%s] expected expired tombstone %s to be purged, got count=%d", kind, pExpired, expCount)
		}

		// Local pPriv, its edits, its note, and its PDF MUST survive intact.
		var privCount, noteCount int
		var privTitle string
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pPriv).Scan(&privCount); err != nil {
			t.Fatal(err)
		}
		if privCount != 1 {
			t.Fatalf("[%s] SILENT DATA LOSS: local toggled-private paper %s was deleted during !remoteChanged post-merge Import", kind, pPriv)
		}
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pPriv).Scan(&privTitle); err != nil {
			t.Fatal(err)
		}
		if privTitle != "Edited Locally After Toggling Private" {
			t.Fatalf("[%s] local title = %q, want %q", kind, privTitle, "Edited Locally After Toggling Private")
		}
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ? AND paper_id = ?`, noteID, pPriv).Scan(&noteCount); err != nil {
			t.Fatal(err)
		}
		if noteCount != 1 {
			t.Fatalf("[%s] local note %s was lost (count=%d)", kind, noteID, noteCount)
		}
		if _, err := os.Stat(filepath.Join(dev.LibDir, filepath.FromSlash(privPDFRel))); err != nil {
			t.Fatalf("[%s] local PDF %s was deleted from libraryDir: %v", kind, privPDFRel, err)
		}
	}

	t.Run("webdav", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })
	t.Run("git", func(t *testing.T) { runCase(t, armsync.KindGit) })
}

// TestSync_RemotePrivateToPublicTransition verifies across WebDAV and Git that
// when Peer A (IncludePrivate=true) syncs a private paper at R1, Peer B
// (IncludePrivate=false) syncs R1 (so parentOpaquePrivate contains p1), and Peer A
// later un-privatizes p1 (private=0) at R2, Peer B imports p1 and its PDF cleanly
// instead of skipping it via parentOpaquePrivate and wiping p1 from Peer A on its
// next push.
func TestSync_RemotePrivateToPublicTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, kind string) {
		t.Parallel()
		var remoteURL, user, tok string
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav := synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		devA := newTestDevice(t, "priv-to-pub-A-"+kind)
		devB := newTestDevice(t, "priv-to-pub-B-"+kind)
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: true},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: false},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p1 := synctest.NewUUIDv7(t)
		pPub := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p1, "Initially Private Paper", t0, true, []byte("%PDF-1.4\npriv-to-pub-p1\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, devA, pPub, "Always Public Paper", t0+10, false, []byte("%PDF-1.4\npriv-to-pub-pub\n%%EOF\n"))

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A un-privatizes p1 (private: 1 -> 0) and syncs R2.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 0, title = 'Now Public Paper', updated_at = ? WHERE id = ?`, t0+2000, p1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B syncs R2: must import p1 and its PDF.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("[%s] devB Sync R2: %v", kind, err)
		}

		// Peer B adds an unrelated public paper and pushes; Peer A syncs.
		pFromB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pFromB, "Peer B New Paper", t0+4000, false, []byte("%PDF-1.4\npriv-to-pub-b\n%%EOF\n"))
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("[%s] devB Sync push: %v", kind, err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("[%s] devA Sync pull: %v", kind, err)
		}

		var bCount, aCount int
		var bTitle, aTitle, bRel string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, p1).Scan(&bCount)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, p1).Scan(&aCount)
		if bCount != 1 || aCount != 1 {
			t.Fatalf("[%s] remote private->public transition broken: devB p1 count=%d (want 1), devA p1 count=%d (want 1)", kind, bCount, aCount)
		}
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, p1).Scan(&bTitle)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, p1).Scan(&aTitle)
		if bTitle != "Now Public Paper" || aTitle != "Now Public Paper" {
			t.Fatalf("[%s] title mismatch after private->public transition: bTitle=%q aTitle=%q", kind, bTitle, aTitle)
		}
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p1).Scan(&bRel); err != nil {
			t.Fatalf("[%s] devB missing attachment row for %s: %v", kind, p1, err)
		}
		if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(bRel))); err != nil {
			t.Fatalf("[%s] devB missing PDF %s on disk: %v", kind, bRel, err)
		}
	}

	t.Run("webdav", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })
	t.Run("git", func(t *testing.T) { runCase(t, armsync.KindGit) })
}

// TestSync_RemotePrivateToPublicWithLocalToggledEdits verifies across WebDAV and
// Git that when a paper synced as private=true at R1 is un-privatized on Peer A
// (R2) concurrently with Device B (having toggled IncludePrivate=false) also
// flipping the paper locally to private=0 with newer edits and a local note,
// Device B rebuilds its local commit without suppressing the un-privatized paper
// so ThreeWayMerge preserves Device B's newer edits and note on both peers.
func TestSync_RemotePrivateToPublicWithLocalToggledEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, kind string) {
		t.Parallel()
		var remoteURL, user, tok string
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav := synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		devA := newTestDevice(t, "priv-pub-edit-A-"+kind)
		devB := newTestDevice(t, "priv-pub-edit-B-"+kind)
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: true},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: true},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pPriv := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPriv, "Original Private Title", t0, true, []byte("%PDF-1.4\npriv-pub-edit\n%%EOF\n"))

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A un-privatizes pPriv with an older title edit and syncs R2.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 0, title = 'Peer A Older Public Title', updated_at = ? WHERE id = ?`, t0+2000, pPriv)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Device B toggles IncludePrivate=false, flips pPriv locally to private=0
		// with a newer title edit and a local note, then syncs against R2.
		incPriv := false
		if _, err := devB.Engine.UpdateRemote(ctx, remB.ID, armsync.RemoteUpdatePatch{IncludePrivate: &incPriv}); err != nil {
			t.Fatal(err)
		}
		noteID := synctest.NewUUIDv7(t)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET private = 0, title = 'DevB Newer Public Title', updated_at = ? WHERE id = ?`, t0+5000, pPriv); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'DevB concurrent note', 'user', ?, ?)`, noteID, pPriv, t0+5100, t0+5100)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("[%s] devB Sync: %v", kind, err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("[%s] devA Sync: %v", kind, err)
		}

		var bTitle, aTitle string
		var bNotes, aNotes int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pPriv).Scan(&bTitle)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pPriv).Scan(&aTitle)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ? AND paper_id = ?`, noteID, pPriv).Scan(&bNotes)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ? AND paper_id = ?`, noteID, pPriv).Scan(&aNotes)
		if bTitle != "DevB Newer Public Title" || aTitle != "DevB Newer Public Title" || bNotes != 1 || aNotes != 1 {
			t.Fatalf("[%s] concurrent un-privatize merge lost DevB edits/notes: devB(title=%q, notes=%d) devA(title=%q, notes=%d)",
				kind, bTitle, bNotes, aTitle, aNotes)
		}
	}

	t.Run("webdav", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })
	t.Run("git", func(t *testing.T) { runCase(t, armsync.KindGit) })
}

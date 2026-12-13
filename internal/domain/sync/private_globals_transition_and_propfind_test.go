package sync_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_PrivateRetainedCollectionsAndTagsDoNotResurrectOnNextSync verifies
// across both Git and WebDAV that:
//   - When IncludePrivate=false and a remote peer deletes collections/tags still
//     referenced by a local private=1 paper, Import preserves them locally for
//     the private paper without re-exporting/resurrecting them on subsequent
//     syncs; adding a non-private paper to them later re-exports them cleanly.
//   - When IncludePrivate=true, importTags honours IncludePrivate and deletes
//     remotely removed tags even when previously attached to synced private papers.
func TestSync_PrivateRetainedCollectionsAndTagsDoNotResurrectOnNextSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runExcludePrivate := func(t *testing.T, kind string) {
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

		devA := newTestDevice(t, "priv-glob-A-"+kind)
		devB := newTestDevice(t, "priv-glob-B-"+kind)
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: false},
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
		pPub := synctest.NewUUIDv7(t)
		colParent := synctest.NewUUIDv7(t)
		colChild := synctest.NewUUIDv7(t)
		tagID := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPub, "Public Paper", t0, false, []byte("%PDF-1.4\npriv-glob-pub\n%%EOF\n"))
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, name, position) VALUES (?, 'Parent Folder', 0)`, colParent); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, parent_id, name, position) VALUES (?, ?, 'Child Folder', 0)`, colChild, colParent); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, 'user')`, colChild, pPub); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, 'shared-then-deleted-tag')`, tagID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pPub, tagID)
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

		// Peer B creates a local private=1 paper referencing colChild and tagID.
		pPriv := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pPriv, "Private Paper", t0+1000, true, []byte("%PDF-1.4\npriv-glob-priv\n%%EOF\n"))
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, 'user')`, colChild, pPriv); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pPriv, tagID)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Peer A deletes colParent (cascading colChild) and tagID and syncs.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, colParent); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B Sync #1 imports deletion while preserving private memberships locally.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #1 (%s): %v", kind, err)
		}

		// Peer B Sync #2 (idle, zero local edits) + Peer A Sync #3:
		// Deleted collections/tags MUST NOT be pushed or resurrected onto Peer A.
		resB2, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil {
			t.Fatalf("devB Sync #2 (%s): %v", kind, err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync #3 (%s): %v", kind, err)
		}

		var aCols, aTags, bPrivCol, bPrivTag, bPubCol, bPubTag int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM collections`).Scan(&aCols)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tags`).Scan(&aTags)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM collection_papers WHERE collection_id = ? AND paper_id = ?`, colChild, pPriv).Scan(&bPrivCol)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_tags WHERE tag_id = ? AND paper_id = ?`, tagID, pPriv).Scan(&bPrivTag)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM collection_papers WHERE collection_id = ? AND paper_id = ?`, colChild, pPub).Scan(&bPubCol)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_tags WHERE tag_id = ? AND paper_id = ?`, tagID, pPub).Scan(&bPubTag)

		if bPrivCol != 1 || bPrivTag != 1 {
			t.Fatalf("[%s] expected private memberships preserved on B: bPrivCol=%d bPrivTag=%d", kind, bPrivCol, bPrivTag)
		}
		if bPubCol != 0 || bPubTag != 0 {
			t.Fatalf("[%s] expected non-private memberships cleared on B: bPubCol=%d bPubTag=%d", kind, bPubCol, bPubTag)
		}
		if resB2.Pushed || aCols != 0 || aTags != 0 {
			t.Fatalf("[%s] RESURRECTION: idle Sync #2 re-pushed private-retained globals (Pushed=%v) aCols=%d aTags=%d",
				kind, resB2.Pushed, aCols, aTags)
		}

		// Adding a non-private paper to colChild and tagID later must re-export them cleanly.
		pPub2 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pPub2, "Later Public Paper", t0+5000, false, []byte("%PDF-1.4\npriv-glob-pub2\n%%EOF\n"))
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, 'user')`, colChild, pPub2); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pPub2, tagID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #3 re-export (%s): %v", kind, err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync #4 re-import (%s): %v", kind, err)
		}
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM collections`).Scan(&aCols)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tags`).Scan(&aTags)
		if aCols != 2 || aTags != 1 {
			t.Fatalf("[%s] expected re-export once non-private paper added: aCols=%d aTags=%d (want 2, 1)", kind, aCols, aTags)
		}
	}

	runIncludePrivate := func(t *testing.T, kind string) {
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

		devA := newTestDevice(t, "incpriv-tag-A-"+kind)
		devB := newTestDevice(t, "incpriv-tag-B-"+kind)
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
		tagID := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPriv, "Synced Private Paper", t0, true, []byte("%PDF-1.4\nincpriv-tag\n%%EOF\n"))
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, 'priv-tag-to-delete')`, tagID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pPriv, tagID)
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

		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID)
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
		var bTagsAfterSync1 int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tags WHERE id = ?`, tagID).Scan(&bTagsAfterSync1)

		resB2, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		var aTags int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tags WHERE id = ?`, tagID).Scan(&aTags)
		if bTagsAfterSync1 != 0 || resB2.Pushed || aTags != 0 {
			t.Fatalf("[%s] INCLUDE_PRIVATE=TRUE TAG DELETION LOST: bTagsAfterSync1=%d resB2.Pushed=%v aTags=%d",
				kind, bTagsAfterSync1, resB2.Pushed, aTags)
		}
	}

	t.Run("exclude_private_webdav", func(t *testing.T) { runExcludePrivate(t, armsync.KindWebDAV) })
	t.Run("exclude_private_git", func(t *testing.T) { runExcludePrivate(t, armsync.KindGit) })
	t.Run("include_private_webdav", func(t *testing.T) { runIncludePrivate(t, armsync.KindWebDAV) })
	t.Run("include_private_git", func(t *testing.T) { runIncludePrivate(t, armsync.KindGit) })
}

// TestSync_RemotePrivateTransitionPreservesLocalEditsAndRecordsConflict verifies
// across both Git and WebDAV that when an IncludePrivate=true peer marks a
// shared paper private=1 while an IncludePrivate=false peer offline modifies
// that paper (metadata, notes, annotations, and attachments):
//   - The merged private=true bundle is published to the remote so Peer A receives
//     every offline edit, note, annotation, and attachment.
//   - The paper is stripped from Peer B's local SQLite/libraryDir, and a
//     sync_conflicts notice row (entity='paper', field='private') is recorded on Peer B.
//   - Subsequent idle syncs converge with zero ping-pong and keep Peer A's paper intact.
//   - Truly opaque (unchanged locally) remote private papers take the fast path
//     without recording spurious conflicts.
func TestSync_RemotePrivateTransitionPreservesLocalEditsAndRecordsConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	run := func(t *testing.T, kind string) {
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

		devA := newTestDevice(t, "asym-priv-A-"+kind)
		devB := newTestDevice(t, "asym-priv-B-"+kind)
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
		pModified := synctest.NewUUIDv7(t)
		pUnchanged := synctest.NewUUIDv7(t)
		att1ID := synctest.SeedPaperWithPDF(t, devA, pModified, "Original Public Title", t0, false, []byte("%PDF-1.4\nasym-mod\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, devA, pUnchanged, "Unchanged Public Title", t0+10, false, []byte("%PDF-1.4\nasym-unch\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A marks both papers private=1 and syncs.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+1000, pModified); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+1000, pUnchanged)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Offline, Peer B modifies pModified (title, note, annotation, new PDF attachment)
		// while leaving pUnchanged completely untouched.
		noteID := synctest.NewUUIDv7(t)
		annID := synctest.NewUUIDv7(t)
		att2ID := synctest.NewUUIDv7(t)
		extraPDF := []byte("%PDF-1.4\npeer-b-offline-supplement\n%%EOF\n")
		sumExtra := sha256.Sum256(extraPDF)
		extraSHA := hex.EncodeToString(sumExtra[:])
		extraRel := filepath.ToSlash(filepath.Join(armsync.PaperRelDir(pModified), "supplement.pdf"))
		extraFull := filepath.Join(devB.LibDir, filepath.FromSlash(extraRel))
		if err := os.MkdirAll(filepath.Dir(extraFull), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(extraFull, extraPDF, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Peer B Offline Title Edit', updated_at = ? WHERE id = ?`, t0+2000, pModified); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'Important offline research note on B', 'user', ?, ?)`,
				noteID, pModified, t0+2000, t0+2000); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO annotations (id, attachment_id, type, text, comment, color, page_index, rects, sort_index, created_at, updated_at)
				VALUES (?, ?, 'highlight', 'key finding', 'offline comment', 'yellow', 0, '[]', '0000:0000', ?, ?)
			`, annID, att1ID, t0+2000, t0+2000); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
			`, att2ID, pModified, extraRel, extraSHA, int64(len(extraPDF)), t0+2000, t0+2000)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Peer B syncs: must push merged private=true bundle for pModified, strip both
		// private papers locally, and record a sync_conflicts notice ONLY for pModified.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #1 (%s): %v", kind, err)
		}
		// Peer A syncs: must receive Peer B's offline edits, note, annotation, and supplement PDF!
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync #2 (%s): %v", kind, err)
		}

		var aTitle string
		var aPrivate, aNotes, aAnns, aAtt2, bModCount, bUnchCount, bModConflicts, bUnchConflicts int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title, private FROM papers WHERE id = ?`, pModified).Scan(&aTitle, &aPrivate)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ?`, noteID).Scan(&aNotes)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM annotations WHERE id = ?`, annID).Scan(&aAnns)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE id = ? AND sha256 = ?`, att2ID, extraSHA).Scan(&aAtt2)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pModified).Scan(&bModCount)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pUnchanged).Scan(&bUnchCount)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE entity = 'paper' AND entity_id = ? AND field = 'private'`, pModified).Scan(&bModConflicts)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE entity_id = ?`, pUnchanged).Scan(&bUnchConflicts)

		if aPrivate != 1 || aTitle != "Peer B Offline Title Edit" || aNotes != 1 || aAnns != 1 || aAtt2 != 1 {
			t.Fatalf("[%s] DATA LOSS on Peer A: aPrivate=%d aTitle=%q aNotes=%d aAnns=%d aAtt2=%d",
				kind, aPrivate, aTitle, aNotes, aAnns, aAtt2)
		}
		if gotBytes, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(extraRel))); err != nil || string(gotBytes) != string(extraPDF) {
			t.Fatalf("[%s] Peer A missing supplement PDF bytes: err=%v len=%d", kind, err, len(gotBytes))
		}
		if bModCount != 0 || bUnchCount != 0 {
			t.Fatalf("[%s] expected private papers stripped from Peer B: bModCount=%d bUnchCount=%d", kind, bModCount, bUnchCount)
		}
		if bModConflicts < 1 {
			t.Fatalf("[%s] expected sync_conflicts private notice on Peer B for modified paper %s, got %d", kind, pModified, bModConflicts)
		}
		if bUnchConflicts != 0 {
			t.Fatalf("[%s] expected 0 conflicts for unchanged opaque private paper %s, got %d", kind, pUnchanged, bUnchConflicts)
		}

		// Peer B catches up its cursor (e.g. WebDAV Retained[devA] update for supplement.pdf)
		// without pushing, and subsequent syncs on both peers are completely idle no-ops.
		catchupB, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil {
			t.Fatalf("devB catchup Sync (%s): %v", kind, err)
		}
		if catchupB.Pushed || catchupB.ImportedPapers != 0 || catchupB.ConflictsRecorded != 0 {
			t.Fatalf("[%s] expected catchupB Pushed=false ImportedPapers=0 Conflicts=0, got %+v", kind, catchupB)
		}
		idleA, err := devA.Engine.Sync(ctx, remA.ID)
		if err != nil {
			t.Fatalf("devA idle Sync (%s): %v", kind, err)
		}
		idleB, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil {
			t.Fatalf("devB idle Sync (%s): %v", kind, err)
		}
		if idleB.Pushed || idleB.Merged || idleA.Pushed || idleA.Merged {
			t.Fatalf("[%s] expected idle convergence, got idleB=%+v idleA=%+v", kind, idleB, idleA)
		}
		var aModStill, aUnchStill int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pModified).Scan(&aModStill)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pUnchanged).Scan(&aUnchStill)
		if aModStill != 1 || aUnchStill != 1 {
			t.Fatalf("[%s] Peer A private papers lost after idle sync: aModStill=%d aUnchStill=%d", kind, aModStill, aUnchStill)
		}
	}

	t.Run("webdav", func(t *testing.T) { run(t, armsync.KindWebDAV) })
	t.Run("git", func(t *testing.T) { run(t, armsync.KindGit) })
}

// TestSync_RemotePrivateTransitionSurvivesPushRetryAndPrePushFailure verifies
// that when an IncludePrivate=false peer offline modifies a paper that an
// IncludePrivate=true peer marked private=1:
//   - On Git, a normal non-fast-forward push retry (Peer A pushing an unrelated
//     commit right before Peer B pushes) never loses Peer B's offline edits,
//     notes, annotations, or attachments; Peer B strips the paper locally and
//     records the sync_conflicts notice only after push succeeds.
//   - On Git, a network/process error before push leaves Peer B's local paper
//     and files intact so the next Sync publishes them cleanly and then strips.
//   - On WebDAV (control), a 412 race before manifest PUT plus a crash after
//     manifest PUT before Import preserves Peer B's edits and records the
//     sync_conflicts notice on recovery.
func TestSync_RemotePrivateTransitionSurvivesPushRetryAndPrePushFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("git_non_fast_forward_push_retry", func(t *testing.T) {
		t.Parallel()
		if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
			t.Skip("git or git-lfs unavailable")
		}
		remoteURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "priv-trans-git-nff-A")
		devB := newTestDevice(t, "priv-trans-git-nff-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: true},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: false},
		}, "")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pModified := synctest.NewUUIDv7(t)
		att1ID := synctest.SeedPaperWithPDF(t, devA, pModified, "Original Public Title", t0, false, []byte("%PDF-1.4\ngit-nff-orig\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A marks pModified private=1 and syncs R2.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+1000, pModified)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Offline, Peer B edits pModified (title, note, annotation, supplement PDF).
		noteID := synctest.NewUUIDv7(t)
		annID := synctest.NewUUIDv7(t)
		att2ID := synctest.NewUUIDv7(t)
		extraPDF := []byte("%PDF-1.4\ngit-nff-supp\n%%EOF\n")
		sumExtra := sha256.Sum256(extraPDF)
		extraSHA := hex.EncodeToString(sumExtra[:])
		extraRel := filepath.ToSlash(filepath.Join(armsync.PaperRelDir(pModified), "supplement.pdf"))
		extraFull := filepath.Join(devB.LibDir, filepath.FromSlash(extraRel))
		if err := os.MkdirAll(filepath.Dir(extraFull), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(extraFull, extraPDF, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Peer B Offline Title Edit', updated_at = ? WHERE id = ?`, t0+2000, pModified); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'Critical offline note', 'user', ?, ?)`,
				noteID, pModified, t0+2000, t0+2000); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO annotations (id, attachment_id, type, text, comment, color, page_index, rects, sort_index, created_at, updated_at)
				VALUES (?, ?, 'highlight', 'finding', 'comment', 'yellow', 0, '[]', '0000:0000', ?, ?)
			`, annID, att1ID, t0+2000, t0+2000); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
			`, att2ID, pModified, extraRel, extraSHA, int64(len(extraPDF)), t0+2000, t0+2000)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Right before Peer B pushes (after_import_before_push), Peer A pushes an
		// unrelated paper R3, triggering a normal non-fast-forward retry on Peer B.
		pUnrelated := synctest.NewUUIDv7(t)
		injected := false
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_import_before_push" && !injected {
				injected = true
				synctest.SeedPaperWithPDF(t, devA, pUnrelated, "Concurrent Unrelated Paper", t0+3000, false, []byte("%PDF-1.4\ngit-nff-unrel\n%%EOF\n"))
				_, err := devA.Engine.Sync(ctx, remA.ID)
				return err
			}
			return nil
		})

		resB, err := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetGitSyncPhaseHookForTest(nil)
		if err != nil {
			t.Fatalf("devB Sync with concurrent push retry failed: %v", err)
		}
		if resB.Retries < 1 {
			t.Fatalf("expected non-fast-forward retry, got retries=%d", resB.Retries)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA follow-up Sync failed: %v", err)
		}

		var aTitle string
		var aPrivate, aNotes, aAnns, aAtt2, bPapers, bUnrelated, bConflicts int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title, private FROM papers WHERE id = ?`, pModified).Scan(&aTitle, &aPrivate)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ?`, noteID).Scan(&aNotes)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM annotations WHERE id = ?`, annID).Scan(&aAnns)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE id = ? AND sha256 = ?`, att2ID, extraSHA).Scan(&aAtt2)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pModified).Scan(&bPapers)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pUnrelated).Scan(&bUnrelated)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE entity = 'paper' AND entity_id = ? AND field = 'private'`, pModified).Scan(&bConflicts)

		if aPrivate != 1 || aTitle != "Peer B Offline Title Edit" || aNotes != 1 || aAnns != 1 || aAtt2 != 1 {
			t.Fatalf("DATA LOSS ON GIT PUSH RETRY: aPrivate=%d aTitle=%q aNotes=%d aAnns=%d aAtt2=%d bPapers=%d",
				aPrivate, aTitle, aNotes, aAnns, aAtt2, bPapers)
		}
		if gotBytes, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(extraRel))); err != nil || string(gotBytes) != string(extraPDF) {
			t.Fatalf("Peer A missing supplement PDF after push retry: err=%v len=%d", err, len(gotBytes))
		}
		if bPapers != 0 || bUnrelated != 1 || bConflicts != 1 {
			t.Fatalf("unexpected Peer B post-strip state: bPapers=%d bUnrelated=%d bConflicts=%d", bPapers, bUnrelated, bConflicts)
		}
		if _, err := os.Stat(extraFull); !os.IsNotExist(err) {
			t.Fatalf("expected Peer B supplement PDF removed from libraryDir after push+strip, stat err=%v", err)
		}
	})

	t.Run("git_error_before_push", func(t *testing.T) {
		t.Parallel()
		if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
			t.Skip("git or git-lfs unavailable")
		}
		remoteURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "priv-trans-git-err-A")
		devB := newTestDevice(t, "priv-trans-git-err-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: true},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true, IncludePrivate: false},
		}, "")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pModified := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pModified, "Original Public Title", t0, false, []byte("%PDF-1.4\ngit-err-orig\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+1000, pModified)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		noteID := synctest.NewUUIDv7(t)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Peer B Offline Title Before Push Error', updated_at = ? WHERE id = ?`, t0+2000, pModified); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'Offline note before push crash', 'user', ?, ?)`,
				noteID, pModified, t0+2000, t0+2000)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_import_before_push" {
				return errors.New("simulated network drop before git push")
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
			t.Fatal("expected simulated push error")
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)

		// While push has not succeeded yet, Peer B must still retain pModified and 0 premature conflicts.
		var bPapersBeforeRecovery, bConflictsBeforeRecovery int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pModified).Scan(&bPapersBeforeRecovery)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE entity = 'paper' AND entity_id = ? AND field = 'private'`, pModified).Scan(&bConflictsBeforeRecovery)
		if bPapersBeforeRecovery != 1 || bConflictsBeforeRecovery != 0 {
			t.Fatalf("expected pModified intact before push succeeds: bPapers=%d bConflicts=%d", bPapersBeforeRecovery, bConflictsBeforeRecovery)
		}

		// Recovery Sync on Peer B publishes the merged private=true bundle and then strips locally.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB recovery Sync failed: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA follow-up Sync failed: %v", err)
		}

		var aTitle string
		var aPrivate, aNotes, bPapers, bConflicts int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title, private FROM papers WHERE id = ?`, pModified).Scan(&aTitle, &aPrivate)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ?`, noteID).Scan(&aNotes)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pModified).Scan(&bPapers)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE entity = 'paper' AND entity_id = ? AND field = 'private'`, pModified).Scan(&bConflicts)

		if aPrivate != 1 || aTitle != "Peer B Offline Title Before Push Error" || aNotes != 1 {
			t.Fatalf("DATA LOSS ON GIT PRE-PUSH ERROR: aPrivate=%d aTitle=%q aNotes=%d", aPrivate, aTitle, aNotes)
		}
		if bPapers != 0 || bConflicts != 1 {
			t.Fatalf("expected Peer B stripped with 1 conflict notice after recovery: bPapers=%d bConflicts=%d", bPapers, bConflicts)
		}
	})

	t.Run("webdav_412_retry_and_post_manifest_crash", func(t *testing.T) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "priv-trans-dav-412-A")
		devB := newTestDevice(t, "priv-trans-dav-412-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u", IncludePrivate: true},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u", IncludePrivate: false},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pModified := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pModified, "Original Public Title", t0, false, []byte("%PDF-1.4\ndav-412-orig\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+1000, pModified)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		noteID := synctest.NewUUIDv7(t)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Peer B WebDAV Offline Edit', updated_at = ? WHERE id = ?`, t0+2000, pModified); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'WebDAV offline note', 'user', ?, ?)`,
				noteID, pModified, t0+2000, t0+2000)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		pUnrelated := synctest.NewUUIDv7(t)
		injected412 := false
		crashedPostPut := false
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_upload_objects_before_manifest" && !injected412 {
				injected412 = true
				synctest.SeedPaperWithPDF(t, devA, pUnrelated, "WebDAV Concurrent Paper", t0+3000, false, []byte("%PDF-1.4\ndav-412-unrel\n%%EOF\n"))
				_, err := devA.Engine.Sync(ctx, remA.ID)
				return err
			}
			if phase == "after_manifest_put_before_import" && !crashedPostPut {
				crashedPostPut = true
				return errors.New("simulated crash after manifest PUT before Import")
			}
			return nil
		})

		if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
			t.Fatal("expected simulated post-manifest crash")
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB recovery Sync: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA follow-up Sync: %v", err)
		}

		var aTitle string
		var aPrivate, aNotes, bPapers, bConflicts int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title, private FROM papers WHERE id = ?`, pModified).Scan(&aTitle, &aPrivate)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE id = ?`, noteID).Scan(&aNotes)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pModified).Scan(&bPapers)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE entity = 'paper' AND entity_id = ? AND field = 'private'`, pModified).Scan(&bConflicts)

		if aPrivate != 1 || aTitle != "Peer B WebDAV Offline Edit" || aNotes != 1 || bPapers != 0 || bConflicts != 1 {
			t.Fatalf("WebDAV 412+crash mismatch: aPrivate=%d aTitle=%q aNotes=%d bPapers=%d bConflicts=%d",
				aPrivate, aTitle, aNotes, bPapers, bConflicts)
		}
	})
}

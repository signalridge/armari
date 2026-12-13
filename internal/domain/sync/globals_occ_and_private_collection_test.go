package sync_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_ConcurrentInAppGlobalsPreservedAcrossImport verifies that in-app
// creation of collections, tags, smart filters, extraction schemas, and paper
// memberships during an active sync (between Export and Import) aborts the
// stale Import with ErrRevisionConflict, retries from fresh Export, preserves
// every in-app row, and converges to peers on both Git and WebDAV.
func TestSync_ConcurrentInAppGlobalsPreservedAcrossImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	run := func(t *testing.T, kind string) {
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

		devA := newTestDevice(t, "globals-occ-A-"+kind)
		devB := newTestDevice(t, "globals-occ-B-"+kind)
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Shared Paper", t0, false, []byte("%PDF-1.4\nshared\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A adds pPeer and pushes so Peer B must run a 3-way merge / Import.
		pPeer := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPeer, "Peer Paper", t0+1000, false, []byte("%PDF-1.4\npeer\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		// Peer B also adds a local paper pLocal so Git takes the 3-way merge path (after_merge_before_import).
		pLocal := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pLocal, "Local Paper", t0+1500, false, []byte("%PDF-1.4\nlocal\n%%EOF\n"))

		colID := synctest.NewUUIDv7(t)
		tagID := synctest.NewUUIDv7(t)
		sfID := synctest.NewUUIDv7(t)
		esID := synctest.NewUUIDv7(t)

		injected := false
		hook := func(phase string) error {
			targetPhase := "after_merge_before_import"
			if kind == armsync.KindWebDAV {
				targetPhase = "after_stage_before_import"
			}
			if phase == targetPhase && !injected {
				injected = true
				return devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, name, position) VALUES (?, 'InApp Folder', 0)`, colID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, 'user')`, colID, p0); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name, color) VALUES (?, 'inapp-tag', '#123456')`, tagID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, p0, tagID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO smart_filters (id, name, query) VALUES (?, 'InApp Filter', 'shared')`, sfID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO extraction_schemas (id, name, version, json_schema, instructions, builtin) VALUES (?, 'InApp Schema', 1, '{}', '', 0)`, esID); err != nil {
						return err
					}
					return nil
				})
			}
			return nil
		}
		if kind == armsync.KindGit {
			devB.Engine.SetGitSyncPhaseHookForTest(hook)
		} else {
			devB.Engine.SetWebDAVSyncPhaseHookForTest(hook)
		}

		resB, err := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetGitSyncPhaseHookForTest(nil)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if err != nil {
			t.Fatalf("devB Sync (%s) failed: %v", kind, err)
		}
		if !injected {
			t.Fatalf("expected hook to fire on %s", kind)
		}
		if resB.Retries < 1 {
			t.Fatalf("expected at least 1 retry after globals conflict on %s, got %d", kind, resB.Retries)
		}

		// All four globals and both memberships MUST survive on Peer B!
		assertExists := func(dev *testDevice, label, query string, args ...any) {
			t.Helper()
			var n int
			if err := dev.DB.Reader().QueryRowContext(ctx, query, args...).Scan(&n); err != nil || n != 1 {
				t.Fatalf("%s: expected %s count=1, got %d (err=%v)", dev.Name, label, n, err)
			}
		}
		assertExists(devB, "collection", `SELECT COUNT(*) FROM collections WHERE id = ?`, colID)
		assertExists(devB, "collection_papers", `SELECT COUNT(*) FROM collection_papers WHERE collection_id = ? AND paper_id = ?`, colID, p0)
		assertExists(devB, "tag", `SELECT COUNT(*) FROM tags WHERE id = ?`, tagID)
		assertExists(devB, "paper_tags", `SELECT COUNT(*) FROM paper_tags WHERE paper_id = ? AND tag_id = ?`, p0, tagID)
		assertExists(devB, "smart_filter", `SELECT COUNT(*) FROM smart_filters WHERE id = ?`, sfID)
		assertExists(devB, "extraction_schema", `SELECT COUNT(*) FROM extraction_schemas WHERE id = ?`, esID)

		// Peer A syncs and receives all four globals and both memberships.
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA follow-up Sync (%s): %v", kind, err)
		}
		assertExists(devA, "collection", `SELECT COUNT(*) FROM collections WHERE id = ?`, colID)
		assertExists(devA, "collection_papers", `SELECT COUNT(*) FROM collection_papers WHERE collection_id = ? AND paper_id = ?`, colID, p0)
		assertExists(devA, "tag", `SELECT COUNT(*) FROM tags WHERE id = ?`, tagID)
		assertExists(devA, "paper_tags", `SELECT COUNT(*) FROM paper_tags WHERE paper_id = ? AND tag_id = ?`, p0, tagID)
		assertExists(devA, "smart_filter", `SELECT COUNT(*) FROM smart_filters WHERE id = ?`, sfID)
		assertExists(devA, "extraction_schema", `SELECT COUNT(*) FROM extraction_schemas WHERE id = ?`, esID)
	}

	t.Run("git", func(t *testing.T) { run(t, armsync.KindGit) })
	t.Run("webdav", func(t *testing.T) { run(t, armsync.KindWebDAV) })
}

// TestSync_ImportAbortsWithRevisionConflictOnStaleGlobalsSig directly verifies
// that Import validates ExpectedGlobalsSig before performing any DB write.
func TestSync_ImportAbortsWithRevisionConflictOnStaleGlobalsSig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dev := newTestDevice(t, "globals-unit")
	outDir := t.TempDir()

	expRep, err := armsync.Export(ctx, dev.DB.Writer(), armsync.ExportOptions{
		LibraryDir:    dev.LibDir,
		MetaOutputDir: outDir,
		Full:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if expRep.GlobalsSig == "" {
		t.Fatalf("expected non-empty ExportReport.GlobalsSig")
	}

	// Mutate a global row in SQLite after Export.
	newTagID := synctest.NewUUIDv7(t)
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, 'concurrent-tag')`, newTagID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	snap, err := armsync.ParseSnapshot(&armsync.DirTreeReader{Root: outDir})
	if err != nil {
		t.Fatal(err)
	}
	_, err = armsync.Import(ctx, dev.DB.Writer(), snap, armsync.ImportOptions{
		LibraryDir:            dev.LibDir,
		ExpectedPaperVersions: expRep.PaperVersions,
		ExpectedGlobalsSig:    expRep.GlobalsSig,
	})
	if !errors.Is(err, armsync.ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict on stale ExpectedGlobalsSig, got %v", err)
	}

	var count int
	if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tags WHERE id = ?`, newTagID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected concurrent-tag to remain intact after aborted Import, count=%d err=%v", count, err)
	}
}

// TestSync_RemoteTagDeleteConvergesInSingleSync verifies that when a peer
// deletes a tag attached to local papers, Import captures paper OCC versions
// before deleting the tag so cascade deletes do not trigger spurious OCC skips
// and a single sync converges and advances last_sync_rev.
func TestSync_RemoteTagDeleteConvergesInSingleSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	run := func(t *testing.T, kind string) {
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

		devA := newTestDevice(t, "tag-del-A-"+kind)
		devB := newTestDevice(t, "tag-del-B-"+kind)
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		tagID := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Tagged Paper", t0, false, []byte("%PDF-1.4\ntagged\n%%EOF\n"))
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, 'ephemeral-tag')`, tagID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, p0, tagID)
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
		beforeRemB, err := devB.Engine.GetRemote(ctx, remB.ID)
		if err != nil {
			t.Fatal(err)
		}

		// Peer A deletes the tag and pushes.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B runs ONE sync: must converge cleanly and advance last_sync_rev!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB single Sync after tag delete (%s): %v", kind, err)
		}
		afterRemB, err := devB.Engine.GetRemote(ctx, remB.ID)
		if err != nil {
			t.Fatal(err)
		}
		if afterRemB.LastSyncRev == beforeRemB.LastSyncRev || afterRemB.LastSyncRev == "" {
			t.Fatalf("expected Peer B last_sync_rev to advance in a single sync (%s): before=%q after=%q",
				kind, beforeRemB.LastSyncRev, afterRemB.LastSyncRev)
		}
		var tagCount, ptCount int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tags WHERE id = ?`, tagID).Scan(&tagCount)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_tags WHERE tag_id = ?`, tagID).Scan(&ptCount)
		if tagCount != 0 || ptCount != 0 {
			t.Fatalf("expected tag and membership deleted on B in single sync (%s): tag=%d pt=%d", kind, tagCount, ptCount)
		}
	}

	t.Run("git", func(t *testing.T) { run(t, armsync.KindGit) })
	t.Run("webdav", func(t *testing.T) { run(t, armsync.KindWebDAV) })
}

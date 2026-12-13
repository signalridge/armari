package webdav

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAV_CrashBeforeImportAndPostImportStaging_PreservesLocalCollisionPDF
// verifies:
// nothing in libraryDir is written, renamed, or deleted before SQLite Import
// commits; files are staged under a revision-keyed staging dir and moved into
// place idempotently after commit (and on recovery). Crashing before Import
// or between Import commit and materialization during a same-filename attachment
// collision never destroys local pdfB or corrupts attB.
func TestSync_WebDAV_CrashBeforeImportAndPostImportStaging_PreservesLocalCollisionPDF(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "r4-dav-step5-A")
	devB := newTestDevice(t, "r4-dav-step5-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	if err != nil {
		t.Fatal(err)
	}

	// Baseline M0 with shared paper p0.
	t0 := time.Now().UTC().UnixMilli()
	p0 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, p0, "Collision Paper", t0, false, []byte("%PDF-1.4\nmain-r4\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Offline: A adds earlier supp.pdf (pdfA); B adds later supp.pdf (pdfB).
	// Merge will keep A at supp.pdf and rename B to supp-conflict-<shaB8>.pdf.
	t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
	attA := synctest.NewUUIDv7(t)
	attB := synctest.NewUUIDv7(t)
	pdfA := []byte("%PDF-1.4\nremote-earlier-supp-A\n%%EOF\n")
	pdfB := []byte("%PDF-1.4\nlocal-later-supp-B-must-not-be-destroyed\n%%EOF\n")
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

	// Device A pushes M1 first.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Crash 1: Right after staging files, BEFORE SQLite Import commits.
	preImportErr := errors.New("simulated crash after stage before import")
	devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_stage_before_import" {
			return preImportErr
		}
		return nil
	})
	if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, preImportErr) {
		t.Fatalf("expected pre-import crash, got %v", err)
	}
	devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

	// Verify libraryDir was NOT mutated before SQLite Import committed:
	// supp.pdf on B MUST still contain pdfB!
	gotSuppAfterPreImport, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(suppRel)))
	if err != nil || !bytes.Equal(gotSuppAfterPreImport, pdfB) {
		t.Fatalf("libraryDir mutated before Import commit: err=%v got=%q want=%q", err, string(gotSuppAfterPreImport), string(pdfB))
	}

	// Crash 2: Right after SQLite Import commits, BEFORE moving staged files into libraryDir.
	postImportErr := errors.New("simulated crash after import before materialize")
	devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_import_before_materialize" {
			return postImportErr
		}
		return nil
	})
	if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, postImportErr) {
		t.Fatalf("expected post-import pre-materialize crash, got %v", err)
	}
	devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

	// Recovery sync on B (replays pending revision-keyed staging idempotently), then sync on A.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("recovery sync B: %v", err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("post-recovery sync A: %v", err)
	}

	for _, dev := range []*testDevice{devA, devB} {
		synctest.AssertSQLiteIntegrityOK(t, ctx, dev)

		var pathA, stateA string
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, attA).Scan(&pathA, &stateA); err != nil {
			t.Fatalf("%s missing attA: %v", dev.Name, err)
		}
		if pathA != suppRel || stateA != "ok" {
			t.Fatalf("%s attA=(%q,%q), want (%q,'ok')", dev.Name, pathA, stateA, suppRel)
		}
		gotA, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(pathA)))
		if err != nil || !bytes.Equal(gotA, pdfA) {
			t.Fatalf("%s attA bytes mismatch: err=%v got=%q", dev.Name, err, string(gotA))
		}

		var pathB, stateB string
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, attB).Scan(&pathB, &stateB); err != nil {
			t.Fatalf("%s missing attB: %v", dev.Name, err)
		}
		if !strings.Contains(pathB, "-conflict-") || stateB != "ok" {
			t.Fatalf("%s attB=(%q,%q), want conflict path and 'ok'", dev.Name, pathB, stateB)
		}
		gotB, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(pathB)))
		if err != nil || !bytes.Equal(gotB, pdfB) {
			t.Fatalf("%s DATA LOSS — attB bytes mismatch: err=%v got=%q want=%q", dev.Name, err, string(gotB), string(pdfB))
		}
	}
}

// TestSync_WebDAV_OnDemandPDF_PurgeVsRestore_PreservesRemotePDFAndBlocksGC
// verifies:
// manifests include every object referenced by SQLite (including state='remote'
// attachments on papers restored/edited after a peer purge), and GC never deletes
// any object referenced by a live row.
func TestSync_WebDAV_OnDemandPDF_PurgeVsRestore_PreservesRemotePDFAndBlocksGC(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "r4-odpurge-A")
	devB := newTestDevice(t, "r4-odpurge-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true}}, "p")
	if err != nil {
		t.Fatal(err)
	}

	// Seed 29-day soft-deleted paper p0 + paper.pdf on A, sync to A and OnDemandPDF=true B.
	now := time.Now().UTC().UnixMilli()
	p0 := synctest.NewUUIDv7(t)
	pdfP0 := []byte("%PDF-1.4\nondemand-purge-vs-restore-r4\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p0, "Restorable Trash Paper", now-31*24*3600*1000, false, pdfP0)
	delAt := now - 29*24*3600*1000
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, delAt, delAt, p0)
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

	// Verify p0/paper.pdf is state='remote' (absent from disk) on B.
	var attID, attState string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id, state FROM attachments WHERE paper_id = ?`, p0).Scan(&attID, &attState); err != nil {
		t.Fatal(err)
	}
	if attState != "remote" {
		t.Fatalf("expected initial attState='remote' on OnDemandPDF B, got %q", attState)
	}

	// Advance A's clock past 30 days -> A purges p0 and commits M1.
	devA.Engine.SetClockForTest(func() time.Time { return time.UnixMilli(now + 3*24*3600*1000).UTC() })
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("devA purge sync: %v", err)
	}

	// User on OnDemandPDF=true B restores and edits p0 locally before syncing.
	restoreTS := now + 1000
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL, venue = 'RestoredOnDemand', updated_at = ? WHERE id = ?`, restoreTS, p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// B syncs M2: must keep p0/paper.pdf in M2.Files and NOT GC-delete its object!
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("devB restore sync: %v", err)
	}

	// B downloads p0/paper.pdf via DownloadAttachment -> MUST succeed (no 404!).
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attID); err != nil {
		t.Fatalf("DATA LOSS — DownloadAttachment failed after OnDemandPDF purge-vs-restore: %v", err)
	}

	// A syncs M2 -> both devices have active p0 and full pdfP0!
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("devA sync after restore: %v", err)
	}

	pdfRel := path.Join(armsync.PaperRelDir(p0), "paper.pdf")
	for _, dev := range []*testDevice{devA, devB} {
		synctest.AssertSQLiteIntegrityOK(t, ctx, dev)
		var venue string
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue,'') FROM papers WHERE id = ? AND deleted_at IS NULL`, p0).Scan(&venue); err != nil {
			t.Fatalf("%s missing restored p0: %v", dev.Name, err)
		}
		if venue != "RestoredOnDemand" {
			t.Fatalf("%s p0.venue=%q, want RestoredOnDemand", dev.Name, venue)
		}
		gotPDF, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(pdfRel)))
		if err != nil || !bytes.Equal(gotPDF, pdfP0) {
			t.Fatalf("%s p0 PDF missing/corrupt: err=%v len=%d", dev.Name, err, len(gotPDF))
		}
	}
}

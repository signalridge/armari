package webdav

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAVOnDemandPDFPreservesRemotePDFsOnLocalPush verifies:
// an OnDemandPDF=true WebDAV client that edits local metadata/notes when
// remoteChanged==false must preserve all undownloaded state='remote' PDFs on
// the WebDAV server instead of deleting them.
func TestSync_WebDAVOnDemandPDFPreservesRemotePDFsOnLocalPush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("", "")
	srv := httptest.NewServer(dav)
	defer srv.Close()
	davURL := srv.URL + "/dav"

	devA := newTestDevice(t, "dav-ondemand-A")
	devB := newTestDevice(t, "dav-ondemand-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: davURL, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: davURL, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	pid := synctest.NewUUIDv7(t)
	pdfBytes := []byte("%PDF-1.4\nondemand-must-survive\n%%EOF\n")
	attID := synctest.SeedPaperWithPDF(t, devA, pid, "OnDemand Target", t0, false, pdfBytes)
	pdfRel := armsync.PaperRelDir(pid) + "/paper.pdf"

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B1 (OnDemandPDF=true): %v", err)
	}

	var stateB string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&stateB); err != nil {
		t.Fatal(err)
	}
	if stateB != "remote" {
		t.Fatalf("expected attachment state='remote' on B, got %q", stateB)
	}

	// Device B edits metadata locally (remoteChanged == false) and pushes.
	t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'NSDI', updated_at = ? WHERE id = ?`, t1, pid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B2 local push: %v", err)
	}

	// Verify PDF object is STILL referenced in .armari-manifest.json and present in objects/<aa>/<sha>!
	dav.Mu.Lock()
	manifestRaw := dav.Files["dav/"+ManifestName]
	dav.Mu.Unlock()
	var manifest Manifest
	if err := decodeJSONUseNumber(manifestRaw, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	entry, inManifest := manifest.Files[pdfRel]
	if !inManifest {
		t.Fatalf("DATA LOSS: %s dropped from WebDAV manifest after OnDemandPDF local push!", pdfRel)
	}
	objPath, err := webdavObjectPath(entry.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	dav.Mu.Lock()
	_, objOnServer := dav.Files["dav/"+objPath]
	dav.Mu.Unlock()
	if !objOnServer {
		t.Fatalf("DATA LOSS: OnDemandPDF=true client B deleted %s (%s) from WebDAV server on local push!", pdfRel, objPath)
	}

	// Verify B can still download the PDF on demand afterwards.
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attID); err != nil {
		t.Fatalf("DownloadAttachment after local push: %v", err)
	}
}

// TestSync_WebDAVPeerSyncNeverResurrectsPurgedOrDeletedPDFs verifies:
//  1. After Device A purges an expired 30-day tombstone and syncs to WebDAV,
//     Device B syncing afterwards must NOT re-upload the purged PDF back onto WebDAV
//     and must delete it from Device B's disk.
//  2. After Device A deletes a supplementary PDF from a surviving paper and syncs
//     to WebDAV, Device B syncing afterwards must NOT re-upload the deleted PDF back
//     onto WebDAV and must delete the orphaned PDF from Device B's disk.
func TestSync_WebDAVPeerSyncNeverResurrectsPurgedOrDeletedPDFs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("peer_sync_does_not_reupload_purged_tombstone_pdf", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("", "")
		srv := httptest.NewServer(dav)
		defer srv.Close()
		davURL := srv.URL + "/dav"

		baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		curTime := baseTime
		devA := newTestDevice(t, "dav-purge-A")
		devB := newTestDevice(t, "dav-purge-B")
		devA.Engine.SetClockForTest(func() time.Time { return curTime })
		devB.Engine.SetClockForTest(func() time.Time { return curTime })

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: davURL, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: davURL, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		pid := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pid, "Doomed Paper", baseTime.UnixMilli(), false, []byte("%PDF-1.4\ndoomed\n%%EOF\n"))
		pdfRel := armsync.PaperRelDir(pid) + "/paper.pdf"

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Soft-delete on A, sync to B, advance clock 31 days, purge on A and sync.
		delAt := baseTime.Add(time.Minute).UnixMilli()
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, delAt, delAt, pid)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		curTime = baseTime.Add(2 * time.Minute)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		curTime = baseTime.Add(31 * 24 * time.Hour)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		// Now peer B syncs!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("peer B sync after tombstone purge: %v", err)
		}

		dav.Mu.Lock()
		manifestRaw := dav.Files["dav/"+ManifestName]
		dav.Mu.Unlock()
		var manifest Manifest
		if err := decodeJSONUseNumber(manifestRaw, &manifest); err != nil {
			t.Fatal(err)
		}
		if _, inManifest := manifest.Files[pdfRel]; inManifest {
			t.Fatalf("WebDAV peer B resurrected purged PDF %s back into manifest", pdfRel)
		}
		if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(pdfRel))); !os.IsNotExist(err) {
			t.Fatalf("purged PDF still exists on peer B disk: %v", err)
		}
	})

	t.Run("deleted_supplement_pdf_removed_from_webdav_and_peer_disk", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("", "")
		srv := httptest.NewServer(dav)
		defer srv.Close()
		davURL := srv.URL + "/dav"

		devA := newTestDevice(t, "dav-supp-A")
		devB := newTestDevice(t, "dav-supp-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: davURL, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: davURL, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pid := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pid, "Paper With Supplement", t0, false, []byte("%PDF-1.4\nmain\n%%EOF\n"))
		suppID := synctest.NewUUIDv7(t)
		suppRel := armsync.PaperRelDir(pid) + "/supplement.pdf"
		suppBytes := []byte("%PDF-1.4\nsupplement\n%%EOF\n")
		suppFull := filepath.Join(devA.LibDir, filepath.FromSlash(suppRel))
		if err := os.WriteFile(suppFull, suppBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		suppSHA, suppSize, err := armsync.FileSHA256AndSize(suppFull)
		if err != nil {
			t.Fatal(err)
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
			`, suppID, pid, suppRel, suppSHA, suppSize, t0, t0)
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

		// Delete supplement attachment on A (DB + disk) and sync A -> B.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, suppID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(suppFull)

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		dav.Mu.Lock()
		manifestRaw := dav.Files["dav/"+ManifestName]
		dav.Mu.Unlock()
		var manifest Manifest
		if err := decodeJSONUseNumber(manifestRaw, &manifest); err != nil {
			t.Fatal(err)
		}
		_, inManifest := manifest.Files[suppRel]
		_, diskBErr := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(suppRel)))
		if inManifest || !os.IsNotExist(diskBErr) {
			t.Fatalf("deleted supplement PDF resurrected/orphaned: inManifest=%v diskBErr=%v", inManifest, diskBErr)
		}
	})
}

// TestSync_DownloadAttachmentBlocksPrivatePaperWhenIncludePrivateFalse verifies:
// neither DownloadAttachment nor DownloadCollectionAttachments may send outbound requests
// for a private=1 paper when IncludePrivate=false.
func TestSync_DownloadAttachmentBlocksPrivatePaperWhenIncludePrivateFalse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var privHits int
	dav := synctest.NewFakeWebDAVServer("", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/objects/") {
			privHits++
		}
		dav.ServeHTTP(w, r)
	}))
	defer srv.Close()
	davURL := srv.URL + "/dav"

	devA := newTestDevice(t, "priv-dl-A")
	devB := newTestDevice(t, "priv-dl-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: davURL, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: davURL, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true, IncludePrivate: false},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	pid := synctest.NewUUIDv7(t)
	attID := synctest.SeedPaperWithPDF(t, devA, pid, "Later Private Paper", t0, false, []byte("%PDF-1.4\nsecret\n%%EOF\n"))
	colID := synctest.NewUUIDv7(t)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, name) VALUES (?, 'ColPriv')`, colID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`, colID, pid)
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

	// Mark the paper private=1 locally on B while attachment is still state='remote'.
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1 WHERE id = ?`, pid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	privHits = 0

	// 1. Direct DownloadAttachment must fail closed with ErrPrivatePaperBlocked and zero HTTP hits.
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attID); !errors.Is(err, armsync.ErrPrivatePaperBlocked) {
		t.Fatalf("expected ErrPrivatePaperBlocked for private paper DownloadAttachment, got %v", err)
	}
	if privHits != 0 {
		t.Fatalf("PRIVACY LEAK: DownloadAttachment sent %d HTTP requests for private paper", privHits)
	}

	// 2. DownloadCollectionAttachments must skip private papers with zero HTTP hits.
	dlRes, err := devB.Engine.DownloadCollectionAttachments(ctx, remB.ID, colID, true)
	if err != nil {
		t.Fatalf("DownloadCollectionAttachments: %v", err)
	}
	if dlRes.Downloaded != 0 || privHits != 0 {
		t.Fatalf("PRIVACY LEAK: DownloadCollectionAttachments downloaded=%d privHits=%d for private paper", dlRes.Downloaded, privHits)
	}
}

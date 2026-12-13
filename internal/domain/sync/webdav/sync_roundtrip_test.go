package webdav

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestWebDAVTwoDeviceSyncMergeRetryAndOnDemandPDF(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("alice", "dav-secret-token")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "dav-a")
	devB := newTestDevice(t, "dav-b")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     srv.URL + "/armari",
		Enabled: true,
		Options: armsync.RemoteOptions{Username: "alice"},
	}, "dav-secret-token")
	if err != nil {
		t.Fatalf("AddRemote A: %v", err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     srv.URL + "/armari",
		Enabled: true,
		Options: armsync.RemoteOptions{Username: "alice", OnDemandPDF: true},
	}, "dav-secret-token")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	// Device A adds paper + PDF and syncs to WebDAV.
	t1 := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	pdfBytes := []byte("%PDF-1.4\nwebdav-pdf-payload\n%%EOF\n")
	sum := sha256.Sum256(pdfBytes)
	wantSHA := hex.EncodeToString(sum[:])
	attID := synctest.SeedPaperWithPDF(t, devA, p1, "WebDAV Paper", t1, false, pdfBytes)

	resA1, err := devA.Engine.Sync(ctx, remA.ID)
	if err != nil {
		t.Fatalf("WebDAV Sync A1: %v", err)
	}
	if !resA1.Pushed {
		t.Fatalf("expected A1 push, got: %+v", resA1)
	}

	// Device B syncs with OnDemandPDF=true: metadata arrives, PDF stays remote.
	resB1, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("WebDAV Sync B1: %v", err)
	}
	if resB1.ImportedPapers != 1 {
		t.Fatalf("B1 ImportedPapers = %d, want 1", resB1.ImportedPapers)
	}

	var gotState, gotPath string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state, path FROM attachments WHERE id = ?`, attID).Scan(&gotState, &gotPath); err != nil {
		t.Fatalf("query attachment on B: %v", err)
	}
	if gotState != model.StateRemote {
		t.Fatalf("B attachment state = %q, want remote", gotState)
	}

	// Download attachment on demand over WebDAV.
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attID); err != nil {
		t.Fatalf("WebDAV DownloadAttachment: %v", err)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&gotState); err != nil {
		t.Fatalf("re-query attachment on B: %v", err)
	}
	if gotState != model.StateOK {
		t.Fatalf("B attachment state after download = %q, want ok", gotState)
	}
	gotSHA, _, err := armsync.FileSHA256AndSize(filepath.Join(devB.LibDir, filepath.FromSlash(gotPath)))
	if err != nil || gotSHA != wantSHA {
		t.Fatalf("downloaded WebDAV PDF sha=%s (err=%v), want %s", gotSHA, err, wantSHA)
	}

	// Offline edits on both A and B + simulate If-Match 412 race on B's first manifest PUT.
	t2 := time.Now().UTC().UnixMilli() + 100
	t3 := t2 + 2000
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'OSDI', rating = 2, updated_at = ? WHERE id = ?`, t2, p1)
		return err
	}); err != nil {
		t.Fatalf("edit A: %v", err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET year = 2026, rating = 4, updated_at = ? WHERE id = ?`, t3, p1)
		return err
	}); err != nil {
		t.Fatalf("edit B: %v", err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("WebDAV Sync A2: %v", err)
	}

	// Trigger one 412 Precondition Failed on B's manifest PUT so retry logic is exercised.
	dav.Mu.Lock()
	dav.InjectOnce = true
	dav.OnFirstPutM = func() {}
	dav.Mu.Unlock()

	resB2, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("WebDAV Sync B2 with 412 retry: %v", err)
	}
	if !resB2.Pushed || resB2.Retries != 1 || resB2.ConflictsRecorded != 1 {
		t.Fatalf("unexpected B2 result: %+v", resB2)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("WebDAV Sync A3: %v", err)
	}

	for _, dev := range []*testDevice{devA, devB} {
		var venue string
		var year, rating int
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT venue, year, rating FROM papers WHERE id = ?`, p1).Scan(&venue, &year, &rating); err != nil {
			t.Fatalf("query converged WebDAV paper on %s: %v", dev.Name, err)
		}
		if venue != "OSDI" || year != 2026 || rating != 4 {
			t.Fatalf("%s got (venue=%q, year=%d, rating=%d), want (OSDI, 2026, 4)", dev.Name, venue, year, rating)
		}
	}

	// Also verify unauthorized request fails cleanly without token.
	_ = os.Remove(filepath.Join(devB.DataDir, "sync", remB.ID, "last-manifest.json"))
	_ = devB.Engine.SetRemoteToken(remB.ID, "wrong-token")
	if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
		t.Fatal("expected WebDAV sync with wrong token to fail")
	}
}

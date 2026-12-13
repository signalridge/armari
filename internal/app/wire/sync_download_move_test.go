package wire_test

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/device"
)

func TestDownloadRemoteAttachment_RetriesOnNewRootAfterLibraryMove(t *testing.T) {
	ctx := testContext(t)
	c, _, devStore, libID, _ := newSyncV1TestContainer(t, ctx)

	libDirA, err := c.LibraryDir(ctx)
	if err != nil {
		t.Fatalf("LibraryDir: %v", err)
	}
	libDirB := filepath.Join(t.TempDir(), "moved-lib")

	payload := []byte("%PDF-1.4\nremote-pdf-after-library-move\n%%EOF\n")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	objPath := "/dav/objects/" + shaHex[:2] + "/" + shaHex

	inFirstFetch := make(chan struct{})
	moveDone := make(chan struct{})
	var fetchCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == objPath {
			if fetchCalls.Add(1) == 1 {
				close(inFirstFetch)
				<-moveDone
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	if err := devStore.UpdateLibraryNetworkMode(ctx, libID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeSync, srv.URL); err != nil {
		t.Fatalf("ApproveOutbound: %v", err)
	}

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}
	if _, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     srv.URL + "/dav",
		Enabled: true,
	}, ""); err != nil {
		t.Fatalf("AddRemote: %v", err)
	}

	paperID := uuid.Must(uuid.NewV7()).String()
	attID := uuid.Must(uuid.NewV7()).String()
	relPath := path.Join(armsync.PaperRelDir(paperID), "paper.pdf")
	now := time.Now().UnixMilli()

	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Move Race Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'remote', ?)
		`, attID, paperID, relPath, shaHex, int64(len(payload)), now, now)
		return err
	}); err != nil {
		t.Fatalf("seed paper/attachment: %v", err)
	}

	dlErrCh := make(chan error, 1)
	go func() {
		dlErrCh <- c.DownloadRemoteAttachment(ctx, attID)
	}()

	select {
	case <-inFirstFetch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first WebDAV object fetch")
	}

	if err := c.ChangeLibraryDir(ctx, libDirB, true); err != nil {
		close(moveDone)
		t.Fatalf("ChangeLibraryDir: %v", err)
	}
	close(moveDone)

	select {
	case err := <-dlErrCh:
		if err != nil {
			t.Fatalf("DownloadRemoteAttachment after library move: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DownloadRemoteAttachment")
	}

	if fetchCalls.Load() < 2 {
		t.Fatalf("expected retry fetch against new root, got %d fetch calls", fetchCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(libDirA, filepath.FromSlash(relPath))); !os.IsNotExist(err) {
		t.Fatalf("old retired libraryDir A unexpectedly contains downloaded file: err=%v", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(libDirB, filepath.FromSlash(relPath)))
	if err != nil {
		t.Fatalf("new libraryDir B missing downloaded file: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded bytes in new libraryDir B mismatch: got %q", strings.TrimSpace(string(gotBytes)))
	}
	var state string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&state); err != nil {
		t.Fatalf("query attachment state: %v", err)
	}
	if state != model.StateOK {
		t.Fatalf("attachment state = %q, want %q", state, model.StateOK)
	}
}

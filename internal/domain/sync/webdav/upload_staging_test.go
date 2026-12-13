package webdav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestWebDAVUpload_StagesBinaryBeforeHashingPreventingTOCTOUMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	devA := newTestDevice(t, "dav-toctou-a")
	devB := newTestDevice(t, "dav-toctou-b")

	t1 := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	origBytes := []byte("%PDF-1.4\noriginal-staged-pdf-payload\n%%EOF\n")
	corruptBytes := []byte("%PDF-1.4\nmutated-by-external-editor-mid-upload\n%%EOF\n")
	origSum := sha256.Sum256(origBytes)
	origSHA := hex.EncodeToString(origSum[:])

	attID := synctest.SeedPaperWithPDF(t, devA, p1, "TOCTOU Upload Paper", t1, false, origBytes)
	var relPath string
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = ?`, attID).Scan(&relPath); err != nil {
		t.Fatalf("query attachment path: %v", err)
	}
	livePDFPath := filepath.Join(devA.LibDir, filepath.FromSlash(relPath))
	targetObjDir := "/armari/objects/" + origSHA[:2]
	targetObjPath := targetObjDir + "/" + origSHA

	var mutated atomic.Bool
	dav := synctest.NewFakeWebDAVServer("alice", "dav-secret-token")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate an external editor modifying the live library PDF after
		// uploadBinaryFiles hashed/staged it and right when putObjectFile
		// prepares the remote directory before PUT.
		cleanPath := strings.TrimSuffix(r.URL.Path, "/")
		if r.Method == "MKCOL" && cleanPath == targetObjDir && mutated.CompareAndSwap(false, true) {
			if err := os.WriteFile(livePDFPath, corruptBytes, 0o600); err != nil {
				t.Errorf("mutate live pdf during upload: %v", err)
			}
		}
		dav.ServeHTTP(w, r)
	}))
	defer srv.Close()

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
		Options: armsync.RemoteOptions{Username: "alice"},
	}, "dav-secret-token")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	resA, err := devA.Engine.Sync(ctx, remA.ID)
	if err != nil {
		t.Fatalf("WebDAV Sync A: %v", err)
	}
	if !resA.Pushed {
		t.Fatalf("expected Sync A push, got %+v", resA)
	}
	if !mutated.Load() {
		t.Fatal("expected MKCOL hook to fire and mutate live PDF during upload")
	}

	// Verify the exact bytes stored at objects/<aa>/<origSHA> match origSHA!
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+targetObjPath, nil)
	if err != nil {
		t.Fatalf("new GET request: %v", err)
	}
	req.SetBasicAuth("alice", "dav-secret-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET uploaded object: %v", err)
	}
	storedBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET uploaded object %s: status=%d err=%v", targetObjPath, resp.StatusCode, err)
	}
	gotSum := sha256.Sum256(storedBytes)
	gotSHA := hex.EncodeToString(gotSum[:])
	if gotSHA != origSHA || !bytes.Equal(storedBytes, origBytes) {
		t.Fatalf("uploaded object digest mismatch: got sha=%s (len=%d), want sha=%s (len=%d)", gotSHA, len(storedBytes), origSHA, len(origBytes))
	}

	// A peer syncing from WebDAV must download and verify the object cleanly.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("WebDAV Sync B failed to verify uploaded object: %v", err)
	}
	peerPDFPath := filepath.Join(devB.LibDir, filepath.FromSlash(path.Clean(relPath)))
	peerBytes, err := os.ReadFile(peerPDFPath)
	if err != nil {
		t.Fatalf("read peer materialized PDF: %v", err)
	}
	if !bytes.Equal(peerBytes, origBytes) {
		t.Fatalf("peer PDF bytes mismatch")
	}

	// Ensure no leftover upload staging directory/files remain under stateDir.
	stageRoot := filepath.Join(devA.DB.DataDir(), "sync", remA.ID, "staging")
	if entries, err := os.ReadDir(stageRoot); err == nil && len(entries) != 0 {
		t.Fatalf("expected staging dir to be cleaned up, found %d entries", len(entries))
	}
}

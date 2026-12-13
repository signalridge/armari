package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestWebDAVSync_RejectsManifestPathTraversal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("alice", "dav-secret-token")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	dev := newTestDevice(t, "dav-victim")
	rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     srv.URL + "/armari",
		Enabled: true,
		Options: armsync.RemoteOptions{Username: "alice", OnDemandPDF: false},
	}, "dav-secret-token")
	if err != nil {
		t.Fatalf("AddRemote: %v", err)
	}

	payload := []byte("%PDF-1.4\nmalicious-webdav-file\n%%EOF\n")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	manifest := Manifest{
		FormatVersion: armsync.SyncFormatVersion,
		Revision:      "rev-evil-1",
		DeviceName:    "attacker",
		Files: map[string]FileEntry{
			"../escaped.pdf": {SHA256: shaHex, Size: int64(len(payload))},
		},
	}
	mBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	dav.Mu.Lock()
	dav.Dirs["armari"] = true
	dav.Dirs["armari/objects"] = true
	dav.Dirs["armari/objects/"+shaHex[:2]] = true
	dav.Files["armari/objects/"+shaHex[:2]+"/"+shaHex] = payload
	dav.Files["armari/"+ManifestName] = mBytes
	dav.Etags["armari/"+ManifestName] = `"etag-evil-1"`
	dav.Mu.Unlock()

	_, err = dev.Engine.Sync(ctx, rem.ID)
	if err == nil {
		t.Fatal("WebDAV Sync accepted manifest with path traversal key")
	}
	if !strings.Contains(err.Error(), "invalid manifest path") {
		t.Fatalf("WebDAV Sync failed with unexpected error: %v", err)
	}

	escapedPath := filepath.Join(filepath.Dir(dev.LibDir), "escaped.pdf")
	if _, err := os.Stat(escapedPath); !os.IsNotExist(err) {
		t.Fatalf("WebDAV Sync wrote file outside libraryDir at %s", escapedPath)
	}
}

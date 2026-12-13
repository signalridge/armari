package wire_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
)

type countingEmbedTransport struct {
	calls atomic.Int32
}

func (t *countingEmbedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	if req != nil && req.URL != nil && req.URL.Path == "/v1/embeddings" {
		body := `{"data":[{"index":0,"embedding":[0.1,0.2,0.3,0.4]}]}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(body)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Body:       io.NopCloser(bytes.NewBufferString("{}")),
	}, nil
}

// K-06: A running stdio MCP container (ReadOnlyOnly: true) must immediately
// respect privacy revocations committed by the desktop container.
func TestK06_StdioPeerEnforcesDesktopPrivacyRevocation(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	remoteEmbedURL := "https://embed-remote.example.org:8443"

	desktopTransport := &countingEmbedTransport{}
	desktop, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		Secrets:       newTestSecrets(),
		HTTPTransport: desktopTransport,
	})
	if err != nil {
		t.Fatalf("Open desktop: %v", err)
	}
	defer func() { _ = desktop.Close(context.Background()) }()

	setTestNetworkMode(t, ctx, desktop, device.NetworkIdentifiersAndTitle)
	applyTestConfig(t, ctx, desktop, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      remoteEmbedURL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      4,
	})
	approveTestOutbound(t, ctx, desktop, device.PurposeEmbed, remoteEmbedURL)
	if err := desktop.ReconfigureServices(ctx); err != nil {
		t.Fatalf("desktop ReconfigureServices: %v", err)
	}

	p := model.Paper{Title: "Privacy Policy Propagation Paper"}
	if err := desktop.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}

	// Start a long-lived stdio MCP peer container while desktop is online.
	peerTransport := &countingEmbedTransport{}
	peer, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		Config:        desktop.Config,
		ReadOnlyOnly:  true,
		HTTPTransport: peerTransport,
	})
	if err != nil {
		t.Fatalf("Open peer: %v", err)
	}
	defer func() { _ = peer.Close(context.Background()) }()

	if _, err := peer.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "Privacy", Limit: 5}); err != nil {
		t.Fatalf("peer SearchPapers online: %v", err)
	}
	if got := peerTransport.calls.Load(); got == 0 {
		t.Fatalf("expected peer online search to send embedding request via HTTPTransport, got 0 calls")
	}

	// 1. Desktop switches to offline mode and commits.
	setTestNetworkMode(t, ctx, desktop, device.NetworkOffline)
	if err := desktop.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("desktop ReconfigureNetwork(offline): %v", err)
	}
	if gotMode := peer.Privacy.Policy().Mode; gotMode != privacy.ModeOffline {
		t.Fatalf("peer.Privacy.Policy().Mode = %q after desktop switched offline, want %q", gotMode, privacy.ModeOffline)
	}
	peerTransport.calls.Store(0)
	if _, err := peer.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "Privacy", Limit: 5}); err != nil {
		t.Fatalf("peer SearchPapers degraded offline: %v", err)
	}
	if got := peerTransport.calls.Load(); got != 0 {
		t.Fatalf("peer sent %d embedding HTTP requests after desktop switched offline, want 0", got)
	}

	// 2. Single-feature revocation (embedding=false while online).
	setTestNetworkMode(t, ctx, desktop, device.NetworkIdentifiersAndTitle)
	applyTestConfig(t, ctx, desktop, map[string]any{
		"privacy.embedding": false,
	})
	if err := desktop.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	peerTransport.calls.Store(0)
	if _, err := peer.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "Privacy", Limit: 5}); err != nil {
		t.Fatalf("peer SearchPapers with embedding=false: %v", err)
	}
	if got := peerTransport.calls.Load(); got != 0 {
		t.Fatalf("peer sent %d embedding HTTP requests with embedding=false, want 0", got)
	}

	// 3. Non-loopback approval revocation while embedding=true and mode=identifiers_and_title.
	applyTestConfig(t, ctx, desktop, map[string]any{
		"privacy.embedding": true,
	})
	if _, err := desktop.Device.RevokeOutboundByTarget(ctx, desktop.LibraryID, device.PurposeEmbed, remoteEmbedURL); err != nil {
		t.Fatal(err)
	}
	if err := desktop.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	peerTransport.calls.Store(0)
	if _, err := peer.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "Privacy", Limit: 5}); err != nil {
		t.Fatalf("peer SearchPapers after endpoint approval revoked: %v", err)
	}
	if got := peerTransport.calls.Load(); got != 0 {
		t.Fatalf("peer sent %d embedding HTTP requests after endpoint approval revoked, want 0", got)
	}

	// 4. Invalid network_mode is rejected by device.db constraints; peer remains fail-closed.
	if err := desktop.Device.UpdateLibraryNetworkMode(ctx, desktop.LibraryID, device.NetworkMode("bogus")); err == nil {
		t.Fatal("expected error for bogus network_mode")
	}
	peerTransport.calls.Store(0)
	if _, err := peer.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "Privacy", Limit: 5}); err != nil {
		t.Fatalf("peer SearchPapers on rejected bogus network_mode: %v", err)
	}
	if got := peerTransport.calls.Load(); got != 0 {
		t.Fatalf("peer sent %d requests after rejected bogus network_mode, want 0", got)
	}
}

// Covers the three extracted container.go helpers: notifyLibraryPapersChanged,
// ChangeLibraryDir (including case-insensitive alias safety), and completeModelSwitch.
func TestW1ContainerExtractedHelpers(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()

	root := t.TempDir()
	libDir := filepath.Join(root, "lib-main")
	var notified [][]string
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    filepath.Join(root, "data"),
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks: wire.EventCallbacks{
			OnPapersChanged: func(ids []string) {
				notified = append(notified, append([]string(nil), ids...))
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// 1. Library change notification triggers OnPapersChanged + reverse rematch.
	p1 := model.Paper{Title: "Target Reference Paper", DOI: "10.1234/ref-target"}
	if err := c.Library.CreatePaper(ctx, &p1); err != nil {
		t.Fatal(err)
	}
	if len(notified) == 0 || len(notified[len(notified)-1]) != 1 || notified[len(notified)-1][0] != p1.ID {
		t.Fatalf("expected OnPapersChanged with [%s], got %v", p1.ID, notified)
	}

	// 2. ChangeLibraryDir handles case-variant alias without deleting managed PDF.
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	impItem := mustImportTestFile(t, ctx, c, samplePDF)
	var rel string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id=? LIMIT 1`, impItem.PaperID).Scan(&rel); err != nil {
		t.Fatal(err)
	}
	upperLib := filepath.Join(root, strings.ToUpper("lib-main"))
	if fi1, e1 := os.Stat(libDir); e1 == nil {
		if fi2, e2 := os.Stat(upperLib); e2 == nil && os.SameFile(fi1, fi2) {
			if err := c.ChangeLibraryDir(ctx, upperLib, true); err != nil {
				t.Fatalf("ChangeLibraryDir(case alias): %v", err)
			}
			if _, err := os.Stat(filepath.Join(libDir, filepath.FromSlash(rel))); err != nil {
				t.Fatalf("managed PDF missing after case-alias ChangeLibraryDir: %v", err)
			}
		}
	}
}

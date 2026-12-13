package wire_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
)

const atomBody = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/1706.03762v7</id>
    <title>Attention Is All You Need</title>
    <summary>The dominant sequence transduction models.</summary>
    <published>2017-06-12T17:57:34Z</published>
    <author><name>Ashish Vaswani</name></author>
  </entry>
</feed>`

type atomRT struct{ calls atomic.Int32 }

func (r *atomRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/atom+xml"}},
		Body:          io.NopCloser(strings.NewReader(atomBody)),
		Request:       req,
		ContentLength: int64(len(atomBody)),
	}, nil
}

// Metadata is governed by the network mode until an approval for the origin is
// revoked (M-C-20): defaults keep working, a revoked origin gets zero requests
// from the real arXiv scraper, and a job re-checks before every request.
func TestMetadataRevocationStopsRealScraperRequests(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	rt := &atomRT{}
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       newTestSecrets(),
		HTTPTransport: rt,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersOnly)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	cfg := scrape.DefaultAllSourcesConfig(c.Privacy)
	cfg.ArXiv.HTTPClient = &http.Client{Transport: rt}
	cfg.ArXiv.Privacy = c.Privacy
	cfg.ArXiv.DisableRateLimit = true
	cfg.ArXiv.MaxRetries = 0
	idScraper, _ := scrape.NewArXivScrapers(cfg.ArXiv)
	run := func() error {
		_, err := idScraper.Scrape(ctx, scrape.Draft{ArXivID: "1706.03762"})
		return err
	}
	const origin = "https://export.arxiv.org"

	// Default: no approval record, mode alone allows the request.
	runErr := run()
	if runErr != nil {
		t.Fatalf("default allowed run should parse the stub feed: %v", runErr)
	}
	if rt.calls.Load() != 1 {
		t.Fatalf("default policy blocked metadata request: calls=%d err=%v policy=%+v", rt.calls.Load(), runErr, c.Privacy.Policy())
	}

	// Grant then revoke between two batches of the same "job".
	approveTestOutbound(t, ctx, c, device.PurposeMetadata, origin)
	if err := run(); err != nil {
		t.Fatalf("granted run: %v", err)
	}
	if rt.calls.Load() != 2 {
		t.Fatalf("granted origin blocked: calls=%d", rt.calls.Load())
	}
	if _, err := c.Device.RevokeOutboundByTarget(ctx, c.LibraryID, device.PurposeMetadata, origin); err != nil {
		t.Fatal(err)
	}
	err = run()
	if !errors.Is(err, privacy.ErrApprovalRevoked) {
		t.Fatalf("after revoke: got %v, want ErrApprovalRevoked", err)
	}
	if got := rt.calls.Load(); got != 2 {
		t.Fatalf("revoked origin still received %d request(s), want 0 new", got-2)
	}

	// Granting again lifts the denial.
	approveTestOutbound(t, ctx, c, device.PurposeMetadata, origin)
	if err := run(); err != nil {
		t.Fatalf("re-granted run: %v", err)
	}
	if got := rt.calls.Load(); got != 3 {
		t.Fatalf("re-granted origin not reachable: calls=%d", got)
	}
}

// A metadata revoke must not stop requests made under another purpose to the
// same origin, and an OA-PDF revoke stops the real PDF fetcher (M-C-20).
func TestRevocationIsPerPurposeAndCoversOAPDF(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	rt := &atomRT{}
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       newTestSecrets(),
		HTTPTransport: rt,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersOnly)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	const origin = "https://api.openalex.org"
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, origin)
	approveTestOutbound(t, ctx, c, device.PurposeMetadata, origin)
	if _, err := c.Device.RevokeOutboundByTarget(ctx, c.LibraryID, device.PurposeMetadata, origin); err != nil {
		t.Fatal(err)
	}

	client := privacy.WrapClient(&http.Client{Transport: rt}, c.Privacy)
	do := func(purpose string) error {
		rctx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, Purpose: purpose})
		req, _ := http.NewRequestWithContext(rctx, http.MethodGet, origin+"/works", nil)
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	if err := do(privacy.PurposeDiscover); err != nil {
		t.Fatalf("discover request after metadata revoke: %v", err)
	}
	if got := rt.calls.Load(); got != 1 {
		t.Fatalf("discover request did not reach the transport: calls=%d", got)
	}
	if err := do(""); !errors.Is(err, privacy.ErrApprovalRevoked) {
		t.Fatalf("metadata request after revoke: got %v, want revoked", err)
	}
	if got := rt.calls.Load(); got != 1 {
		t.Fatalf("revoked metadata request reached the transport: calls=%d", got)
	}

	// OA PDF download through the real fetcher.
	const pdfOrigin = "https://arxiv.org"
	approveTestOutbound(t, ctx, c, device.PurposeOAPDF, pdfOrigin)
	if _, err := c.Device.RevokeOutboundByTarget(ctx, c.LibraryID, device.PurposeOAPDF, pdfOrigin); err != nil {
		t.Fatal(err)
	}
	fetcher := scrape.NewPDFFetcher(scrape.FetcherConfig{
		Privacy:    c.Privacy,
		HTTPClient: &http.Client{Transport: rt},
	})
	before := rt.calls.Load()
	if _, err := fetcher.FetchArXivPDF(ctx, "p1", false, "1706.03762", filepath.Join(t.TempDir(), "x.pdf")); err == nil {
		t.Fatal("PDF download from a revoked origin succeeded")
	}
	if got := rt.calls.Load(); got != before {
		t.Fatalf("revoked OA PDF origin received %d request(s)", got-before)
	}
}

// Deny on a never-approved built-in origin is a single revoked record: the
// very first request after it is refused, with no approved moment in between.
func TestDenyNeverApprovedOriginBlocksImmediately(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	rt := &atomRT{}
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       newTestSecrets(),
		HTTPTransport: rt,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersOnly)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := scrape.DefaultAllSourcesConfig(c.Privacy)
	cfg.ArXiv.HTTPClient = &http.Client{Transport: rt}
	cfg.ArXiv.Privacy = c.Privacy
	cfg.ArXiv.DisableRateLimit = true
	cfg.ArXiv.MaxRetries = 0
	idScraper, _ := scrape.NewArXivScrapers(cfg.ArXiv)
	const origin = "https://export.arxiv.org"

	if _, err := c.Device.DenyOutbound(ctx, c.LibraryID, device.PurposeMetadata, origin); err != nil {
		t.Fatal(err)
	}
	if active, _ := c.Device.ListOutboundApprovals(ctx, c.LibraryID, false); len(active) != 0 {
		t.Fatalf("deny created an active approval: %+v", active)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = idScraper.Scrape(ctx, scrape.Draft{ArXivID: "1706.03762"})
	if !errors.Is(err, privacy.ErrApprovalRevoked) {
		t.Fatalf("after deny: got %v, want ErrApprovalRevoked", err)
	}
	if got := rt.calls.Load(); got != 0 {
		t.Fatalf("denied origin received %d request(s), want 0", got)
	}
}

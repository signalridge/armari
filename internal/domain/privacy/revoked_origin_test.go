package privacy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
)

type countingRT struct {
	calls    atomic.Int32
	redirect string // when set, the first hop answers 302 to this URL
}

func (c *countingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	h := http.Header{}
	if c.redirect != "" && req.URL.String() != c.redirect {
		h.Set("Location", c.redirect)
		return &http.Response{StatusCode: http.StatusFound, Header: h, Body: http.NoBody, Request: req}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: http.NoBody, Request: req}, nil
}

func revokedPolicy(origin string, purposes ...string) Policy {
	p := DefaultPolicy(ModeIdentifiersAndTitle)
	for _, pu := range purposes {
		p.MarkRevoked(pu, origin)
	}
	return p
}

func TestPolicyRefusesRevokedExternalOrigin(t *testing.T) {
	p := revokedPolicy("https://export.arxiv.org:443", PurposeMetadata)
	revoked, _ := url.Parse("https://export.arxiv.org/api/query?id_list=1")
	other, _ := url.Parse("https://api.crossref.org/works/x")

	err := p.Check(RequestMeta{Kind: KindScrapeIdentifier}, revoked)
	if !errors.Is(err, ErrApprovalRevoked) {
		t.Fatalf("revoked origin: got %v, want ErrApprovalRevoked", err)
	}
	if err := p.Check(RequestMeta{Kind: KindScrapeIdentifier}, other); err != nil {
		t.Fatalf("unrelated origin must stay allowed by mode: %v", err)
	}
	// Preflight with a nil URL keeps its meaning.
	if err := p.Check(RequestMeta{Kind: KindScrapeIdentifier}, nil); err != nil {
		t.Fatalf("nil URL preflight: %v", err)
	}
	// Other kinds are unaffected.
	if err := p.Check(RequestMeta{Kind: KindFetchPDF}, revoked); err != nil {
		t.Fatalf("other kind: %v", err)
	}
	if got := p.Clone().IsRevoked(PurposeMetadata, revoked); !got {
		t.Fatal("Clone dropped RevokedOrigins")
	}
}

func TestRevokedOriginZeroRequestsAndRedirectHop(t *testing.T) {
	rt := &countingRT{}
	mgr := NewManager(revokedPolicy("https://export.arxiv.org:443", PurposeMetadata))
	client := WrapClient(&http.Client{Transport: rt}, mgr)
	ctx := WithRequestMeta(context.Background(), RequestMeta{Kind: KindScrapeIdentifier, Source: "arxiv"})

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://export.arxiv.org/api/query", nil)
	if resp, err := client.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("request to revoked origin succeeded")
	}
	if got := rt.calls.Load(); got != 0 {
		t.Fatalf("transport saw %d requests to a revoked origin, want 0", got)
	}

	// A redirect hop landing on the revoked origin is refused; the first hop
	// (approved by mode) is the only request that reaches the transport.
	rt = &countingRT{redirect: "https://export.arxiv.org/api/query"}
	client = WrapClient(&http.Client{Transport: rt}, mgr)
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, "https://api.crossref.org/works/x", nil)
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrApprovalRevoked) {
		t.Fatalf("redirect to revoked origin: got %v, want ErrApprovalRevoked", err)
	}
	if got := rt.calls.Load(); got != 1 {
		t.Fatalf("transport saw %d requests, want 1 (first hop only)", got)
	}
}

func TestRevocationIsScopedToPurpose(t *testing.T) {
	p := revokedPolicy("https://api.openalex.org:443", PurposeMetadata)
	u, _ := url.Parse("https://api.openalex.org/works")
	if err := p.Check(RequestMeta{Kind: KindScrapeIdentifier}, u); !errors.Is(err, ErrApprovalRevoked) {
		t.Fatalf("metadata request: got %v, want revoked", err)
	}
	for _, purpose := range []string{PurposeDiscover, PurposeFeed, PurposeGraph, PurposeSiteScrape} {
		if err := p.Check(RequestMeta{Kind: KindScrapeIdentifier, Purpose: purpose}, u); err != nil {
			t.Fatalf("purpose %s must not be affected by a metadata revoke: %v", purpose, err)
		}
	}
	if err := p.Check(RequestMeta{Kind: KindScrapeTitle, Purpose: PurposeMetadata}, u); !errors.Is(err, ErrApprovalRevoked) {
		t.Fatalf("explicit metadata purpose: got %v, want revoked", err)
	}
}

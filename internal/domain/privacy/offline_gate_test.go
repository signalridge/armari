package privacy_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

type recordingRoundTripper struct {
	calls atomic.Int32
	base  http.RoundTripper
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls.Add(1)
	if r.base != nil {
		return r.base.RoundTrip(req)
	}
	return nil, context.Canceled
}

// B3: Offline mode must allow zero outgoing HTTP requests to any non-loopback
// destination (and zero non-local-capable requests even to loopback listeners).
func TestOfflineModeZeroOutgoingRequests(t *testing.T) {
	var serverHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rec := &recordingRoundTripper{base: http.DefaultTransport}
	pol := privacy.DefaultPolicy(privacy.ModeOffline)
	// Even if a non-loopback service was previously confirmed while online,
	// switching to ModeOffline must block requests to it.
	_ = pol.ConfirmNonLoopback(privacy.KindParse, "https://grobid.example.org:8070")
	_ = pol.ConfirmNonLoopback(privacy.KindEmbed, "https://embed.example.org")
	_ = pol.ConfirmNonLoopback(privacy.KindLLM, "https://llm.example.org")

	mgr := privacy.NewManager(pol)
	client := &http.Client{Transport: privacy.NewRoundTripper(rec, mgr)}

	cases := []struct {
		name string
		kind privacy.RequestKind
		url  string
	}{
		{"scrape_identifier", privacy.KindScrapeIdentifier, "https://api.crossref.org/works/10.1000/1"},
		{"scrape_title", privacy.KindScrapeTitle, "https://api.openalex.org/works?search=test"},
		{"fetch_pdf", privacy.KindFetchPDF, "https://arxiv.org/pdf/2401.00001"},
		{"update_check", privacy.KindUpdateCheck, "https://releases.example.org/latest"},
		{"sync_remote", privacy.KindSync, "https://huggingface.co/api/datasets/u/r"},
		{"sync_loopback_listener", privacy.KindSync, srv.URL + "/webdav/"},
		{"scrape_loopback_listener", privacy.KindScrapeIdentifier, srv.URL + "/works"},
		{"parse_confirmed_nonloopback", privacy.KindParse, "https://grobid.example.org:8070/api/isalive"},
		{"embed_confirmed_nonloopback", privacy.KindEmbed, "https://embed.example.org/v1/embeddings"},
		{"llm_confirmed_nonloopback", privacy.KindLLM, "https://llm.example.org/v1/chat/completions"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
				Kind:   tc.kind,
				Source: tc.name,
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatalf("NewRequestWithContext: %v", err)
			}
			resp, err := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("expected offline error for %s, got nil", tc.url)
			}
		})
	}

	if got := rec.calls.Load(); got != 0 {
		t.Fatalf("recording RoundTripper saw %d requests in offline mode, want 0", got)
	}
	if got := serverHits.Load(); got != 0 {
		t.Fatalf("local listener saw %d requests in offline mode, want 0", got)
	}
}

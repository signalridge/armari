package discover_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/privacy"
)

type failingTransport struct {
	err error
}

func (f failingTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return nil, f.err
}

// I13: Transport failures and HTTP error responses in discover must never expose
// API keys, mailto addresses, or user search queries in ProviderStatus.Error or
// returned errors.
func TestI13DiscoverErrorsRedactAPIKeysAndQueries(t *testing.T) {
	const (
		oaKey  = "secret-openalex-key-XYZ"
		pmKey  = "secret-pubmed-key-XYZ"
		s2Key  = "secret-s2-key-XYZ"
		mailto = "secret-user@example.org"
		query  = "unpublished-confidential-method"
	)

	checker := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	cfg := discover.DefaultAllSourcesConfig(checker)
	cfg.ArXiv.Enabled = false
	cfg.DBLP.Enabled = false
	cfg.EuropePMC.Enabled = false
	cfg.OpenReview.Enabled = false
	cfg.Lacuna.Enabled = false

	httpClient := &http.Client{Transport: failingTransport{err: context.DeadlineExceeded}}
	cfg.OpenAlex.Enabled = true
	cfg.OpenAlex.OpenAlexAPIKey = oaKey
	cfg.OpenAlex.HTTPClient = httpClient
	cfg.OpenAlex.DisableRateLimit = true

	cfg.PubMed.Enabled = true
	cfg.PubMed.PubMedAPIKey = pmKey
	cfg.PubMed.HTTPClient = httpClient
	cfg.PubMed.DisableRateLimit = true

	cfg.SemanticScholar.Enabled = true
	cfg.SemanticScholar.SemanticScholarAPIKey = s2Key
	cfg.SemanticScholar.HTTPClient = httpClient
	cfg.SemanticScholar.DisableRateLimit = true

	cfg.Crossref.Enabled = true
	cfg.Crossref.CrossrefMailto = mailto
	cfg.Crossref.HTTPClient = httpClient
	cfg.Crossref.DisableRateLimit = true

	svc := discover.NewService(cfg)
	resp, err := svc.Search(context.Background(), discover.Query{
		Keywords: query,
		Limit:    5,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	sensitive := []string{
		oaKey, pmKey, s2Key, mailto, query,
		"api_key=", "search=", "term=", "query=",
	}
	for _, st := range resp.Providers {
		if st.Error == "" {
			continue
		}
		for _, tok := range sensitive {
			if strings.Contains(st.Error, tok) {
				t.Fatalf("provider %s diagnostic error leaked %q: %s", st.Source, tok, st.Error)
			}
		}
	}

	// Ensure errors.Is(err, context.DeadlineExceeded) still holds when calling provider directly.
	oaCfg := cfg.OpenAlex
	oaCfg.Privacy = checker
	oa := discover.NewOpenAlexProvider(oaCfg)
	_, directErr := oa.Search(context.Background(), discover.Query{Keywords: query, Limit: 5})
	if directErr == nil {
		t.Fatal("expected error from OpenAlexProvider")
	}
	if !errors.Is(directErr, context.DeadlineExceeded) {
		t.Fatalf("expected error to unwrap to context.DeadlineExceeded, got %v", directErr)
	}
	for _, tok := range sensitive {
		if strings.Contains(directErr.Error(), tok) {
			t.Fatalf("direct OpenAlex error leaked %q: %v", tok, directErr)
		}
	}

	// HTTP 400 echoing API key & query in response body must also be redacted.
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":"bad request for %s"}`, r.URL.String())
	}))
	defer echoSrv.Close()

	oaCfg.BaseURL = echoSrv.URL
	oaCfg.HTTPClient = echoSrv.Client()
	oaEcho := discover.NewOpenAlexProvider(oaCfg)
	_, echoErr := oaEcho.Search(context.Background(), discover.Query{Keywords: query, Limit: 5})
	if echoErr == nil {
		t.Fatal("expected HTTP 400 error from echo server")
	}
	for _, tok := range sensitive {
		if strings.Contains(echoErr.Error(), tok) {
			t.Fatalf("HTTP error response leaked %q: %v", tok, echoErr)
		}
	}
}

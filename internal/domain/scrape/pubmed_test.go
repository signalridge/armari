package scrape

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/testkit"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func readPubMedFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "provider", "pubmed", "testdata", name))
	if err != nil {
		t.Fatalf("read pubmed fixture %s: %v", name, err)
	}
	return b
}

func TestPubMedScraperPMIDAndDOIAndTitleCrossCheck(t *testing.T) {
	rp := testkit.NewReplayer(t, filepath.Join("testdata", "pubmed_scrape.cassette.json"))
	var lastKey, lastField string
	httpc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		lastKey = r.URL.Query().Get("api_key")
		if r.URL.Path != "" && strings.HasSuffix(r.URL.Path, "/esearch.fcgi") {
			lastField = r.URL.Query().Get("field")
		}
		return rp.RoundTrip(r)
	})}

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	idScraper, titleScraper := NewPubMedScrapers(SourceConfig{
		Enabled:          true,
		HTTPClient:       httpc,
		DisableRateLimit: true,
		Privacy:          mgr,
	}, WithPubMedAPIKey("test-pubmed-key"))

	// 1. Direct PMID lookup for bilingual article PMID:43133889.
	pBilingual, err := idScraper.Scrape(context.Background(), Draft{Title: "PMID:43133889"})
	if err != nil {
		t.Fatalf("Scrape by PMID:43133889: %v", err)
	}
	if lastKey != "test-pubmed-key" {
		t.Errorf("api_key = %q, want test-pubmed-key", lastKey)
	}
	if pBilingual.PMID != "43133889" || pBilingual.DOI != "10.16250/j.32.1915.2026132" {
		t.Errorf("unexpected identifiers: pmid=%q doi=%q", pBilingual.PMID, pBilingual.DOI)
	}
	if pBilingual.Year == nil || *pBilingual.Year != 2026 {
		t.Errorf("Year = %v, want 2026", pBilingual.Year)
	}
	if len(pBilingual.Creators) != 3 || pBilingual.Creators[0].Family != "Gong" {
		t.Errorf("Creators = %+v", pBilingual.Creators)
	}
	if pBilingual.VenueShort != "Zhongguo Xue Xi Chong Bing Fang Zhi Za Zhi" {
		t.Errorf("VenueShort = %q", pBilingual.VenueShort)
	}
	if pBilingual.Language != "chi" {
		t.Errorf("Language = %q, want chi", pBilingual.Language)
	}
	if !strings.Contains(pBilingual.Abstract, "OBJECTIVE: To investigate") {
		t.Errorf("English abstract missing: %q", pBilingual.Abstract)
	}
	if _, ok := pBilingual.Extra["other_abstracts"]; !ok {
		t.Errorf("expected Extra[other_abstracts] for Chinese abstract, got %+v", pBilingual.Extra)
	}
	if _, ok := pBilingual.Extra["keywords"]; !ok {
		t.Errorf("expected Extra[keywords], got %+v", pBilingual.Extra)
	}

	// 2. DOI lookup (must select exact matching article 43133994 from multi-article response).
	pDOI, err := idScraper.Scrape(context.Background(), Draft{DOI: "10.14814/phy2.71207"})
	if err != nil {
		t.Fatalf("Scrape by DOI: %v", err)
	}
	if pDOI.PMID != "43133994" || pDOI.Venue != "Physiological reports" || pDOI.VenueShort != "Physiol Rep" {
		t.Errorf("unexpected DOI patch: %+v", pDOI)
	}

	// 3. Title search with MeSH + PMCID OA URL metadata.
	pTitle, err := titleScraper.Scrape(context.Background(), Draft{
		Title: "Comparison of anterior nares CT values in asymptomatic and symptomatic individuals diagnosed with SARS-CoV-2 in a university screening program",
	})
	if err != nil {
		t.Fatalf("Scrape by title: %v", err)
	}
	if lastField != "title" {
		t.Errorf("esearch field = %q, want title", lastField)
	}
	if pTitle.PMID != "35830378" || pTitle.DOI != "10.1371/journal.pone.0270694" {
		t.Errorf("unexpected title match IDs: pmid=%q doi=%q", pTitle.PMID, pTitle.DOI)
	}
	if pTitle.Extra["pmcid"] != "PMC9278773" || pTitle.Extra["pmc_url"] != "https://pmc.ncbi.nlm.nih.gov/articles/PMC9278773/" {
		t.Errorf("expected PMCID and PMC URL in Extra, got %+v", pTitle.Extra)
	}
	if _, ok := pTitle.Extra["mesh_terms"]; !ok {
		t.Errorf("expected MeSH terms in Extra, got %+v", pTitle.Extra)
	}

	// 4. Orchestrator cross-check rejects mismatched DOI against first-page text and falls back to title.
	orch := NewOrchestrator(OrchestratorConfig{
		Privacy:  mgr,
		Scrapers: []Scraper{idScraper, titleScraper},
	})
	wrongDOIOutcome, err := orch.ScrapeDraft(context.Background(), Draft{
		HasPDF:        true,
		DOI:           "10.16250/j.32.1915.2026132", // PMID 43133889 (Plasmodium)
		Title:         "Innocuous lung thrombosis inhibits sepsis-induced lung injury via endothelial hypoxia-inducible factor-1alpha in mice",
		FirstPageText: "Innocuous lung thrombosis inhibits sepsis-induced lung injury via endothelial hypoxia-inducible factor-1alpha in mice. Colin E Evans.",
	}, nil)
	if err != nil {
		t.Fatalf("Orchestrator ScrapeDraft: %v", err)
	}
	if len(wrongDOIOutcome.RejectedDOIs) != 1 || wrongDOIOutcome.RejectedDOIs[0] != "10.16250/j.32.1915.2026132" {
		t.Errorf("RejectedDOIs = %v, want [10.16250/j.32.1915.2026132]", wrongDOIOutcome.RejectedDOIs)
	}
	if wrongDOIOutcome.Status != model.StatusOK || wrongDOIOutcome.Patch.PMID != "43133994" {
		t.Errorf("expected fallback title match 43133994, got status=%q pmid=%q", wrongDOIOutcome.Status, wrongDOIOutcome.Patch.PMID)
	}

	// 5. Privacy isolation: private papers and offline mode make zero network calls.
	hitsBefore := rp.Hits()
	if idScraper.Applies(Draft{DOI: "10.14814/phy2.71207", Private: true}) {
		t.Errorf("Applies returned true for Private draft")
	}
	if _, err := idScraper.Scrape(context.Background(), Draft{DOI: "10.14814/phy2.71207", Private: true}); !errors.Is(err, privacy.ErrDenied) {
		t.Errorf("private Scrape err = %v, want ErrDenied", err)
	}
	offlineID, offlineTitle := NewPubMedScrapers(SourceConfig{
		Enabled:          true,
		HTTPClient:       httpc,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
	})
	if _, err := offlineID.Scrape(context.Background(), Draft{DOI: "10.14814/phy2.71207"}); !errors.Is(err, privacy.ErrDenied) {
		t.Errorf("offline id Scrape err = %v, want ErrDenied", err)
	}
	if _, err := offlineTitle.Scrape(context.Background(), Draft{Title: "Innocuous lung thrombosis"}); !errors.Is(err, privacy.ErrDenied) {
		t.Errorf("offline title Scrape err = %v, want ErrDenied", err)
	}
	if rp.Hits() != hitsBefore {
		t.Errorf("expected 0 requests in private/offline checks, got %d", rp.Hits()-hitsBefore)
	}
}

func TestPubMedScraper_APIKeyRedactionStrictPMIDQuotedDOIAndNilReceiver(t *testing.T) {
	// 1. Transport error must redact both raw and URL-encoded SlotPubMedAPIKey across Error() and Unwrap().
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	const secretKey = "super+secret/ncbi=slot-key-98765"
	encodedSecret := url.QueryEscape(secretKey)
	idClosed, _ := NewPubMedScrapers(SourceConfig{
		Enabled:          true,
		BaseURL:          closedURL,
		DisableRateLimit: true,
		MaxRetries:       0,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
	}, WithPubMedAPIKey(secretKey))

	_, err := idClosed.Scrape(context.Background(), Draft{DOI: "10.1038/s41467-024-44824-z"})
	if err == nil {
		t.Fatal("expected error from closed server")
	}
	for checkErr := err; checkErr != nil; checkErr = errors.Unwrap(checkErr) {
		if strings.Contains(checkErr.Error(), secretKey) || strings.Contains(checkErr.Error(), encodedSecret) {
			t.Errorf("SlotPubMedAPIKey leaked in Scrape error chain: %v", checkErr)
		}
	}

	// 2. Strict PMID filtering in multi-article XML responses.
	bilingualXML := readPubMedFixture(t, "efetch_bilingual.xml") // 43133994 first, 43133889 second
	multiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write(bilingualXML)
	}))
	defer multiSrv.Close()

	pmClient := NewPubMedClient(SourceConfig{
		Enabled:          true,
		BaseURL:          multiSrv.URL,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
	})
	p1, err := pmClient.ScrapePMID(context.Background(), "43133889", Draft{})
	if err != nil || p1.PMID != "43133889" {
		t.Fatalf("ScrapePMID(43133889) got (%+v, %v), want PMID 43133889", p1.PMID, err)
	}
	p2, err := pmClient.IdentifierScraper().Scrape(context.Background(), Draft{Title: "PMID:43133994"})
	if err != nil || p2.PMID != "43133994" {
		t.Fatalf("IdentifierScraper(PMID:43133994) got (%+v, %v), want PMID 43133994", p2.PMID, err)
	}

	// 3. Quoted [DOI] query, strict rejection of DOI-less legacy articles, empty sanitized query & malformed idlist guards.
	var esearchTerms []string
	var efetchIDs []string
	var totalHits atomic.Int32
	edgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/esearch.fcgi"):
			term := r.URL.Query().Get("term")
			esearchTerms = append(esearchTerms, term)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(term, "10.9999/bad-idlist") {
				_, _ = w.Write([]byte(`{"esearchresult":{"count":"1","idlist":["not-a-valid-pmid"]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"esearchresult":{"count":"1","idlist":["1234567"]}}`))
		case strings.HasSuffix(r.URL.Path, "/efetch.fcgi"):
			efetchIDs = append(efetchIDs, r.URL.Query().Get("id"))
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><PubmedArticleSet><PubmedArticle><MedlineCitation><PMID>1234567</PMID><Article><Journal><JournalIssue><PubDate><Year>1995</Year></PubDate></JournalIssue><Title>Old Journal</Title></Journal><ArticleTitle>Unrelated Legacy Paper Without DOI.</ArticleTitle></Article></MedlineCitation><PubmedData><ArticleIdList><ArticleId IdType="pubmed">1234567</ArticleId></ArticleIdList></PubmedData></PubmedArticle></PubmedArticleSet>`))
		}
	}))
	defer edgeSrv.Close()

	idEdge, titleEdge := NewPubMedScrapers(SourceConfig{
		Enabled:          true,
		BaseURL:          edgeSrv.URL,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
	})

	if got, err := idEdge.Scrape(context.Background(), Draft{DOI: "10.1016/S0140-6736(21)00425-6"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound for DOI-less non-matching article, got patch=%+v err=%v", got, err)
	}
	if len(esearchTerms) == 0 || esearchTerms[0] != `"10.1016/s0140-6736(21)00425-6"[DOI]` {
		t.Errorf("expected quoted [DOI] term, got %v", esearchTerms)
	}

	hitsBefore := totalHits.Load()
	if _, err := titleEdge.Scrape(context.Background(), Draft{Title: `["]`}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for empty sanitized title, got %v", err)
	}
	if totalHits.Load() != hitsBefore {
		t.Errorf("empty sanitized title made %d HTTP requests, want 0", totalHits.Load()-hitsBefore)
	}

	efetchIDs = nil
	if _, err := idEdge.Scrape(context.Background(), Draft{DOI: "10.9999/bad-idlist"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound for invalid esearch idlist, got %v", err)
	}
	if len(efetchIDs) != 0 {
		t.Errorf("malformed esearch idlist triggered efetch requests: %v", efetchIDs)
	}

	// 4. Nil *PubMedClient guard.
	var nilPMC *PubMedClient
	if _, err := nilPMC.ScrapePMID(context.Background(), "43133889", Draft{}); err == nil {
		t.Errorf("nil PubMedClient.ScrapePMID should return error")
	}
}

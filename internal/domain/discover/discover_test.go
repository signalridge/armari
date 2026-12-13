package discover

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func mustReadTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return b
}

func TestAllEightProvidersReplay(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	var sawCrossrefMailto atomic.Bool
	var sawOpenAlexKey atomic.Bool
	var sawS2Key atomic.Bool
	var pubmedStep atomic.Int32

	arxivSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sq := r.URL.Query().Get("search_query")
		if !strings.Contains(sq, "all:attention") || !strings.Contains(sq, `au:"Ashish Vaswani"`) || !strings.Contains(sq, "submittedDate:[201701010000 TO 201812312359]") {
			t.Errorf("unexpected arXiv search_query: %q", sq)
		}
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write(mustReadTestdata(t, "arxiv_search.xml"))
	}))
	defer arxivSrv.Close()

	crossrefSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("mailto") != "" || strings.Contains(r.Header.Get("User-Agent"), "mailto:") {
			sawCrossrefMailto.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "crossref_search.json"))
	}))
	defer crossrefSrv.Close()

	dblpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "dblp_search.json"))
	}))
	defer dblpSrv.Close()

	openalexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != "" {
			sawOpenAlexKey.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "1000")
		w.Header().Set("X-RateLimit-Remaining", "25")
		w.Header().Set("X-RateLimit-Reset", "27357")
		w.Header().Set("X-RateLimit-Limit-USD", "0.1")
		w.Header().Set("X-RateLimit-Remaining-USD", "0.0025")
		w.Header().Set("X-RateLimit-Cost-USD", "0.001")
		_, _ = w.Write(mustReadTestdata(t, "openalex_search.json"))
	}))
	defer openalexSrv.Close()

	s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			sawS2Key.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "s2_search.json"))
	}))
	defer s2Srv.Close()

	epmcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("resultType") != "core" {
			t.Errorf("expected resultType=core, got %q", r.URL.Query().Get("resultType"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "europepmc_search.json"))
	}))
	defer epmcSrv.Close()

	pubmedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/esearch.fcgi"):
			pubmedStep.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(mustReadTestdata(t, "pubmed_esearch.json"))
		case strings.HasSuffix(r.URL.Path, "/efetch.fcgi"):
			pubmedStep.Add(1)
			if r.URL.Query().Get("id") != "43133994,43133889" {
				t.Errorf("unexpected pubmed efetch id param: %q", r.URL.Query().Get("id"))
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write(mustReadTestdata(t, "pubmed_efetch.xml"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer pubmedSrv.Close()

	openreviewSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("term") == "" {
			t.Errorf("expected non-empty term param")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "openreview_search.json"))
	}))
	defer openreviewSrv.Close()

	// 1. Test arXiv with author + year filter.
	y2017, y2018 := 2017, 2018
	arxiv := NewArXivProvider(SourceConfig{Enabled: true, BaseURL: arxivSrv.URL, DisableRateLimit: true, Privacy: mgr})
	axRes, err := arxiv.Search(context.Background(), Query{Keywords: "attention", Author: "Ashish Vaswani", YearFrom: &y2017, YearTo: &y2018, Limit: 5})
	if err != nil {
		t.Fatalf("arXiv Search: %v", err)
	}
	if len(axRes) != 1 || axRes[0].ArXivID != "1706.03762" || !axRes[0].CanDownloadPDF || axRes[0].OpenAccessPDFURL != "https://arxiv.org/pdf/1706.03762v7" {
		t.Fatalf("unexpected arXiv results: %+v", axRes)
	}

	// 2. Test Crossref without mailto.
	crossref := NewCrossrefProvider(SourceConfig{Enabled: true, BaseURL: crossrefSrv.URL, DisableRateLimit: true, Privacy: mgr})
	crRes, err := crossref.Search(context.Background(), Query{Keywords: "Attention Is All You Need", Limit: 5})
	if err != nil {
		t.Fatalf("Crossref Search: %v", err)
	}
	if len(crRes) == 0 {
		t.Fatal("expected Crossref results")
	}
	if sawCrossrefMailto.Load() {
		t.Errorf("Crossref sent mailto when unconfigured")
	}

	// 3. Test DBLP.
	dblp := NewDBLPProvider(SourceConfig{Enabled: true, BaseURL: dblpSrv.URL, DisableRateLimit: true, Privacy: mgr})
	dbRes, err := dblp.Search(context.Background(), Query{Keywords: "Attention", YearFrom: &y2017, YearTo: &y2017, Limit: 5})
	if err != nil {
		t.Fatalf("DBLP Search: %v", err)
	}
	if len(dbRes) != 2 || dbRes[0].VenueShort != "NIPS" || dbRes[1].ArXivID != "1706.03762" {
		t.Fatalf("unexpected DBLP results: %+v", dbRes)
	}

	// 4. Test OpenAlex header capture.
	oa := NewOpenAlexProvider(SourceConfig{Enabled: true, BaseURL: openalexSrv.URL, DisableRateLimit: true, Privacy: mgr})
	oaCtx, oaSlot := withRateLimitSlot(context.Background())
	oaRes, err := oa.Search(oaCtx, Query{Keywords: "Attention Is All You Need", Limit: 5})
	if err != nil {
		t.Fatalf("OpenAlex Search: %v", err)
	}
	if len(oaRes) == 0 {
		t.Fatal("expected OpenAlex results")
	}
	if sawOpenAlexKey.Load() {
		t.Errorf("OpenAlex sent api_key when unconfigured")
	}
	rl := oaSlot.get()
	if rl == nil || rl.Remaining == nil || *rl.Remaining != 25 || rl.QuotaNotice == "" {
		t.Fatalf("expected OpenAlex rate-limit capture with low-quota notice, got %+v", rl)
	}

	// 5. Test Semantic Scholar.
	s2 := NewSemanticScholarProvider(SourceConfig{Enabled: true, BaseURL: s2Srv.URL, DisableRateLimit: true, Privacy: mgr})
	s2Res, err := s2.Search(context.Background(), Query{Keywords: "Temporal Resampling Network", Limit: 5})
	if err != nil {
		t.Fatalf("S2 Search: %v", err)
	}
	if len(s2Res) == 0 || s2Res[0].DOI != "10.5555/synthetic.0001" || !s2Res[0].CanDownloadPDF {
		t.Fatalf("unexpected S2 results: %+v", s2Res)
	}
	if sawS2Key.Load() {
		t.Errorf("S2 sent x-api-key when unconfigured")
	}

	// 6. Test Europe PMC.
	epmc := NewEuropePMCProvider(SourceConfig{Enabled: true, BaseURL: epmcSrv.URL, DisableRateLimit: true, Privacy: mgr})
	epmcRes, err := epmc.Search(context.Background(), Query{Keywords: "thrombosis", Limit: 5})
	if err != nil {
		t.Fatalf("Europe PMC Search: %v", err)
	}
	if len(epmcRes) != 2 {
		t.Fatalf("expected 2 Europe PMC results, got %d", len(epmcRes))
	}
	if epmcRes[0].PMID != "43133994" || epmcRes[0].PMCID != "PMC11223344" || !epmcRes[0].CanDownloadPDF || epmcRes[0].OpenAccessPDFURL != "https://europepmc.org/articles/PMC11223344?pdf=render" {
		t.Fatalf("unexpected Europe PMC first result: %+v", epmcRes[0])
	}
	if !epmcRes[1].IsPreprint || epmcRes[1].Type != "preprint" {
		t.Fatalf("expected Europe PMC PPR entry to be preprint, got %+v", epmcRes[1])
	}

	// 7. Test PubMed.
	pubmed := NewPubMedProvider(SourceConfig{Enabled: true, BaseURL: pubmedSrv.URL, DisableRateLimit: true, Privacy: mgr})
	pmRes, err := pubmed.Search(context.Background(), Query{Keywords: "CRISPR", Limit: 5})
	if err != nil {
		t.Fatalf("PubMed Search: %v", err)
	}
	if pubmedStep.Load() != 2 {
		t.Errorf("expected esearch + efetch (2 calls), got %d", pubmedStep.Load())
	}
	if len(pmRes) != 2 || pmRes[0].PMID != "43133994" || pmRes[0].DOI != "10.14814/phy2.71207" {
		t.Fatalf("unexpected PubMed results: %+v", pmRes)
	}

	// 8. Test OpenReview.
	openreview := NewOpenReviewProvider(SourceConfig{Enabled: true, BaseURL: openreviewSrv.URL, DisableRateLimit: true, Privacy: mgr})
	orRes, err := openreview.Search(context.Background(), Query{Keywords: "attention is all you need", Limit: 5})
	if err != nil {
		t.Fatalf("OpenReview Search: %v", err)
	}
	if len(orRes) == 0 || !orRes[0].CanDownloadPDF || !strings.HasPrefix(orRes[0].OpenAccessPDFURL, "https://openreview.net/pdf/") {
		t.Fatalf("unexpected OpenReview results: %+v", orRes)
	}
}

func TestOpenAlexQuotaExhaustedAndS2BackoffNoStorm(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	var s2Hits atomic.Int32
	s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "15")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write(mustReadTestdata(t, "s2_429.json"))
	}))
	defer s2Srv.Close()

	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "1000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Limit-USD", "0.1")
		w.Header().Set("X-RateLimit-Remaining-USD", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error": "rate limit exceeded"}`)
	}))
	defer oaSrv.Close()

	s2 := NewSemanticScholarProvider(SourceConfig{Enabled: true, BaseURL: s2Srv.URL, DisableRateLimit: true, Privacy: mgr})
	oa := NewOpenAlexProvider(SourceConfig{Enabled: true, BaseURL: oaSrv.URL, DisableRateLimit: true, Privacy: mgr})

	svc := NewService(DefaultAllSourcesConfig(mgr), WithProviders(s2, oa))
	resp, err := svc.Search(context.Background(), Query{Keywords: "attention", Limit: 5})
	if err != nil {
		t.Fatalf("Service.Search failed: %v", err)
	}

	// Semantic Scholar should be hit ONCE per search (no retry storm).
	if s2Hits.Load() != 1 {
		t.Errorf("expected 1 upstream call to S2 (no retry storm), got %d", s2Hits.Load())
	}

	// Second call while cooldown is active must NOT hit S2 upstream at all.
	resp2, err := svc.Search(context.Background(), Query{Keywords: "attention", Limit: 5})
	if err != nil {
		t.Fatalf("second Service.Search failed: %v", err)
	}
	if s2Hits.Load() != 1 {
		t.Errorf("expected S2 cooldown to block upstream call, got %d hits", s2Hits.Load())
	}
	if resp2.Providers[0].Status != model.ProviderStatusRateLimited {
		t.Errorf("expected S2 status rate_limited, got %q", resp2.Providers[0].Status)
	}

	// OpenAlex status should report rate_limited with Exhausted=true and QuotaNotice.
	oaStatus := resp.Providers[1]
	if oaStatus.Status != model.ProviderStatusRateLimited {
		t.Errorf("expected OpenAlex status rate_limited, got %q", oaStatus.Status)
	}
	if oaStatus.RateLimit == nil || !oaStatus.RateLimit.Exhausted || oaStatus.RateLimit.QuotaNotice == "" {
		t.Errorf("expected OpenAlex Exhausted rate-limit info with QuotaNotice, got %+v", oaStatus.RateLimit)
	}
}

func TestDBLPChallengeClassifiedNeedsUser(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write(mustReadTestdata(t, "dblp_challenge.html"))
	}))
	defer srv.Close()

	dblp := NewDBLPProvider(SourceConfig{Enabled: true, BaseURL: srv.URL, DisableRateLimit: true, Privacy: mgr})
	svc := NewService(DefaultAllSourcesConfig(mgr), WithProviders(dblp))
	resp, err := svc.Search(context.Background(), Query{Keywords: "Attention", Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Providers) != 1 {
		t.Fatalf("expected 1 provider status, got %d", len(resp.Providers))
	}
	st := resp.Providers[0]
	if st.Status != model.ProviderStatusError || st.ErrorClass != model.ErrNeedsUser {
		t.Errorf("expected error/needs_user for DBLP challenge, got status=%q class=%q err=%q", st.Status, st.ErrorClass, st.Error)
	}
}

func TestConcurrentTimeoutAndIsolation(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			_, _ = w.Write(mustReadTestdata(t, "arxiv_search.xml"))
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "dblp_search.json"))
	}))
	defer fastSrv.Close()

	slowArXiv := NewArXivProvider(SourceConfig{Enabled: true, BaseURL: slowSrv.URL, DisableRateLimit: true, Privacy: mgr})
	fastDBLP := NewDBLPProvider(SourceConfig{Enabled: true, BaseURL: fastSrv.URL, DisableRateLimit: true, Privacy: mgr})
	disabledOA := NewOpenAlexProvider(SourceConfig{Enabled: false, Privacy: mgr})

	svc := NewService(
		DefaultAllSourcesConfig(mgr),
		WithProviderTimeout(60*time.Millisecond),
		WithProviders(slowArXiv, fastDBLP, disabledOA),
	)

	resp, err := svc.Search(context.Background(), Query{Keywords: "Attention", Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected fast provider results despite slow timeout, got %d", len(resp.Results))
	}
	if resp.Providers[0].Status != model.ProviderStatusError {
		t.Errorf("expected slow arXiv status error, got %q", resp.Providers[0].Status)
	}
	if resp.Providers[1].Status != model.ProviderStatusOK || resp.Providers[1].Count != 2 {
		t.Errorf("expected fast DBLP ok/2, got %+v", resp.Providers[1])
	}
	if resp.Providers[2].Status != model.ProviderStatusDisabled {
		t.Errorf("expected disabled OpenAlex status disabled, got %q", resp.Providers[2].Status)
	}
}

func TestDeduplicateMergeLibraryMatchAndToPaper(t *testing.T) {
	y2017 := 2017
	y2018 := 2018
	y2023 := 2023
	c9000 := 9000

	inputs := []Result{
		{
			Type:             "preprint",
			IsPreprint:       true,
			Title:            "Attention Is All You Need",
			Abstract:         "The dominant sequence transduction models...",
			Year:             &y2017,
			Venue:            "arXiv",
			VenueShort:       "arXiv",
			ArXivID:          "1706.03762",
			DOI:              "10.48550/arxiv.1706.03762",
			URL:              "https://arxiv.org/abs/1706.03762",
			OpenAccessPDFURL: "https://arxiv.org/pdf/1706.03762",
			CanDownloadPDF:   true,
			Sources:          []string{model.DiscoverSourceArXiv},
			SourceURLs:       map[string]string{model.DiscoverSourceArXiv: "https://arxiv.org/abs/1706.03762"},
			Creators:         []model.Creator{{Family: "Vaswani", Given: "Ashish", Role: "author"}},
		},
		{
			Type:          "conference",
			Title:         "Attention is All you Need",
			Year:          &y2017,
			Venue:         "Advances in Neural Information Processing Systems",
			VenueShort:    "NIPS",
			Pages:         "5998-6008",
			DOI:           "10.5555/3295222.3295349",
			URL:           "https://dblp.org/rec/conf/nips/VaswaniSPUJGKP17",
			Sources:       []string{model.DiscoverSourceDBLP},
			SourceURLs:    map[string]string{model.DiscoverSourceDBLP: "https://dblp.org/rec/conf/nips/VaswaniSPUJGKP17"},
			CitationCount: &c9000,
		},
		{
			// Same paper matched via arXiv ID & title+year even with formal DOI.
			Type:       "conference",
			Title:      "Attention Is All You Need",
			Year:       &y2018,
			Venue:      "NeurIPS",
			ArXivID:    "1706.03762",
			DOI:        "10.5555/3295222.3295349",
			Sources:    []string{model.DiscoverSourceOpenAlex},
			SourceURLs: map[string]string{model.DiscoverSourceOpenAlex: "https://openalex.org/W2626778328"},
		},
		{
			// Distinct paper with same generic title and different formal DOI + distant year.
			Type:    "article",
			Title:   "Attention Is All You Need",
			Year:    &y2023,
			DOI:     "10.1000/completely-different-paper",
			Sources: []string{model.DiscoverSourceCrossref},
		},
	}

	merged := DeduplicateAndMerge(inputs)
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged results, got %d: %+v", len(merged), merged)
	}

	first := merged[0]
	if first.Type != "conference" || first.IsPreprint {
		t.Errorf("expected formal conference to override preprint, got type=%q preprint=%v", first.Type, first.IsPreprint)
	}
	if first.VenueShort != "NIPS" || first.ArXivID != "1706.03762" || first.DOI != "10.5555/3295222.3295349" {
		t.Errorf("unexpected merged fields: %+v", first)
	}
	if first.Abstract == "" || !first.CanDownloadPDF || first.OpenAccessPDFURL != "https://arxiv.org/pdf/1706.03762" {
		t.Errorf("expected abstract and OA PDF preserved, got %+v", first)
	}
	if len(first.Sources) != 3 {
		t.Errorf("expected 3 sources, got %v", first.Sources)
	}

	// Test local library matcher.
	matcher := NewSliceLibraryMatcher([]model.Paper{
		{ID: "paper-1", Title: "Attention Is All You Need", DOI: "10.5555/3295222.3295349", Year: &y2017},
		{ID: "paper-2", Title: "Deleted Paper", DOI: "10.1000/completely-different-paper", DeletedAt: ptrInt64(1234)},
	})
	m1, ok, err := matcher.MatchPaper(context.Background(), LibraryMatchQuery{DOI: first.DOI, ArXivID: first.ArXivID, Title: first.Title, Year: first.Year})
	if err != nil || !ok || m1.PaperID != "paper-1" || m1.Reason != "doi" {
		t.Errorf("expected DOI match paper-1, got %+v ok=%v err=%v", m1, ok, err)
	}
	// Deleted paper should not match.
	_, ok2, _ := matcher.MatchPaper(context.Background(), LibraryMatchQuery{DOI: "10.1000/completely-different-paper"})
	if ok2 {
		t.Errorf("expected deleted paper not to match")
	}

	// Test ToPaper conversion.
	paper := ToPaper(first)
	if paper.Status != model.StatusOK || paper.Type != "conference" || paper.ArXivID != "1706.03762" || paper.DOI != "10.5555/3295222.3295349" {
		t.Errorf("unexpected ToPaper result: %+v", paper)
	}
	if paper.Extra[model.ExtraKeyOpenAccessPDFURL] != "https://arxiv.org/pdf/1706.03762" {
		t.Errorf("expected %s in paper.Extra, got %+v", model.ExtraKeyOpenAccessPDFURL, paper.Extra)
	}
}

func TestPrivacyModesBlockWithoutNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "crossref_search.json"))
	}))
	defer srv.Close()

	var mu sync.Mutex
	var events []PrivacyEvent
	rec := PrivacyRecorderFunc(func(ev PrivacyEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	// 1. Offline mode blocks all requests.
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	cr := NewCrossrefProvider(SourceConfig{Enabled: true, BaseURL: srv.URL, DisableRateLimit: true, Privacy: mgr, Recorder: rec})
	svc := NewService(DefaultAllSourcesConfig(mgr), WithProviders(cr))

	resp, err := svc.Search(context.Background(), Query{Keywords: "attention", Limit: 5})
	if err != nil {
		t.Fatalf("Search in offline mode: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests in offline mode, got %d", hits.Load())
	}
	if resp.Providers[0].Status != model.ProviderStatusError || resp.Providers[0].ErrorClass != model.ErrNeedsUser {
		t.Errorf("expected error/needs_user in offline mode, got %+v", resp.Providers[0])
	}

	// 2. Identifiers-only mode blocks keyword search, allows pure DOI lookup.
	mgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	_, _ = svc.Search(context.Background(), Query{Keywords: "attention is all you need", Limit: 5})
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for keyword query in identifiers_only mode, got %d", hits.Load())
	}
	_, _ = svc.Search(context.Background(), Query{Keywords: "10.5555/3295222.3295349", Limit: 5})
	if hits.Load() != 1 {
		t.Fatalf("expected pure DOI query to be allowed in identifiers_only mode, got %d hits", hits.Load())
	}

	// 3. Nil Privacy defaults to fail-closed offline.
	failClosed := NewCrossrefProvider(SourceConfig{Enabled: true, BaseURL: srv.URL, DisableRateLimit: true})
	if _, err := failClosed.Search(context.Background(), Query{Keywords: "10.5555/3295222.3295349"}); !errors.Is(err, privacy.ErrOffline) {
		t.Errorf("expected nil Privacy to fail closed with ErrOffline, got %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("expected fail-closed provider not to hit server, got %d hits", hits.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 3 {
		t.Errorf("expected recorded privacy events, got %d", len(events))
	}
}

func ptrInt64(v int64) *int64 { return &v }

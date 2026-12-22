package scrape

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func pubmedScrapers(t *testing.T, list []Scraper) (id, title Scraper) {
	t.Helper()
	for _, s := range list {
		if s.Name() != SourcePubMed {
			continue
		}
		if s.Sends() == QueryIdentifier {
			id = s
		} else {
			title = s
		}
	}
	return id, title
}

// TestNewDefaultScrapersRegistersPubMed checks PubMed is part of the default
// enrichment set, replays a recorded efetch response through it, and that the
// privacy gate (offline mode, private papers) and the Enabled switch keep it
// from sending anything.
func TestNewDefaultScrapersRegistersPubMed(t *testing.T) {
	bilingualXML := readPubMedFixture(t, "efetch_bilingual.xml")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasSuffix(r.URL.Path, "/efetch.fcgi") {
			_, _ = w.Write(bilingualXML)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	build := func(mode privacy.NetworkMode) AllSourcesConfig {
		cfg := DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(mode)))
		cfg.PubMed.BaseURL = srv.URL
		cfg.PubMed.DisableRateLimit = true
		return cfg
	}

	id, title := pubmedScrapers(t, NewDefaultScrapers(build(privacy.ModeIdentifiersAndTitle)))
	if id == nil || title == nil {
		t.Fatalf("PubMed identifier/title scrapers missing from NewDefaultScrapers")
	}
	p, err := id.Scrape(context.Background(), Draft{Title: "PMID:43133889"})
	if err != nil {
		t.Fatalf("PubMed via default scrapers: %v", err)
	}
	if p.PMID != "43133889" {
		t.Errorf("PMID = %q, want 43133889", p.PMID)
	}

	// Private papers never reach the source.
	if id.Applies(Draft{Title: "PMID:43133889", Private: true}) || title.Applies(Draft{Title: "Some title", Private: true}) {
		t.Errorf("PubMed applies to a private paper")
	}

	// Offline mode: the privacy wrapper refuses the request.
	hits.Store(0)
	idOff, _ := pubmedScrapers(t, NewDefaultScrapers(build(privacy.ModeOffline)))
	if _, err := idOff.Scrape(context.Background(), Draft{Title: "PMID:43133889"}); err == nil {
		t.Errorf("offline mode: expected error")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("offline mode sent %d requests", n)
	}

	// Disabled source never applies.
	cfg := build(privacy.ModeIdentifiersAndTitle)
	cfg.PubMed.Enabled = false
	idOff2, titleOff2 := pubmedScrapers(t, NewDefaultScrapers(cfg))
	if idOff2.Applies(Draft{Title: "PMID:43133889"}) || titleOff2.Applies(Draft{Title: "Some title"}) {
		t.Errorf("disabled PubMed applies")
	}
}

type stubIDScraper struct {
	name  string
	patch Patch
	err   error
	calls atomic.Int32
}

func (s *stubIDScraper) Name() string     { return s.name }
func (s *stubIDScraper) Sends() QueryKind { return QueryIdentifier }
func (s *stubIDScraper) Applies(d Draft) bool {
	return !d.Private && strings.TrimSpace(d.DOI) != ""
}
func (s *stubIDScraper) Scrape(context.Context, Draft) (Patch, error) {
	s.calls.Add(1)
	return s.patch, s.err
}

// PubMed is a fallback source: a DOI paper another source already matched sends
// zero NCBI requests, while a paper without a match, or one that already has a
// PMID, still reaches it.
func TestPubMedIsFallbackOnlyInOrchestrator(t *testing.T) {
	bilingualXML := readPubMedFixture(t, "efetch_bilingual.xml")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/esearch.fcgi"):
			_, _ = w.Write([]byte(`{"esearchresult":{"count":"1","idlist":["43133889"]}}`))
		case strings.HasSuffix(r.URL.Path, "/efetch.fcgi"):
			_, _ = w.Write(bilingualXML)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	const doi = "10.16250/j.32.1915.2026132"
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	run := func(t *testing.T, crossref *stubIDScraper, d Draft) ScrapeOutcome {
		t.Helper()
		pmID, pmTitle := NewPubMedScrapers(SourceConfig{Enabled: true, BaseURL: srv.URL, DisableRateLimit: true, Privacy: mgr})
		orch := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{crossref, pmID, pmTitle}})
		out, err := orch.ScrapeDraft(context.Background(), d, nil)
		if err != nil {
			t.Fatalf("ScrapeDraft: %v", err)
		}
		return out
	}
	matched := func() *stubIDScraper {
		return &stubIDScraper{name: SourceCrossref, patch: Patch{Source: SourceCrossref, Title: "Some Matched Paper", DOI: doi}}
	}

	t.Run("matched by Crossref sends zero NCBI requests", func(t *testing.T) {
		hits.Store(0)
		cr := matched()
		run(t, cr, Draft{DOI: doi})
		if cr.calls.Load() == 0 {
			t.Fatal("Crossref stub was never queried")
		}
		if n := hits.Load(); n != 0 {
			t.Fatalf("NCBI got %d requests for a paper Crossref already matched", n)
		}
	})

	t.Run("no other source matched falls back to PubMed", func(t *testing.T) {
		hits.Store(0)
		cr := &stubIDScraper{name: SourceCrossref, err: &ScrapeError{Source: SourceCrossref, Err: ErrNotFound}}
		run(t, cr, Draft{DOI: doi})
		if hits.Load() == 0 {
			t.Fatal("PubMed was not queried although no other source matched")
		}
	})

	t.Run("paper with a PMID queries PubMed even when Crossref matched", func(t *testing.T) {
		hits.Store(0)
		run(t, matched(), Draft{DOI: doi, PMID: "43133889"})
		if hits.Load() == 0 {
			t.Fatal("PubMed was not queried for a paper that has a PMID")
		}
	})
}

// TestScrapeDraftWithOnlyPMID checks a paper imported by PMID, whose title is
// still the pasted identifier, is completed from PubMed.
func TestScrapeDraftWithOnlyPMID(t *testing.T) {
	body := readPubMedFixture(t, "efetch_bilingual.xml")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/efetch.fcgi") && r.URL.Query().Get("id") == "43133889" {
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	id, title := NewPubMedScrapers(SourceConfig{Enabled: true, BaseURL: srv.URL, DisableRateLimit: true, Privacy: mgr})
	orch := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{id, title}})
	paper := &model.Paper{ID: "p1", Title: "PMID: 43133889", PMID: "43133889"}

	out, err := orch.ScrapeDraft(context.Background(), Draft{Title: paper.Title}, paper)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != model.StatusOK {
		t.Fatalf("status = %q, errors = %v", out.Status, out.Errors)
	}
	if out.Patch.DOI != "10.16250/j.32.1915.2026132" || strings.HasPrefix(out.Patch.Title, "PMID") {
		t.Errorf("merged = %q %q", out.Patch.DOI, out.Patch.Title)
	}
}

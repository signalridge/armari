package scrape

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestDBLPScraperQuirksAndChallenge(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			// Single author object (not array), array venue, disambiguation digits, HTML entities, trailing period.
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"result": {
					"hits": {
						"hit": [{
							"info": {
								"title": "Deep Residual Learning &amp; Recognition.",
								"authors": {"author": {"@pid": "12/34", "text": "Wei Wang 0001"}},
								"venue": ["CVPR"],
								"year": "2016",
								"pages": "770-778",
								"type": "Conference and Workshop Papers",
								"key": "conf/cvpr/Wang16",
								"doi": "10.1109/CVPR.2016.90",
								"url": "https://dblp.org/rec/conf/cvpr/Wang16"
							}
						}]
					}
				}
			}`)
		case 1:
			// Multiple authors array + CoRR preprint.
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"result": {
					"hits": {
						"hit": [{
							"info": {
								"title": "Preprint Title.",
								"authors": {"author": [{"text": "Alice Smith"}, {"text": "Bob Jones 0002"}]},
								"venue": "CoRR",
								"volume": "abs/2401.00001",
								"year": "2024",
								"type": "Informal and Other Publications",
								"key": "journals/corr/abs-2401-00001"
							}
						}]
					}
				}
			}`)
		case 2:
			// Anubis HTML anti-bot challenge with HTTP 202.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `<!doctype html><html><title>Making sure you're not a bot!</title></html>`)
		}
	}))
	defer srv.Close()

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	idScraper, titleScraper := NewDBLPScrapers(SourceConfig{
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: time.Millisecond,
		Privacy:     mgr,
	})

	// 1. Identifier query with single author & HTML entities.
	p, err := idScraper.Scrape(context.Background(), Draft{DOI: "10.1109/CVPR.2016.90"})
	if err != nil {
		t.Fatalf("DBLP id Scrape: %v", err)
	}
	if p.Title != "Deep Residual Learning & Recognition" {
		t.Errorf("Title = %q", p.Title)
	}
	if p.VenueShort != "CVPR" || p.Type != "conference" || p.IsPreprint {
		t.Errorf("VenueShort=%q Type=%q IsPreprint=%v", p.VenueShort, p.Type, p.IsPreprint)
	}
	if len(p.Creators) != 1 || p.Creators[0].Family != "Wang" || p.Creators[0].Given != "Wei" {
		t.Errorf("Creators = %+v, want Wei Wang (without 0001)", p.Creators)
	}

	// 2. Title query with array authors & CoRR preprint detection.
	mode.Store(1)
	p2, err := titleScraper.Scrape(context.Background(), Draft{Title: "Preprint Title"})
	if err != nil {
		t.Fatalf("DBLP title Scrape: %v", err)
	}
	if !p2.IsPreprint || p2.Type != "preprint" || p2.ArXivID != "2401.00001" {
		t.Errorf("expected CoRR preprint with arxiv 2401.00001, got %+v", p2)
	}
	if len(p2.Creators) != 2 || p2.Creators[1].Family != "Jones" {
		t.Errorf("Creators = %+v", p2.Creators)
	}

	// 3. Anti-bot HTML challenge classified as needs_user.
	mode.Store(2)
	_, err = titleScraper.Scrape(context.Background(), Draft{Title: "Anything"})
	if err == nil {
		t.Fatal("expected error on HTML challenge")
	}
	if ErrorClass(err) != model.ErrNeedsUser {
		t.Errorf("ErrorClass = %q, want needs_user (err=%v)", ErrorClass(err), err)
	}
}

func TestOpenAlexScraper(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/works/https://doi.org/10.1145/3442188.3445922":
			_, _ = fmt.Fprint(w, `{
				"id": "https://openalex.org/W3133702157",
				"doi": "https://doi.org/10.1145/3442188.3445922",
				"title": "On the Dangers of Stochastic Parrots",
				"publication_year": 2021,
				"publication_date": "2021-03-01",
				"language": "en",
				"type": "conference-paper",
				"cited_by_count": 4200,
				"ids": {"doi": "https://doi.org/10.1145/3442188.3445922"},
				"primary_location": {
					"landing_page_url": "https://doi.org/10.1145/3442188.3445922",
					"raw_source_name": "Proceedings of the 2021 ACM Conference on Fairness, Accountability, and Transparency",
					"source": {"display_name": "ACM FAccT", "host_organization_name": "ACM", "type": "conference"}
				},
				"biblio": {"volume": "1", "first_page": "610", "last_page": "623"},
				"authorships": [{
					"author": {"display_name": "Emily M. Bender", "orcid": "https://orcid.org/0000-0001-5384-6227"}
				}],
				"abstract_inverted_index": {"Language": [0], "models": [1], "scale": [2]}
			}`)
		case r.URL.Path == "/works" && r.URL.Query().Get("filter") == "ids.arxiv:1706.03762":
			_, _ = fmt.Fprint(w, `{"results": [{
				"id": "https://openalex.org/W2626778328",
				"doi": "https://doi.org/10.48550/arxiv.1706.03762",
				"title": "Attention Is All You Need",
				"publication_year": 2017,
				"publication_date": "2017-06-12",
				"type": "conference-paper",
				"ids": {"arxiv": "https://arxiv.org/abs/1706.03762"},
				"primary_location": {
					"raw_source_name": "Advances in Neural Information Processing Systems 30",
					"source": {"display_name": "neural information processing systems", "type": "conference"}
				},
				"authorships": [{"raw_author_name": "Ashish Vaswani"}]
			}]}`)
		case r.URL.Path == "/works" && r.URL.Query().Get("filter") != "":
			_, _ = fmt.Fprint(w, `{"results": []}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	idScraper, titleScraper := NewOpenAlexScrapers(SourceConfig{
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: time.Millisecond,
		Privacy:     mgr,
	})

	p, err := idScraper.Scrape(context.Background(), Draft{DOI: "10.1145/3442188.3445922"})
	if err != nil {
		t.Fatalf("OpenAlex DOI Scrape: %v", err)
	}
	if p.Abstract != "Language models scale" {
		t.Errorf("Abstract = %q, want 'Language models scale'", p.Abstract)
	}
	if p.Pages != "610-623" || p.Publisher != "ACM" || p.Type != "conference" {
		t.Errorf("Pages=%q Publisher=%q Type=%q", p.Pages, p.Publisher, p.Type)
	}
	if len(p.Creators) != 1 || p.Creators[0].ORCID != "0000-0001-5384-6227" {
		t.Errorf("Creators = %+v", p.Creators)
	}

	pArxiv, err := idScraper.Scrape(context.Background(), Draft{ArXivID: "1706.03762"})
	if err != nil {
		t.Fatalf("OpenAlex arXiv Scrape: %v", err)
	}
	// DisplayName was lowercase; should pick RawSourceName.
	if pArxiv.Venue != "Advances in Neural Information Processing Systems 30" {
		t.Errorf("Venue = %q", pArxiv.Venue)
	}
	if pArxiv.ArXivID != "1706.03762" {
		t.Errorf("ArXivID = %q", pArxiv.ArXivID)
	}

	_, err = titleScraper.Scrape(context.Background(), Draft{Title: "Nonexistent Paper"})
	if !errors.Is(err, ErrNotFound) || ErrorClass(err) != model.ErrPermanent {
		t.Errorf("expected ErrNotFound/permanent, got %v", err)
	}
}

func TestSemanticScholarScraperAndDisableToggle(t *testing.T) {
	var sawAPIKey atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			sawAPIKey.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/paper/ARXIV:1706.03762":
			_, _ = fmt.Fprint(w, `{
				"paperId": "abc123",
				"url": "https://www.semanticscholar.org/paper/abc123",
				"title": "Attention Is All You Need",
				"abstract": "The dominant sequence transduction models...",
				"venue": "NeurIPS",
				"year": 2017,
				"publicationDate": "2017-06-12",
				"citationCount": 90000,
				"publicationTypes": ["Conference"],
				"publicationVenue": {"name": "Neural Information Processing Systems", "type": "conference"},
				"authors": [{"name": "Ashish Vaswani"}],
				"externalIds": {"ArXiv": "1706.03762", "DBLP": "conf/nips/VaswaniSPUJGKP17"},
				"openAccessPdf": {"url": "https://arxiv.org/pdf/1706.03762.pdf"}
			}`)
		case "/paper/search":
			_, _ = fmt.Fprint(w, `{"total": 1, "data": [{
				"paperId": "def456",
				"title": "Deep Residual Learning for Image Recognition",
				"venue": "CVPR",
				"year": 2016,
				"publicationTypes": ["Conference"],
				"externalIds": {"DOI": "10.1109/CVPR.2016.90"}
			}]}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	idScraper, titleScraper := NewSemanticScholarScrapers(SourceConfig{
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: time.Millisecond,
		Privacy:     mgr,
	})

	p, err := idScraper.Scrape(context.Background(), Draft{ArXivID: "1706.03762"})
	if err != nil {
		t.Fatalf("S2 arXiv Scrape: %v", err)
	}
	if p.Title != "Attention Is All You Need" || p.Type != "conference" || p.Venue != "NeurIPS" {
		t.Errorf("unexpected S2 patch: %+v", p)
	}
	if sawAPIKey.Load() {
		t.Errorf("x-api-key header sent when unconfigured")
	}

	p2, err := titleScraper.Scrape(context.Background(), Draft{Title: "Deep Residual Learning for Image Recognition"})
	if err != nil {
		t.Fatalf("S2 title Scrape: %v", err)
	}
	if p2.DOI != "10.1109/cvpr.2016.90" {
		t.Errorf("DOI = %q", p2.DOI)
	}

	// Disabled source does not apply and returns ErrSourceDisabled.
	disabledID, _ := NewSemanticScholarScrapers(SourceConfig{Enabled: false, BaseURL: srv.URL, Privacy: mgr})
	if disabledID.Applies(Draft{ArXivID: "1706.03762"}) {
		t.Errorf("disabled scraper Applies() = true, want false")
	}
	if _, err := disabledID.Scrape(context.Background(), Draft{ArXivID: "1706.03762"}); !errors.Is(err, ErrSourceDisabled) {
		t.Errorf("expected ErrSourceDisabled, got %v", err)
	}
}

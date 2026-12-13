package discover

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestSliceLibraryMatcher_TwoTierAndDOIConflict(t *testing.T) {
	y2017 := 2017
	matcher := NewSliceLibraryMatcher([]model.Paper{
		{
			ID:      "lib-doi-a",
			Title:   "Attention Is All You Need",
			Year:    &y2017,
			DOI:     "10.1000/paper-a",
			ArXivID: "",
		},
		{
			ID:    "lib-no-doi",
			Title: "Neural Machine Translation Benchmark",
			Year:  &y2017,
		},
	})

	// 1. Same title + year, but conflicting DOI must NOT match as in-library.
	if m, ok, err := matcher.MatchPaper(context.Background(), LibraryMatchQuery{
		Title: "Attention Is All You Need",
		Year:  &y2017,
		DOI:   "10.1000/paper-b",
	}); err != nil {
		t.Fatalf("MatchPaper conflict: %v", err)
	} else if ok {
		t.Fatalf("expected DOI conflict not to match, got ok=true (%+v)", m)
	}

	// 2. Service.Search with conflicting DOI must keep InLibrary=false and LibraryPaperID="".
	svc := NewService(DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))),
		WithProviders(staticProvider{
			name: "crossref",
			results: []Result{
				{
					Title:   "Attention Is All You Need",
					Year:    &y2017,
					DOI:     "10.1000/paper-b",
					Sources: []string{"crossref"},
				},
				{
					Title:   "Neural Machine Translation Benchmark",
					Year:    &y2017,
					DOI:     "10.1000/nmt-2017",
					Sources: []string{"crossref"},
				},
				{
					Title:   "Attention Is All You Need",
					Year:    &y2017,
					DOI:     "10.1000/paper-a",
					Sources: []string{"crossref"},
				},
			},
		}),
		WithLibraryMatcher(matcher),
	)

	resp, err := svc.Search(context.Background(), Query{Keywords: "Attention", Limit: 10})
	if err != nil {
		t.Fatalf("Service.Search: %v", err)
	}
	byKey := make(map[string]Result, len(resp.Results))
	for _, r := range resp.Results {
		byKey[r.DOI] = r
	}

	if r := byKey["10.1000/paper-b"]; r.InLibrary || r.LibraryPaperID != "" {
		t.Errorf("conflicting DOI must not match library, got InLibrary=%v LibraryPaperID=%q Reason=%q",
			r.InLibrary, r.LibraryPaperID, r.MatchReason)
	}
	// Title+year match where at least one side lacks DOI -> suspected (InLibrary=false, LibraryPaperID set).
	if r := byKey["10.1000/nmt-2017"]; r.InLibrary || r.LibraryPaperID != "lib-no-doi" {
		t.Errorf("title+year with missing DOI must be suspected (InLibrary=false, LibraryPaperID=lib-no-doi), got InLibrary=%v LibraryPaperID=%q Extra=%v",
			r.InLibrary, r.LibraryPaperID, r.Extra)
	}
	// Exact DOI match -> confirmed (InLibrary=true).
	if r := byKey["10.1000/paper-a"]; !r.InLibrary || r.LibraryPaperID != "lib-doi-a" {
		t.Errorf("exact DOI match must be confirmed InLibrary=true, got %+v", r)
	}
}

func TestDiscoverOAEvidenceAndToPaperFieldNames(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	// Crossref returns a normal application/pdf link (no OA guarantee) -> must NOT become OpenAccessPDFURL.
	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "ok",
			"message": {
				"items": [{
					"DOI": "10.1016/j.paywalled.2024.01.001",
					"type": "journal-article",
					"title": ["Paywalled Subscription Paper"],
					"issued": {"date-parts": [[2024]]},
					"link": [{"URL": "https://publisher.example.com/article.pdf", "content-type": "application/pdf"}]
				}]
			}
		}`))
	}))
	defer crSrv.Close()

	cr := NewCrossrefProvider(SourceConfig{Enabled: true, BaseURL: crSrv.URL, DisableRateLimit: true, Privacy: mgr})
	crRes, err := cr.Search(context.Background(), Query{Keywords: "Paywalled Subscription Paper", Limit: 5})
	if err != nil {
		t.Fatalf("Crossref Search: %v", err)
	}
	if len(crRes) != 1 {
		t.Fatalf("expected 1 Crossref result, got %d", len(crRes))
	}
	if crRes[0].OpenAccessPDFURL != "" || crRes[0].CanDownloadPDF {
		t.Fatalf("Crossref non-OA PDF link treated as OA: OpenAccessPDFURL=%q CanDownloadPDF=%v",
			crRes[0].OpenAccessPDFURL, crRes[0].CanDownloadPDF)
	}

	// OpenAlex returns primary_location with is_oa=false and a pdf_url, and no best_oa_location -> must NOT fall back.
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": [
				{
					"id": "https://openalex.org/W111",
					"doi": "https://doi.org/10.1000/closed-primary",
					"title": "Closed Primary Location Paper",
					"publication_year": 2024,
					"primary_location": {
						"is_oa": false,
						"landing_page_url": "https://publisher.example.com/abs",
						"pdf_url": "https://publisher.example.com/closed.pdf"
					},
					"best_oa_location": null,
					"open_access": {"is_oa": false}
				},
				{
					"id": "https://openalex.org/W222",
					"doi": "https://doi.org/10.1000/verified-oa",
					"title": "Verified Best OA Paper",
					"publication_year": 2024,
					"primary_location": {
						"is_oa": false,
						"landing_page_url": "https://publisher.example.com/abs2"
					},
					"best_oa_location": {
						"is_oa": true,
						"pdf_url": "https://repo.example.org/open.pdf"
					},
					"open_access": {"is_oa": true}
				}
			]
		}`))
	}))
	defer oaSrv.Close()

	oa := NewOpenAlexProvider(SourceConfig{Enabled: true, BaseURL: oaSrv.URL, DisableRateLimit: true, Privacy: mgr})
	oaRes, err := oa.Search(context.Background(), Query{Keywords: "Location Paper", Limit: 5})
	if err != nil {
		t.Fatalf("OpenAlex Search: %v", err)
	}
	if len(oaRes) != 2 {
		t.Fatalf("expected 2 OpenAlex results, got %d", len(oaRes))
	}
	if oaRes[0].OpenAccessPDFURL != "" || oaRes[0].CanDownloadPDF {
		t.Fatalf("OpenAlex fell back to unverified primary_location: OpenAccessPDFURL=%q CanDownloadPDF=%v",
			oaRes[0].OpenAccessPDFURL, oaRes[0].CanDownloadPDF)
	}
	if oaRes[1].OpenAccessPDFURL != "https://repo.example.org/open.pdf" || !oaRes[1].CanDownloadPDF {
		t.Fatalf("OpenAlex verified best_oa_location missing: %+v", oaRes[1])
	}

	// ToPaper must write open_access_pdf_url (matching fetch_pdf), not oa_pdf_url, along with oa_evidence.
	paper := ToPaper(oaRes[1])
	if paper.Extra["open_access_pdf_url"] != "https://repo.example.org/open.pdf" {
		t.Fatalf("expected Extra[open_access_pdf_url] = https://repo.example.org/open.pdf, got %+v", paper.Extra)
	}
	if _, hasOld := paper.Extra["oa_pdf_url"]; hasOld {
		t.Fatalf("legacy Extra[oa_pdf_url] should not be written, got %+v", paper.Extra)
	}
	if paper.Extra["oa_evidence"] == nil {
		t.Fatalf("expected Extra[oa_evidence] provenance, got %+v", paper.Extra)
	}
}

type staticProvider struct {
	name    string
	results []Result
}

func (p staticProvider) Name() string                                        { return p.name }
func (p staticProvider) Search(_ context.Context, _ Query) ([]Result, error) { return p.results, nil }

package scrape

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestScrapeOAValidationAndFieldUnification(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	// 1. Crossref normal PDF link must NOT be treated as OA.
	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "ok",
			"message": {
				"DOI": "10.1016/j.paywalled.2024.01.001",
				"type": "journal-article",
				"title": ["Paywalled Subscription Paper"],
				"issued": {"date-parts": [[2024]]},
				"link": [{"URL": "https://publisher.example.com/article.pdf", "content-type": "application/pdf"}]
			}
		}`))
	}))
	defer crSrv.Close()

	crID, _ := NewCrossrefScrapers(SourceConfig{
		Enabled:     true,
		BaseURL:     crSrv.URL,
		MinInterval: time.Millisecond,
		Privacy:     mgr,
	})
	crPatch, err := crID.Scrape(context.Background(), Draft{DOI: "10.1016/j.paywalled.2024.01.001"})
	if err != nil {
		t.Fatalf("Crossref Scrape: %v", err)
	}
	if crPatch.OpenAccessPDFURL != "" {
		t.Fatalf("Crossref non-OA PDF link treated as OA: %q", crPatch.OpenAccessPDFURL)
	}
	if _, hasOld := crPatch.Extra["oa_pdf_url"]; hasOld {
		t.Fatalf("Crossref Extra should not contain oa_pdf_url: %+v", crPatch.Extra)
	}

	// 2. OpenAlex must NOT fall back to unverified primary_location; verified best_oa_location uses open_access_pdf_url + oa_evidence.
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/works/https://doi.org/10.1000/closed-primary":
			_, _ = w.Write([]byte(`{
				"id": "https://openalex.org/W111",
				"doi": "https://doi.org/10.1000/closed-primary",
				"title": "Closed Primary Location Paper",
				"publication_year": 2024,
				"primary_location": {
					"is_oa": false,
					"pdf_url": "https://publisher.example.com/closed.pdf"
				},
				"best_oa_location": null,
				"open_access": {"is_oa": false}
			}`))
		case "/works/https://doi.org/10.1000/verified-oa":
			_, _ = w.Write([]byte(`{
				"id": "https://openalex.org/W222",
				"doi": "https://doi.org/10.1000/verified-oa",
				"title": "Verified Best OA Paper",
				"publication_year": 2024,
				"primary_location": {"is_oa": false},
				"best_oa_location": {
					"is_oa": true,
					"pdf_url": "https://repo.example.org/open.pdf"
				},
				"open_access": {"is_oa": true}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer oaSrv.Close()

	oaID, _ := NewOpenAlexScrapers(SourceConfig{
		Enabled:     true,
		BaseURL:     oaSrv.URL,
		MinInterval: time.Millisecond,
		Privacy:     mgr,
	})
	closedPatch, err := oaID.Scrape(context.Background(), Draft{DOI: "10.1000/closed-primary"})
	if err != nil {
		t.Fatalf("OpenAlex closed Scrape: %v", err)
	}
	if closedPatch.OpenAccessPDFURL != "" {
		t.Fatalf("OpenAlex fell back to unverified primary_location: %q", closedPatch.OpenAccessPDFURL)
	}

	verifiedPatch, err := oaID.Scrape(context.Background(), Draft{DOI: "10.1000/verified-oa"})
	if err != nil {
		t.Fatalf("OpenAlex verified Scrape: %v", err)
	}
	if verifiedPatch.OpenAccessPDFURL != "https://repo.example.org/open.pdf" {
		t.Fatalf("OpenAlex verified OA URL = %q", verifiedPatch.OpenAccessPDFURL)
	}
	if verifiedPatch.Extra["open_access_pdf_url"] != "https://repo.example.org/open.pdf" {
		t.Fatalf("expected Extra[open_access_pdf_url], got %+v", verifiedPatch.Extra)
	}
	if verifiedPatch.Extra["oa_evidence"] == nil {
		t.Fatalf("expected Extra[oa_evidence], got %+v", verifiedPatch.Extra)
	}
}

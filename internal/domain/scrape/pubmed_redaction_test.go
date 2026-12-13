package scrape

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestPubMedScrape_RedactsAPIKeyOnPrivacyDeniedError(t *testing.T) {
	t.Parallel()
	const secretKey = "pm-scrape-secret-45678"

	// 1. Direct redaction helper on *url.Error wrapping privacy.ErrDenied.
	uErr := &url.Error{
		Op:  "Get",
		URL: "https://eutils.ncbi.nlm.nih.gov/entrez/eutils/esearch.fcgi?api_key=" + secretKey + "&db=pubmed",
		Err: &privacy.DeniedError{Reason: privacy.ErrOffline, Detail: "offline mode"},
	}
	red := redactPubMedScrapeError(uErr, secretKey)
	if !errors.Is(red, privacy.ErrDenied) {
		t.Fatalf("redactPubMedScrapeError lost privacy.ErrDenied: %v", red)
	}
	if strings.Contains(red.Error(), secretKey) {
		t.Fatalf("redactPubMedScrapeError leaked api_key: %v", red)
	}

	wrapped := wrapPubMedDecodeError(uErr, secretKey, "decode")
	if !errors.Is(wrapped, privacy.ErrDenied) {
		t.Fatalf("wrapPubMedDecodeError lost privacy.ErrDenied: %v", wrapped)
	}
	if strings.Contains(wrapped.Error(), secretKey) {
		t.Fatalf("wrapPubMedDecodeError leaked api_key: %v", wrapped)
	}

	// 2. End-to-end scraper in offline mode.
	idScraper, _ := NewPubMedScrapers(SourceConfig{
		Enabled: true,
		Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
	}, WithPubMedAPIKey(secretKey))
	_, err := idScraper.Scrape(context.Background(), Draft{PMID: "35830378"})
	if !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("Scrape err = %v, want privacy.ErrDenied", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("PubMed Scrape leaked api_key: %v", err)
	}
}

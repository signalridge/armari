package wire

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/subscription"
)

func TestFeedEntryToPaper_DoesNotTagNonArXivPDFAsArXivOAEvidence(t *testing.T) {
	t.Parallel()

	// 1. Arbitrary HTTPS PDF URL from an RSS feed with an arXiv ID must NOT be
	// stamped as arXiv OA evidence; it must fall back to the canonical arxiv.org URL.
	paper := feedEntryToPaper(subscription.FeedEntry{
		Title:   "Feed Paper",
		ArXivID: "2401.12345",
		PDFURL:  "https://untrusted.example/malicious.pdf",
	}, "", "2401.12345")
	gotURL, _ := paper.Extra[model.ExtraKeyOpenAccessPDFURL].(string)
	wantURL := "https://arxiv.org/pdf/2401.12345"
	if gotURL != wantURL {
		t.Fatalf("open_access_pdf_url = %q, want %q", gotURL, wantURL)
	}
	ev, ok := model.ParseOpenAccessEvidence(paper.Extra)
	if !ok || ev.URL != wantURL || ev.Criterion != model.OAEvidenceArXiv {
		t.Fatalf("open_access_evidence = (%+v, %v), want URL=%q Criterion=%q", ev, ok, wantURL, model.OAEvidenceArXiv)
	}

	// 2. Genuine arxiv.org HTTPS PDF URL is preserved as arXiv OA evidence.
	paperOK := feedEntryToPaper(subscription.FeedEntry{
		Title:   "Genuine arXiv Feed Paper",
		ArXivID: "2401.12345",
		PDFURL:  "https://arxiv.org/pdf/2401.12345v2.pdf",
	}, "", "2401.12345")
	gotOK, _ := paperOK.Extra[model.ExtraKeyOpenAccessPDFURL].(string)
	if gotOK != "https://arxiv.org/pdf/2401.12345v2.pdf" {
		t.Fatalf("genuine arxiv PDF URL = %q, want preserved", gotOK)
	}
}

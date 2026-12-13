package discover

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestResultToPaper_DoesNotTagNonArXivPDFAsArXivOAEvidence(t *testing.T) {
	t.Parallel()

	paper := ToPaper(Result{
		Title:            "Discover Result",
		ArXivID:          "2401.12345",
		OpenAccessPDFURL: "https://untrusted.example/not-arxiv.pdf",
	})
	wantURL := "https://arxiv.org/pdf/2401.12345"
	gotURL, _ := paper.Extra[model.ExtraKeyOpenAccessPDFURL].(string)
	if gotURL != wantURL {
		t.Fatalf("open_access_pdf_url = %q, want %q", gotURL, wantURL)
	}
	ev, ok := model.ParseOpenAccessEvidence(paper.Extra)
	if !ok || ev.URL != wantURL || ev.Criterion != model.OAEvidenceArXiv {
		t.Fatalf("open_access_evidence = (%+v, %v), want URL=%q Criterion=%q", ev, ok, wantURL, model.OAEvidenceArXiv)
	}
}

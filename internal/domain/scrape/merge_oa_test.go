package scrape

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestMergePatches_DoesNotTagNonArXivPDFAsArXivOAEvidence(t *testing.T) {
	t.Parallel()

	merged := MergePatches(nil, []Patch{
		{
			Source:           SourceOpenAlex,
			Title:            "Merged Paper",
			ArXivID:          "2401.12345",
			OpenAccessPDFURL: "https://untrusted.example/not-arxiv.pdf",
		},
	}, MergeConfig{})
	wantURL := "https://arxiv.org/pdf/2401.12345"
	if merged.OpenAccessPDFURL != wantURL {
		t.Fatalf("OpenAccessPDFURL = %q, want %q", merged.OpenAccessPDFURL, wantURL)
	}
	if merged.OpenAccessEvidence == nil || merged.OpenAccessEvidence.URL != wantURL || merged.OpenAccessEvidence.Criterion != model.OAEvidenceArXiv {
		t.Fatalf("OpenAccessEvidence = %+v, want URL=%q Criterion=%q", merged.OpenAccessEvidence, wantURL, model.OAEvidenceArXiv)
	}
}

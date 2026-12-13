package importer

import (
	"errors"
	"testing"
)

func TestParseIdentifier(t *testing.T) {
	p, err := ParseIdentifier("https://doi.org/10.48550/arXiv.2301.00001v2")
	if err != nil {
		t.Fatalf("ParseIdentifier arXiv DOI: %v", err)
	}
	if p.DOI != "10.48550/arxiv.2301.00001v2" || p.ArXivID != "2301.00001" || p.ArXivVersion != "v2" {
		t.Fatalf("unexpected parsed arXiv DOI: %+v", p)
	}
	if got := p.DedupeKeyPart(); got != "doi:10.48550/arxiv.2301.00001v2|arxiv:2301.00001" {
		t.Fatalf("DedupeKeyPart = %q", got)
	}

	p2, err := ParseIdentifier("https://arxiv.org/abs/1706.03762v7")
	if err != nil {
		t.Fatalf("ParseIdentifier arXiv URL: %v", err)
	}
	if p2.ArXivID != "1706.03762" || p2.ArXivVersion != "v7" {
		t.Fatalf("unexpected parsed arXiv URL: %+v", p2)
	}

	if _, err := ParseIdentifier("https://example.com/not-a-paper"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier for arbitrary URL, got %v", err)
	}
}

func TestParseBibliographyAndIsBibliographyPath(t *testing.T) {
	if !IsBibliographyPath("refs.bib") || !IsBibliographyPath("refs.csl.json") || !IsBibliographyPath("refs.ris") || !IsBibliographyPath("refs.enw") {
		t.Fatal("expected bibliography extensions to be recognized")
	}
	if IsBibliographyPath("paper.pdf") {
		t.Fatal("paper.pdf must not be classified as bibliography")
	}

	bib := `@article{vaswani2017attention,
  title = {Attention Is All You Need},
  author = {Vaswani, Ashish and Shazeer, Noam},
  year = {2017},
  doi = {10.48550/arXiv.1706.03762}
}`
	batch, err := ParseBibliography(BibFormatAuto, "refs.bib", bib, ImportOptions{Private: true, CollectionID: "col-1"})
	if err != nil {
		t.Fatalf("ParseBibliography: %v", err)
	}
	if batch.Format != BibFormatBibTeX || len(batch.Entries) != 1 || !batch.Entries[0].Complete {
		t.Fatalf("unexpected batch: %+v", batch)
	}
	p := batch.Entries[0].Paper
	if !p.Private || len(p.Collections) != 1 || p.Collections[0] != "col-1" || p.ArXivID != "1706.03762" {
		t.Fatalf("unexpected parsed paper: %+v", p)
	}

	// Non-CSL JSON must be rejected.
	if _, err := ParseBibliography(BibFormatCSLJSON, "pkg.json", `{"name":"foo","version":"1.0"}`, ImportOptions{}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected ErrUnsupportedFormat for non-CSL JSON, got %v", err)
	}
}

func TestClassifyPastedText(t *testing.T) {
	fmtHit, _, _, err := ClassifyPastedText(`@inproceedings{k, title={T}, author={A}, year={2024}}`)
	if err != nil || fmtHit != BibFormatBibTeX {
		t.Fatalf("expected BibTeX, got fmt=%q err=%v", fmtHit, err)
	}

	fmtHit, _, _, err = ClassifyPastedText("TY  - JOUR\nTI  - Test\nER  -")
	if err != nil || fmtHit != BibFormatRIS {
		t.Fatalf("expected RIS, got fmt=%q err=%v", fmtHit, err)
	}

	fmtHit, _, _, err = ClassifyPastedText(`[{"id":"1","type":"article-journal","title":"CSL Paper"}]`)
	if err != nil || fmtHit != BibFormatCSLJSON {
		t.Fatalf("expected CSL-JSON, got fmt=%q err=%v", fmtHit, err)
	}

	_, _, idents, err := ClassifyPastedText("See 10.1145/1234567.1234568 and https://arxiv.org/abs/2401.00001v1.")
	if err != nil || len(idents) != 2 {
		t.Fatalf("expected 2 extracted identifiers, got %+v err=%v", idents, err)
	}

	if _, _, _, err := ClassifyPastedText("just some plain notes"); !errors.Is(err, ErrNoRecognizedInput) {
		t.Fatalf("expected ErrNoRecognizedInput, got %v", err)
	}
}

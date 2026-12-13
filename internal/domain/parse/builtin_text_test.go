package parse

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/pdftext"
)

type fakePagesExtractor struct{ pages []pdftext.Page }

func (f fakePagesExtractor) ExtractPages(context.Context, string, int) ([]pdftext.Page, error) {
	return f.pages, nil
}
func (f fakePagesExtractor) PageCount(context.Context, string) (int, error) {
	return len(f.pages), nil
}

// shapedPages builds a PDFium-shaped 6 page paper: a running header and a page
// number footer on every page, U+FFFE at line-end hyphens, and a trailing
// reference list followed by an appendix.
func shapedPages() []pdftext.Page {
	body := []string{
		"Attention mechanisms have become an integral part of sequence modeling and transduc\ufffetion models in various tasks, allowing modeling of dependencies.",
		"The position\ufffewise feed-forward network is small and feed\ufffeforward layers are cheap. The network is applied to each position. Self-attention relates positions of one sequence and the transduction cost is low.",
		"We combine Lucene\ufffeBM25 with dense retrieval; the soft\u00adware stack is small and the software is open.",
		"Results show that mo\ufffements of the optimiser are stable. The moments of the gradient are tracked.",
		"References\n[1] A. Author. A paper about attention. 2017.\n[2] B. Author. Another paper. 2018.",
		"Appendix A Extra details\nMore body text about the model.",
	}
	var pages []pdftext.Page
	for i, b := range body {
		pages = append(pages, pdftext.Page{
			Number: i + 1,
			Text:   fmt.Sprintf("Journal of Tests Vol. 3\n%s\n%d", b, i+1),
		})
	}
	return pages
}

func parseShaped(t *testing.T) *docjson.Document {
	t.Helper()
	pdf := filepath.Join(t.TempDir(), "x.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := NewBuiltin(fakePagesExtractor{pages: shapedPages()}).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Doc.Validate(); err != nil {
		t.Fatal(err)
	}
	return res.Doc
}

func TestBuiltinRepairsLineEndHyphensByEvidence(t *testing.T) {
	doc := parseShaped(t)
	var all strings.Builder
	for _, b := range doc.Blocks {
		all.WriteString(b.Text + "\n")
	}
	text := all.String()
	if strings.ContainsAny(text, "\ufffe\u00ad") {
		t.Fatalf("break markers survived: %q", text)
	}
	for _, want := range []string{
		"transduction models", // joined word occurs elsewhere
		"positionwise",        // no evidence, lowercase right half: joined (pdf.js rule)
		"feed-forward layers", // compound attested elsewhere: hyphen kept
		"Lucene-BM25",         // capitalised right half: compound
		"software stack",      // soft hyphen without a hyphen form: joined
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	// "mo\ufffements" joins to "moments" because "moments" is attested.
	if !strings.Contains(text, "moments of the optimiser") {
		t.Errorf("mo-ments not rejoined: %q", text)
	}
}

func TestBuiltinStripsRunningEdgesAndMarksReferences(t *testing.T) {
	doc := parseShaped(t)
	for _, b := range doc.Blocks {
		if strings.Contains(b.Text, "Journal of Tests") {
			t.Errorf("running header kept in %s: %q", b.ID, b.Text)
		}
		if b.Type == docjson.BlockParagraph && strings.HasPrefix(strings.TrimSpace(b.Text), "1 ") {
			t.Errorf("page number kept: %q", b.Text)
		}
	}
	var refs, appendix int
	for _, b := range doc.Blocks {
		if b.Type == docjson.BlockReference {
			refs++
			if !strings.Contains(b.Text, "References") && !strings.Contains(b.Text, "Author") {
				t.Errorf("unexpected reference block %q", b.Text)
			}
		}
		if b.Type == docjson.BlockParagraph && strings.Contains(b.Text, "More body text") {
			appendix++
		}
	}
	if refs == 0 {
		t.Error("reference list not marked")
	}
	if appendix != 1 {
		t.Errorf("appendix body must stay a paragraph, got %d", appendix)
	}

	items, err := chunk.SplitDocument(doc, chunk.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if strings.Contains(it.Text, "A paper about attention") {
			t.Errorf("reference list indexed as passage: %q", it.Text)
		}
		if strings.Contains(it.Text, "Journal of Tests") {
			t.Errorf("running header indexed: %q", it.Text)
		}
	}
}

func TestStripRunningEdgesKeepsRareEdgeLines(t *testing.T) {
	pages := [][]string{
		{"Unique title", "body one", "1"},
		{"body two", "2"},
		{"body three", "3"},
		{"body four", "Unique title"},
	}
	out := stripRunningEdges(pages)
	if out[0][0] != "Unique title" || out[3][1] != "Unique title" {
		t.Errorf("lines repeated on < 30%% of pages (2 of 4 < 3) must stay: %v", out)
	}
	for _, p := range out {
		for _, l := range p {
			if l == "1" || l == "2" || l == "3" {
				t.Errorf("page number kept: %v", out)
			}
		}
	}
}

func TestBuiltinVersionBumped(t *testing.T) {
	if BuiltinVersion == "1.0.0" {
		t.Fatal("builtin text changes must bump BuiltinVersion so config_hash changes")
	}
	a := NewBuiltin(fakePagesExtractor{}).ConfigHash()
	if a == shortSHA256(fmt.Sprintf("%s:%s:min_chars=%d", BuiltinName, "1.0.0", DefaultMinTextChars)) {
		t.Fatal("config hash unchanged")
	}
}

func refPages(heading string) [][]string {
	refs := []string{"References", "[1] A. Author. A paper about attention. 2017.", "[2] B. Author. Another paper. 2018."}
	return [][]string{
		{"body one"}, {"body two"}, {"body three"}, {"body four"},
		append(refs, heading, "More appendix text without any entries.", "Still appendix prose here."),
	}
}

func TestReferenceRegionEndsAtAppendixHeadings(t *testing.T) {
	for _, heading := range []string{
		"Appendix A Extra details",
		"A Extended derivations",
		"A. Appendix",
		"10 APPENDIX",
		"B.1 Datasets",
		"Supplementary Material",
	} {
		pages := refPages(heading)
		marks := referenceMarks(pages)
		last := marks[4]
		if !last[0] || !last[1] || !last[2] {
			t.Errorf("%q: reference entries not marked: %v", heading, last)
		}
		if last[3] || last[4] || last[5] {
			t.Errorf("%q: appendix swallowed as references: %v", heading, last)
		}
	}
}

func TestReferenceRegionKeepsEntriesWithInitials(t *testing.T) {
	pages := refPages("A Extended derivations")
	pages[4] = []string{"References", "[1] A. Author. Paper. 2017.", "A. Vaswani, N. Shazeer, N. Parmar. 2017.", "A Graves. Sequence transduction with RNNs. 2012."}
	marks := referenceMarks(pages)
	for i, m := range marks[4] {
		if !m {
			t.Errorf("entry line %d wrongly ended the list: %q", i, pages[4][i])
		}
	}
}

func TestReferenceRegionStopsOnPageWithoutEntries(t *testing.T) {
	pages := refPages("[x]")
	pages = append(pages, []string{"Unlabelled appendix prose about hyper parameters.", "More prose lines follow here without entries."})
	marks := referenceMarks(pages)
	for i, m := range marks[5] {
		if m {
			t.Errorf("prose page line %d marked as reference", i)
		}
	}
}

func TestReferenceHeadingMustBeWholeLine(t *testing.T) {
	for _, l := range []string{"a reference.", "Reference:", "references.", "was used as a reference", "Reference Standards"} {
		if refHeadingRe.MatchString(l) {
			t.Errorf("%q must not match the reference heading", l)
		}
	}
	for _, l := range []string{"References", "REFERENCES", "7 References", "VII. REFERENCES", "Reference", "Bibliography", "参考文献"} {
		if !refHeadingRe.MatchString(l) {
			t.Errorf("%q must match the reference heading", l)
		}
	}
	// A table label without entries after it never starts the region.
	pages := [][]string{{"x"}, {"y"}, {"z"}, {"w"}, {"Reference", "Source sentence goes here", "Output sentence goes here"}}
	for _, m := range referenceMarks(pages)[4] {
		if m {
			t.Error("table label started the reference region")
		}
	}
}

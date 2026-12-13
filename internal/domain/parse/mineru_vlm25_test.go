package parse

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
)

func blocksByType(doc *docjson.Document, typ string) []docjson.Block {
	var out []docjson.Block
	for _, b := range doc.Blocks {
		if b.Type == typ {
			out = append(out, b)
		}
	}
	return out
}

// MinerU 2.5 (VLM) added code/algorithm blocks that nest code_caption,
// code_body and code_footnote under the parent block, like tables do. The
// converter used to drop them because the parent has no lines of its own.
func TestParseMinerUJSONVLM25MiddleKeepsCodeAndAlgorithmBlocks(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "mineru", "vlm-2.5-middle.json"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParseMinerUJSON(raw, "deadbeef", "", "cfg", nil)
	if err != nil {
		t.Fatalf("ParseMinerUJSON: %v", err)
	}
	doc := out.Result.Doc
	if err := doc.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if doc.ParserVersion != "2.5.4" {
		t.Fatalf("ParserVersion = %q, want 2.5.4", doc.ParserVersion)
	}

	var texts []string
	for _, b := range doc.Blocks {
		texts = append(texts, b.Text)
	}
	joined := strings.Join(texts, "\n---\n")
	for _, want := range []string{
		"while queue not empty do\n    merge(a, b)\nend while",
		"Algorithm 1: Greedy merge.",
		"print(sum(range(10)))",
		"Listing runs unmodified.",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("block texts miss %q; got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "Running header text") {
		t.Errorf("discarded header leaked into blocks:\n%s", joined)
	}
	if got := blocksByType(doc, docjson.BlockCaption); len(got) != 1 || !strings.Contains(got[0].Text, "Algorithm 1") {
		t.Errorf("captions = %+v, want the algorithm caption", got)
	}
	if got := blocksByType(doc, docjson.BlockFootnote); len(got) != 1 {
		t.Errorf("footnotes = %+v, want one code footnote", got)
	}
	for _, b := range doc.Blocks {
		if strings.Contains(b.Text, "merge(a, b)") && !strings.Contains(b.Markdown, "```") {
			t.Errorf("code block lost its fenced markdown: %+v", b)
		}
		if strings.Contains(b.Text, "merge(a, b)") && len(b.Spans) == 0 {
			t.Errorf("code block has no coordinates: %+v", b)
		}
	}
}

func TestParseMinerUJSONVLM25ContentListKeepsCodeBlocks(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "mineru", "vlm-2.5-content-list.json"))
	if err != nil {
		t.Fatal(err)
	}
	boxes := []PageBox{PageBox{Index: 0, MediaBox: PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792}}.Normalize()}
	out, err := ParseMinerUJSON(raw, "deadbeef", "2.5.4", "cfg", boxes)
	if err != nil {
		t.Fatalf("ParseMinerUJSON: %v", err)
	}
	doc := out.Result.Doc
	if err := doc.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	var texts []string
	for _, b := range doc.Blocks {
		texts = append(texts, b.Text)
	}
	joined := strings.Join(texts, "\n---\n")
	for _, want := range []string{"merge(a, b)", "Algorithm 1: Greedy merge.", "print(sum(range(10)))"} {
		if !strings.Contains(joined, want) {
			t.Errorf("block texts miss %q; got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "Running header text") {
		t.Errorf("header leaked into blocks:\n%s", joined)
	}
}

func TestFencedCodeOutgrowsBackticksAndKeepsIndent(t *testing.T) {
	if got := fencedCode("a"); got != "```\na\n```" {
		t.Fatalf("plain fence = %q", got)
	}
	code := "    x := \"```go\"\n````"
	got := fencedCode(code)
	if !strings.HasPrefix(got, "`````\n    x") || !strings.HasSuffix(got, "\n`````") {
		t.Fatalf("fence = %q, want a five-backtick fence and the first-line indent kept", got)
	}
	blk := mineruMiddleBlk{Lines: []mineruLine{{Spans: []mineruSpan{{Content: "    indented"}}}, {Spans: []mineruSpan{{Content: "next"}}}}}
	if got := extractMiddleBlockLines(blk); got != "    indented\nnext" {
		t.Fatalf("lines = %q", got)
	}
}

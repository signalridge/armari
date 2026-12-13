package parse

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

// The fixtures are hand-written and redacted. Their shape comes from PaddleX's
// serving schema (paddlex/inference/serving/schemas/paddleocr_vl.py: the
// layoutParsingResults[] prunedResult / markdown / dataInfo envelope), from
// PaddleOCRVLResult._to_json (parsing_res_list entries: block_label,
// block_content, block_bbox, block_id, block_order, group_id) and
// from the AI Studio async-jobs docs (JSONL lines of {"result": {...}}). The
// page is 612x792 pt rendered at PaddleX's PDF_RENDER_SCALE 2.0, i.e. 1224x1584 px.

func loadPaddleFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "paddleocr", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func paddleLetterBoxes() []PageBox {
	return []PageBox{
		PageBox{Index: 0, MediaBox: PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792}}.Normalize(),
		PageBox{Index: 1, MediaBox: PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792}}.Normalize(),
	}
}

func parsePaddleFixture(t *testing.T, name string) *ParseOutput {
	t.Helper()
	out, err := ParsePaddleLayoutResults(loadPaddleFixture(t, name), "deadbeef", "paddleocr-vl", "cfg", paddleLetterBoxes())
	if err != nil {
		t.Fatalf("ParsePaddleLayoutResults(%s): %v", name, err)
	}
	if err := out.Result.Doc.Validate(); err != nil {
		t.Fatalf("doc invalid: %v", err)
	}
	return out
}

func TestParsePaddleLayoutResultsVLSelfHostedStructure(t *testing.T) {
	out := parsePaddleFixture(t, "vl-selfhosted.json")
	doc := out.Result.Doc
	if doc.Parser != "paddleocr" || doc.ParserVersion != "paddleocr-vl" || doc.ConfigHash != "cfg" {
		t.Fatalf("doc identity = %q %q %q", doc.Parser, doc.ParserVersion, doc.ConfigHash)
	}
	want := []blockSummary{
		{docjson.BlockTitle, 0, "Sparse Attention for Long Documents"},
		{docjson.BlockParagraph, 0, "Ada Example, Grace Sample Example Institute of Technology"},
		{docjson.BlockHeading, 1, "Abstract"},
		{docjson.BlockParagraph, 0, "We study sparse attention patterns that reduce the cost of reading long documents from $O(n^2)$ to $O(n \\log n)$ while keeping accuracy on summarisation benchmarks."},
		{docjson.BlockHeading, 1, "1 Introduction"},
		{docjson.BlockParagraph, 0, "Transformers compute attention over all pairs of tokens, which costs $O(n^2)$ time and limits the input length [1]. We propose a window pattern that is cheaper."},
		{docjson.BlockEquation, 0, `\operatorname{Attn}(Q,K,V)=\mathrm{softmax}\left(\frac{QK^{T}}{\sqrt{d_k}}\right)V`},
		{docjson.BlockFigure, 0, ""},
		{docjson.BlockCaption, 0, "Figure 1: Overview of the sparse attention pattern."},
		{docjson.BlockFootnote, 0, "1 Work done while at Example Labs."},
		{docjson.BlockHeading, 1, "2 Method"},
		{docjson.BlockHeading, 2, "2.1 Local windows"},
		{docjson.BlockParagraph, 0, "Each token attends to a window of $w$ neighbours."},
		{docjson.BlockCaption, 0, "Table 1: Translation quality."},
		{docjson.BlockTable, 0, ""}, // text checked separately
		{docjson.BlockFootnote, 0, "* single run"},
		{docjson.BlockParagraph, 0, "for i in range(n):\n    attend(i, window)"},
		{docjson.BlockHeading, 1, "References"},
		{docjson.BlockReference, 0, "A. Author and B. Writer. Attention at scale. In Proceedings of the Example Conference, 2017. doi:10.1000/example.2017.001"},
		{docjson.BlockReference, 0, "C. Person. A study of windows. Journal of Examples, 12(3):45-67, 2019."},
	}
	got := summarize(doc)
	// Compare the table row loosely: its text is the plain cell text.
	for i := range got {
		if got[i].Type == docjson.BlockTable && want[i].Type == docjson.BlockTable {
			if !strings.Contains(got[i].Text, "Sparse (ours)") {
				t.Fatalf("table text = %q", got[i].Text)
			}
			got[i].Text = ""
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("blocks mismatch.\n got: %#v\nwant: %#v", got, want)
	}
}

func TestParsePaddleLayoutResultsDropsPageFurnitureAndFormulaNumbers(t *testing.T) {
	out := parsePaddleFixture(t, "vl-selfhosted.json")
	for _, b := range out.Result.Doc.Blocks {
		for _, bad := range []string{"Preprint. Under review.", "arXiv:0000.00000", "(1)"} {
			if strings.Contains(b.Text, bad) {
				t.Fatalf("furniture %q leaked into block %s %q", bad, b.Type, b.Text)
			}
		}
		if b.Text == "1" && b.Type != docjson.BlockHeading {
			t.Fatalf("page number leaked: %#v", b)
		}
	}
}

func TestParsePaddleLayoutResultsSectionPathAndTable(t *testing.T) {
	doc := parsePaddleFixture(t, "vl-selfhosted.json").Result.Doc
	var para, table docjson.Block
	for _, b := range doc.Blocks {
		if b.Type == docjson.BlockParagraph && strings.HasPrefix(b.Text, "Each token") {
			para = b
		}
		if b.Type == docjson.BlockTable {
			table = b
		}
	}
	if !reflect.DeepEqual(para.SectionPath, []string{"2 Method", "2.1 Local windows"}) {
		t.Fatalf("section path = %v", para.SectionPath)
	}
	wantMD := "| Model | Params | BLEU |\n| --- | --- | --- |\n| Dense | 65M | 27.3 |\n| Sparse (ours) | 63M | 27.9 |"
	if strings.TrimSpace(table.Markdown) != wantMD {
		t.Fatalf("table markdown = %q\nwant %q", table.Markdown, wantMD)
	}
}

func TestParsePaddleLayoutResultsScalesPixelsToPDFPoints(t *testing.T) {
	doc := parsePaddleFixture(t, "vl-selfhosted.json").Result.Doc
	title := doc.Blocks[0]
	if len(title.Spans) != 1 || title.Spans[0].Page != 0 || title.Spans[0].Rect == nil {
		t.Fatalf("title spans = %#v", title.Spans)
	}
	// 1224x1584 px page image on a 612x792 pt page: every pixel is half a point.
	if got, want := *title.Spans[0].Rect, (model.Rect{131, 80, 481, 118}); got != want {
		t.Fatalf("title rect = %v, want %v", got, want)
	}
	last := doc.Blocks[len(doc.Blocks)-1]
	if last.Spans[0].Page != 1 {
		t.Fatalf("last block page = %d, want 1", last.Spans[0].Page)
	}
	if len(doc.Pages) != 2 || doc.Pages[0].Width != 612 || doc.Pages[1].Height != 792 {
		t.Fatalf("pages = %#v", doc.Pages)
	}
	if !out2Stats(t).Capabilities.HasCoords {
		t.Fatal("HasCoords = false")
	}
}

func out2Stats(t *testing.T) Stats {
	t.Helper()
	return parsePaddleFixture(t, "vl-selfhosted.json").Stats
}

func TestParsePaddleLayoutResultsReferenceEntries(t *testing.T) {
	out := parsePaddleFixture(t, "vl-selfhosted.json")
	if len(out.References) != 2 {
		t.Fatalf("references = %#v", out.References)
	}
	r := out.References[0]
	if r.Ordinal != 1 || r.DOI != "10.1000/example.2017.001" || r.Year == nil || *r.Year != 2017 {
		t.Fatalf("ref 1 = %#v", r)
	}
	if strings.HasPrefix(r.Raw, "[1]") || !strings.HasPrefix(r.Raw, "A. Author") {
		t.Fatalf("ref 1 raw keeps the marker: %q", r.Raw)
	}
	r2 := out.References[1]
	if r2.Ordinal != 2 || r2.DOI != "" || r2.Year == nil || *r2.Year != 2019 {
		t.Fatalf("ref 2 = %#v", r2)
	}
	if !out.RefsRawOnly {
		t.Fatal("PaddleOCR references are raw strings; RefsRawOnly must be set")
	}
}

func TestParsePaddleLayoutResultsCloudJSONLEqualsSelfHosted(t *testing.T) {
	a := parsePaddleFixture(t, "vl-selfhosted.json")
	b := parsePaddleFixture(t, "vl-cloud.jsonl")
	if !reflect.DeepEqual(a.Result.Doc.Blocks, b.Result.Doc.Blocks) {
		t.Fatalf("cloud and self-hosted payloads must give one DocJSON.\nself:  %#v\ncloud: %#v", summarize(a.Result.Doc), summarize(b.Result.Doc))
	}
	if !reflect.DeepEqual(a.References, b.References) {
		t.Fatalf("references differ: %#v vs %#v", a.References, b.References)
	}
}

func TestParsePaddleLayoutResultsPPStructureV3SameDocument(t *testing.T) {
	vl := parsePaddleFixture(t, "vl-selfhosted.json")
	v3 := parsePaddleFixture(t, "ppstructurev3-selfhosted.json")
	// Heading levels come from the numbering (PaddleX emits no title_level).
	if !reflect.DeepEqual(summarize(vl.Result.Doc), summarize(v3.Result.Doc)) {
		t.Fatalf("pp-structurev3 differs.\nvl: %#v\nv3: %#v", summarize(vl.Result.Doc), summarize(v3.Result.Doc))
	}
}

func TestParsePaddleLayoutResultsPageSizeFallbackAndMismatch(t *testing.T) {
	var env map[string]any
	if err := json.Unmarshal(loadPaddleFixture(t, "vl-selfhosted.json"), &env); err != nil {
		t.Fatal(err)
	}
	pages := env["result"].(map[string]any)["layoutParsingResults"].([]any)
	// width/height only in dataInfo.
	for _, p := range pages {
		pr := p.(map[string]any)["prunedResult"].(map[string]any)
		delete(pr, "width")
		delete(pr, "height")
	}
	raw, _ := json.Marshal(env)
	out, err := ParsePaddleLayoutResults(raw, "deadbeef", "v", "cfg", paddleLetterBoxes())
	if err != nil {
		t.Fatal(err)
	}
	if r := out.Result.Doc.Blocks[0].Spans[0].Rect; r == nil || r[2] != 481 {
		t.Fatalf("dataInfo fallback rect = %v", r)
	}
	// neither: spans keep the page but no rectangle.
	delete(env["result"].(map[string]any), "dataInfo")
	raw, _ = json.Marshal(env)
	out, err = ParsePaddleLayoutResults(raw, "deadbeef", "v", "cfg", paddleLetterBoxes())
	if err != nil {
		t.Fatal(err)
	}
	if sp := out.Result.Doc.Blocks[0].Spans; len(sp) != 1 || sp[0].Rect != nil || sp[0].Page != 0 {
		t.Fatalf("spans without page size = %#v", sp)
	}
	if out.Stats.Capabilities.HasCoords {
		t.Fatal("HasCoords must be false without a pixel size")
	}
	// A page image whose aspect ratio is not the PDF page's cannot be mapped.
	landscape := []PageBox{
		PageBox{Index: 0, MediaBox: PDFRect{X1: 0, Y1: 0, X2: 792, Y2: 612}}.Normalize(),
		PageBox{Index: 1, MediaBox: PDFRect{X1: 0, Y1: 0, X2: 792, Y2: 612}}.Normalize(),
	}
	out, err = ParsePaddleLayoutResults(loadPaddleFixture(t, "vl-selfhosted.json"), "deadbeef", "v", "cfg", landscape)
	if err != nil {
		t.Fatal(err)
	}
	if out.Stats.Capabilities.HasCoords {
		t.Fatal("a page image of another aspect ratio must not produce coordinates")
	}
}

func TestParsePaddleLayoutResultsMarkdownIgnoreLabelsAreHonoured(t *testing.T) {
	var env map[string]any
	if err := json.Unmarshal(loadPaddleFixture(t, "vl-selfhosted.json"), &env); err != nil {
		t.Fatal(err)
	}
	for _, p := range env["result"].(map[string]any)["layoutParsingResults"].([]any) {
		ms := p.(map[string]any)["prunedResult"].(map[string]any)["model_settings"].(map[string]any)
		ms["markdown_ignore_labels"] = []any{"figure_title", "vision_footnote"}
	}
	raw, _ := json.Marshal(env)
	out, err := ParsePaddleLayoutResults(raw, "deadbeef", "v", "cfg", paddleLetterBoxes())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range out.Result.Doc.Blocks {
		if b.Type == docjson.BlockCaption || strings.HasPrefix(b.Text, "* single run") {
			t.Fatalf("ignored label survived: %#v", b)
		}
	}
}

func TestParsePaddleLayoutResultsRejectsBadPayloads(t *testing.T) {
	for name, raw := range map[string]string{
		"empty":         ``,
		"not json":      `<html>`,
		"error code":    `{"logId":"x","errorCode":500,"errorMsg":"Internal server error"}`,
		"no result":     `{"logId":"x","errorCode":0,"errorMsg":"Success"}`,
		"no pages":      `{"errorCode":0,"result":{"layoutParsingResults":[]}}`,
		"wrong result":  `{"result":{"ocrResults":[{}]}}`,
		"no pruned":     `{"result":{"layoutParsingResults":[{"markdown":{"text":"x"}}]}}`,
		"bad jsonl row": "{\"result\":{\"layoutParsingResults\":[]}}\n{nope",
	} {
		if _, err := ParsePaddleLayoutResults([]byte(raw), "deadbeef", "v", "cfg", nil); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPaddleHeadingLevel(t *testing.T) {
	for in, want := range map[string]int{
		"1 Introduction":       1,
		"1. Introduction":      1,
		"2.1 Local windows":    2,
		"3.2.1 Deep":           3,
		"Introduction":         1,
		"References":           1,
		"A Proofs":             1,
		"A.1 Extra proofs":     2,
		"II. RELATED WORK":     1,
		"2.1.":                 2,
		"12 Appendix":          1,
		"4.10 Ten":             2,
		"1000 Words Are Worth": 1,
	} {
		if got := paddleHeadingLevel(in); got != want {
			t.Errorf("paddleHeadingLevel(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestSplitPaddleReferenceEntries(t *testing.T) {
	multi := "[1] A. One. First paper. 2015.\n[2] B. Two. Second paper with a\nwrapped line. 2016.\n[3] C. Three. Third. 2017."
	got := splitPaddleReferenceEntries(multi)
	want := []string{"A. One. First paper. 2015.", "B. Two. Second paper with a wrapped line. 2016.", "C. Three. Third. 2017."}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("split = %#v, want %#v", got, want)
	}
	// Author-year entries without markers stay one entry per block.
	one := "Smith, J. (2020). Something long-\nhyphenated. Journal."
	if got := splitPaddleReferenceEntries(one); len(got) != 1 || got[0] != "Smith, J. (2020). Something longhyphenated. Journal." {
		t.Fatalf("author-year = %#v", got)
	}
	if got := splitPaddleReferenceEntries("  \n "); len(got) != 0 {
		t.Fatalf("blank = %#v", got)
	}
}

func TestParsePaddleReferenceLabelHeadingIsSplitOff(t *testing.T) {
	raw := `{"result":{"layoutParsingResults":[{"markdown":{"text":""},"prunedResult":{"width":1224,"height":1584,"model_settings":{},"parsing_res_list":[
	  {"block_label":"reference","block_content":"References\n[1] A. One. First. 2015.\n[2] B. Two. Second. 2016.","block_bbox":[200,200,1000,500],"block_id":0,"block_order":null}
	]}}]}}`
	out, err := ParsePaddleLayoutResults([]byte(raw), "deadbeef", "v", "cfg", paddleLetterBoxes()[:1])
	if err != nil {
		t.Fatal(err)
	}
	got := summarize(out.Result.Doc)
	want := []blockSummary{
		{docjson.BlockHeading, 1, "References"},
		{docjson.BlockReference, 0, "A. One. First. 2015."},
		{docjson.BlockReference, 0, "B. Two. Second. 2016."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

func TestParsePaddleChartSealAndUnknownLabels(t *testing.T) {
	raw := `{"result":{"layoutParsingResults":[{"markdown":{"text":""},"prunedResult":{"width":1224,"height":1584,"model_settings":{},"parsing_res_list":[
	  {"block_label":"chart","block_content":"year|score\n2019|1.5\n2020|2.5","block_bbox":[200,200,1000,500],"block_id":0,"block_order":null},
	  {"block_label":"seal","block_content":"CONFIDENTIAL","block_bbox":[200,520,400,560],"block_id":1,"block_order":null},
	  {"block_label":"vertical_text","block_content":"arXiv sideways","block_bbox":[20,200,50,900],"block_id":2,"block_order":2},
	  {"block_label":"brand_new_label","block_content":"kept as text","block_bbox":[200,600,1000,640],"block_id":3,"block_order":3},
	  {"block_label":"content","block_content":"1 Intro ... 1\n2 Method ... 3","block_bbox":[200,700,1000,800],"block_id":4,"block_order":4}
	]}}]}}`
	out, err := ParsePaddleLayoutResults([]byte(raw), "deadbeef", "v", "cfg", paddleLetterBoxes()[:1])
	if err != nil {
		t.Fatal(err)
	}
	got := summarize(out.Result.Doc)
	want := []blockSummary{
		{docjson.BlockFigure, 0, "year|score\n2019|1.5\n2020|2.5"},
		{docjson.BlockParagraph, 0, "arXiv sideways"},
		{docjson.BlockParagraph, 0, "kept as text"},
		{docjson.BlockList, 0, "- 1 Intro ... 1\n- 2 Method ... 3"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}
	if md := out.Result.Doc.Blocks[0].Markdown; !strings.HasPrefix(md, "| year | score |") {
		t.Fatalf("chart markdown = %q", md)
	}
}

func TestParsePaddleFormulaDelimitersAreStripped(t *testing.T) {
	cases := map[string]string{
		" $$ E = mc^2 $$ ":                "E = mc^2",
		"$$E=mc^2$$":                      "E=mc^2",
		`\[ E = mc^2 \]`:                  "E = mc^2",
		"$ E = mc^2 $":                    "E = mc^2",
		"E = mc^2":                        "E = mc^2",
		`\begin{aligned} a \end{aligned}`: `\begin{aligned} a \end{aligned}`,
	}
	for in, want := range cases {
		if got := stripPaddleMathDelimiters(in); got != want {
			t.Errorf("stripPaddleMathDelimiters(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitPaddleReferenceEntriesIgnoresWrappedYearLines(t *testing.T) {
	// A wrapped line that starts with a year must not become its own reference.
	one := "[12] A. Vaswani, N. Shazeer et al.\n2017. Attention is all you need. In NeurIPS."
	if got := splitPaddleReferenceEntries(one); len(got) != 1 || !strings.Contains(got[0], "2017. Attention") {
		t.Fatalf("one wrapped reference split into %q", got)
	}
	two := "[12] A. Vaswani et al.\n2017. Attention is all you need.\n[13] J. Devlin et al.\n2019. BERT."
	got := splitPaddleReferenceEntries(two)
	if len(got) != 2 || !strings.HasPrefix(got[0], "A. Vaswani") || !strings.HasPrefix(got[1], "J. Devlin") {
		t.Fatalf("got %q", got)
	}
	// A page-number style line in a dot-numbered list is not a marker unless it continues the sequence.
	dots := "1. First, A. Paper.\n2. Second, B. Paper.\n12. pages 3-4 of the proceedings"
	if got := splitPaddleReferenceEntries(dots); len(got) != 2 {
		t.Fatalf("dot list split into %q", got)
	}
}

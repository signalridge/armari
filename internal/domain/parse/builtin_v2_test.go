package parse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
)

type fakeLayoutExtractor struct {
	layout    pdftext.LayoutResult
	layoutErr error
}

func (f fakeLayoutExtractor) ExtractPages(_ context.Context, _ string, _ int) ([]pdftext.Page, error) {
	return f.layout.Pages, nil
}

func (f fakeLayoutExtractor) PageCount(_ context.Context, _ string) (int, error) {
	return len(f.layout.Pages), nil
}

func (f fakeLayoutExtractor) ExtractLayout(_ context.Context, _ string, _ int) (pdftext.LayoutResult, error) {
	if f.layoutErr != nil {
		return pdftext.LayoutResult{}, f.layoutErr
	}
	return f.layout, nil
}

func mkWord(text string, left, bottom, right, top, fs float64, bold bool) pdftext.Word {
	return pdftext.Word{
		Text:     text,
		Rect:     pdftext.Rect{Left: left, Bottom: bottom, Right: right, Top: top},
		FontSize: fs,
		FontName: map[bool]string{true: "Times-Bold", false: "Times-Roman"}[bold],
		Bold:     bold,
	}
}

func mkLineWords(text string, xStart, yBottom, fs float64, bold bool) []pdftext.Word {
	parts := strings.Fields(text)
	var out []pdftext.Word
	x := xStart
	for _, p := range parts {
		w := float64(len([]rune(p))) * fs * 0.52
		if w < fs*0.6 {
			w = fs * 0.6
		}
		out = append(out, mkWord(p, x, yBottom, x+w, yBottom+fs, fs, bold))
		x += w + fs*0.32
	}
	return out
}

func TestBuiltinV2_VersionCapabilitiesAndTwoColumnMixedXYCut(t *testing.T) {
	if BuiltinVersion != "2.0.0" {
		t.Fatalf("BuiltinVersion = %q, want 2.0.0", BuiltinVersion)
	}
	pdf := filepath.Join(t.TempDir(), "two_col.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Page 612x792:
	// - Full-width title (y=740, 16pt bold)
	// - Full-width abstract spanning x=72..540 (y=690, 10pt)
	// - Left column x=72..285 (y=620..520) with heading "1 Introduction" + two lines
	// - Right column x=325..540 (y=620..520) with heading "2 Method" + two lines
	// - Left margin review line numbers 001..008 at x=25..40
	var words []pdftext.Word
	words = append(words, mkLineWords("Scalable Autoregressive Speech Synthesis", 110, 740, 16, true)...)
	words = append(words, mkLineWords("Abstract We present a scalable neural codec architecture spanning the entire page width.", 72, 695, 10, false)...)

	// Left margin review line numbers (must be stripped).
	for i := 0; i < 8; i++ {
		y := 640 - float64(i)*18
		words = append(words, mkWord(fmt.Sprintf("%03d", i+1), 24, y, 40, y+9, 9, false))
	}

	// Left column (x=72..280)
	words = append(words, mkLineWords("1 Introduction", 72, 630, 12, true)...)
	words = append(words, mkLineWords("LEFT_COL_FIRST_SENTENCE begins here.", 72, 608, 10, false)...)
	words = append(words, mkLineWords("LEFT_COL_SECOND_SENTENCE continues cleanly.", 72, 592, 10, false)...)
	words = append(words, mkLineWords("LEFT_COL_THIRD_SENTENCE finishes column one.", 72, 576, 10, false)...)

	// Right column (x=330..540)
	words = append(words, mkLineWords("2 Method", 330, 630, 12, true)...)
	words = append(words, mkLineWords("RIGHT_COL_FIRST_SENTENCE starts column two.", 330, 608, 10, false)...)
	words = append(words, mkLineWords("RIGHT_COL_SECOND_SENTENCE follows after left.", 330, 592, 10, false)...)
	words = append(words, mkLineWords("RIGHT_COL_THIRD_SENTENCE concludes page one.", 330, 576, 10, false)...)

	// Embedded figure box with small axis tick labels inside (must be excluded from body).
	figRect := pdftext.Rect{Left: 330, Bottom: 300, Right: 530, Top: 450}
	words = append(words, mkWord("0.25", 340, 310, 355, 317, 7, false))
	words = append(words, mkWord("GFLOPs", 400, 310, 428, 317, 7, false))

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 1,
		Pages: []pdftext.Page{{
			Number:  1,
			Label:   "1",
			Width:   612,
			Height:  792,
			Words:   words,
			Figures: []pdftext.Rect{figRect},
		}},
	}}

	p := NewBuiltin(ext)
	caps := p.Capabilities()
	if !caps.HasSections || !caps.HasCoords || !caps.HasTables {
		t.Fatalf("Capabilities() = %+v, want HasSections/HasCoords/HasTables all true", caps)
	}

	res, err := p.Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := res.Doc.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	full := allBlockText(res.Doc)
	// Reading order: Title -> Abstract -> LEFT_COL_FIRST -> LEFT_COL_THIRD -> RIGHT_COL_FIRST -> RIGHT_COL_THIRD.
	idxTitle := strings.Index(full, "Scalable Autoregressive")
	idxLeft1 := strings.Index(full, "LEFT_COL_FIRST_SENTENCE")
	idxLeft3 := strings.Index(full, "LEFT_COL_THIRD_SENTENCE")
	idxRight1 := strings.Index(full, "RIGHT_COL_FIRST_SENTENCE")
	idxRight3 := strings.Index(full, "RIGHT_COL_THIRD_SENTENCE")
	if !(idxTitle >= 0 && idxTitle < idxLeft1 && idxLeft1 < idxLeft3 && idxLeft3 < idxRight1 && idxRight1 < idxRight3) {
		t.Fatalf("XY-cut reading order broken:\n%s", full)
	}
	if strings.Contains(full, "001") || strings.Contains(full, "008") {
		t.Errorf("review margin line numbers leaked into output:\n%s", full)
	}
	if strings.Contains(full, "GFLOPs") {
		t.Errorf("figure axis label leaked into body text:\n%s", full)
	}

	var sawIntroHeading, sawMethodHeading, sawCoords bool
	for _, b := range res.Doc.Blocks {
		if b.Type == docjson.BlockHeading && strings.Contains(b.Text, "1 Introduction") {
			sawIntroHeading = true
		}
		if b.Type == docjson.BlockHeading && strings.Contains(b.Text, "2 Method") {
			sawMethodHeading = true
		}
		for _, s := range b.Spans {
			if s.Rect != nil {
				sawCoords = true
			}
		}
	}
	if !sawIntroHeading || !sawMethodHeading || !sawCoords {
		t.Errorf("headings/coords missing: intro=%v method=%v coords=%v", sawIntroHeading, sawMethodHeading, sawCoords)
	}
}

func TestBuiltinV2_BooktabsTableAndCrossPageHeaderCarry(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "tables.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Page 1: Booktabs table with toprule/midrule/bottomrule at bottom of page.
	// Page 2: Continuation table at very top of page (no preceding heading/table, matching 3 columns, empty caption).
	row := func(y float64, c1, c2, c3 string, bold bool) []pdftext.Word {
		var w []pdftext.Word
		w = append(w, mkLineWords(c1, 80, y, 10, bold)...)
		w = append(w, mkLineWords(c2, 260, y, 10, bold)...)
		w = append(w, mkLineWords(c3, 420, y, 10, bold)...)
		return w
	}

	var p1Words []pdftext.Word
	p1Words = append(p1Words, mkLineWords("1 Experiments", 72, 720, 12, true)...)
	p1Words = append(p1Words, mkLineWords("Table 1: Benchmark accuracy across speech models.", 72, 680, 10, false)...)
	p1Words = append(p1Words, row(650, "Model", "WER", "MOS", true)...)
	p1Words = append(p1Words, row(628, "Baseline", "4.8%", "3.91", false)...)
	p1Words = append(p1Words, row(610, "Ours-Small", "2.9%", "4.25", false)...)
	p1Words = append(p1Words, row(592, "Ours-Large", "2.1%", "4.48", false)...)

	p1Rules := []pdftext.Rule{
		{Rect: pdftext.Rect{Left: 75, Bottom: 664, Right: 500, Top: 665}, Horizontal: true},
		{Rect: pdftext.Rect{Left: 75, Bottom: 644, Right: 500, Top: 645}, Horizontal: true},
		{Rect: pdftext.Rect{Left: 75, Bottom: 584, Right: 500, Top: 585}, Horizontal: true},
	}

	var p2Words []pdftext.Word
	p2Words = append(p2Words, row(720, "Ours-XL", "1.8%", "4.55", false)...)
	p2Words = append(p2Words, row(702, "Ours-XXL", "1.6%", "4.61", false)...)

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 2,
		Pages: []pdftext.Page{
			{Number: 1, Label: "1", Width: 612, Height: 792, Words: p1Words, Rules: p1Rules},
			{Number: 2, Label: "2", Width: 612, Height: 792, Words: p2Words},
		},
	}}

	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse tables: %v", err)
	}

	var tables []docjson.Block
	for _, b := range res.Doc.Blocks {
		if b.Type == docjson.BlockTable {
			tables = append(tables, b)
		}
	}
	if len(tables) != 2 {
		t.Fatalf("found %d table blocks, want 2 (blocks=%+v)", len(tables), res.Doc.Blocks)
	}
	if !strings.Contains(tables[0].Markdown, "| Model |") || !strings.Contains(tables[0].Markdown, "Ours-Large") {
		t.Errorf("page 1 table markdown malformed:\n%s", tables[0].Markdown)
	}
	// Cross-page header carry must prepend "| Model | WER | MOS |" onto page 2 table.
	if !strings.Contains(tables[1].Markdown, "| Model |") || !strings.Contains(tables[1].Markdown, "Ours-XL") {
		t.Errorf("page 2 continued table missing carried header:\n%s", tables[1].Markdown)
	}
}

func TestBuiltinV2_ChineseHeadingsBookmarksAndReferencesIsolation(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "chinese_paper.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var p1 []pdftext.Word
	p1 = append(p1, mkLineWords("第一章 绪论", 72, 720, 14, true)...)
	p1 = append(p1, mkLineWords("本文提出了一种面向语音生成的分层量化框架，能够在保证自然度的同时提升效率。", 72, 690, 10.5, false)...)
	p1 = append(p1, mkLineWords("一、研究背景", 72, 650, 12, true)...)
	p1 = append(p1, mkLineWords("现有的神经语音编解码器在多码本深度预测阶段存在误差累积问题。", 72, 625, 10.5, false)...)

	var p2 []pdftext.Word
	p2 = append(p2, mkLineWords("参考文献", 72, 720, 13, true)...)
	p2 = append(p2, mkLineWords("[1] Vaswani et al. Attention Is All You Need. 2017.", 72, 690, 10, false)...)
	p2 = append(p2, mkLineWords("[2] Borsos et al. AudioLM: a Language Modeling Approach to Audio Generation. 2023.", 72, 670, 10, false)...)

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 2,
		Pages: []pdftext.Page{
			{Number: 1, Label: "1", Width: 612, Height: 792, Words: p1},
			{Number: 2, Label: "2", Width: 612, Height: 792, Words: p2},
		},
	}}

	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse chinese: %v", err)
	}
	var headings []string
	var sawRef bool
	for _, b := range res.Doc.Blocks {
		if b.Type == docjson.BlockHeading {
			headings = append(headings, b.Text)
		}
		if b.Type == docjson.BlockReference {
			sawRef = true
		}
	}
	if len(headings) < 2 {
		t.Fatalf("expected >= 2 Chinese headings, got %v (blocks=%+v)", headings, res.Doc.Blocks)
	}
	if !sawRef {
		t.Fatalf("expected References isolated as BlockReference, blocks=%+v", res.Doc.Blocks)
	}
}

func TestBuiltinV2_BookmarkTierClassification(t *testing.T) {
	// 6 entries across 2 levels on 10-page paper => FULL.
	bms := []pdftext.Bookmark{
		{Title: "1 Introduction", Page: 1, Level: 1, Children: []pdftext.Bookmark{
			{Title: "1.1 Motivation", Page: 1, Level: 2},
			{Title: "1.2 Contributions", Page: 2, Level: 2},
		}},
		{Title: "2 Method", Page: 3, Level: 1, Children: []pdftext.Bookmark{
			{Title: "2.1 Architecture", Page: 4, Level: 2},
		}},
		{Title: "3 Experiments", Page: 6, Level: 1},
	}
	tier, flat := classifyBookmarks(bms, 10)
	if tier != bookmarkTierFull || len(flat) != 6 {
		t.Fatalf("got tier=%v len=%d, want FULL len=6", tier, len(flat))
	}

	// Single-counter "Chapter 1" is NOT dropped as noise; repeated >= 3 identical titles ARE dropped.
	noisy := []pdftext.Bookmark{
		{Title: "Chapter 1", Page: 1, Level: 1},
		{Title: "Chapter 2", Page: 4, Level: 1},
		{Title: "Chapter 3", Page: 7, Level: 1},
		{Title: "Duplicate", Page: 2, Level: 1},
		{Title: "Duplicate", Page: 3, Level: 1},
		{Title: "Duplicate", Page: 5, Level: 1},
	}
	tier2, flat2 := classifyBookmarks(noisy, 10)
	if tier2 != bookmarkTierSkeleton || len(flat2) != 3 {
		t.Fatalf("noisy bookmarks: tier=%v len=%d (%+v), want SKELETON len=3", tier2, len(flat2), flat2)
	}
}

func TestBuiltinV2_StructTreePriorityAndNumericTableNoSplitGuard(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "struct_and_table.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mc0, mc1, mcArt := 0, 1, 2
	// Tagged H2 heading that is same size as body and not bold — only StructTree identifies it!
	hWords := mkLineWords("Tagged Subsection", 72, 720, 10, false)
	for i := range hWords {
		hWords[i].MCID = &mc0
	}
	artWord := mkWord("CONFIDENTIAL DRAFT HEADER", 200, 770, 380, 780, 9, false)
	artWord.MCID = &mcArt

	// Wide borderless numeric table (>30% numeric right side) must NOT be split into 2 prose columns by XY-cut.
	var tblWords []pdftext.Word
	for r, vals := range [][2]string{
		{"MethodA", "92.4%"},
		{"MethodB", "94.1%"},
		{"MethodC", "95.8%"},
		{"MethodD", "96.2%"},
	} {
		y := 660 - float64(r)*18
		wL := mkLineWords(vals[0], 72, y, 10, false)
		wR := mkLineWords(vals[1], 360, y, 10, false)
		for i := range wL {
			wL[i].MCID = &mc1
		}
		for i := range wR {
			wR[i].MCID = &mc1
		}
		tblWords = append(tblWords, wL...)
		tblWords = append(tblWords, wR...)
	}

	var all []pdftext.Word
	all = append(all, artWord)
	all = append(all, hWords...)
	all = append(all, tblWords...)

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 1,
		Pages: []pdftext.Page{{
			Number: 1,
			Label:  "1",
			Width:  612,
			Height: 792,
			Words:  all,
			StructTree: []pdftext.StructNode{
				{Type: "Document", Children: []pdftext.StructNode{
					{Type: "Artifact", MCIDs: []int{mcArt}},
					{Type: "H2", MCIDs: []int{mc0}},
					{Type: "P", MCIDs: []int{mc1}},
				}},
			},
		}},
	}}

	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse struct_and_table: %v", err)
	}
	full := allBlockText(res.Doc)
	if strings.Contains(full, "CONFIDENTIAL DRAFT HEADER") {
		t.Errorf("StructTree Artifact leaked into output:\n%s", full)
	}
	var sawH2, sawTable bool
	for _, b := range res.Doc.Blocks {
		if b.Type == docjson.BlockHeading && b.Level == 2 && strings.Contains(b.Text, "Tagged Subsection") {
			sawH2 = true
		}
		if b.Type == docjson.BlockTable && strings.Contains(b.Markdown, "MethodA") && strings.Contains(b.Markdown, "96.2%") {
			sawTable = true
		}
	}
	if !sawH2 {
		t.Errorf("missing StructTree H2 heading in blocks=%+v", res.Doc.Blocks)
	}
	if !sawTable {
		t.Errorf("numeric table was split or missed; blocks=%+v", res.Doc.Blocks)
	}
}

func TestBuiltinV2_BooktabsRuleBandDoesNotSwallowOtherColumnOrInterveningLines(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "booktabs_twocol.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Construct a two-column page (612x792, bottom-up PDF coordinates) where a
	// booktabs table sits in column 0 (x=[60..280], top-down y=[105..195]) with
	// horizontal rules reaching x=315 (within the +10pt tolerance of column 1's
	// x=320), while column 1 has a heading and prose at the same Y range.
	// Column 1's heading and prose MUST NOT be swallowed or skipped!
	var words []pdftext.Word
	// Column 0 (x=72..275)
	words = append(words, mkLineWords("1 Introduction", 72, 720, 12, true)...)
	words = append(words, mkLineWords("Model", 72, 677, 9, true)...)
	words = append(words, mkLineWords("Acc", 190, 677, 9, true)...)
	words = append(words, mkLineWords("Base", 72, 647, 9, false)...)
	words = append(words, mkLineWords("81.2", 190, 647, 9, false)...)
	words = append(words, mkLineWords("Ours", 72, 617, 9, false)...)
	words = append(words, mkLineWords("93.4", 190, 617, 9, false)...)
	words = append(words, mkLineWords("Left column conclusion below table.", 72, 530, 10, false)...)
	words = append(words, mkLineWords("More left column prose continues.", 72, 510, 10, false)...)
	words = append(words, mkLineWords("Even more left column text here.", 72, 490, 10, false)...)
	// Column 1 (x=330..535) at the EXACT same Y range
	words = append(words, mkLineWords("2 Related Work", 330, 677, 12, true)...)
	words = append(words, mkLineWords("Right column prose stays intact.", 330, 647, 10, false)...)
	words = append(words, mkLineWords("Second right column sentence here.", 330, 617, 10, false)...)
	words = append(words, mkLineWords("Third right column sentence below.", 330, 530, 10, false)...)
	words = append(words, mkLineWords("Fourth right column sentence here.", 330, 510, 10, false)...)

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 1,
		Pages: []pdftext.Page{{
			Number: 1,
			Label:  "1",
			Width:  612,
			Height: 792,
			Words:  words,
			// Booktabs rules spanning x=[72..325] (note x2=325 is within 10pt of column 1 x1=330).
			Rules: []pdftext.Rule{
				{Rect: pdftext.Rect{Left: 72, Bottom: 690, Right: 325, Top: 691}, Horizontal: true},
				{Rect: pdftext.Rect{Left: 72, Bottom: 662, Right: 325, Top: 663}, Horizontal: true},
				{Rect: pdftext.Rect{Left: 72, Bottom: 602, Right: 325, Top: 603}, Horizontal: true},
			},
		}},
	}}

	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse booktabs_twocol: %v", err)
	}
	var sawTable, sawCol1Heading, sawCol1Prose, sawCol0Below bool
	for _, b := range res.Doc.Blocks {
		if b.Type == docjson.BlockTable {
			sawTable = true
			if strings.Contains(b.Markdown, "Related Work") || strings.Contains(b.Markdown, "Right column") {
				t.Errorf("table swallowed column 1 content:\n%s", b.Markdown)
			}
		}
		if b.Type == docjson.BlockHeading && strings.Contains(b.Text, "2 Related Work") {
			sawCol1Heading = true
		}
		if b.Type == docjson.BlockParagraph && strings.Contains(b.Text, "Right column prose stays intact") {
			sawCol1Prose = true
		}
		if b.Type == docjson.BlockParagraph && strings.Contains(b.Text, "Left column conclusion") {
			sawCol0Below = true
		}
	}
	if !sawTable {
		t.Errorf("expected left-column booktabs table, blocks=%+v", res.Doc.Blocks)
	}
	if !sawCol1Heading {
		t.Errorf("column 1 heading '2 Related Work' was swallowed/dropped; blocks=%+v", res.Doc.Blocks)
	}
	if !sawCol1Prose {
		t.Errorf("column 1 prose was swallowed/dropped; blocks=%+v", res.Doc.Blocks)
	}
	if !sawCol0Below {
		t.Errorf("column 0 prose below table was dropped; blocks=%+v", res.Doc.Blocks)
	}
}

func TestBuiltinV2_BookmarkMatchRejectsShortFragmentAndUsesCursor(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "bm_fragment.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Page 1 has a stray single-char fragment "o" BEFORE the real bold heading "1 Introduction",
	// plus an inline mention before "2 Methods" and a FULL-tier bookmark tree.
	var words []pdftext.Word
	words = append(words, mkLineWords("Scalable Acoustic Generation", 100, 740, 16, true)...)
	words = append(words, mkLineWords("o", 20, 680, 10, false)...)
	words = append(words, mkLineWords("1 Introduction", 72, 640, 12, true)...)
	words = append(words, mkLineWords("We describe the problem of speech modeling in detail here.", 72, 615, 10, false)...)
	words = append(words, mkLineWords("1.1 Problem Setup", 72, 580, 11, true)...)
	words = append(words, mkLineWords("Given an audio stream, we quantize tokens progressively.", 72, 558, 10, false)...)
	words = append(words, mkLineWords("2 Methods", 72, 515, 12, true)...)
	words = append(words, mkLineWords("Our method applies bitwise residual prediction.", 72, 492, 10, false)...)
	words = append(words, mkLineWords("2.1 Architecture", 72, 460, 11, true)...)
	words = append(words, mkLineWords("The backbone uses causal self-attention layers.", 72, 438, 10, false)...)
	words = append(words, mkLineWords("3 Experiments", 72, 395, 12, true)...)
	words = append(words, mkLineWords("We evaluate across speech benchmarks.", 72, 372, 10, false)...)
	words = append(words, mkLineWords("4 Conclusion", 72, 330, 12, true)...)
	words = append(words, mkLineWords("We conclude with future directions.", 72, 308, 10, false)...)

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 1,
		Bookmarks: []pdftext.Bookmark{
			{Title: "1 Introduction", Page: 1, Level: 1, Children: []pdftext.Bookmark{
				{Title: "1.1 Problem Setup", Page: 1, Level: 2},
			}},
			{Title: "2 Methods", Page: 1, Level: 1, Children: []pdftext.Bookmark{
				{Title: "2.1 Architecture", Page: 1, Level: 2},
			}},
			{Title: "3 Experiments", Page: 1, Level: 1},
			{Title: "4 Conclusion", Page: 1, Level: 1},
		},
		Pages: []pdftext.Page{{
			Number: 1,
			Label:  "1",
			Width:  612,
			Height: 792,
			Words:  words,
		}},
	}}

	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse bm_fragment: %v", err)
	}
	var sawIntroHeading bool
	for _, b := range res.Doc.Blocks {
		if b.Type == docjson.BlockHeading && strings.TrimSpace(b.Text) == "o" {
			t.Fatalf("single-char fragment 'o' wrongly matched bookmark as heading: %+v", b)
		}
		if b.Type == docjson.BlockHeading && strings.Contains(b.Text, "1 Introduction") {
			sawIntroHeading = true
		}
	}
	if !sawIntroHeading {
		t.Fatalf("real heading '1 Introduction' was swallowed instead of matched to bookmark; blocks=%+v", res.Doc.Blocks)
	}
}

func TestBuiltinV2_P15_STXHyphenAndCJKWrapJoin(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "stx_cjk.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var words []pdftext.Word
	words = append(words, mkLineWords("We deter\x02", 72, 700, 10, false)...)
	words = append(words, mkLineWords("mine the optimal rate to determine convergence\x07 cleanly.", 72, 686, 10, false)...)
	words = append(words, mkLineWords("本文提出了一种面向语音合成的", 72, 650, 10, false)...)
	words = append(words, mkLineWords("新型分层残差量化框架。", 72, 636, 10, false)...)

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 1,
		Pages:     []pdftext.Page{{Number: 1, Label: "1", Width: 612, Height: 792, Words: words}},
	}}
	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	full := allBlockText(res.Doc)
	if !strings.Contains(full, "We determine the optimal rate") {
		t.Fatalf("P1-5: U+0002 line-end hyphen not rejoined across wrapped lines: %q", full)
	}
	if strings.ContainsAny(full, "\x02\x07\ufffe") {
		t.Fatalf("P1-5: control/break markers leaked into output: %q", full)
	}
	if !strings.Contains(full, "面向语音合成的新型分层残差量化框架") {
		t.Fatalf("P2-21: wrapped CJK lines wrongly joined with ASCII space: %q", full)
	}
}

func TestBuiltinV2_P16_LayoutErrorFallsBackToExtractPages(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "thick.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := fakeLayoutExtractor{
		layoutErr: errors.New("worker response exceeds 64 MiB limit"),
		layout: pdftext.LayoutResult{
			PageCount: 1,
			Pages: []pdftext.Page{{
				Number: 1,
				Label:  "1",
				Width:  612,
				Height: 792,
				Text:   "Fallback body paragraph extracted cleanly from a thick PDF document.",
			}},
		},
	}
	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("P1-6: expected fallback to ExtractPages on ExtractLayout error, got %v", err)
	}
	if !strings.Contains(allBlockText(res.Doc), "Fallback body paragraph") {
		t.Fatalf("P1-6: missing fallback text in blocks=%+v", res.Doc.Blocks)
	}
}

type countingTimeoutLayoutExtractor struct {
	extractPagesCalls int
}

func (c *countingTimeoutLayoutExtractor) PageCount(context.Context, string) (int, error) {
	return 1, nil
}
func (c *countingTimeoutLayoutExtractor) ExtractMetadata(context.Context, string) (pdftext.DocumentMetadata, error) {
	return pdftext.DocumentMetadata{}, nil
}
func (c *countingTimeoutLayoutExtractor) ExtractPages(context.Context, string, int) ([]pdftext.Page, error) {
	c.extractPagesCalls++
	return []pdftext.Page{{Number: 1, Text: "should not be called"}}, nil
}
func (c *countingTimeoutLayoutExtractor) ExtractLayout(context.Context, string, int) (pdftext.LayoutResult, error) {
	return pdftext.LayoutResult{}, fmt.Errorf("pdfium extract_layout_path: %w", context.DeadlineExceeded)
}

func TestBuiltinParseSkipsExtractPagesFallbackOnLayoutTimeout(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "slow.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := &countingTimeoutLayoutExtractor{}
	_, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Parse err = %v, want context.DeadlineExceeded", err)
	}
	if ext.extractPagesCalls != 0 {
		t.Fatalf("ExtractPages called %d times after layout timeout, want 0", ext.extractPagesCalls)
	}
}

func TestBuiltinV2_P17_NarrowEightPointThreeGutterSplitsTwoColumns(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "narrow_gutter.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Page width 612, left col x=[72..295.8], right col x=[304.1..535] -> 8.3pt gutter!
	// Also include a full-width title above to exercise mixed-layout gutter step too.
	var words []pdftext.Word
	words = append(words, mkLineWords("Narrow Gutter Benchmark Study on Speech Codec Modeling Across Scales", 72, 742, 14, true)...)
	for i := 0; i < 6; i++ {
		y := 690 - float64(i)*16
		words = append(words,
			mkWord(fmt.Sprintf("LEFT_%d_START", i), 72, y, 175, y+10, 10, false),
			mkWord(fmt.Sprintf("LEFT_%d_END", i), 185, y, 295.8, y+10, 10, false),
			mkWord(fmt.Sprintf("RIGHT_%d_START", i), 304.1, y, 415, y+10, 10, false),
			mkWord(fmt.Sprintf("RIGHT_%d_END", i), 425, y, 535, y+10, 10, false),
		)
	}
	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 1,
		Pages:     []pdftext.Page{{Number: 1, Label: "1", Width: 612, Height: 792, Words: words}},
	}}
	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	full := allBlockText(res.Doc)
	idxL0 := strings.Index(full, "LEFT_0_START")
	idxL5 := strings.Index(full, "LEFT_5_END")
	idxR0 := strings.Index(full, "RIGHT_0_START")
	idxR5 := strings.Index(full, "RIGHT_5_END")
	if !(idxL0 >= 0 && idxL0 < idxL5 && idxL5 < idxR0 && idxR0 < idxR5) {
		t.Fatalf("P1-7: 8.3pt narrow gutter failed to split columns cleanly:\n%s", full)
	}
}

func TestBuiltinV2_P18_MultiLineYearTitleAndHeadingFalsePositives(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "headings_fp.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var words []pdftext.Word
	// Multi-line title starting with year "2024 " (Minor 4 + P1-8).
	words = append(words, mkLineWords("2024 Survey of Neural Speech", 95, 745, 16, true)...)
	words = append(words, mkLineWords("Tokenization and Residual Codecs", 105, 725, 16, true)...)
	// Author & affiliation lines (must NOT become headings).
	words = append(words, mkLineWords("Jane Doe, John Smith", 180, 696, 11.5, true)...)
	words = append(words, mkLineWords("Stanford University, Department of Computer Science", 110, 678, 11.5, false)...)

	// Real heading with vertical spacing.
	words = append(words, mkLineWords("1 Introduction", 72, 632, 12, true)...)
	// Dense body prose with multiple false-positive traps:
	// - numbered list item ending in period
	// - bold run-in lead-in paragraph
	// - plain body-size single word "Model" (P2-21 canonicalHeadRe trap)
	// - inline Chinese prose "第3节中提到的..."
	words = append(words, mkLineWords("We outline our findings below in three key observations.", 72, 608, 10, false)...)
	words = append(words, mkLineWords("1. First we initialize the codebook weights randomly.", 72, 594, 10, false)...)
	words = append(words, mkLineWords("Implementation details. We train using AdamW for 100k steps.", 72, 580, 10, true)...)
	words = append(words, mkLineWords("Model", 72, 566, 10, false)...)
	words = append(words, mkLineWords("第3节中提到的实验结果表明该方法在低比特率下更稳定。", 72, 552, 10, false)...)

	// Margin words "mid" and "CD" in bottom 7% (P2-21 roman numeral trap) vs real "iv".
	words = append(words, mkWord("mid", 72, 20, 96, 30, 10, false))
	words = append(words, mkWord("CD", 120, 20, 140, 30, 10, false))
	words = append(words, mkWord("iv", 300, 20, 312, 30, 10, false))

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 1,
		Pages:     []pdftext.Page{{Number: 1, Label: "1", Width: 612, Height: 792, Words: words}},
	}}
	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var titles []string
	var headings []string
	for _, b := range res.Doc.Blocks {
		switch b.Type {
		case docjson.BlockTitle:
			titles = append(titles, b.Text)
		case docjson.BlockHeading:
			headings = append(headings, b.Text)
		}
	}
	if len(titles) != 1 || !strings.Contains(titles[0], "2024 Survey of Neural Speech") || !strings.Contains(titles[0], "Tokenization and Residual Codecs") {
		t.Fatalf("P1-8/Minor 4: expected single merged 2-line title, got titles=%v headings=%v", titles, headings)
	}
	if len(headings) != 1 || headings[0] != "1 Introduction" {
		t.Fatalf("P1-8/P2-21: false-positive headings leaked! got headings=%v, want only [1 Introduction]", headings)
	}
	full := allBlockText(res.Doc)
	if !strings.Contains(full, "mid") || !strings.Contains(full, "CD") {
		t.Fatalf("P2-21: English words 'mid'/'CD' wrongly stripped as roman page numbers: %q", full)
	}
}

func TestBuiltinV2_P221_EquationsAxesBooktabsGapAndCarryHeaderAlignment(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "tables_p221.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Page 1:
	// - Equation lines with right-aligned equation numbers (1), (2) -> NOT a table.
	// - Pure numeric chart tick rows -> NOT a table.
	// - Booktabs table with blank label col header ["", "WER", "MOS"] at bottom.
	var p1 []pdftext.Word
	p1 = append(p1, mkLineWords("y = Wx + b", 140, 720, 10, false)...)
	p1 = append(p1, mkLineWords("(1)", 500, 720, 10, false)...)
	p1 = append(p1, mkLineWords("z = softmax(y)", 140, 700, 10, false)...)
	p1 = append(p1, mkLineWords("(2)", 500, 700, 10, false)...)

	p1 = append(p1, mkLineWords("0", 100, 650, 9, false)...)
	p1 = append(p1, mkLineWords("20", 200, 650, 9, false)...)
	p1 = append(p1, mkLineWords("40", 300, 650, 9, false)...)
	p1 = append(p1, mkLineWords("0.0", 100, 634, 9, false)...)
	p1 = append(p1, mkLineWords("0.5", 200, 634, 9, false)...)
	p1 = append(p1, mkLineWords("1.0", 300, 634, 9, false)...)

	// Two separate horizontal rules 280pt apart with prose in between -> MUST NOT merge into one table.
	p1 = append(p1, mkLineWords("Ordinary paragraph between distant rules.", 72, 540, 10, false)...)

	// Real 3-column table with blank first header cell ["", "WER", "MOS"]
	p1 = append(p1, mkLineWords("WER", 260, 220, 10, true)...)
	p1 = append(p1, mkLineWords("MOS", 400, 220, 10, true)...)
	p1 = append(p1, mkLineWords("Base", 80, 198, 10, false)...)
	p1 = append(p1, mkLineWords("4.8%", 260, 198, 10, false)...)
	p1 = append(p1, mkLineWords("3.91", 400, 198, 10, false)...)
	p1 = append(p1, mkLineWords("Ours", 80, 180, 10, false)...)
	p1 = append(p1, mkLineWords("2.1%", 260, 180, 10, false)...)
	p1 = append(p1, mkLineWords("4.48", 400, 180, 10, false)...)

	p1Rules := []pdftext.Rule{
		{Rect: pdftext.Rect{Left: 75, Bottom: 570, Right: 480, Top: 571}, Horizontal: true},
		{Rect: pdftext.Rect{Left: 75, Bottom: 234, Right: 480, Top: 235}, Horizontal: true},
		{Rect: pdftext.Rect{Left: 75, Bottom: 214, Right: 480, Top: 215}, Horizontal: true},
		{Rect: pdftext.Rect{Left: 75, Bottom: 170, Right: 480, Top: 171}, Horizontal: true},
	}

	// Page 2: continuation with 2 value columns (missing label col) -> must carry ["WER", "MOS"], NOT ["", "WER"]!
	var p2 []pdftext.Word
	p2 = append(p2, mkLineWords("1.9%", 260, 720, 10, false)...)
	p2 = append(p2, mkLineWords("4.52", 400, 720, 10, false)...)
	p2 = append(p2, mkLineWords("1.7%", 260, 702, 10, false)...)
	p2 = append(p2, mkLineWords("4.60", 400, 702, 10, false)...)

	ext := fakeLayoutExtractor{layout: pdftext.LayoutResult{
		PageCount: 2,
		Pages: []pdftext.Page{
			{Number: 1, Label: "1", Width: 612, Height: 792, Words: p1, Rules: p1Rules},
			{Number: 2, Label: "2", Width: 612, Height: 792, Words: p2},
		},
	}}
	res, err := NewBuiltin(ext).Parse(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var tables []docjson.Block
	for _, b := range res.Doc.Blocks {
		if b.Type == docjson.BlockTable {
			tables = append(tables, b)
		}
	}
	if len(tables) != 2 {
		t.Fatalf("P2-21: expected exactly 2 real tables (no equations/axes/distant-rule swallow), got %d: %+v", len(tables), tables)
	}
	if !strings.Contains(tables[1].Markdown, "| WER | MOS |") {
		t.Fatalf("P2-21: cross-page header carry truncated last column instead of dropping blank label col:\n%s", tables[1].Markdown)
	}
}

func TestBuiltinV2_P222_LongAuthorListReferencesIsolated(t *testing.T) {
	// First citation after "References" has 15 wrapped lines of co-authors before year appears.
	refPage := []string{"References"}
	for i := 1; i <= 14; i++ {
		refPage = append(refPage, fmt.Sprintf("First%d Last%d, First%dB Last%dB, First%dC Last%dC,", i, i, i, i, i, i))
	}
	refPage = append(refPage, "Scaling Foundation Models to Trillions of Tokens. NeurIPS 2024.")
	pages := [][]string{
		{"Introduction body line."},
		{"Methods body line."},
		{"Experiments body line."},
		{"Conclusion body line."},
		refPage,
	}
	marks := referenceMarks(pages)
	for i, m := range marks[4] {
		if !m {
			t.Fatalf("P2-22: line %d (%q) after References with 14-line author list was not marked as reference", i, refPage[i])
		}
	}
}

func TestBuiltinV2_GoldenPDFCorpusEval(t *testing.T) {
	dir := os.Getenv("ARMARI_GOLDEN_EVAL_DIR")
	if dir == "" {
		t.Skip("ARMARI_GOLDEN_EVAL_DIR not set; skipping 50-paper golden evaluation harness")
	}
	var pdfs []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".pdf") {
			pdfs = append(pdfs, p)
		}
		return nil
	})
	if len(pdfs) == 0 {
		t.Fatalf("no PDFs found under ARMARI_GOLDEN_EVAL_DIR=%s", dir)
	}
	ctx := context.Background()
	ext, err := pdftext.NewPDFiumExtractorWithOptions(ctx, pdftext.WithMaxWorkers(2))
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	parser := NewBuiltin(ext)
	arxivWatermarkRe := regexp.MustCompile(`arXiv:\d{4}\.\d+v\d+`)
	var (
		okCount, withSections, withCoords, withTables, withRefs, garbledCount int
		totalHeadings, bogusHeadings, watermarkLeaks, stxLeaks                int
		page0NonMonotonic                                                     int
	)
	for _, p := range pdfs {
		res, err := parser.Parse(ctx, p)
		if err != nil {
			t.Errorf("Parse(%s) failed: %v", filepath.Base(p), err)
			continue
		}
		if err := res.Doc.Validate(); err != nil {
			t.Errorf("Validate(%s) failed: %v", filepath.Base(p), err)
			continue
		}
		stats := InspectDoc(res.Doc, res.PagesOK, 0)
		built := docjson.BuildTextAndOutline(res.Doc)
		if stats.Status == StatusOK {
			okCount++
		}
		if stats.Capabilities.HasSections {
			withSections++
		}
		if stats.Capabilities.HasCoords {
			withCoords++
		}
		if stats.Capabilities.HasTables {
			withTables++
		}
		for _, n := range built.Outline.Nodes {
			if n.Kind == docjson.OutlineKindRefs {
				withRefs++
				break
			}
		}
		if res.Doc.HasGarbledPages {
			garbledCount++
		}
		// Quality assertions (Batch 3):
		if arxivWatermarkRe.MatchString(built.BodyText) {
			watermarkLeaks++
			t.Errorf("%s: rotated arXiv watermark leaked into BodyText", filepath.Base(p))
		}
		if strings.ContainsRune(built.BodyText, '\x02') {
			stxLeaks++
			t.Errorf("%s: PDFium U+0002 break marker leaked into BodyText", filepath.Base(p))
		}
		var prevPage0Y float64 = -1
		prevPage0Col := -1
		for _, b := range res.Doc.Blocks {
			if b.Type == docjson.BlockHeading {
				totalHeadings++
				h := strings.TrimSpace(b.Text)
				if len(strings.Fields(h)) > 16 || len([]rune(h)) < 2 || strings.HasSuffix(h, ",") {
					bogusHeadings++
				}
			}
			// Check intra-column monotonic Y progression on page 0 (no backward jumps within same half).
			if len(b.Spans) > 0 && b.Spans[0].Page == 0 && b.Spans[0].Rect != nil {
				r := *b.Spans[0].Rect
				col := 0
				if r[0] > 280 {
					col = 1
				}
				if col == prevPage0Col && prevPage0Y >= 0 && r[1] < prevPage0Y-25 {
					page0NonMonotonic++
				}
				prevPage0Col = col
				prevPage0Y = r[1]
			}
		}
	}
	t.Logf("Golden Eval (%d PDFs): ok=%d sections=%d coords=%d tables=%d refs=%d garbled=%d headings=%d bogusHeadings=%d watermarks=%d stxLeaks=%d nonMonoP0=%d",
		len(pdfs), okCount, withSections, withCoords, withTables, withRefs, garbledCount,
		totalHeadings, bogusHeadings, watermarkLeaks, stxLeaks, page0NonMonotonic)
	if len(pdfs) >= 10 && totalHeadings > 0 && bogusHeadings*10 > totalHeadings {
		t.Errorf("bogus heading ratio too high: %d/%d", bogusHeadings, totalHeadings)
	}
}

func TestBuiltinV2_TwoColumnFullWidthTitleNotSplit(t *testing.T) {
	// Simulate an ICML/IEEE 2-column first page with 400+ body words (so a single
	// centered title word crossing the gutter is < 1% of words) and verify
	// xyCutOrder keeps the full-width title intact instead of slicing it vertically.
	var words []layoutWord
	// Full-width centered title at y=60..76 spanning x=120..490 across center x=306.
	titleWords := []struct {
		text string
		x0   float64
		x1   float64
	}{
		{"Neural", 120, 175},
		{"Residual", 182, 248},
		{"Quantization", 255, 355},
		{"for", 362, 385},
		{"Speech", 392, 445},
		{"Codecs", 452, 500},
	}
	for _, tw := range titleWords {
		words = append(words, layoutWord{
			Text: tw.text, FontSize: 14, Bold: true,
			Rect: model.Rect{tw.x0, 60, tw.x1, 76},
		})
	}
	// Two-column body: 40 lines per column * 5 words = 400 body words (gutter x=290..322).
	for row := 0; row < 40; row++ {
		y := 130.0 + float64(row)*14.0
		for col := 0; col < 5; col++ {
			lx := 50.0 + float64(col)*46.0
			words = append(words, layoutWord{
				Text: fmt.Sprintf("left%d_%d", row, col), FontSize: 10,
				Rect: model.Rect{lx, y, lx + 40, y + 10},
			})
			rx := 326.0 + float64(col)*46.0
			words = append(words, layoutWord{
				Text: fmt.Sprintf("right%d_%d", row, col), FontSize: 10,
				Rect: model.Rect{rx, y, rx + 40, y + 10},
			})
		}
	}

	regions := xyCutOrder(words, 612, 10, 0)
	if len(regions) < 3 {
		t.Fatalf("expected >= 3 regions (title + left col + right col), got %d", len(regions))
	}
	var firstLines []string
	for _, ln := range assembleVisualLines(0, 0, regions[0], 10) {
		firstLines = append(firstLines, ln.Text)
	}
	gotTitle := strings.Join(firstLines, " ")
	wantTitle := "Neural Residual Quantization for Speech Codecs"
	if gotTitle != wantTitle {
		t.Fatalf("full-width title was split across columns: got %q, want %q", gotTitle, wantTitle)
	}

	// Regression (Fable B1): pages with >= 4 crossing bands (title + author + 2 footnotes)
	// must NOT exhaust xyCutOrder depth and return the 2-column body unsplit.
	multiWords := append([]layoutWord(nil), words...)
	multiWords = append(multiWords,
		layoutWord{Text: "Author", FontSize: 10, Rect: model.Rect{220, 86, 265, 96}},
		layoutWord{Text: "MiddleName", FontSize: 10, Rect: model.Rect{272, 86, 345, 96}},
		layoutWord{Text: "University", FontSize: 10, Rect: model.Rect{352, 86, 410, 96}},
		// Two spanning footnote lines at the bottom with gaps between them so multiple Y-strips peel off.
		layoutWord{Text: "1Footnote", FontSize: 8, Rect: model.Rect{180, 710, 260, 718}},
		layoutWord{Text: "SpanningCenter", FontSize: 8, Rect: model.Rect{266, 710, 355, 718}},
		layoutWord{Text: "Proceedings", FontSize: 8, Rect: model.Rect{361, 710, 440, 718}},
		layoutWord{Text: "2SecondNote", FontSize: 8, Rect: model.Rect{180, 740, 260, 748}},
		layoutWord{Text: "AlsoCrosses", FontSize: 8, Rect: model.Rect{266, 740, 355, 748}},
		layoutWord{Text: "Copyright", FontSize: 8, Rect: model.Rect{361, 740, 440, 748}},
	)
	multiRegions := xyCutOrder(multiWords, 612, 10, 0)
	sawLeftOnly := false
	sawRightOnly := false
	for _, reg := range multiRegions {
		hasLeft, hasRight := false, false
		for _, w := range reg {
			if strings.HasPrefix(w.Text, "left") {
				hasLeft = true
			}
			if strings.HasPrefix(w.Text, "right") {
				hasRight = true
			}
		}
		if hasLeft && hasRight {
			t.Fatalf("B1 regression: 2-column body region interleaved left and right columns (%d words)", len(reg))
		}
		if hasLeft {
			sawLeftOnly = true
		}
		if hasRight {
			sawRightOnly = true
		}
	}
	if !sawLeftOnly || !sawRightOnly {
		t.Fatalf("expected separate left and right body regions, got %d regions", len(multiRegions))
	}
}

func TestBuiltinV2_IEEEBookmarksAndFullTierFallback(t *testing.T) {
	// Case A: IEEE bookmarks ("1  Introduction", "2.1 Architecture") must match
	// punctuated/uppercase/letter-numbered page headings ("1. INTRODUCTION", "A. ARCHITECTURE").
	pageLines := [][]visualLine{
		{
			{Text: "Paper Title", FontSize: 16, Bold: true},
			{Text: "1. INTRODUCTION", FontSize: 11, Bold: true},
			{Text: "Intro body paragraph text here.", FontSize: 10},
			{Text: "2. PROPOSED METHOD", FontSize: 11, Bold: true},
			{Text: "A. ARCHITECTURE", FontSize: 10, Bold: true},
			{Text: "Method architecture details.", FontSize: 10},
		},
		{
			{Text: "B. TRAINING", FontSize: 10, Bold: true},
			{Text: "Training schedule.", FontSize: 10},
			{Text: "3. EXPERIMENTS", FontSize: 11, Bold: true},
			{Text: "Experimental setup and results.", FontSize: 10},
			{Text: "4. CONCLUSION", FontSize: 11, Bold: true},
			{Text: "Concluding remarks.", FontSize: 10},
		},
	}
	bms := []pdftext.Bookmark{
		{Title: "1  Introduction", Page: 1, Level: 1},
		{Title: "2  Proposed Method", Page: 1, Level: 1, Children: []pdftext.Bookmark{
			{Title: "2.1 Architecture", Page: 1, Level: 2},
			{Title: "2.2 Training", Page: 2, Level: 2},
		}},
		{Title: "3  Experiments", Page: 2, Level: 1},
		{Title: "4  Conclusion", Page: 2, Level: 1},
	}
	levels := detectHeadings(pageLines, []float64{792, 792}, bms, 10, 0, 0)
	if levels[0][1] != 1 || levels[0][3] != 1 || levels[0][4] != 2 || levels[1][0] != 2 || levels[1][2] != 1 || levels[1][4] != 1 {
		t.Fatalf("IEEE bookmark matching missed headings: p0=%v p1=%v", levels[0], levels[1])
	}

	// Case B: FULL bookmark tier where none of the bookmark titles match page text
	// must fall back to heuristic heading detection instead of collapsing to 0 headings.
	unmatchedBMs := []pdftext.Bookmark{
		{Title: "Completely Different Section One", Page: 1, Level: 1, Children: []pdftext.Bookmark{
			{Title: "Unrelated Sub A", Page: 1, Level: 2},
			{Title: "Unrelated Sub B", Page: 2, Level: 2},
		}},
		{Title: "Completely Different Section Two", Page: 1, Level: 1},
		{Title: "Completely Different Section Three", Page: 2, Level: 1},
		{Title: "Completely Different Section Four", Page: 2, Level: 1},
	}
	levelsFallback := detectHeadings(pageLines, []float64{792, 792}, unmatchedBMs, 10, 0, 0)
	total := len(levelsFallback[0]) + len(levelsFallback[1])
	if total < 3 {
		t.Fatalf("FULL bookmark fallback collapsed to %d headings (p0=%v p1=%v), want heuristic recovery", total, levelsFallback[0], levelsFallback[1])
	}
}

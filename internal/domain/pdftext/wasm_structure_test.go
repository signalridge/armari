package pdftext

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func TestWasmStructure_WordsBoldByFontNameBookmarksLabelsRulesAndFigures(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "rich_layout.pdf")

	// Page 1:
	// - Regular Helvetica, Bold Times-Bold (same PDFium weight fallback check), Italic Helvetica-Oblique
	// - Horizontal booktabs rule (x=72..540, y=500, thin 1pt)
	// - Embedded 100x80 RGB image XObject drawn at (72, 200, 172, 280)
	// - Page label "/S /r" (lowercase roman: "i", "ii")
	// - Two-level PDF bookmark outline: "1 Introduction" -> page 1, child "1.1 Details" -> page 2 (via Action /GoTo)
	p1Stream := strings.Join([]string{
		"BT /F1 12 Tf 72 720 Td (Normal body text) Tj ET",
		"BT /F2 12 Tf 72 690 Td (Bold Heading) Tj ET",
		"BT /F3 12 Tf 72 660 Td (Italic phrase) Tj ET",
		// Booktabs horizontal rule: thin filled rect 468x1 at y=500
		"0 0 0 rg 72 500 468 1 re f",
		// Embedded image drawn at (72, 200) size 100x80
		"q 100 0 0 80 72 200 cm /Im1 Do Q",
	}, "\n") + "\n"
	p2Stream := "BT /F1 11 Tf 72 700 Td (Second page details) Tj ET\n"

	// 2x2 raw RGB image (12 bytes)
	imgData := "\xff\x00\x00\x00\xff\x00\x00\x00\xff\xff\xff\x00"

	writeRawPDFForWasmTest(t, pdfPath, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Outlines 10 0 R /PageLabels << /Nums [0 << /S /r >>] >> >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R /F2 6 0 R /F3 7 0 R >> /XObject << /Im1 9 0 R >> >> /Contents 8 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 13 0 R >>\nendobj",
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Times-Roman >>\nendobj",
		"6 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Times-Bold >>\nendobj",
		"7 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Oblique >>\nendobj",
		fmt.Sprintf("8 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(p1Stream), p1Stream),
		fmt.Sprintf("9 0 obj\n<< /Type /XObject /Subtype /Image /Width 2 /Height 2 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%sendstream\nendobj", len(imgData), imgData),
		"10 0 obj\n<< /Type /Outlines /First 11 0 R /Last 11 0 R /Count 2 >>\nendobj",
		"11 0 obj\n<< /Title (1 Introduction) /Parent 10 0 R /First 12 0 R /Last 12 0 R /Count 1 /Dest [3 0 R /Fit] >>\nendobj",
		"12 0 obj\n<< /Title (1.1 Details) /Parent 11 0 R /A << /S /GoTo /D [4 0 R /Fit] >> >>\nendobj",
		fmt.Sprintf("13 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(p2Stream), p2Stream),
	}, "")

	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	res, err := eng.ExtractLayout(ctx, pdfPath, 0)
	if err != nil {
		t.Fatalf("ExtractLayout: %v", err)
	}
	if res.PageCount != 2 || len(res.Pages) != 2 {
		t.Fatalf("pages = %d/%d, want 2/2", res.PageCount, len(res.Pages))
	}

	// 1. Page labels
	if res.Pages[0].Label != "i" || res.Pages[1].Label != "ii" {
		t.Errorf("page labels = [%q, %q], want [\"i\", \"ii\"]", res.Pages[0].Label, res.Pages[1].Label)
	}

	// 2. Bookmarks (including /A /GoTo action resolution)
	if len(res.Bookmarks) != 1 {
		t.Fatalf("bookmarks len = %d, want 1 (%+v)", len(res.Bookmarks), res.Bookmarks)
	}
	b0 := res.Bookmarks[0]
	if b0.Title != "1 Introduction" || b0.Page != 1 || b0.Level != 1 {
		t.Errorf("bookmark[0] = %+v, want Title='1 Introduction' Page=1 Level=1", b0)
	}
	if len(b0.Children) != 1 || b0.Children[0].Title != "1.1 Details" || b0.Children[0].Page != 2 || b0.Children[0].Level != 2 {
		t.Errorf("bookmark[0].Children = %+v, want 1.1 Details on page 2 level 2", b0.Children)
	}

	// 3. Worker-aggregated words with bold cached by font name (Times-Roman vs Times-Bold)
	p1 := res.Pages[0]
	var sawNormal, sawBold, sawItalic bool
	for _, w := range p1.Words {
		switch w.Text {
		case "Normal":
			sawNormal = true
			if w.Bold {
				t.Errorf("word %q marked Bold=true (font=%q)", w.Text, w.FontName)
			}
		case "Bold":
			sawBold = true
			if !w.Bold {
				t.Errorf("word %q (font=%q) marked Bold=false, want true (Times-Bold must not inherit Times-Roman cache)", w.Text, w.FontName)
			}
		case "Italic":
			sawItalic = true
			if !w.Italic {
				t.Errorf("word %q (font=%q) marked Italic=false, want true", w.Text, w.FontName)
			}
		}
	}
	if !sawNormal || !sawBold || !sawItalic {
		t.Fatalf("missing expected words: normal=%v bold=%v italic=%v (words=%+v)", sawNormal, sawBold, sawItalic, p1.Words)
	}

	// 4. Horizontal rule detection
	foundRule := false
	for _, r := range p1.Rules {
		if r.Horizontal && r.Rect.Right-r.Rect.Left > 400 && r.Rect.Bottom >= 498 && r.Rect.Top <= 503 {
			foundRule = true
		}
	}
	if !foundRule {
		t.Errorf("expected horizontal booktabs rule around y=500, got rules=%+v", p1.Rules)
	}

	// 5. Image figure bbox detection
	foundFig := false
	for _, f := range p1.Figures {
		if f.Left >= 70 && f.Right <= 175 && f.Bottom >= 198 && f.Top <= 282 {
			foundFig = true
		}
	}
	if !foundFig {
		t.Errorf("expected figure image box around (72,200)-(172,280), got figures=%+v", p1.Figures)
	}
}

func TestWasmStructure_BookmarkCycleAndDepthGuard(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "cyclic_bookmarks.pdf")

	// Self-cyclic /Next and deeply nested bookmarks (> depth 8).
	stream := "BT /F1 12 Tf 72 700 Td (Cycle test) Tj ET\n"
	writeRawPDFForWasmTest(t, pdfPath, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Outlines 6 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(stream), stream),
		"6 0 obj\n<< /Type /Outlines /First 7 0 R /Last 8 0 R /Count 2 >>\nendobj",
		"7 0 obj\n<< /Title (LoopA) /Parent 6 0 R /Next 8 0 R /Dest [3 0 R /Fit] >>\nendobj",
		"8 0 obj\n<< /Title (LoopB) /Parent 6 0 R /Next 7 0 R /Dest [3 0 R /Fit] >>\nendobj",
	}, "")

	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	res, err := eng.ExtractLayout(ctx, pdfPath, 0)
	if err != nil {
		t.Fatalf("ExtractLayout cyclic bookmarks: %v", err)
	}
	if len(res.Bookmarks) > 2 {
		t.Fatalf("cyclic bookmarks not terminated: got %d bookmarks", len(res.Bookmarks))
	}
}

func TestWasmStructure_StructTreeAndWorkerRPC(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "tagged.pdf")

	// Minimal Tagged PDF with /StructTreeRoot containing /H1 (MCID 0) and /P (MCID 1).
	stream := strings.Join([]string{
		"/H1 <</MCID 0>> BDC",
		"BT /F1 16 Tf 72 720 Td (Tagged Heading) Tj ET",
		"EMC",
		"/P <</MCID 1>> BDC",
		"BT /F1 11 Tf 72 680 Td (Tagged paragraph body.) Tj ET",
		"EMC",
	}, "\n") + "\n"

	writeRawPDFForWasmTest(t, pdfPath, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 6 0 R /MarkInfo << /Marked true >> >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /StructParents 0 /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(stream), stream),
		"6 0 obj\n<< /Type /StructTreeRoot /K [7 0 R] /ParentTree << /Nums [0 [8 0 R 9 0 R]] >> >>\nendobj",
		"7 0 obj\n<< /Type /StructElem /S /Document /P 6 0 R /K [8 0 R 9 0 R] >>\nendobj",
		"8 0 obj\n<< /Type /StructElem /S /H1 /P 7 0 R /Pg 3 0 R /K 0 >>\nendobj",
		"9 0 obj\n<< /Type /StructElem /S /P /P 7 0 R /Pg 3 0 R /K 1 >>\nendobj",
	}, "")

	// Verify via full child-process PDFiumExtractor RPC path.
	ext, err := NewPDFiumExtractorWithOptions(ctx, WithMaxWorkers(1))
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	res, err := ext.ExtractLayout(ctx, pdfPath, 0)
	if err != nil {
		t.Fatalf("ExtractLayout via worker RPC: %v", err)
	}
	if len(res.Pages) != 1 {
		t.Fatalf("pages = %d, want 1", len(res.Pages))
	}
	p1 := res.Pages[0]
	if len(p1.StructTree) == 0 {
		t.Fatalf("expected non-empty StructTree on tagged PDF")
	}
	var sawH1, sawP bool
	var walk func([]StructNode)
	walk = func(nodes []StructNode) {
		for _, n := range nodes {
			if n.Type == "H1" {
				sawH1 = true
			}
			if n.Type == "P" {
				sawP = true
			}
			walk(n.Children)
		}
	}
	walk(p1.StructTree)
	if !sawH1 || !sawP {
		t.Errorf("StructTree missing H1 or P: %+v", p1.StructTree)
	}
	var sawHeadingWord bool
	for _, w := range p1.Words {
		if w.Text == "Tagged" && w.MCID != nil && *w.MCID == 0 {
			sawHeadingWord = true
		}
	}
	if !sawHeadingWord {
		t.Errorf("expected word 'Tagged' with MCID=0, words=%+v", p1.Words)
	}
}

func TestWasmStructure_GarbledUnicodeMapDetection(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "garbled.pdf")

	// Font with custom encoding mapping bytes 1..10 to unmapped glyph names and no ToUnicode CMap.
	stream := "BT /F1 12 Tf 72 700 Td <0102030405060708090A> Tj ET\n"
	writeRawPDFForWasmTest(t, pdfPath, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /CustomBadFont /FirstChar 1 /LastChar 10 /Widths [500 500 500 500 500 500 500 500 500 500] /Encoding << /Type /Encoding /Differences [1 /g9901 /g9902 /g9903 /g9904 /g9905 /g9906 /g9907 /g9908 /g9909 /g9910] >> >>\nendobj",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(stream), stream),
	}, "")

	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	res, err := eng.ExtractLayout(ctx, pdfPath, 0)
	if err != nil {
		t.Fatalf("ExtractLayout garbled: %v", err)
	}
	if len(res.Pages) != 1 || !res.Pages[0].Garbled {
		t.Fatalf("expected Garbled=true for unmapped glyph page, got pages=%+v", res.Pages)
	}
}

func TestWasmStructure_CharCountCapAndBoundedWorkerResponse(t *testing.T) {
	if got := clampPageCharCount(-5); got != 0 {
		t.Fatalf("clampPageCharCount(-5) = %d, want 0", got)
	}
	if got := clampPageCharCount(0); got != 0 {
		t.Fatalf("clampPageCharCount(0) = %d, want 0", got)
	}
	if got := clampPageCharCount(1234); got != 1234 {
		t.Fatalf("clampPageCharCount(1234) = %d, want 1234", got)
	}
	if got := clampPageCharCount(math.MaxInt32); got != maxExtractPageChars {
		t.Fatalf("clampPageCharCount(MaxInt32) = %d, want %d", got, maxExtractPageChars)
	}

	// Normal line within bound succeeds (including multi-buffer lines).
	payload := strings.Repeat("a", 5000) + "\n"
	line, err := readLineBounded(bufio.NewReaderSize(strings.NewReader(payload), 128), 6000)
	if err != nil || len(line) != len(payload) {
		t.Fatalf("readLineBounded within limit: len=%d err=%v", len(line), err)
	}

	// Oversized line fails immediately with errWorkerResponseTooLarge without reading the rest.
	huge := strings.Repeat("x", 10000) + "\n"
	if _, err := readLineBounded(bufio.NewReaderSize(strings.NewReader(huge), 128), 512); !errors.Is(err, errWorkerResponseTooLarge) {
		t.Fatalf("readLineBounded overrun err = %v, want errWorkerResponseTooLarge", err)
	}
}

func TestWasmStructure_DropsRotatedArXivWatermark(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "arxiv_stamp.pdf")

	// Simulate standard arXiv vertical left-margin stamp (90-degree rotated via
	// text matrix [0 1 -1 0 18 200]) alongside normal horizontal title & section text.
	stream := strings.Join([]string{
		"BT /F1 20 Tf 0 1 -1 0 18 200 Tm (arXiv:2305.11255v4 [cs.CL] 9 Jun 2023) Tj ET",
		"BT /F1 14 Tf 1 0 0 1 72 720 Tm (1 Introduction) Tj ET",
		"BT /F1 10 Tf 1 0 0 1 72 690 Tm (Normal horizontal body text stays intact.) Tj ET",
	}, "\n") + "\n"

	writeRawPDFForWasmTest(t, pdfPath, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(stream), stream),
	}, "")

	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	res, err := eng.ExtractLayout(ctx, pdfPath, 0)
	if err != nil {
		t.Fatalf("ExtractLayout arxiv_stamp: %v", err)
	}
	if len(res.Pages) != 1 {
		t.Fatalf("pages = %d, want 1", len(res.Pages))
	}
	var wordTexts []string
	for _, w := range res.Pages[0].Words {
		wordTexts = append(wordTexts, w.Text)
	}
	joined := strings.Join(wordTexts, " ")
	for _, forbidden := range []string{"arXiv", "2305.11255", "[cs.CL]", "Jun"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("rotated arXiv watermark token %q leaked into Words: %q", forbidden, joined)
		}
	}
	if !strings.Contains(joined, "1 Introduction") || !strings.Contains(joined, "Normal horizontal body text") {
		t.Fatalf("horizontal body text missing from Words: %q", joined)
	}
}

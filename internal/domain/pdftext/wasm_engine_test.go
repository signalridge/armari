package pdftext

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeRawPDFForWasmTest(t *testing.T, path string, objects []string, trailerExtra string) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = buf.Len()
		buf.WriteString(obj)
		if !strings.HasSuffix(obj, "\n") {
			buf.WriteByte('\n')
		}
	}
	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R %s >>\nstartxref\n%d\n%%%%EOF\n",
		len(objects)+1, trailerExtra, xrefPos)
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWasmEngine_TextMatrixScaledFontSizeAndTitle(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "tm_scaled.pdf")

	// Title rendered at 18pt via /F1 1 Tf + 18 0 0 18 Tm;
	// Figure label rendered at /F1 48 Tf scaled down by 0.15 -> 7.2pt visually.
	stream := strings.Join([]string{
		"BT",
		"/F1 1 Tf",
		"18 0 0 18 72 700 Tm",
		"(Attention Is All You Need) Tj",
		"ET",
		"BT",
		"/F1 11 Tf",
		"1 0 0 1 72 660 Tm",
		"(Ashish Vaswani and Noam Shazeer) Tj",
		"ET",
		"BT",
		"/F1 48 Tf",
		"0.15 0 0 0.15 72 520 Tm",
		"(GFLOPs Figure Axis Label) Tj",
		"ET",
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

	res, err := eng.Inspect(ctx, pdfPath, 1)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	p1 := res.Pages[0]
	if got := GuessTitle(p1); got != "Attention Is All You Need" {
		t.Fatalf("GuessTitle = %q, want %q (lines=%+v)", got, "Attention Is All You Need", p1.Lines)
	}
	for _, ln := range p1.Lines {
		if strings.Contains(ln.Text, "GFLOPs") && ln.FontSize > 10 {
			t.Errorf("downscaled figure label got unscaled FontSize=%.1f, want ~7.2", ln.FontSize)
		}
	}
}

func TestWasmEngine_AdjacentSmallCharDoesNotPolluteTitleFont(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "midpoint_font.pdf")

	stream := strings.Join([]string{
		"BT /F1 7 Tf 238 703 Td (1) Tj ET",
		"BT /F1 18 Tf 72 700 Td (Deep Residual          Learning Models) Tj ET",
		"BT /F1 12 Tf 72 650 Td (Kaiming He and Xiangyu Zhang) Tj ET",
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

	res, err := eng.Inspect(ctx, pdfPath, 1)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	p1 := res.Pages[0]
	for _, ln := range p1.Lines {
		if strings.Contains(ln.Text, "Deep Residual") && ln.FontSize < 15 {
			t.Errorf("18pt title line got FontSize=%.1f (polluted by 7pt char)", ln.FontSize)
		}
	}
}

func TestWasmEngine_LongFontNameDoesNotReadStaleHeap(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	shortFontPDF := filepath.Join(dir, "short.pdf")
	longFontPDF := filepath.Join(dir, "long.pdf")

	s1 := "BT /F1 14 Tf 72 700 Td (Hello Short Font) Tj ET\n"
	writeRawPDFForWasmTest(t, shortFontPDF, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /STALE_PREVIOUS_FONT_NAME_LEAKED >>\nendobj",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(s1), s1),
	}, "")

	longName := "L" + strings.Repeat("O", 270) + "NGFONT"
	s2 := "BT /F1 14 Tf 72 700 Td (Hello Long Font) Tj ET\n"
	writeRawPDFForWasmTest(t, longFontPDF, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj",
		fmt.Sprintf("4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /%s >>\nendobj", longName),
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(s2), s2),
	}, "")

	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	if _, err := eng.Inspect(ctx, shortFontPDF, 1); err != nil {
		t.Fatalf("Inspect short: %v", err)
	}
	res2, err := eng.Inspect(ctx, longFontPDF, 1)
	if err != nil {
		t.Fatalf("Inspect long: %v", err)
	}
	gotFont := res2.Pages[0].Lines[0].FontName
	if !strings.HasPrefix(gotFont, "LOOO") {
		t.Fatalf("long font name = %q, want prefix LOOO...", gotFont)
	}
}

func TestWasmEngine_AstralRotationErrorsAndDensePage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	// 1. Astral UTF-16 surrogate pair + CJK + Rotate 90 + CropBox.
	astralPDF := filepath.Join(dir, "astral_cjk.pdf")
	cmap := strings.Join([]string{
		"/CIDInit /ProcSet findresource begin",
		"12 dict begin",
		"begincmap",
		"/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def",
		"/CMapName /AstralMap def",
		"/CMapType 2 def",
		"1 begincodespacerange",
		"<00> <FF>",
		"endcodespacerange",
		"4 beginbfchar",
		"<01> <D835DC00>",
		"<02> <4E2D>",
		"<03> <6587>",
		"<04> <FB01>",
		"endbfchar",
		"endcmap",
		"CMapName currentdict /CMap defineresource pop",
		"end",
		"end",
	}, "\n") + "\n"
	sAstral := "BT /F1 14 Tf 72 700 Td <01020304> Tj ET\n"
	writeRawPDFForWasmTest(t, astralPDF, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Rotate 90 /CropBox [50 60 550 760] /Resources << /Font << /F1 4 0 R >> >> /Contents 6 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /ToUnicode 5 0 R >>\nendobj",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(cmap), cmap),
		fmt.Sprintf("6 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(sAstral), sAstral),
	}, "")

	resA, err := eng.Inspect(ctx, astralPDF, 1)
	if err != nil {
		t.Fatalf("Inspect astral_cjk: %v", err)
	}
	pA := resA.Pages[0]
	if pA.Width != 700 || pA.Height != 500 {
		t.Errorf("Rotated CropBox dimensions = %.1fx%.1f, want 700x500", pA.Width, pA.Height)
	}
	if !strings.Contains(pA.Text, "𝐀中文") || len(pA.Lines) == 0 || !strings.Contains(pA.Lines[0].Text, "𝐀中文") {
		t.Errorf("Astral+CJK Text=%q Lines=%+v, want substring %q", pA.Text, pA.Lines, "𝐀中文")
	}

	// 2. Password-encrypted PDF returns descriptive password error.
	encPDF := filepath.Join(dir, "encrypted.pdf")
	writeRawPDFForWasmTest(t, encPDF, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>\nendobj",
		"4 0 obj\n<< /Filter /Standard /V 2 /R 3 /Length 128 /P -4 /O (01234567890123456789012345678901) /U (01234567890123456789012345678901) >>\nendobj",
	}, "/Encrypt 4 0 R")
	if _, err := eng.Inspect(ctx, encPDF, 1); err == nil || !strings.Contains(err.Error(), "password") {
		t.Errorf("encrypted PDF err = %v, want password error", err)
	}

	// 3. Corrupted PDF returns descriptive format error.
	brokenPDF := filepath.Join(dir, "broken.pdf")
	if err := os.WriteFile(brokenPDF, []byte("%PDF-1.4\ngarbage-not-a-valid-xref"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Inspect(ctx, brokenPDF, 1); err == nil || !strings.Contains(err.Error(), "corrupted") {
		t.Errorf("broken PDF err = %v, want corrupted format error", err)
	}

	// 4. Dense page (1,500 cells / 10,500 chars) extracts in linear time without O(chars * rects) blowup.
	densePDF := filepath.Join(dir, "dense.pdf")
	var sb strings.Builder
	for row := 0; row < 150; row++ {
		for col := 0; col < 10; col++ {
			x := 36 + col*54
			y := 770 - row*5
			fmt.Fprintf(&sb, "BT /F1 6 Tf %d %d Td (Cell%03d) Tj ET\n", x, y, row*10+col)
		}
	}
	denseStream := sb.String()
	writeRawPDFForWasmTest(t, densePDF, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(denseStream), denseStream),
	}, "")

	t0 := time.Now()
	resD, err := eng.Inspect(ctx, densePDF, 1)
	dur := time.Since(t0)
	if err != nil {
		t.Fatalf("Inspect dense: %v", err)
	}
	if len(resD.Pages) != 1 || len(resD.Pages[0].Lines) < 1000 {
		t.Fatalf("dense page lines = %d, want >= 1000", len(resD.Pages[0].Lines))
	}
	t.Logf("Dense 1-page PDF (1500 cells, 10500 chars) took %v (lines=%d)", dur, len(resD.Pages[0].Lines))
	if dur > 500*time.Millisecond {
		t.Errorf("dense page extraction took %v (> 500ms), expected linear-time extraction", dur)
	}
}

func TestWasmEngine_ModuleCloseDoesNotPanicOnSubsequentCalls(t *testing.T) {
	ctx := context.Background()
	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	// Simulate an abort host callback closing the module with a non-zero exit code.
	if err := eng.mod.CloseWithExitCode(ctx, 1); err != nil {
		t.Fatalf("CloseWithExitCode: %v", err)
	}
	pdfPath := filepath.Join(t.TempDir(), "dummy.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.open(ctx, pdfPath); err == nil {
		t.Fatal("expected error after module closed by abort, got nil")
	}
}

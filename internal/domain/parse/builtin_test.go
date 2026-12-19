package parse

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/pdftext"
)

func TestBuiltinParserSamplePDF(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")

	pdfiumExt, err := pdftext.NewPDFiumExtractor(ctx)
	if err != nil {
		t.Fatalf("NewPDFiumExtractor: %v", err)
	}
	defer pdfiumExt.Close()

	extractors := []struct {
		name string
		ext  pdftext.Extractor
	}{
		{"ledongthuc", pdftext.NewLedongthucExtractor()},
		{"pdfium", pdfiumExt},
	}

	for _, tc := range extractors {
		t.Run(tc.name, func(t *testing.T) {
			p := NewBuiltin(tc.ext)
			if p.Name() != "builtin" {
				t.Errorf("Name() = %q, want builtin", p.Name())
			}
			if !p.Available(ctx) {
				t.Errorf("Available() = false, want true")
			}
			if v, err := p.Version(ctx); err != nil || v == "" {
				t.Errorf("Version() = (%q, %v)", v, err)
			}
			if p.Capabilities() != (Capabilities{HasSections: true, HasCoords: true, HasTables: true}) {
				t.Errorf("Capabilities() = %+v, want HasSections/HasCoords/HasTables", p.Capabilities())
			}

			res, err := p.Parse(ctx, pdfPath)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if err := res.Doc.Validate(); err != nil {
				t.Fatalf("Doc.Validate: %v", err)
			}
			if len(res.Doc.Pages) != 2 {
				t.Fatalf("len(Pages) = %d, want 2", len(res.Doc.Pages))
			}
			if len(res.Doc.Blocks) == 0 {
				t.Fatal("expected non-empty blocks")
			}

			stats := InspectDoc(res.Doc, res.PagesOK, 0)
			if stats.Status != StatusOK || !stats.HasTextLayer {
				t.Errorf("stats = %+v, want StatusOK and HasTextLayer=true", stats)
			}
			if tc.name == "pdfium" && !stats.Capabilities.HasCoords {
				t.Errorf("pdfium builtin 2.0 expected HasCoords=true, got %+v", stats.Capabilities)
			}

			var allText strings.Builder
			for _, b := range res.Doc.Blocks {
				if tc.name == "ledongthuc" {
					if b.Type != docjson.BlockParagraph {
						t.Errorf("block %s type = %q, want paragraph", b.ID, b.Type)
					}
					if len(b.Spans) != 1 || b.Spans[0].Rect != nil {
						t.Errorf("block %s spans = %+v, want single PageSpan without rect", b.ID, b.Spans)
					}
				} else {
					if len(b.Spans) != 1 || b.Spans[0].Rect == nil {
						t.Errorf("pdfium block %s spans = %+v, want RectSpan with coordinates", b.ID, b.Spans)
					}
				}
				allText.WriteString(b.Text)
				allText.WriteByte('\n')
			}
			if !strings.Contains(allText.String(), "Efficient Pure-Go Extraction") {
				t.Errorf("extracted text missing title: %q", allText.String())
			}
		})
	}
}

func TestBuiltinParserEmptyScannedPDF(t *testing.T) {
	ctx := context.Background()
	emptyPDF := filepath.Join(t.TempDir(), "scanned.pdf")
	if err := os.WriteFile(emptyPDF, buildMinimalBlankPDF(), 0o644); err != nil {
		t.Fatalf("write blank pdf: %v", err)
	}

	p := NewBuiltin(nil)
	res, err := p.Parse(ctx, emptyPDF)
	if err != nil {
		t.Fatalf("Parse blank pdf: %v", err)
	}
	if p.HasTextLayer(res.Doc) {
		t.Errorf("expected HasTextLayer=false for blank pdf")
	}
	stats := InspectDoc(res.Doc, res.PagesOK, 0)
	if stats.Status != StatusEmpty {
		t.Errorf("Status = %q, want %q", stats.Status, StatusEmpty)
	}

	if _, err := p.Parse(ctx, "/nonexistent/missing.pdf"); err == nil {
		t.Error("expected error for missing pdf")
	}
	if _, err := p.Parse(ctx, ""); err == nil {
		t.Error("expected error for empty pdfPath")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Parse(canceledCtx, emptyPDF); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func TestBuiltinParserRotatedAndPartialPages(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	rotPDF := filepath.Join(tmpDir, "rotated90.pdf")
	if err := os.WriteFile(rotPDF, buildRotatedTextPDF(90, "Rotated page academic content for testing."), 0o644); err != nil {
		t.Fatalf("write rotated pdf: %v", err)
	}

	partialPDF := filepath.Join(tmpDir, "partial.pdf")
	if err := os.WriteFile(partialPDF, buildPartialPagesPDF(), 0o644); err != nil {
		t.Fatalf("write partial pdf: %v", err)
	}

	pdfiumExt, err := pdftext.NewPDFiumExtractor(ctx)
	if err != nil {
		t.Fatalf("NewPDFiumExtractor: %v", err)
	}
	defer pdfiumExt.Close()

	for _, tc := range []struct {
		name string
		ext  pdftext.Extractor
	}{
		{"ledongthuc", pdftext.NewLedongthucExtractor()},
		{"pdfium", pdfiumExt},
	} {
		t.Run(tc.name+"/rotated", func(t *testing.T) {
			p := NewBuiltin(tc.ext)
			res, err := p.Parse(ctx, rotPDF)
			if err != nil {
				t.Fatalf("Parse rotated: %v", err)
			}
			if err := res.Doc.Validate(); err != nil {
				t.Fatalf("Validate rotated: %v", err)
			}
			if len(res.Doc.Pages) != 1 {
				t.Fatalf("len(Pages) = %d, want 1", len(res.Doc.Pages))
			}
			if !strings.Contains(allBlockText(res.Doc), "Rotated page academic content") {
				t.Errorf("rotated text missing: %q", allBlockText(res.Doc))
			}
		})

		t.Run(tc.name+"/partial", func(t *testing.T) {
			p := NewBuiltin(tc.ext)
			res, err := p.Parse(ctx, partialPDF)
			if err != nil {
				t.Fatalf("Parse partial: %v", err)
			}
			if len(res.Doc.Pages) != 3 {
				t.Fatalf("len(Pages) = %d, want 3", len(res.Doc.Pages))
			}
			stats := InspectDoc(res.Doc, res.PagesOK, 0)
			if stats.Status != StatusOK || stats.PagesOK != 2 {
				t.Errorf("partial stats = %+v, want StatusOK and PagesOK=2", stats)
			}
		})
	}
}

func TestRealPapersIntegration(t *testing.T) {
	dir := os.Getenv("ARMARI_EVAL_PDF_DIR")
	if dir == "" {
		t.Skip("ARMARI_EVAL_PDF_DIR not set; skipping real-paper integration test")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Skipf("ARMARI_EVAL_PDF_DIR %s not available (%v); skipping real-paper integration test", dir, err)
	}
	var pdfs []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".pdf") {
			pdfs = append(pdfs, filepath.Join(dir, e.Name()))
		}
	}
	if len(pdfs) == 0 {
		t.Skipf("no PDFs found in %s; skipping real-paper integration test", dir)
	}

	ctx := context.Background()
	ext, err := pdftext.NewPDFiumExtractor(ctx)
	if err != nil {
		t.Fatalf("NewPDFiumExtractor: %v", err)
	}
	defer ext.Close()

	p := NewBuiltin(ext)
	limit := len(pdfs)
	if limit > 5 {
		limit = 5
	}
	for _, pdfPath := range pdfs[:limit] {
		res, err := p.Parse(ctx, pdfPath)
		if err != nil {
			t.Fatalf("Parse(%s): %v", filepath.Base(pdfPath), err)
		}
		if err := res.Doc.Validate(); err != nil {
			t.Fatalf("Validate(%s): %v", filepath.Base(pdfPath), err)
		}
		stats := InspectDoc(res.Doc, res.PagesOK, 0)
		if stats.Status != StatusOK || stats.PagesOK == 0 {
			t.Errorf("%s unexpected stats: %+v", filepath.Base(pdfPath), stats)
		}
	}
}

func allBlockText(doc *docjson.Document) string {
	var b strings.Builder
	for _, blk := range doc.Blocks {
		b.WriteString(blk.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

func buildRotatedTextPDF(rotate int, text string) []byte {
	stream := "BT /F1 12 Tf 72 700 Td (" + escapePDFString(text) + ") Tj ET\n"
	objs := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [0 0 612 792] /Rotate " + intToStr(rotate) + " /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>\nendobj\n",
		"4 0 obj\n<< /Length " + intToStr(len(stream)) + " >>\nstream\n" + stream + "endstream\nendobj\n",
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	}
	return assemblePDFObjects(objs)
}

func buildPartialPagesPDF() []byte {
	s1 := "BT /F1 12 Tf 72 700 Td (First page extracted content for testing.) Tj ET\n"
	s3 := "BT /F1 12 Tf 72 700 Td (Third page extracted content after blank page.) Tj ET\n"
	objs := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R 5 0 R] /Count 3 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 9 0 R >> >> /Contents 6 0 R >>\nendobj\n",
		"4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 7 0 R >>\nendobj\n",
		"5 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 9 0 R >> >> /Contents 8 0 R >>\nendobj\n",
		"6 0 obj\n<< /Length " + intToStr(len(s1)) + " >>\nstream\n" + s1 + "endstream\nendobj\n",
		"7 0 obj\n<< /Length 0 >>\nstream\n\nendstream\nendobj\n",
		"8 0 obj\n<< /Length " + intToStr(len(s3)) + " >>\nstream\n" + s3 + "endstream\nendobj\n",
		"9 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	}
	return assemblePDFObjects(objs)
}

func escapePDFString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "(", `\(`)
	s = strings.ReplaceAll(s, ")", `\)`)
	return s
}

// buildMinimalBlankPDF builds a valid 1-page PDF with an empty content stream
// (simulating a scanned PDF without an embedded text layer).
func buildMinimalBlankPDF() []byte {
	objs := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>\nendobj\n",
		"4 0 obj\n<< /Length 0 >>\nstream\n\nendstream\nendobj\n",
	}
	return assemblePDFObjects(objs)
}

func assemblePDFObjects(objs []string) []byte {

	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, obj := range objs {
		offsets[i+1] = b.Len()
		b.WriteString(obj)
	}
	xrefOffset := b.Len()
	b.WriteString("xref\n")
	b.WriteString("0 " + intToStr(len(objs)+1) + "\n")
	b.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		b.WriteString(pad10(offsets[i]))
		b.WriteString(" 00000 n \n")
	}
	b.WriteString("trailer\n<< /Size " + intToStr(len(objs)+1) + " /Root 1 0 R >>\nstartxref\n")
	b.WriteString(intToStr(xrefOffset))
	b.WriteString("\n%%EOF\n")
	return []byte(b.String())
}

func pad10(n int) string {
	s := intToStr(n)
	if len(s) >= 10 {
		return s
	}
	return strings.Repeat("0", 10-len(s)) + s
}

func intToStr(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

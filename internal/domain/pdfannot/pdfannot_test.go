package pdfannot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	pdfiumhost "github.com/signalridge/armari/internal/platform/pdfiumwasm/host"
)

func TestCoordinateRoundTripAllRotationsAndCropBoxes(t *testing.T) {
	cropBoxes := [][4]float64{
		{0, 0, 612, 792},
		{50, 60, 550, 760},
		{20.5, 30.25, 520.5, 730.25},
	}
	rotations := []int{0, 90, 180, 270}
	sampleRect := model.Rect{42.5, 88.25, 240.75, 114.5}

	for _, crop := range cropBoxes {
		for _, rot := range rotations {
			pdfRect, err := ToPDFRect(sampleRect, crop, rot)
			if err != nil {
				t.Fatalf("ToPDFRect(crop=%v, rot=%d): %v", crop, rot, err)
			}
			got, err := FromPDFRect(pdfRect, crop, rot)
			if err != nil {
				t.Fatalf("FromPDFRect(crop=%v, rot=%d): %v", crop, rot, err)
			}
			for i := 0; i < 4; i++ {
				if diff := math.Abs(got[i] - sampleRect[i]); diff > 0.02 {
					t.Fatalf("rect roundtrip mismatch crop=%v rot=%d idx=%d: got=%v want=%v (diff=%v)",
						crop, rot, i, got, sampleRect, diff)
				}
			}

			quad, err := RectToQuadPoints(sampleRect, crop, rot)
			if err != nil {
				t.Fatalf("RectToQuadPoints(crop=%v, rot=%d): %v", crop, rot, err)
			}
			gotQ, err := QuadPointsToRect(quad, crop, rot)
			if err != nil {
				t.Fatalf("QuadPointsToRect(crop=%v, rot=%d): %v", crop, rot, err)
			}
			for i := 0; i < 4; i++ {
				if diff := math.Abs(gotQ[i] - sampleRect[i]); diff > 0.02 {
					t.Fatalf("quad roundtrip mismatch crop=%v rot=%d idx=%d: got=%v want=%v (diff=%v)",
						crop, rot, i, gotQ, sampleRect, diff)
				}
			}

			// Verify ToPDFPoint is the exact inverse of docjson.FromPDFPoint.
			px, py, err := ToPDFPoint(sampleRect[0], sampleRect[1], crop, rot)
			if err != nil {
				t.Fatalf("ToPDFPoint: %v", err)
			}
			rx, ry, err := docjson.FromPDFPoint(px, py, crop, rot)
			if err != nil {
				t.Fatalf("docjson.FromPDFPoint: %v", err)
			}
			if math.Abs(rx-sampleRect[0]) > 1e-6 || math.Abs(ry-sampleRect[1]) > 1e-6 {
				t.Fatalf("point inverse mismatch crop=%v rot=%d: got=(%v,%v) want=(%v,%v)",
					crop, rot, rx, ry, sampleRect[0], sampleRect[1])
			}
		}
	}
}

func TestColorMappingAndRoundTrip(t *testing.T) {
	roundTripNames := []string{
		"yellow", "green", "blue", "pink", "purple",
		"key", "method", "question", "def",
	}
	for _, name := range roundTripNames {
		rgb := ColorToRGB(name)
		got := RGBToColorName(rgb)
		if got != name {
			t.Errorf("color %q -> %s -> %q, want %q", name, rgb.Hex(), got, name)
		}
	}

	externalCases := map[string]string{
		"#ffd400": "yellow", // Zotero yellow
		"#ffff00": "yellow", // Acrobat yellow
		"#ffeb6b": "yellow", // macOS Preview yellow
		"#5fb236": "green",  // Zotero green
		"#2ea8e5": "blue",   // Zotero blue
		"#ff6666": "pink",   // Zotero red/coral
		"#e56eee": "pink",   // Zotero magenta
		"#a28ae5": "purple", // Zotero purple
		"":        "yellow",
	}
	for hexIn, want := range externalCases {
		if got := NormalizeColor(hexIn); got != want {
			t.Errorf("NormalizeColor(%q) = %q, want %q", hexIn, got, want)
		}
	}
}

func TestPDFAnnotationsExportCopyAndReimportRoundTrip(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "rotated_source.pdf")
	dstPath := filepath.Join(dir, "annotated_copy.pdf")

	pdfBytes := buildMultiPageRotatedPDF()
	if err := os.WriteFile(srcPath, pdfBytes, 0o600); err != nil {
		t.Fatalf("write test pdf: %v", err)
	}
	srcHashBefore := sha256File(t, srcPath)

	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	boxes, err := eng.ReadPageBoxes(ctx, srcPath)
	if err != nil {
		t.Fatalf("ReadPageBoxes: %v", err)
	}
	if len(boxes) != 4 {
		t.Fatalf("expected 4 pages, got %d", len(boxes))
	}
	wantRots := []int{0, 90, 180, 270}
	for i, wantRot := range wantRots {
		if boxes[i].Rotate != wantRot {
			t.Fatalf("page %d rotation = %d, want %d", i, boxes[i].Rotate, wantRot)
		}
	}
	// Page 1 (index 1) has CropBox [50 60 550 760] rotated 90 -> display width 700, height 500.
	if math.Abs(boxes[1].RotatedWidth-700) > 0.5 || math.Abs(boxes[1].RotatedHeight-500) > 0.5 {
		t.Fatalf("page 2 rotated size = (%.2f, %.2f), want (700, 500)", boxes[1].RotatedWidth, boxes[1].RotatedHeight)
	}

	nowMs := time.Date(2026, 3, 15, 10, 20, 30, 0, time.UTC).UnixMilli()
	inputAnnots := []model.Annotation{
		{
			ID:        "ann-p0-highlight",
			Type:      "highlight",
			Comment:   "Key theorem on page 1 — 核心定理",
			Color:     "yellow",
			PageIndex: 0,
			Rects: []model.Rect{
				{70, 70, 310, 96},
				{70, 102, 260, 124},
			},
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
		},
		{
			ID:        "ann-p1-underline-rot90",
			Type:      "underline",
			Comment:   "Rotated 90° CropBox underline",
			Color:     "blue",
			PageIndex: 1,
			Rects: []model.Rect{
				{90, 60, 360, 88},
			},
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
		},
		{
			ID:        "ann-p1-note-rot90",
			Type:      "note",
			Comment:   "Sticky note on rotated page 批注",
			Color:     "green",
			PageIndex: 1,
			Rects: []model.Rect{
				{420, 210, 444, 234},
			},
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
		},
		{
			ID:        "ann-p2-image-rot180",
			Type:      "image",
			Comment:   "Figure region on 180° page",
			Color:     "pink",
			PageIndex: 2,
			Rects: []model.Rect{
				{100, 140, 340, 280},
			},
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
		},
		{
			ID:        "ann-p3-semantic-rot270",
			Type:      "highlight",
			Comment:   "Semantic key color on 270° page",
			Color:     "key",
			PageIndex: 3,
			Rects: []model.Rect{
				{120, 80, 380, 106},
			},
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
		},
	}

	if err := eng.ExportCopy(ctx, srcPath, dstPath, inputAnnots, ExportOptions{Author: "armari-test"}); err != nil {
		t.Fatalf("ExportCopy: %v", err)
	}

	// Verify source PDF was never modified (spec §1.3 & §7).
	srcHashAfter := sha256File(t, srcPath)
	if srcHashBefore != srcHashAfter {
		t.Fatalf("source PDF SHA-256 changed: before=%s after=%s", srcHashBefore, srcHashAfter)
	}

	// Verify exported file starts with %PDF-.
	exportedRaw, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read exported pdf: %v", err)
	}
	if !bytes.HasPrefix(exportedRaw, []byte("%PDF-")) {
		t.Fatalf("exported PDF missing %%PDF- header")
	}

	// Re-import annotations from the exported copy and compare every field.
	reimported, err := eng.ImportFile(ctx, dstPath, ImportOptions{AttachmentID: "att-1"})
	if err != nil {
		t.Fatalf("ImportFile: %v", err)
	}
	if len(reimported) != len(inputAnnots) {
		t.Fatalf("reimported count = %d, want %d", len(reimported), len(inputAnnots))
	}

	byName := make(map[string]ImportedAnnotation, len(reimported))
	for _, imp := range reimported {
		byName[imp.PDFName] = imp
	}

	for _, want := range inputAnnots {
		got, ok := byName[want.ID]
		if !ok {
			t.Fatalf("missing reimported annotation %q (got keys: %v)", want.ID, mapKeys(byName))
		}
		if got.Annotation.AttachmentID != "att-1" {
			t.Errorf("%s: AttachmentID = %q, want att-1", want.ID, got.Annotation.AttachmentID)
		}
		if got.Annotation.Type != want.Type {
			t.Errorf("%s: Type = %q, want %q", want.ID, got.Annotation.Type, want.Type)
		}
		if got.Annotation.PageIndex != want.PageIndex {
			t.Errorf("%s: PageIndex = %d, want %d", want.ID, got.Annotation.PageIndex, want.PageIndex)
		}
		if got.Annotation.Comment != want.Comment {
			t.Errorf("%s: Comment = %q, want %q", want.ID, got.Annotation.Comment, want.Comment)
		}
		if got.Annotation.Color != want.Color {
			t.Errorf("%s: Color = %q (raw=%s), want %q", want.ID, got.Annotation.Color, got.RawColorHex, want.Color)
		}
		if got.Author != "armari-test" {
			t.Errorf("%s: Author = %q, want armari-test", want.ID, got.Author)
		}
		if got.Annotation.CreatedAt != want.CreatedAt {
			t.Errorf("%s: CreatedAt = %d, want %d", want.ID, got.Annotation.CreatedAt, want.CreatedAt)
		}
		if len(got.Annotation.Rects) != len(want.Rects) {
			t.Fatalf("%s: rects len = %d, want %d", want.ID, len(got.Annotation.Rects), len(want.Rects))
		}
		for ri, wr := range want.Rects {
			gr := got.Annotation.Rects[ri]
			for ci := 0; ci < 4; ci++ {
				if diff := math.Abs(gr[ci] - wr[ci]); diff >= 0.5 {
					t.Errorf("%s rect[%d][%d]: got=%.3f want=%.3f (diff=%.3f >= 0.5 pt)",
						want.ID, ri, ci, gr[ci], wr[ci], diff)
				}
			}
		}
	}

	// Verify underlying PDF text extraction worked on page 1 highlight where text exists.
	p0Highlight := byName["ann-p0-highlight"]
	if !strings.Contains(p0Highlight.Annotation.Text, "Page Zero") {
		t.Errorf("expected extracted bounded text to contain 'Page Zero', got %q", p0Highlight.Annotation.Text)
	}

	// Verify idempotent deduplication against already-imported annotations.
	existing := make([]model.Annotation, 0, len(reimported))
	for _, imp := range reimported {
		existing = append(existing, imp.Annotation)
	}
	if deduped := DeduplicateImported(existing, reimported); len(deduped) != 0 {
		t.Fatalf("expected 0 new annotations on idempotent re-import, got %d", len(deduped))
	}
}

func TestPDFAnnotationsImportPreExistingRawPDFAnnots(t *testing.T) {
	dir := t.TempDir()
	pdfPath := filepath.Join(dir, "external_annots.pdf")
	if err := os.WriteFile(pdfPath, buildPDFWithPreExistingAnnots(), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	ctx := context.Background()
	imported, err := ImportFile(ctx, pdfPath, ImportOptions{AttachmentID: "ext-att"})
	if err != nil {
		t.Fatalf("ImportFile: %v", err)
	}
	// Expect 2 supported annotations (Highlight + Text); Link and Popup must be ignored.
	if len(imported) != 2 {
		t.Fatalf("expected 2 imported annotations (Link/Popup skipped), got %d: %+v", len(imported), imported)
	}

	var foundHL, foundNote bool
	for _, imp := range imported {
		switch imp.Annotation.Type {
		case "highlight":
			foundHL = true
			if imp.Annotation.Comment != "External highlight comment" {
				t.Errorf("highlight comment = %q", imp.Annotation.Comment)
			}
			if imp.Annotation.Color != "yellow" {
				t.Errorf("highlight color = %q, want yellow", imp.Annotation.Color)
			}
			if !strings.Contains(imp.Annotation.Text, "Attention Mechanism") {
				t.Errorf("highlight extracted text = %q, want substring 'Attention Mechanism'", imp.Annotation.Text)
			}
			if len(imp.Annotation.Rects) != 1 {
				t.Fatalf("highlight rects len = %d, want 1", len(imp.Annotation.Rects))
			}
			// Raw PDF QuadPoints span x=[72..260], y=[690..714] on MediaBox [0 0 612 792], Rotate 0
			// -> §5.6 top-left: [72, 792-714=78, 260, 792-690=102].
			r := imp.Annotation.Rects[0]
			want := model.Rect{72, 78, 260, 102}
			for i := 0; i < 4; i++ {
				if math.Abs(r[i]-want[i]) >= 0.5 {
					t.Errorf("highlight rect[%d] = %.2f, want %.2f", i, r[i], want[i])
				}
			}
		case "note":
			foundNote = true
			if imp.Annotation.Comment != "Sticky note from Preview" {
				t.Errorf("note comment = %q", imp.Annotation.Comment)
			}
			if imp.Annotation.Color != "blue" {
				t.Errorf("note color = %q, want blue", imp.Annotation.Color)
			}
		}
	}
	if !foundHL || !foundNote {
		t.Fatalf("expected both highlight (%v) and note (%v)", foundHL, foundNote)
	}
}

func TestPDFAnnotationsExportRefusesOverwriteSource(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "orig.pdf")
	if err := os.WriteFile(srcPath, buildMultiPageRotatedPDF(), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	if err := eng.ExportCopy(ctx, srcPath, srcPath, nil, ExportOptions{}); !errors.Is(err, ErrSameSourceAndDest) {
		t.Fatalf("expected ErrSameSourceAndDest for identical path, got %v", err)
	}

	linkPath := filepath.Join(dir, "alias.pdf")
	if err := os.Symlink(srcPath, linkPath); err == nil {
		if err := eng.ExportCopy(ctx, srcPath, linkPath, nil, ExportOptions{}); !errors.Is(err, ErrSameSourceAndDest) {
			t.Fatalf("expected ErrSameSourceAndDest for symlink to source, got %v", err)
		}
	}
}

func TestPDFAnnotationsOnSamplePaperPDF(t *testing.T) {
	samplePath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	if _, err := os.Stat(samplePath); err != nil {
		t.Skipf("sample_paper.pdf not available: %v", err)
	}

	srcHashBefore := sha256File(t, samplePath)
	dstPath := filepath.Join(t.TempDir(), "sample_annotated.pdf")

	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	annots := []model.Annotation{
		{
			ID:        "sample-hl-1",
			Type:      "highlight",
			Comment:   "Sample paper highlight",
			Color:     "purple",
			PageIndex: 0,
			Rects:     []model.Rect{{72, 72, 300, 96}},
		},
	}
	if err := eng.ExportCopy(ctx, samplePath, dstPath, annots, ExportOptions{}); err != nil {
		t.Fatalf("ExportCopy on sample_paper.pdf: %v", err)
	}
	if sha256File(t, samplePath) != srcHashBefore {
		t.Fatalf("sample_paper.pdf was modified!")
	}
	got, err := eng.ImportFile(ctx, dstPath, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportFile on exported sample_paper.pdf: %v", err)
	}
	if len(got) != 1 || got[0].Annotation.Comment != "Sample paper highlight" || got[0].Annotation.Color != "purple" {
		t.Fatalf("unexpected reimport result on sample_paper.pdf: %+v", got)
	}
}

func TestPDFAnnotationsPageLabelsPopupFallbackAndErrors(t *testing.T) {
	dir := t.TempDir()
	// 1. PDF with /PageLabels (Roman numerals starting at iv) and a Highlight whose comment lives only on its linked /Popup.
	stream0 := "BT /F1 14 Tf 72 698 Td (Popup Comment Target) Tj ET\n"
	pdfWithPopup := assembleMinimalPDF([]string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /PageLabels << /Nums [0 << /S /r /St 4 >>] >> >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R /Annots [6 0 R 7 0 R] >>\nendobj\n",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream0), stream0),
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		"6 0 obj\n<< /Type /Annot /Subtype /Highlight /Rect [72 690 220 714] /QuadPoints [72 714 220 714 72 690 220 690] /C [0.37 0.70 0.21] /Popup 7 0 R >>\nendobj\n",
		"7 0 obj\n<< /Type /Annot /Subtype /Popup /Rect [300 650 450 720] /Parent 6 0 R /Contents (Comment inside linked popup) >>\nendobj\n",
	})
	popupPath := filepath.Join(dir, "popup_labels.pdf")
	if err := os.WriteFile(popupPath, pdfWithPopup, 0o600); err != nil {
		t.Fatalf("write popup pdf: %v", err)
	}

	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	got, err := eng.ImportFile(ctx, popupPath, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportFile(popup): %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 annotation, got %d", len(got))
	}
	if got[0].Annotation.PageLabel != "iv" {
		t.Errorf("PageLabel = %q, want %q", got[0].Annotation.PageLabel, "iv")
	}
	if got[0].Annotation.Comment != "Comment inside linked popup" {
		t.Errorf("Comment = %q, want linked popup comment", got[0].Annotation.Comment)
	}
	if got[0].Annotation.Color != "green" {
		t.Errorf("Color = %q, want green", got[0].Annotation.Color)
	}

	// 2. Non-PDF file must fail with ErrInvalidPDF.
	fakePDF := filepath.Join(dir, "not_a_pdf.pdf")
	if err := os.WriteFile(fakePDF, []byte("<html>not a pdf</html>"), 0o600); err != nil {
		t.Fatalf("write fake pdf: %v", err)
	}
	if _, err := eng.ImportFile(ctx, fakePDF, ImportOptions{}); !errors.Is(err, ErrInvalidPDF) {
		t.Fatalf("expected ErrInvalidPDF for HTML file, got %v", err)
	}

	// 3. Out-of-range page index on export must fail cleanly without creating dst file.
	badDst := filepath.Join(dir, "should_not_exist.pdf")
	err = eng.ExportCopy(ctx, popupPath, badDst, []model.Annotation{
		{Type: "highlight", PageIndex: 5, Rects: []model.Rect{{10, 10, 50, 30}}},
	}, ExportOptions{})
	if err == nil {
		t.Fatalf("expected error for out-of-range PageIndex 5")
	}
	if _, statErr := os.Stat(badDst); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed export not to leave destination file %s", badDst)
	}
}

func TestPDFAnnotationsRealArXivEndToEnd(t *testing.T) {
	arxivDir := strings.TrimSpace(os.Getenv("ARMARI_ARXIV_E2E_DIR"))
	if arxivDir == "" {
		t.Skip("set ARMARI_ARXIV_E2E_DIR to a directory with real arXiv PDFs to run")
	}

	entries, err := os.ReadDir(arxivDir)
	if err != nil {
		t.Fatalf("read %s: %v", arxivDir, err)
	}
	var pdfs []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".pdf") {
			pdfs = append(pdfs, filepath.Join(arxivDir, e.Name()))
		}
	}
	if len(pdfs) == 0 {
		t.Fatalf("no PDFs found in %s", arxivDir)
	}

	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	outDir := t.TempDir()
	for _, src := range pdfs {
		base := filepath.Base(src)
		srcHash := sha256File(t, src)

		boxes, err := eng.ReadPageBoxes(ctx, src)
		if err != nil {
			t.Fatalf("%s: ReadPageBoxes: %v", base, err)
		}
		if len(boxes) == 0 {
			t.Fatalf("%s: expected >= 1 page", base)
		}

		// Record any pre-existing annotations before adding ours.
		preExisting, err := eng.ImportFile(ctx, src, ImportOptions{})
		if err != nil {
			t.Fatalf("%s: ImportFile(pre): %v", base, err)
		}

		targetPage := 0
		if len(boxes) > 1 {
			targetPage = 1
		}
		added := []model.Annotation{
			{
				ID:        "e2e-hl-" + base,
				Type:      "highlight",
				Comment:   "Real arXiv highlight on " + base,
				Color:     "yellow",
				PageIndex: 0,
				Rects:     []model.Rect{{72, 100, 520, 140}},
			},
			{
				ID:        "e2e-ul-" + base,
				Type:      "underline",
				Comment:   "Real arXiv underline",
				Color:     "blue",
				PageIndex: targetPage,
				Rects:     []model.Rect{{72, 160, 480, 185}},
			},
			{
				ID:        "e2e-note-" + base,
				Type:      "note",
				Comment:   "Real arXiv sticky note 笔记",
				Color:     "green",
				PageIndex: targetPage,
				Rects:     []model.Rect{{500, 120, 524, 144}},
			},
		}

		dst := filepath.Join(outDir, "annotated-"+base)
		if err := eng.ExportCopy(ctx, src, dst, added, ExportOptions{Author: "armari-e2e"}); err != nil {
			t.Fatalf("%s: ExportCopy: %v", base, err)
		}
		if sha256File(t, src) != srcHash {
			t.Fatalf("%s: source arXiv PDF was mutated!", base)
		}

		reimported, err := eng.ImportFile(ctx, dst, ImportOptions{AttachmentID: "att-" + base})
		if err != nil {
			t.Fatalf("%s: ImportFile(post): %v", base, err)
		}
		if len(reimported) != len(preExisting)+len(added) {
			t.Fatalf("%s: reimported len = %d, want %d (pre=%d + added=%d)",
				base, len(reimported), len(preExisting)+len(added), len(preExisting), len(added))
		}

		byName := make(map[string]ImportedAnnotation, len(reimported))
		for _, imp := range reimported {
			byName[imp.PDFName] = imp
		}
		for _, want := range added {
			got, ok := byName[want.ID]
			if !ok {
				t.Fatalf("%s: missing reimported annotation %s", base, want.ID)
			}
			if got.Annotation.Comment != want.Comment || got.Annotation.Color != want.Color || got.Annotation.Type != want.Type {
				t.Errorf("%s/%s: mismatch got=(type=%q color=%q comment=%q) want=(type=%q color=%q comment=%q)",
					base, want.ID, got.Annotation.Type, got.Annotation.Color, got.Annotation.Comment,
					want.Type, want.Color, want.Comment)
			}
			for i := 0; i < 4; i++ {
				if diff := math.Abs(got.Annotation.Rects[0][i] - want.Rects[0][i]); diff >= 0.5 {
					t.Errorf("%s/%s rect[%d] diff=%.3f >= 0.5pt", base, want.ID, i, diff)
				}
			}
		}
		t.Logf("E2E PASS %s: pages=%d preAnnots=%d reimported=%d extractedHighlightText=%q",
			base, len(boxes), len(preExisting), len(reimported), byName["e2e-hl-"+base].Annotation.Text)
	}
}

func TestPDFAnnotationsInheritedParentPagesCropBoxAndMediaBox(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "inherited_boxes.pdf")
	dstPath := filepath.Join(dir, "inherited_boxes_exported.pdf")

	// Define MediaBox, CropBox, and Rotate ONLY on parent /Pages (object 2), omitted on leaf /Page (object 3).
	stream := "BT /F1 14 Tf 110 160 Td (Inherited Parent Pages CropBox Rot90) Tj ET\n"
	pdfBytes := assembleMinimalPDF([]string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 /MediaBox [0 0 612 792] /CropBox [50 60 550 760] /Rotate 90 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>\nendobj\n",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream), stream),
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	})
	if err := os.WriteFile(srcPath, pdfBytes, 0o600); err != nil {
		t.Fatalf("write inherited pdf: %v", err)
	}

	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	boxes, err := eng.ReadPageBoxes(ctx, srcPath)
	if err != nil {
		t.Fatalf("ReadPageBoxes: %v", err)
	}
	if len(boxes) != 1 {
		t.Fatalf("expected 1 page, got %d", len(boxes))
	}
	wantCrop := [4]float64{50, 60, 550, 760}
	for i := 0; i < 4; i++ {
		if math.Abs(boxes[0].CropBox[i]-wantCrop[i]) > 0.5 {
			t.Fatalf("inherited CropBox[%d] = %.2f, want %.2f (full=%v)", i, boxes[0].CropBox[i], wantCrop[i], boxes[0].CropBox)
		}
	}
	if boxes[0].Rotate != 90 || math.Abs(boxes[0].RotatedWidth-700) > 0.5 || math.Abs(boxes[0].RotatedHeight-500) > 0.5 {
		t.Fatalf("inherited page box geometry unexpected: %+v", boxes[0])
	}

	annots := []model.Annotation{
		{
			ID:        "inh-hl-1",
			Type:      "highlight",
			Comment:   "Inherited CropBox highlight",
			Color:     "yellow",
			PageIndex: 0,
			Rects:     []model.Rect{{100, 60, 320, 90}},
		},
	}
	if err := eng.ExportCopy(ctx, srcPath, dstPath, annots, ExportOptions{}); err != nil {
		t.Fatalf("ExportCopy: %v", err)
	}
	reimp, err := eng.ImportFile(ctx, dstPath, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportFile: %v", err)
	}
	if len(reimp) != 1 {
		t.Fatalf("expected 1 reimported annotation, got %d", len(reimp))
	}
	for i := 0; i < 4; i++ {
		if diff := math.Abs(reimp[0].Annotation.Rects[0][i] - annots[0].Rects[0][i]); diff >= 0.5 {
			t.Fatalf("inherited CropBox round-trip rect[%d]: got=%.2f want=%.2f (diff=%.2f)",
				i, reimp[0].Annotation.Rects[0][i], annots[0].Rects[0][i], diff)
		}
	}
}

func TestPDFAnnotationsDeduplicateExportedAgainstOriginalLibraryRecords(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.pdf")
	dstPath := filepath.Join(dir, "exported.pdf")
	if err := os.WriteFile(srcPath, buildMultiPageRotatedPDF(), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// Original library annotations have DOM-selected text (or empty text) that differs
	// from FPDFText_GetBoundedText's ±1pt extracted text.
	original := []model.Annotation{
		{
			ID:        "lib-hl-1",
			Type:      "highlight",
			Text:      "Attention Mechanism", // narrower than bounded extraction "Page Zero Attention Mechanism Test"
			Comment:   "Core idea",
			Color:     "yellow",
			PageIndex: 0,
			Rects:     []model.Rect{{70, 70, 310, 96}},
		},
		{
			ID:        "", // also test pure fingerprint dedup when ID/NM is absent
			Type:      "underline",
			Text:      "",
			Comment:   "Check proof",
			Color:     "blue",
			PageIndex: 1,
			Rects:     []model.Rect{{90, 60, 360, 88}},
		},
	}

	if err := eng.ExportCopy(ctx, srcPath, dstPath, original, ExportOptions{}); err != nil {
		t.Fatalf("ExportCopy: %v", err)
	}
	reimp, err := eng.ImportFile(ctx, dstPath, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportFile: %v", err)
	}
	if len(reimp) != len(original) {
		t.Fatalf("expected %d reimported, got %d", len(original), len(reimp))
	}
	if dups := DeduplicateImported(original, reimp); len(dups) != 0 {
		t.Fatalf("expected 0 new annotations when deduplicating exported copy against original library records, got %d: %+v", len(dups), dups)
	}
}

func TestPDFiumCacheDirIsolationMinutePrecisionDatesAndZeroRectFallback(t *testing.T) {
	// 1. Under go test, CacheDir() must stay inside os.TempDir() and never touch host UserCacheDir.
	t.Setenv(pdfiumhost.EnvCacheDir, "")
	gotDir := pdfiumhost.CacheDir()
	tmpAbs, _ := filepath.Abs(os.TempDir())
	gotAbs, _ := filepath.Abs(gotDir)
	if !strings.HasPrefix(gotAbs, tmpAbs) {
		t.Fatalf("CacheDir() during go test = %q, must reside under os.TempDir() %q", gotAbs, tmpAbs)
	}

	customCache := filepath.Join(t.TempDir(), "custom-pdfium-cache")
	t.Setenv(pdfiumhost.EnvCacheDir, customCache)
	if got := pdfiumhost.CacheDir(); got != customCache {
		t.Fatalf("CacheDir() with env override = %q, want %q", got, customCache)
	}

	// 2. Minute-precision PDF date with timezone offset preserves offset.
	wantMs := time.Date(2024, 3, 15, 10, 20, 0, 0, time.FixedZone("", 9*3600)).UnixMilli()
	if gotMs := parsePDFDate("D:202403151020+09'00'"); gotMs != wantMs {
		t.Fatalf("parsePDFDate minute-precision = %d, want %d", gotMs, wantMs)
	}

	// 3. Zero-rect highlight downgrades to sticky note (/Text) instead of highlighting arbitrary glyphs.
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.pdf")
	dstPath := filepath.Join(dir, "zero_rect.pdf")
	if err := os.WriteFile(srcPath, buildMultiPageRotatedPDF(), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	ctx := context.Background()
	eng, err := NewEngine(ctx)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	if err := eng.ExportCopy(ctx, srcPath, dstPath, []model.Annotation{
		{
			ID:        "zero-rect-hl",
			Type:      "highlight",
			Comment:   "Page-level remark",
			Color:     "yellow",
			PageIndex: 0,
			Rects:     nil,
		},
	}, ExportOptions{}); err != nil {
		t.Fatalf("ExportCopy(zero-rect): %v", err)
	}
	reimp, err := eng.ImportFile(ctx, dstPath, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportFile(zero-rect): %v", err)
	}
	if len(reimp) != 1 || reimp[0].Annotation.Type != "note" || reimp[0].Subtype != "Text" {
		t.Fatalf("expected zero-rect highlight to downgrade to Text note, got %+v", reimp)
	}

	// 4. Cancelled context returns cleanly without poisoning the Engine for subsequent calls.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := eng.ImportFile(canceledCtx, dstPath, ImportOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if after, err := eng.ImportFile(ctx, dstPath, ImportOptions{}); err != nil || len(after) != 1 {
		t.Fatalf("engine unusable after canceled call: err=%v len=%d", err, len(after))
	}
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func mapKeys(m map[string]ImportedAnnotation) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// buildMultiPageRotatedPDF creates a valid 4-page PDF with rotations 0, 90, 180, 270
// and a non-zero CropBox on page 2 ([50 60 550 760]) plus readable Helvetica text.
func buildMultiPageRotatedPDF() []byte {
	stream0 := "BT /F1 14 Tf 72 706 Td (Page Zero Attention Mechanism Test) Tj 0 -24 Td (Second line on page zero) Tj ET\n"
	stream1 := "BT /F1 14 Tf 110 160 Td (Page One Rotated 90 CropBox) Tj ET\n"
	stream2 := "BT /F1 14 Tf 100 600 Td (Page Two Rotated 180) Tj ET\n"
	stream3 := "BT /F1 14 Tf 100 500 Td (Page Three Rotated 270) Tj ET\n"

	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R 5 0 R 7 0 R 9 0 R] /Count 4 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [0 0 612 792] /Rotate 0 /Resources << /Font << /F1 11 0 R >> >> /Contents 4 0 R >>\nendobj\n",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream0), stream0),
		"5 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [50 60 550 760] /Rotate 90 /Resources << /Font << /F1 11 0 R >> >> /Contents 6 0 R >>\nendobj\n",
		fmt.Sprintf("6 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream1), stream1),
		"7 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [0 0 612 792] /Rotate 180 /Resources << /Font << /F1 11 0 R >> >> /Contents 8 0 R >>\nendobj\n",
		fmt.Sprintf("8 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream2), stream2),
		"9 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [0 0 612 792] /Rotate 270 /Resources << /Font << /F1 11 0 R >> >> /Contents 10 0 R >>\nendobj\n",
		fmt.Sprintf("10 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream3), stream3),
		"11 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	}
	return assembleMinimalPDF(objects)
}

func buildPDFWithPreExistingAnnots() []byte {
	stream0 := "BT /F1 14 Tf 72 698 Td (Attention Mechanism Preexisting Highlight) Tj ET\n"
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R /Annots [6 0 R 7 0 R 8 0 R 9 0 R] >>\nendobj\n",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream0), stream0),
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		"6 0 obj\n<< /Type /Annot /Subtype /Highlight /Rect [72 690 260 714] /QuadPoints [72 714 260 714 72 690 260 690] /C [1 0.831 0] /Contents (External highlight comment) /T (Reviewer) /Popup 9 0 R >>\nendobj\n",
		"7 0 obj\n<< /Type /Annot /Subtype /Text /Rect [400 680 424 704] /C [0.18 0.66 0.90] /Contents (Sticky note from Preview) >>\nendobj\n",
		"8 0 obj\n<< /Type /Annot /Subtype /Link /Rect [72 600 180 620] /A << /S /URI /URI (https://example.org) >> >>\nendobj\n",
		"9 0 obj\n<< /Type /Annot /Subtype /Popup /Rect [300 650 450 720] /Parent 6 0 R /Open false >>\nendobj\n",
	}
	return assembleMinimalPDF(objects)
}

func assembleMinimalPDF(objects []string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = buf.Len()
		buf.WriteString(obj)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objects)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return buf.Bytes()
}

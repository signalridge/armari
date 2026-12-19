package pdftext

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderPagePNG_FullPageMaxEdgeAndTopLeftCropAlignment(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "render_quadrants.pdf")

	// Page is 600 x 800 PDF points.
	// PDF bottom-left coords:
	//   - Red square at top-left:    x=[50, 150], y_pdf=[650, 750]  => top-left crop=[50, 50, 150, 150]
	//   - Blue square at bottom-left: x=[50, 150], y_pdf=[50, 150]   => top-left crop=[50, 650, 150, 750]
	stream := strings.Join([]string{
		"1 0 0 rg 50 650 100 100 re f",
		"0 0 1 rg 50 50 100 100 re f",
	}, "\n") + "\n"

	writeRawPDFForWasmTest(t, pdfPath, []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /PageLabels << /Nums [0 << /P (A-) /S /D >>] >> >>\nendobj",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Contents 4 0 R >>\nendobj",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj", len(stream), stream),
	}, "")

	ext, err := NewPDFiumExtractorWithOptions(ctx, WithMaxWorkers(1))
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	// 1. Default maxEdge = 1568 on 600x800 page => 1176 x 1568.
	full, err := ext.RenderPagePNG(ctx, pdfPath, RenderOptions{Page: 1})
	if err != nil {
		t.Fatalf("RenderPagePNG full: %v", err)
	}
	if full.Width != 1176 || full.Height != 1568 {
		t.Errorf("full dimensions = %dx%d, want 1176x1568", full.Width, full.Height)
	}
	if full.PageLabel != "A-1" {
		t.Errorf("PageLabel = %q, want A-1", full.PageLabel)
	}
	img, err := png.Decode(bytes.NewReader(full.PNG))
	if err != nil {
		t.Fatalf("png.Decode full: %v", err)
	}
	if b := img.Bounds(); b.Dx() != full.Width || b.Dy() != full.Height {
		t.Errorf("decoded PNG bounds = %dx%d, want %dx%d", b.Dx(), b.Dy(), full.Width, full.Height)
	}

	// 2. MaxEdge > 2048 is clamped to 2048.
	clamped, err := ext.RenderPagePNG(ctx, pdfPath, RenderOptions{Page: 1, MaxEdge: 9999})
	if err != nil {
		t.Fatalf("RenderPagePNG clamped: %v", err)
	}
	if clamped.Height != MaxRenderMaxEdge || clamped.Width != 1536 {
		t.Errorf("clamped dimensions = %dx%d, want 1536x2048", clamped.Width, clamped.Height)
	}

	// 3. Top-left crop [50, 50, 150, 150] MUST capture the RED square (proves top-left Y-downward alignment).
	redCrop, err := ext.RenderPagePNG(ctx, pdfPath, RenderOptions{
		Page:    1,
		MaxEdge: 200,
		Crop:    &RenderCrop{X1: 50, Y1: 50, X2: 150, Y2: 150},
	})
	if err != nil {
		t.Fatalf("RenderPagePNG red crop: %v", err)
	}
	redImg, err := png.Decode(bytes.NewReader(redCrop.PNG))
	if err != nil {
		t.Fatalf("png.Decode red crop: %v", err)
	}
	r, g, b, a := redImg.At(redCrop.Width/2, redCrop.Height/2).RGBA()
	if r < 0xd000 || g > 0x2000 || b > 0x2000 || a < 0xf000 {
		t.Errorf("top-left crop center pixel = (%#x,%#x,%#x,%#x), want solid red", r, g, b, a)
	}

	// 4. Bottom-left crop [50, 650, 150, 750] MUST capture the BLUE square.
	blueCrop, err := ext.RenderPagePNG(ctx, pdfPath, RenderOptions{
		Page:    1,
		MaxEdge: 200,
		Crop:    &RenderCrop{X1: 50, Y1: 650, X2: 150, Y2: 750},
	})
	if err != nil {
		t.Fatalf("RenderPagePNG blue crop: %v", err)
	}
	blueImg, err := png.Decode(bytes.NewReader(blueCrop.PNG))
	if err != nil {
		t.Fatalf("png.Decode blue crop: %v", err)
	}
	r, g, b, a = blueImg.At(blueCrop.Width/2, blueCrop.Height/2).RGBA()
	if b < 0xd000 || r > 0x2000 || g > 0x2000 || a < 0xf000 {
		t.Errorf("bottom-left crop center pixel = (%#x,%#x,%#x,%#x), want solid blue", r, g, b, a)
	}

	// 5. Out-of-range page and empty crop return errors.
	if _, err := ext.RenderPagePNG(ctx, pdfPath, RenderOptions{Page: 2}); err == nil {
		t.Fatal("expected error for out-of-range page 2, got nil")
	}
	if _, err := ext.RenderPagePNG(ctx, pdfPath, RenderOptions{
		Page: 1,
		Crop: &RenderCrop{X1: 100, Y1: 100, X2: 50, Y2: 200},
	}); err == nil {
		t.Fatal("expected error for inverted empty crop, got nil")
	}
}

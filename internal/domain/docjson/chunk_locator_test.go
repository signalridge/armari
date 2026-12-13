package docjson

import (
	"math"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestValidateCropBoxAndNormalizeRotation(t *testing.T) {
	x0, y0, w, h, err := ValidateCropBox([4]float64{10, 20, 610, 820})
	if err != nil || x0 != 10 || y0 != 20 || w != 600 || h != 800 {
		t.Fatalf("ValidateCropBox valid = (%v,%v,%v,%v,%v)", x0, y0, w, h, err)
	}
	if _, _, _, _, err := ValidateCropBox([4]float64{0, 0, 0, 100}); err == nil {
		t.Fatal("expected error for zero width cropBox")
	}
	if _, _, _, _, err := ValidateCropBox([4]float64{math.NaN(), 0, 100, 100}); err == nil {
		t.Fatal("expected error for NaN cropBox")
	}

	for _, tc := range []struct {
		in   int
		want int
		ok   bool
	}{
		{0, 0, true},
		{90, 90, true},
		{-90, 270, true},
		{450, 90, true},
		{45, 0, false},
	} {
		got, err := NormalizeRotation(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("NormalizeRotation(%d) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("NormalizeRotation(%d) expected error", tc.in)
		}
	}
}

func TestParseChunkRectsAndBuildChunkLocator(t *testing.T) {
	for _, empty := range []string{"", "  ", "null", "[]"} {
		got, err := ParseChunkRects(empty)
		if err != nil || len(got) != 0 {
			t.Fatalf("ParseChunkRects(%q) = (%v, %v), want (nil, nil)", empty, got, err)
		}
	}
	if _, err := ParseChunkRects("{bad"); err == nil {
		t.Fatal("ParseChunkRects expected error on invalid JSON")
	}

	rects, err := ParseChunkRects(`[{"page":1,"rect":[1,2,3,4]},{"page":2,"rect":[5,6,7,8]}]`)
	if err != nil || len(rects) != 2 || rects[0].Page != 1 || rects[1].Rect != (model.Rect{5, 6, 7, 8}) {
		t.Fatalf("ParseChunkRects valid = (%v, %v)", rects, err)
	}

	// Empty AttachmentID always yields nil.
	if loc := BuildChunkLocator(ChunkLocatorOptions{Rects: rects}); loc != nil {
		t.Fatalf("expected nil locator when AttachmentID is empty, got %+v", loc)
	}

	// PageStart mismatch: FallbackAllRects=true keeps all rects; false leaves empty rects.
	pageStart := 0
	locAll := BuildChunkLocator(ChunkLocatorOptions{
		AttachmentID:     "att-1",
		SHA256:           "abc",
		PageStart:        &pageStart,
		Rects:            rects,
		Quote:            "  raw quote  ",
		FallbackAllRects: true,
	})
	if locAll.PageIndex != 0 || len(locAll.Rects) != 2 || locAll.Quote != "  raw quote  " {
		t.Fatalf("FallbackAllRects=true got %+v", locAll)
	}

	locStrict := BuildChunkLocator(ChunkLocatorOptions{
		AttachmentID:     "att-1",
		SHA256:           "abc",
		PageStart:        &pageStart,
		Rects:            rects,
		Quote:            "  " + strings.Repeat("a", 250) + "  ",
		MaxQuoteRunes:    200,
		FallbackAllRects: false,
	})
	if locStrict.PageIndex != 0 || len(locStrict.Rects) != 0 || len(locStrict.Quote) != 200 {
		t.Fatalf("FallbackAllRects=false got page=%d rects=%d quoteLen=%d", locStrict.PageIndex, len(locStrict.Rects), len(locStrict.Quote))
	}

	// Nil PageStart falls back to rects[0].Page.
	locNilPage := BuildChunkLocator(ChunkLocatorOptions{
		AttachmentID: "att-1",
		Rects:        rects,
		Quote:        "snippet",
	})
	if locNilPage.PageIndex != 1 || len(locNilPage.Rects) != 1 {
		t.Fatalf("nil PageStart got %+v", locNilPage)
	}
}

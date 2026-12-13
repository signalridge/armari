package docjson

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	doc := &Document{
		Parser:           "docling",
		ParserVersion:    "2.14.0",
		ConfigHash:       "cfg123",
		AttachmentSHA256: strings.Repeat("a", 64),
		Pages: []Page{
			{Index: 0, Label: "i", Width: 612, Height: 792},
			{Index: 1, Label: "1", Width: 612, Height: 792},
		},
		Blocks: []Block{
			{
				ID:   "b1",
				Type: BlockTitle,
				Text: "Sample Paper",
				Spans: []Span{
					RectSpan(0, model.Rect{72, 100, 540, 140}),
				},
			},
			{
				ID:          "b2",
				Type:        BlockHeading,
				Level:       1,
				SectionPath: []string{"1 Introduction"},
				Text:        "1 Introduction",
				Spans:       []Span{PageSpan(0)},
			},
			{
				ID:          "b3",
				Type:        BlockTable,
				SectionPath: []string{"2 Results"},
				Text:        "A B\n1 2",
				Markdown:    "| A | B |\n|---|---|\n| 1 | 2 |",
				Spans:       []Span{RectSpan(1, model.Rect{540, 400, 72, 200})}, // inverted input normalized
			},
		},
	}

	raw, err := Encode(doc)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	got, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if got.Parser != doc.Parser || len(got.Pages) != 2 || len(got.Blocks) != 3 {
		t.Fatalf("round-trip mismatch: got %+v", got)
	}
	if got.Blocks[1].Spans[0].Rect != nil {
		t.Errorf("expected nil rect for PageSpan, got %+v", got.Blocks[1].Spans[0].Rect)
	}
	wantRect := model.Rect{72, 200, 540, 400}
	if got.Blocks[2].Spans[0].Rect == nil || *got.Blocks[2].Spans[0].Rect != wantRect {
		t.Errorf("normalized rect = %v, want %v", got.Blocks[2].Spans[0].Rect, wantRect)
	}

	tmpPath := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(tmpPath, raw, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	fromFile, err := ReadFile(tmpPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if fromFile.AttachmentSHA256 != doc.AttachmentSHA256 {
		t.Errorf("ReadFile sha = %q, want %q", fromFile.AttachmentSHA256, doc.AttachmentSHA256)
	}
}

func TestValidateErrors(t *testing.T) {
	base := func() *Document {
		return &Document{
			Parser:           "builtin",
			ParserVersion:    "1.0.0",
			ConfigHash:       "default",
			AttachmentSHA256: "abc123",
			Pages:            []Page{{Index: 0, Width: 612, Height: 792}},
			Blocks:           []Block{{ID: "b1", Type: BlockParagraph, Text: "hi", Spans: []Span{PageSpan(0)}}},
		}
	}

	cases := []struct {
		name   string
		mutate func(*Document)
	}{
		{"nil doc", func(d *Document) {}},
		{"empty parser", func(d *Document) { d.Parser = "" }},
		{"empty sha256", func(d *Document) { d.AttachmentSHA256 = "  " }},
		{"negative page index", func(d *Document) { d.Pages[0].Index = -1 }},
		{"duplicate page index", func(d *Document) { d.Pages = append(d.Pages, Page{Index: 0, Width: 100, Height: 100}) }},
		{"negative page width", func(d *Document) { d.Pages[0].Width = -10 }},
		{"empty block id", func(d *Document) { d.Blocks[0].ID = "" }},
		{"duplicate block id", func(d *Document) { d.Blocks = append(d.Blocks, Block{ID: "b1", Type: BlockParagraph}) }},
		{"invalid block type", func(d *Document) { d.Blocks[0].Type = "unknown" }},
		{"level on non-heading", func(d *Document) { d.Blocks[0].Level = 1 }},
		{"unknown span page", func(d *Document) { d.Blocks[0].Spans[0].Page = 5 }},
		{"inverted span rect", func(d *Document) {
			r := model.Rect{100, 10, 50, 20}
			d.Blocks[0].Spans[0].Rect = &r
		}},
		{"NaN span rect", func(d *Document) {
			r := model.Rect{math.NaN(), 10, 50, 20}
			d.Blocks[0].Spans[0].Rect = &r
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var doc *Document
			if tc.name != "nil doc" {
				doc = base()
				tc.mutate(doc)
			}
			if err := doc.Validate(); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestFromPDFRectAndRotations(t *testing.T) {
	// CropBox shifted from [0,0]: width=600, height=800
	crop := [4]float64{10, 20, 610, 820}
	// PDF rect near top-left of unrotated cropbox:
	// x in [10+50, 10+250] = [60, 260]; y in [20+700, 20+760] = [720, 780]
	pdfRect := [4]float64{60, 720, 260, 780}

	tests := []struct {
		rot      int
		wantW    float64
		wantH    float64
		wantRect model.Rect
	}{
		{
			rot:      0,
			wantW:    600,
			wantH:    800,
			wantRect: model.Rect{50, 40, 250, 100},
		},
		{
			rot:      90,
			wantW:    800,
			wantH:    600,
			wantRect: model.Rect{700, 50, 760, 250},
		},
		{
			rot:      180,
			wantW:    600,
			wantH:    800,
			wantRect: model.Rect{350, 700, 550, 760},
		},
		{
			rot:      270,
			wantW:    800,
			wantH:    600,
			wantRect: model.Rect{40, 350, 100, 550},
		},
		{
			rot:      -90,
			wantW:    800,
			wantH:    600,
			wantRect: model.Rect{40, 350, 100, 550},
		},
	}

	for _, tc := range tests {
		w, h, err := RotatedPageSize(crop, tc.rot)
		if err != nil {
			t.Fatalf("RotatedPageSize(%d): %v", tc.rot, err)
		}
		if w != tc.wantW || h != tc.wantH {
			t.Errorf("rot=%d size=(%v,%v), want (%v,%v)", tc.rot, w, h, tc.wantW, tc.wantH)
		}

		got, err := FromPDFRect(pdfRect, crop, tc.rot)
		if err != nil {
			t.Fatalf("FromPDFRect(%d): %v", tc.rot, err)
		}
		if got != tc.wantRect {
			t.Errorf("rot=%d rect=%v, want %v", tc.rot, got, tc.wantRect)
		}
	}

	if _, _, err := RotatedPageSize(crop, 45); err == nil {
		t.Error("expected error for non-90 rotation")
	}

	bl := FromBottomLeftRect(72, 324, 540, 382, 792)
	wantBL := model.Rect{72, 410, 540, 468}
	if bl != wantBL {
		t.Errorf("FromBottomLeftRect = %v, want %v", bl, wantBL)
	}

	tlwh := FromTopLeftWH(72, 410, 468, 58)
	if tlwh != wantBL {
		t.Errorf("FromTopLeftWH = %v, want %v", tlwh, wantBL)
	}
}

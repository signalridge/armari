package pdftext

import (
	"context"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/ident"
)

func samplePDFPath(t *testing.T) string {
	t.Helper()
	return "../../../testdata/pdf/sample_paper.pdf"
}

func TestExtractorsOnSamplePDF(t *testing.T) {
	ctx := context.Background()
	path := samplePDFPath(t)

	pdfiumExt, err := NewPDFiumExtractor(ctx)
	if err != nil {
		t.Fatalf("NewPDFiumExtractor: %v", err)
	}
	defer func() {
		if err := pdfiumExt.Close(); err != nil {
			t.Errorf("PDFiumExtractor.Close: %v", err)
		}
	}()

	ledongExt := NewLedongthucExtractor()

	backends := []struct {
		name string
		ext  Extractor
		meta MetadataExtractor
	}{
		{name: "pdfium", ext: pdfiumExt, meta: pdfiumExt},
		{name: "ledongthuc", ext: ledongExt, meta: ledongExt},
	}

	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			count, err := b.ext.PageCount(ctx, path)
			if err != nil {
				t.Fatalf("PageCount: %v", err)
			}
			if count != 2 {
				t.Fatalf("PageCount = %d, want 2", count)
			}

			firstOnly, err := b.ext.ExtractPages(ctx, path, 1)
			if err != nil {
				t.Fatalf("ExtractPages(1): %v", err)
			}
			if len(firstOnly) != 1 {
				t.Fatalf("len(ExtractPages(1)) = %d, want 1", len(firstOnly))
			}

			allPages, err := b.ext.ExtractPages(ctx, path, 0)
			if err != nil {
				t.Fatalf("ExtractPages(0): %v", err)
			}
			if len(allPages) != 2 {
				t.Fatalf("len(ExtractPages(0)) = %d, want 2", len(allPages))
			}

			p1 := allPages[0]
			if p1.Number != 1 {
				t.Errorf("p1.Number = %d, want 1", p1.Number)
			}
			if len(p1.Lines) == 0 {
				t.Fatalf("p1.Lines is empty")
			}

			dois := ident.FindDOIs(p1.Text)
			if len(dois) != 1 || dois[0] != "10.1145/3442188.3445922" {
				t.Errorf("FindDOIs(p1.Text) = %v, want [10.1145/3442188.3445922] (text=%q)", dois, p1.Text)
			}

			arxivs := ident.FindArXivIDs(p1.Text)
			if len(arxivs) != 1 || arxivs[0].ID != "2401.12345" || arxivs[0].Version != "v2" {
				t.Errorf("FindArXivIDs(p1.Text) = %+v, want ID=2401.12345 Version=v2 (text=%q)", arxivs, p1.Text)
			}

			gotTitle := GuessTitle(p1)
			wantTitle := "Efficient Pure-Go Extraction of Academic Identifiers from PDFs"
			if gotTitle != wantTitle {
				t.Errorf("GuessTitle() = %q, want %q\nlines: %+v", gotTitle, wantTitle, p1.Lines)
			}

			if !strings.Contains(allPages[1].Text, "10.5555/3295222.3295349") {
				t.Errorf("page 2 text missing expected DOI: %q", allPages[1].Text)
			}

			meta, err := b.meta.ExtractMetadata(ctx, path)
			if err != nil {
				t.Fatalf("ExtractMetadata: %v", err)
			}
			if meta.Title != wantTitle {
				t.Errorf("meta.Title = %q, want %q", meta.Title, wantTitle)
			}
			if meta.Subject != "arXiv:2401.12345v2" {
				t.Errorf("meta.Subject = %q, want arXiv:2401.12345v2", meta.Subject)
			}
		})
	}

	// Verify nonexistent path error and handle reuse/Inspect on the same warmed PDFium pool.
	t.Run("pdfium_nonexistent_and_handle_reuse", func(t *testing.T) {
		if _, err := pdfiumExt.PageCount(ctx, "/nonexistent/file.pdf"); err == nil {
			t.Fatal("expected error for nonexistent PDF in pdfium")
		}
		if _, err := ledongExt.PageCount(ctx, "/nonexistent/file.pdf"); err == nil {
			t.Fatal("expected error for nonexistent PDF in ledongthuc")
		}

		res, err := pdfiumExt.Inspect(ctx, path, 1)
		if err != nil {
			t.Fatalf("pdfium Inspect: %v", err)
		}
		if res.PageCount != 2 || len(res.Pages) != 1 {
			t.Fatalf("Inspect PageCount=%d len(Pages)=%d, want 2 and 1", res.PageCount, len(res.Pages))
		}
		if res.Metadata.Subject != "arXiv:2401.12345v2" {
			t.Errorf("Inspect Metadata.Subject = %q, want arXiv:2401.12345v2", res.Metadata.Subject)
		}

		p1, err := pdfiumExt.ExtractPages(ctx, path, 1)
		if err != nil {
			t.Fatalf("pdfium ExtractPages: %v", err)
		}
		cnt, err := pdfiumExt.PageCount(ctx, path)
		if err != nil {
			t.Fatalf("pdfium PageCount: %v", err)
		}
		meta, err := pdfiumExt.ExtractMetadata(ctx, path)
		if err != nil {
			t.Fatalf("pdfium ExtractMetadata: %v", err)
		}
		if cnt != 2 || len(p1) != 1 || meta.Title != res.Metadata.Title {
			t.Fatalf("PDFium results mismatch: cnt=%d len=%d meta=%+v", cnt, len(p1), meta)
		}

		lRes, err := ledongExt.Inspect(ctx, path, 1)
		if err != nil {
			t.Fatalf("ledongthuc Inspect: %v", err)
		}
		if lRes.PageCount != 2 || len(lRes.Pages) != 1 || lRes.Metadata.Subject != "arXiv:2401.12345v2" {
			t.Fatalf("ledongthuc Inspect unexpected: %+v", lRes)
		}
	})
}

func TestGuessTitle(t *testing.T) {
	tests := []struct {
		name string
		page Page
		want string
	}{
		{
			name: "empty page",
			page: Page{Number: 1},
			want: "",
		},
		{
			name: "excludes conference header, arxiv watermark, and article badge",
			page: Page{
				Number: 1,
				Width:  612,
				Height: 792,
				Lines: []Line{
					{Text: "Published as a conference paper at ICLR 2024", FontSize: 10, Rect: Rect{Left: 72, Bottom: 755, Right: 400, Top: 765}},
					{Text: "RESEARCH ARTICLE", FontSize: 20, Rect: Rect{Left: 72, Bottom: 730, Right: 220, Top: 750}},
					{Text: "arXiv:2401.12345v2 [cs.LG] 20 Jan 2024", FontSize: 18, Rect: Rect{Left: 20, Bottom: 200, Right: 35, Top: 500}},
					{Text: "Attention Is All You Need*", FontSize: 17, Rect: Rect{Left: 72, Bottom: 680, Right: 480, Top: 697}},
					{Text: "Ashish Vaswani, Noam Shazeer", FontSize: 11, Rect: Rect{Left: 72, Bottom: 640, Right: 400, Top: 651}},
				},
			},
			want: "Attention Is All You Need",
		},
		{
			name: "multi-line title with hyphenation and drop cap below",
			page: Page{
				Number: 1,
				Width:  612,
				Height: 792,
				Lines: []Line{
					{Text: "CVPR 2023", FontSize: 18, Rect: Rect{Left: 72, Bottom: 740, Right: 180, Top: 758}},
					{Text: "Self-", FontSize: 16, Rect: Rect{Left: 72, Bottom: 700, Right: 120, Top: 716}},
					{Text: "Supervised Learning at Scale", FontSize: 16, Rect: Rect{Left: 72, Bottom: 680, Right: 380, Top: 696}},
					{Text: "I", FontSize: 28, Rect: Rect{Left: 72, Bottom: 500, Right: 85, Top: 528}},
					{Text: "1 Introduction", FontSize: 16, Rect: Rect{Left: 72, Bottom: 460, Right: 200, Top: 476}},
				},
			},
			want: "Self-Supervised Learning at Scale",
		},
		{
			name: "excludes footer copyright in large font",
			page: Page{
				Number: 1,
				Width:  612,
				Height: 792,
				Lines: []Line{
					{Text: "Deep Residual Learning for Image Recognition", FontSize: 15, Rect: Rect{Left: 72, Bottom: 690, Right: 480, Top: 705}},
					{Text: "978-1-4673-8851-1/16/$31.00 ©2016 IEEE", FontSize: 18, Rect: Rect{Left: 72, Bottom: 40, Right: 400, Top: 58}},
				},
			},
			want: "Deep Residual Learning for Image Recognition",
		},
		{
			name: "drop cap digit does not merge with body line",
			page: Page{
				Number: 1,
				Width:  612,
				Height: 792,
				Lines: mergeSpansToLines([]Line{
					{Text: "MicroSDF: Hybrid Neural SDFs", FontSize: 17.9, Rect: Rect{Left: 100, Bottom: 715, Right: 500, Top: 732}},
					{Text: "3", FontSize: 28.7, Rect: Rect{Left: 49, Bottom: 286, Right: 62, Top: 306}},
					{Text: "D surface reconstruction aims to recover", FontSize: 9.0, Rect: Rect{Left: 64, Bottom: 297, Right: 300, Top: 306}},
				}),
			},
			want: "MicroSDF: Hybrid Neural SDFs",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := GuessTitle(tc.page)
			if got != tc.want {
				t.Fatalf("GuessTitle() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMergeExtractedSpans_SmallCapsAndNumericTokens(t *testing.T) {
	// Reproduces ViT (arXiv:2010.11929) small-caps title spans where:
	// - "WORTH" (13.77pt) + SpaceBefore + "16" (17.22pt) must keep the space (not treated as footnote marker)
	// - "16" + "X" + "16" (no space, 3.01pt gap) must stay "16X16"
	// - "WORDS" + ":" (no space, 3.14pt gap) must stay "WORDS:"
	// - "S" (17.22pt) + "CALE" (13.77pt, no space, 2.36pt gap) must stay "SCALE"
	spans := []extractedSpan{
		{Line: Line{Text: "AN", FontSize: 17.22, Rect: Rect{Left: 108.69, Bottom: 698.31, Right: 131.46, Top: 710.05}}, HasSpaceInfo: true},
		{Line: Line{Text: "IMAGE IS", FontSize: 13.77, Rect: Rect{Left: 137.13, Bottom: 698.27, Right: 203.32, Top: 709.85}}, SpaceBefore: true, HasSpaceInfo: true},
		{Line: Line{Text: "W", FontSize: 17.22, Rect: Rect{Left: 209.45, Bottom: 698.28, Right: 225.41, Top: 709.85}}, SpaceBefore: true, HasSpaceInfo: true},
		{Line: Line{Text: "ORTH", FontSize: 13.77, Rect: Rect{Left: 226.79, Bottom: 698.27, Right: 265.26, Top: 707.76}}, SpaceBefore: false, HasSpaceInfo: true},
		{Line: Line{Text: "16", FontSize: 17.22, Rect: Rect{Left: 272.59, Bottom: 698.23, Right: 288.21, Top: 710.22}}, SpaceBefore: true, HasSpaceInfo: true},
		{Line: Line{Text: "X", FontSize: 13.77, Rect: Rect{Left: 289.76, Bottom: 698.45, Right: 299.32, Top: 707.57}}, SpaceBefore: false, HasSpaceInfo: true},
		{Line: Line{Text: "16 W", FontSize: 17.22, Rect: Rect{Left: 302.33, Bottom: 698.23, Right: 339.70, Top: 710.22}}, SpaceBefore: false, HasSpaceInfo: true},
		{Line: Line{Text: "ORDS", FontSize: 13.77, Rect: Rect{Left: 341.08, Bottom: 698.27, Right: 379.00, Top: 707.76}}, SpaceBefore: false, HasSpaceInfo: true},
		{Line: Line{Text: ":", FontSize: 17.22, Rect: Rect{Left: 382.14, Bottom: 698.28, Right: 384.05, Top: 706.35}}, SpaceBefore: false, HasSpaceInfo: true},
		{Line: Line{Text: "TRANSFORMERS FOR IMAGE RECOGNITION AT", FontSize: 17.22, Rect: Rect{Left: 108.72, Bottom: 678.34, Right: 449.38, Top: 689.92}}, HasSpaceInfo: true},
		{Line: Line{Text: "S", FontSize: 17.22, Rect: Rect{Left: 455.37, Bottom: 678.30, Right: 463.10, Top: 690.16}}, SpaceBefore: true, HasSpaceInfo: true},
		{Line: Line{Text: "CALE", FontSize: 13.77, Rect: Rect{Left: 465.46, Bottom: 678.34, Right: 503.39, Top: 687.83}}, SpaceBefore: false, HasSpaceInfo: true},
	}
	lines := mergeExtractedSpans(spans)
	if len(lines) != 2 {
		t.Fatalf("len(lines) = %d, want 2: %+v", len(lines), lines)
	}
	if lines[0].Text != "AN IMAGE IS WORTH 16X16 WORDS:" {
		t.Errorf("lines[0].Text = %q, want %q", lines[0].Text, "AN IMAGE IS WORTH 16X16 WORDS:")
	}
	if lines[1].Text != "TRANSFORMERS FOR IMAGE RECOGNITION AT SCALE" {
		t.Errorf("lines[1].Text = %q, want %q", lines[1].Text, "TRANSFORMERS FOR IMAGE RECOGNITION AT SCALE")
	}

	gotTitle := GuessTitle(Page{Number: 1, Width: 612, Height: 792, Lines: lines})
	wantTitle := "An Image Is Worth 16x16 Words: Transformers for Image Recognition at Scale"
	if gotTitle != wantTitle {
		t.Errorf("GuessTitle() = %q, want %q", gotTitle, wantTitle)
	}
}

func TestNormalizeTitleText_AllCapsAndSpacing(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   "AN IMAGE IS WORTH 16X16 WORDS : TRANSFORMERS FOR IMAGE RECOGNITION AT S C A L E",
			want: "An Image Is Worth 16x16 Words: Transformers for Image Recognition at Scale",
		},
		{
			in:   "AN IMAGE AT S C A L E : A SURVEY",
			want: "An Image at Scale: A Survey",
		},
		{
			in:   "自然语言处理: 基于BERT与GPT的NLP模型",
			want: "自然语言处理: 基于BERT与GPT的NLP模型",
		},
		{
			in:   "计算机视觉 目标检测综述: 从R-CNN到DETR的演进",
			want: "计算机视觉 目标检测综述: 从R-CNN到DETR的演进",
		},
		{
			in:   "图像识别研究: 基于CNN与TRANSFORMER的特征提取",
			want: "图像识别研究: 基于CNN与TRANSFORMER的特征提取",
		},
		{
			in:   "中文 BERT 与 ELECTRA 预训练模型评估",
			want: "中文 BERT 与 ELECTRA 预训练模型评估",
		},
		{
			in:   "BERT : PRE-TRAINING OF DEEP BIDIRECTIONAL TRANSFORMERS FOR NLP",
			want: "BERT: Pre-Training of Deep Bidirectional Transformers for NLP",
		},
		{
			in:   "THE ERA OF 1-BIT LLMS: ALL LARGE LANGUAGE MODELS ARE IN 1.58 BITS",
			want: "The Era of 1-bit LLMs: All Large Language Models Are in 1.58 Bits",
		},
		{
			in:   "GPT-4",
			want: "GPT-4",
		},
	}
	for _, tc := range cases {
		if got := NormalizeTitleText(tc.in); got != tc.want {
			t.Errorf("NormalizeTitleText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseXMPPacket(t *testing.T) {
	raw := []byte(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
  <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
    <rdf:Description rdf:about=""
      xmlns:dc="http://purl.org/dc/elements/1.1/"
      xmlns:prism="http://prismstandard.org/namespaces/basic/2.0/"
      prism:doi="10.1145/3442188.3445922">
      <dc:title><rdf:Alt><rdf:li xml:lang="x-default">An Image is Worth 16x16 Words</rdf:li></rdf:Alt></dc:title>
      <dc:creator><rdf:Seq><rdf:li>Alexey Dosovitskiy</rdf:li><rdf:li>Lucas Beyer</rdf:li></rdf:Seq></dc:creator>
      <dc:identifier>arXiv:2010.11929v2</dc:identifier>
    </rdf:Description>
  </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`)
	xmp := parseXMPPacket(raw)
	if xmp == nil {
		t.Fatal("parseXMPPacket returned nil")
	}
	if xmp.Title != "An Image is Worth 16x16 Words" {
		t.Errorf("Title = %q", xmp.Title)
	}
	if xmp.DOI != "10.1145/3442188.3445922" {
		t.Errorf("DOI = %q", xmp.DOI)
	}
	if len(xmp.Authors) != 2 || xmp.Authors[0] != "Alexey Dosovitskiy" || xmp.Authors[1] != "Lucas Beyer" {
		t.Errorf("Authors = %v", xmp.Authors)
	}
	if len(xmp.Identifiers) < 2 {
		t.Errorf("Identifiers = %v", xmp.Identifiers)
	}

	// Catalog xmp:CreateDate (PDF generation timestamp) must be ignored so it
	// does not masquerade as the paper's publication year.
	createOnly := parseXMPPacket([]byte(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
  <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
    <rdf:Description rdf:about=""
      xmlns:xmp="http://ns.adobe.com/xap/1.0/">
      <xmp:CreateDate>2023-08-01T12:00:00Z</xmp:CreateDate>
    </rdf:Description>
  </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`))
	if createOnly != nil && createOnly.Date != "" {
		t.Errorf("parseXMPPacket captured xmp:CreateDate into Date = %q, want empty", createOnly.Date)
	}

	// Genuine publication date (dc:date / prism:publicationDate) is kept while xmp:CreateDate is ignored.
	withPubDate := parseXMPPacket([]byte(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
  <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
    <rdf:Description rdf:about=""
      xmlns:xmp="http://ns.adobe.com/xap/1.0/"
      xmlns:dc="http://purl.org/dc/elements/1.1/"
      xmlns:prism="http://prismstandard.org/namespaces/basic/2.0/"
      prism:publicationDate="2016-06-27">
      <xmp:CreateDate>2024-02-15T09:30:00Z</xmp:CreateDate>
      <dc:date>2016</dc:date>
    </rdf:Description>
  </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`))
	if withPubDate == nil || !strings.HasPrefix(withPubDate.Date, "2016") {
		t.Errorf("parseXMPPacket with prism:publicationDate/dc:date = %+v, want 2016*", withPubDate)
	}
}

package chunk

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

var updateGolden = flag.Bool("update", false, "update golden files")

func TestSplitDocumentGolden(t *testing.T) {
	sha := strings.Repeat("e", 64)

	structuredDoc := &docjson.Document{
		Parser:           "docling",
		ParserVersion:    "2.14.0",
		ConfigHash:       "default",
		AttachmentSHA256: sha,
		Pages: []docjson.Page{
			{Index: 0, Label: "1", Width: 612, Height: 792},
			{Index: 1, Label: "2", Width: 612, Height: 792},
		},
		Blocks: []docjson.Block{
			{
				ID:    "b1",
				Type:  docjson.BlockTitle,
				Text:  "Contrastive Learning for Tabular Data",
				Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 60, 540, 96})},
			},
			{
				ID:          "b2",
				Type:        docjson.BlockHeading,
				Level:       1,
				SectionPath: []string{"1 Introduction"},
				Text:        "1 Introduction",
				Spans:       []docjson.Span{docjson.RectSpan(0, model.Rect{72, 120, 250, 140})},
			},
			{
				ID:          "b3",
				Type:        docjson.BlockParagraph,
				SectionPath: []string{"1 Introduction"},
				Text:        repeatSentence("Self-supervised contrastive representation learning aligns augmented views of tabular samples.", 18),
				Spans:       []docjson.Span{docjson.RectSpan(0, model.Rect{72, 148, 540, 320})},
			},
			{
				ID:          "b4",
				Type:        docjson.BlockParagraph,
				SectionPath: []string{"1 Introduction"},
				Text:        repeatSentence("Random feature corruption serves as an effective pretext task without domain augmentations.", 18),
				Spans:       []docjson.Span{docjson.RectSpan(0, model.Rect{72, 330, 540, 510})},
			},
			{
				ID:          "b5",
				Type:        docjson.BlockHeading,
				Level:       2,
				SectionPath: []string{"2 Method", "2.1 Loss"},
				Text:        "2.1 Loss",
				Spans:       []docjson.Span{docjson.RectSpan(1, model.Rect{72, 72, 200, 90})},
			},
			{
				ID:          "b6",
				Type:        docjson.BlockParagraph,
				SectionPath: []string{"2 Method", "2.1 Loss"},
				Text:        "对比学习通过拉近正样本对并推远负样本对来优化表示空间。该方法在低资源场景中同样有效。",
				Spans:       []docjson.Span{docjson.RectSpan(1, model.Rect{72, 98, 540, 150})},
			},
			{
				ID:          "b7",
				Type:        docjson.BlockEquation,
				SectionPath: []string{"2 Method", "2.1 Loss"},
				Text:        "L = -log(exp(sim(z_i, z_j)/tau) / sum_k exp(sim(z_i, z_k)/tau))",
				Markdown:    "$$\\mathcal{L} = -\\log \\frac{\\exp(\\text{sim}(z_i, z_j)/\\tau)}{\\sum_k \\exp(\\text{sim}(z_i, z_k)/\\tau)}$$",
				Spans:       []docjson.Span{docjson.RectSpan(1, model.Rect{120, 160, 480, 195})},
			},
			{
				ID:          "b8",
				Type:        docjson.BlockTable,
				SectionPath: []string{"2 Method", "2.1 Loss"},
				Text:        "Method Acc\nSCARF 84.2",
				Markdown:    "| Method | Acc |\n|---|---|\n| SCARF | 84.2 |",
				Spans:       []docjson.Span{docjson.RectSpan(1, model.Rect{72, 210, 540, 290})},
			},
			{
				ID:          "b9",
				Type:        docjson.BlockCaption,
				SectionPath: []string{"2 Method", "2.1 Loss"},
				Text:        "Table 1: Downstream classification accuracy.",
				Spans:       []docjson.Span{docjson.RectSpan(1, model.Rect{72, 294, 540, 312})},
			},
			{
				ID:          "b10",
				Type:        docjson.BlockReference,
				SectionPath: []string{"References"},
				Text:        "[1] Bahri et al. SCARF: Self-Supervised Contrastive Learning using Random Feature Corruption.",
				Spans:       []docjson.Span{docjson.PageSpan(1)},
			},
		},
	}

	unstructuredDoc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "1.0.0",
		ConfigHash:       "default",
		AttachmentSHA256: sha,
		Pages: []docjson.Page{
			{Index: 0, Label: "1", Width: 612, Height: 792},
			{Index: 1, Label: "2", Width: 612, Height: 792},
		},
		Blocks: []docjson.Block{
			{ID: "p0-b0", Type: docjson.BlockParagraph, Text: "Page zero paragraph one.", Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "p0-b1", Type: docjson.BlockParagraph, Text: "Page zero paragraph two.", Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "p1-b0", Type: docjson.BlockParagraph, Text: "Page one paragraph one.", Spans: []docjson.Span{docjson.PageSpan(1)}},
		},
	}

	cases := []struct {
		name string
		doc  *docjson.Document
	}{
		{name: "structured_multimodal", doc: structuredDoc},
		{name: "unstructured_builtin_per_page", doc: unstructuredDoc},
	}

	var b strings.Builder
	for _, tc := range cases {
		items, err := SplitDocument(tc.doc, Options{})
		if err != nil {
			t.Fatalf("SplitDocument(%s): %v", tc.name, err)
		}
		fmt.Fprintf(&b, "=== %s (chunks=%d) ===\n", tc.name, len(items))
		for _, it := range items {
			ps, pe := -1, -1
			if it.PageStart != nil {
				ps = *it.PageStart
			}
			if it.PageEnd != nil {
				pe = *it.PageEnd
			}
			fmt.Fprintf(&b, "[%d] kind=%s section=%q pages=%d..%d rects=%d tokens=%d\n%s\n---\n",
				it.Ordinal, it.Kind, it.SectionPath, ps, pe, len(it.Spans), it.TokenCount, it.Text)
		}
		b.WriteByte('\n')
	}

	goldenPath := filepath.Join("testdata", "chunks.golden")
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
			t.Fatalf("mkdir testdata: %v", err)
		}
		if err := os.WriteFile(goldenPath, []byte(b.String()), 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
		return
	}

	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden %s (run with -update to create): %v", goldenPath, err)
	}
	if got := b.String(); got != string(want) {
		t.Fatalf("golden mismatch:\n--- GOT ---\n%s\n--- WANT ---\n%s", got, string(want))
	}
}

func repeatSentence(sentence string, n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = sentence
	}
	return strings.Join(parts, " ")
}

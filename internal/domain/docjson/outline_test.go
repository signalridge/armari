package docjson

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestBuildTextAndOutline_SectionsTablesRefsAndFallback(t *testing.T) {
	doc := &Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		ConfigHash:       "abc",
		AttachmentSHA256: "sha1",
		Pages: []Page{
			{Index: 0, Label: "i", Width: 612, Height: 792},
			{Index: 1, Label: "1", Width: 612, Height: 792},
		},
		Blocks: []Block{
			{
				ID:    "b0",
				Type:  BlockTitle,
				Text:  "Test Paper Title",
				Spans: []Span{RectSpan(0, model.Rect{72, 60, 500, 90})},
			},
			{
				ID:          "b1",
				Type:        BlockHeading,
				Level:       1,
				SectionPath: []string{"1 Introduction"},
				Text:        "1 Introduction",
				Spans:       []Span{RectSpan(0, model.Rect{72, 120, 260, 138})},
			},
			{
				ID:          "b2",
				Type:        BlockParagraph,
				SectionPath: []string{"1 Introduction"},
				Text:        "We study scalable speech generation with residual vector quantization.",
				Spans:       []Span{RectSpan(0, model.Rect{72, 150, 540, 190})},
			},
			{
				ID:          "b3",
				Type:        BlockHeading,
				Level:       2,
				SectionPath: []string{"1 Introduction", "1.1 Results"},
				Text:        "1.1 Results",
				Spans:       []Span{RectSpan(1, model.Rect{72, 80, 220, 96})},
			},
			{
				ID:          "b4",
				Type:        BlockTable,
				SectionPath: []string{"1 Introduction", "1.1 Results"},
				Text:        "Method\tWER\nOurs\t2.1",
				Markdown:    "| Method | WER |\n| --- | --- |\n| Ours | 2.1 |",
				Spans:       []Span{RectSpan(1, model.Rect{72, 120, 500, 200})},
			},
			{
				ID:          "b5",
				Type:        BlockReference,
				SectionPath: []string{"References"},
				Text:        "[1] Vaswani et al. Attention Is All You Need. NeurIPS 2017.",
				Spans:       []Span{RectSpan(1, model.Rect{72, 500, 540, 540})},
			},
		},
	}

	built := BuildTextAndOutline(doc)
	if len(built.Outline.Pages) != 2 || built.Outline.Pages[0].Label != "i" || built.Outline.Pages[1].Label != "1" {
		t.Fatalf("outline pages = %+v, want labels [i, 1]", built.Outline.Pages)
	}
	if len(built.Outline.Tables) != 1 || built.Outline.Tables[0].ID != "t01" || built.Outline.Tables[0].Page != 1 {
		t.Fatalf("outline tables = %+v, want single table t01 on page 1", built.Outline.Tables)
	}
	if built.BodyHash == "" {
		t.Fatal("expected non-empty BodyHash")
	}

	// Verify off/len slices point cleanly into built.Text and refs node is marked kind="refs".
	var sawIntro, sawSub, sawRefs bool
	var introID string
	for _, n := range built.Outline.Nodes {
		if n.Off < 0 || n.Len < 0 || n.Off+n.Len > len(built.Text) {
			t.Fatalf("node %s invalid byte slice [%d:%d] for text len %d", n.ID, n.Off, n.Off+n.Len, len(built.Text))
		}
		if n.Hash == "" {
			t.Errorf("node %s has empty hash", n.ID)
		}
		switch n.Title {
		case "1 Introduction":
			sawIntro = true
			introID = n.ID
			if n.Kind != OutlineKindSection || n.Level != 1 {
				t.Errorf("intro node = %+v", n)
			}
		case "1.1 Results":
			sawSub = true
			if n.Parent != introID || n.Level != 2 {
				t.Errorf("sub node parent=%q want %q, level=%d", n.Parent, introID, n.Level)
			}
		default:
			if n.Kind == OutlineKindRefs {
				sawRefs = true
			}
		}
	}
	if !sawIntro || !sawSub || !sawRefs {
		t.Fatalf("missing expected outline nodes: intro=%v sub=%v refs=%v (nodes=%+v)", sawIntro, sawSub, sawRefs, built.Outline.Nodes)
	}

	// BodyHash must be invariant to reference changes.
	doc2 := *doc
	doc2.Blocks = append([]Block(nil), doc.Blocks...)
	doc2.Blocks[len(doc2.Blocks)-1].Text = "[1] Different reference text 2025."
	built2 := BuildTextAndOutline(&doc2)
	if built2.BodyHash != built.BodyHash {
		t.Errorf("BodyHash changed when only references changed: %s vs %s", built.BodyHash, built2.BodyHash)
	}

	// Heading-less document degrades cleanly to one kind="page" node per page.
	flatDoc := &Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		AttachmentSHA256: "sha2",
		Pages:            []Page{{Index: 0, Label: "1"}, {Index: 1, Label: "2"}},
		Blocks: []Block{
			{ID: "p0", Type: BlockParagraph, Text: "Page one text.", Spans: []Span{PageSpan(0)}},
			{ID: "p1", Type: BlockParagraph, Text: "Page two text.", Spans: []Span{PageSpan(1)}},
		},
	}
	flatBuilt := BuildTextAndOutline(flatDoc)
	if len(flatBuilt.Outline.Nodes) != 2 || flatBuilt.Outline.Nodes[0].Kind != OutlineKindPage || flatBuilt.Outline.Nodes[1].Kind != OutlineKindPage {
		t.Fatalf("flat doc outline nodes = %+v, want 2 page nodes", flatBuilt.Outline.Nodes)
	}
}

func TestBuildTextAndOutline_ReferencesDoNotSwallowAppendixOrBackMatter(t *testing.T) {
	doc := &Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		AttachmentSHA256: "sha-appx",
		Pages:            []Page{{Index: 0, Label: "1"}, {Index: 1, Label: "2"}},
		Blocks: []Block{
			{ID: "h1", Type: BlockHeading, Level: 1, Text: "1 Intro", Spans: []Span{PageSpan(0)}},
			{ID: "p1", Type: BlockParagraph, Text: "Intro body.", Spans: []Span{PageSpan(0)}},
			{ID: "r1", Type: BlockReference, Text: "[1] Ref One 2024.", Spans: []Span{PageSpan(0)}},
			{ID: "h2", Type: BlockHeading, Level: 2, Text: "A.1 Proof Details", Spans: []Span{PageSpan(1)}},
			{ID: "p2", Type: BlockParagraph, Text: "Appendix theorem proof body.", Spans: []Span{PageSpan(1)}},
		},
	}
	built := BuildTextAndOutline(doc)
	var refsNode, appxNode *OutlineNode
	for i := range built.Outline.Nodes {
		n := &built.Outline.Nodes[i]
		if n.Kind == OutlineKindRefs {
			refsNode = n
		}
		if n.Title == "A.1 Proof Details" {
			appxNode = n
		}
	}
	if refsNode == nil || appxNode == nil {
		t.Fatalf("expected both refs and appendix nodes, got %+v", built.Outline.Nodes)
	}
	if appxNode.Parent == refsNode.ID {
		t.Fatalf("appendix heading (level=2) was parented under References (%+v)", appxNode)
	}
	if refsNode.Off+refsNode.Len > appxNode.Off {
		t.Fatalf("References span [%d,%d) swallowed appendix at %d", refsNode.Off, refsNode.Off+refsNode.Len, appxNode.Off)
	}

	// Non-heading block immediately after References must also leave References.
	doc2 := &Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		AttachmentSHA256: "sha-bm",
		Pages:            []Page{{Index: 0, Label: "1"}},
		Blocks: []Block{
			{ID: "h1", Type: BlockHeading, Level: 1, Text: "1 Intro", Spans: []Span{PageSpan(0)}},
			{ID: "r1", Type: BlockReference, Text: "[1] Ref One.", Spans: []Span{PageSpan(0)}},
			{ID: "p2", Type: BlockParagraph, Text: "Post-reference supplementary note.", Spans: []Span{PageSpan(0)}},
		},
	}
	built2 := BuildTextAndOutline(doc2)
	for _, n := range built2.Outline.Nodes {
		if n.Kind == OutlineKindRefs {
			refsSlice := built2.Text[n.Off : n.Off+n.Len]
			if refsSlice != "[1] Ref One." {
				t.Fatalf("References swallowed non-heading post-ref block: %q", refsSlice)
			}
		}
	}
}

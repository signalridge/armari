package search_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
)

func TestSearchV2_NearNeedleRecallHeadingDiscountAndRefExclusion(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Scattered paper: mentions "bitwise" at page 0 and "quantizer" 400 words later on page 8,
	// plus both terms inside References (which must be excluded from FTS & L2).
	filler := strings.Repeat("background filler analysis experiment context ", 55)
	insertPaper(t, db, seedPaper{id: "p-scatter", seq: 1, title: "Long Survey Paper", addedAt: 2000})
	insertPaperDocBlocks(t, db, "p-scatter", "att-scatter", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Introduction", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "We briefly mention bitwise encoding here. " + filler, Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: filler, Spans: []docjson.Span{{Page: 3}}},
		{Type: docjson.BlockParagraph, Text: "Later in the appendix we mention quantizer stability.", Spans: []docjson.Span{{Page: 7}}},
		{Type: docjson.BlockReference, Text: "[1] Bitwise quantizer error correction benchmark reference.", Spans: []docjson.Span{{Page: 9}}},
	})

	// Needle paper: mentions "bitwise quantizer" together in one paragraph in Section 7.
	insertPaper(t, db, seedPaper{id: "p-needle", seq: 2, title: "Visual Generation Study", addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-needle", "att-needle", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Overview", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: filler, Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockHeading, Level: 1, Text: "7 Bitwise Quantizer", Spans: []docjson.Span{{Page: 6}}},
		{Type: docjson.BlockParagraph, Text: "Our bitwise quantizer applies self-correction by flipping random bits during training.", Spans: []docjson.Span{{Page: 6}}},
	})

	// Ref-only paper: target terms appear ONLY in References -> must NOT match.
	insertPaper(t, db, seedPaper{id: "p-refonly", seq: 3, title: "Unrelated Paper", addedAt: 3000})
	insertPaperDocBlocks(t, db, "p-refonly", "att-refonly", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Pure acoustic modeling without discrete tokens.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockReference, Text: "[9] Infinity bitwise quantizer reference entry.", Spans: []docjson.Span{{Page: 5}}},
	})

	s, err := search.New(db, search.Options{L2Workers: 4, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           "bitwise quantizer",
		DisableSemantic: true,
	})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("expected 2 hits (ref-only excluded), got %d: %+v", len(res.Hits), res.Hits)
	}
	if res.Hits[0].PaperID != "p-needle" {
		t.Fatalf("expected p-needle ranked #1 via NEAR+L2, got %s (#2=%s)", res.Hits[0].PaperID, res.Hits[1].PaperID)
	}
	// Heading discount (0.5) should promote the body paragraph over the bare heading on page 6.
	if len(res.Hits[0].Snippets) == 0 || !strings.Contains(res.Hits[0].Snippets[0].Text, "self-correction") {
		t.Fatalf("expected body paragraph snippet first (heading discounted), got %+v", res.Hits[0].Snippets)
	}
}

func TestSearchV2_TrashedAndPrivateNeverOccupyBodyFTSSlots(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Seed 5 private/trashed papers with very high term frequency for "spectroscopy".
	for i := 1; i <= 5; i++ {
		pid := fmt.Sprintf("hidden-%d", i)
		p := seedPaper{
			id:      pid,
			seq:     int64(i),
			title:   fmt.Sprintf("Hidden %d", i),
			addedAt: int64(5000 + i),
		}
		if i%2 == 0 {
			p.private = true
		} else {
			p.deletedAt = int64Ptr(99999)
		}
		insertPaper(t, db, p)
		insertPaperDocBlocks(t, db, pid, "att-"+pid, []docjson.Block{
			{Type: docjson.BlockParagraph, Text: strings.Repeat("raman spectroscopy ", 25), Spans: []docjson.Span{{Page: 0}}},
		})
	}

	// Single public visible paper with 1 occurrence.
	insertPaper(t, db, seedPaper{id: "public-ok", seq: 6, title: "Visible Chemistry", addedAt: 1000})
	insertPaperDocBlocks(t, db, "public-ok", "att-public-ok", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "We use raman spectroscopy once in section three.", Spans: []docjson.Span{{Page: 2}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Unfiltered query (no metadata filter) with ExcludePrivate=true must still
	// filter deleted_at IS NULL and private = 0 inside body-AND & body-NEAR!
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           "raman spectroscopy",
		ExcludePrivate:  true,
		DisableSemantic: true,
		Limit:           1,
	})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if res.Total != 1 || len(res.Hits) != 1 || res.Hits[0].PaperID != "public-ok" {
		t.Fatalf("expected only [public-ok] total=1, got total=%d hits=%+v", res.Total, res.Hits)
	}
}

func TestSearchV2_ForestModeAncestorClosureAndSnippets(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{
		id: "p-tree", seq: 1, title: "Hierarchical Speech Codec",
		citationKey: "codec2026", extra: `{"citation_count": 77}`, addedAt: 1000,
	})
	rectLeaf := model.Rect{72, 220, 520, 260}
	insertPaperDocBlocks(t, db, "p-tree", "att-tree", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Method", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "General overview of our framework.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockHeading, Level: 2, Text: "1.1 Residual Quantizer", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockParagraph, Text: "High-level codebook hierarchy description.", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockHeading, Level: 3, Text: "1.1.1 Suffix Lattice Training", Spans: []docjson.Span{{Page: 2}}},
		{Type: docjson.BlockParagraph, Text: "We compute lattice supervision over valid acoustic suffixes under first-code perturbation.", Spans: []docjson.Span{{Page: 2, Rect: &rectLeaf}}},
		{Type: docjson.BlockHeading, Level: 1, Text: "2 Experiments", Spans: []docjson.Span{{Page: 4}}},
		{Type: docjson.BlockParagraph, Text: "Evaluation on LibriSpeech clean and other splits.", Spans: []docjson.Span{{Page: 4}}},
		{Type: docjson.BlockReference, Text: "[1] Acoustic lattice reference.", Spans: []docjson.Span{{Page: 7}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           "lattice supervision acoustic suffixes",
		Mode:            search.SearchModeForest,
		DisableSemantic: true,
	})
	if err != nil {
		t.Fatalf("SearchPapers forest: %v", err)
	}
	if res.Total != 1 || len(res.Forest) != 1 {
		t.Fatalf("expected 1 forest paper, got total=%d len=%d", res.Total, len(res.Forest))
	}
	fp := res.Forest[0]
	if fp.PaperID != "p-tree" || fp.AttachmentID != "att-tree" {
		t.Fatalf("unexpected forest paper: %+v", fp)
	}
	if fp.CitationCount == nil || *fp.CitationCount != 77 {
		t.Fatalf("expected citationCount=77, got %v", fp.CitationCount)
	}
	// Expect exact ancestor closure: "1 Method" (ancestor) -> "1.1 Residual Quantizer" (ancestor) -> "1.1.1 Suffix Lattice Training" (DirectHit).
	// Unrelated "2 Experiments" and "References" must NOT appear.
	if len(fp.Nodes) != 3 {
		t.Fatalf("expected 3 nodes in ancestor closure, got %d: %+v", len(fp.Nodes), fp.Nodes)
	}
	if fp.Nodes[0].Title != "1 Method" || fp.Nodes[0].DirectHit {
		t.Fatalf("node[0] = %+v, want ancestor '1 Method'", fp.Nodes[0])
	}
	if fp.Nodes[1].Title != "1.1 Residual Quantizer" || fp.Nodes[1].DirectHit {
		t.Fatalf("node[1] = %+v, want ancestor '1.1 Residual Quantizer'", fp.Nodes[1])
	}
	leaf := fp.Nodes[2]
	if leaf.Title != "1.1.1 Suffix Lattice Training" || !leaf.DirectHit || leaf.Score <= 0 {
		t.Fatalf("node[2] = %+v, want DirectHit leaf", leaf)
	}
	if leaf.Snippet == nil || leaf.Snippet.Locator == nil || leaf.Snippet.Locator.PageIndex != 2 || len(leaf.Snippet.Locator.Rects) != 1 {
		t.Fatalf("expected highlighted snippet with locator on winning leaf, got %+v", leaf.Snippet)
	}
}

func TestSearchV2_MultiQuerySearchesAndValidation(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/multi#d=4"
	ensureModel(t, db, modelID, 4)

	insertPaper(t, db, seedPaper{id: "p-lex", seq: 1, title: "Lexical Match Paper", addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-lex", "att-lex", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Residual vector quantization with codebook dropout.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "p-lex", modelID, unitVec(4, map[int]float32{0: 0.2, 1: 0.98}))

	insertPaper(t, db, seedPaper{id: "p-vec", seq: 2, title: "Semantic Only Paper", addedAt: 2000})
	insertPaperEmbedding(t, db, "p-vec", modelID, unitVec(4, map[int]float32{0: 1.0}))

	emb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		vectors: map[string][]float32{"neural audio codec": {1, 0, 0, 0}},
	}
	s, err := search.New(db, search.Options{Embedder: emb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Searches: []search.SubQuery{
			{Type: search.SubQueryLex, Query: "codebook dropout"},
			{Type: search.SubQueryVec, Query: "neural audio codec"},
		},
	})
	if err != nil {
		t.Fatalf("multi-query search: %v", err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("expected 2 hits from lex+vec searches, got %d: %+v", len(res.Hits), res.Hits)
	}

	// Validation: Query XOR Searches, max 4 legs, invalid mode.
	if _, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:    "foo",
		Searches: []search.SubQuery{{Type: "lex", Query: "bar"}},
	}); !errors.Is(err, search.ErrInvalidQuery) {
		t.Fatalf("expected ErrInvalidQuery for Query+Searches, got %v", err)
	}
	if _, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Searches: []search.SubQuery{
			{Type: "lex", Query: "a"}, {Type: "lex", Query: "b"},
			{Type: "lex", Query: "c"}, {Type: "lex", Query: "d"},
			{Type: "lex", Query: "e"},
		},
	}); !errors.Is(err, search.ErrInvalidQuery) {
		t.Fatalf("expected ErrInvalidQuery for >4 legs, got %v", err)
	}
	if _, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "foo", Mode: "unknown",
	}); !errors.Is(err, search.ErrInvalidMode) {
		t.Fatalf("expected ErrInvalidMode, got %v", err)
	}
}

func TestSearchV2_SmallTableInlineAndSemanticDisabledSetting(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Disable per-library semantic search via settings['indexing.semantic_enabled'] = 'false'.
	if _, err := db.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('indexing.semantic_enabled', 'false') ON CONFLICT(key) DO UPDATE SET value = 'false'`); err != nil {
		t.Fatal(err)
	}

	tableMD := "| Model | WER | SIM-O |\n| --- | --- | --- |\n| Baseline | 4.8 | 0.61 |\n| LatticeRVQ | 2.9 | 0.74 |"
	insertPaper(t, db, seedPaper{id: "p-tbl", seq: 1, title: "Codec Benchmarks", addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-tbl", "att-tbl", []docjson.Block{
		{Type: docjson.BlockCaption, Text: "Table 1: Zero-shot TTS benchmark results.", Spans: []docjson.Span{{Page: 3}}},
		{Type: docjson.BlockTable, Markdown: tableMD, Spans: []docjson.Span{{Page: 3}}},
	})

	// Configure a broken embedder: because semantic_enabled=false, it MUST NOT be called
	// and DegradedReason MUST stay empty (Spec §5.4).
	brokenEmb := &fakeEmbedder{modelID: "m", dim: 4, err: errors.New("should not be called")}
	s, err := search.New(db, search.Options{Embedder: brokenEmb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "LatticeRVQ"})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if brokenEmb.calls.Load() != 0 {
		t.Fatalf("embedder called %d times when indexing.semantic_enabled=false", brokenEmb.calls.Load())
	}
	if res.SemanticAvailable || res.DegradedReason != "" {
		t.Fatalf("expected SemanticAvailable=false and empty DegradedReason, got avail=%v reason=%q", res.SemanticAvailable, res.DegradedReason)
	}
	if len(res.Hits) != 1 || len(res.Hits[0].Snippets) != 1 {
		t.Fatalf("expected 1 hit with 1 table snippet, got %+v", res.Hits)
	}
	if res.Hits[0].Snippets[0].Text != tableMD {
		t.Fatalf("expected small table inlined verbatim, got %q", res.Hits[0].Snippets[0].Text)
	}
}

func TestSearchV2_OutlineGetContentKnownDedupeAndCSV(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tableMD := "| Method | FID | Latency |\n| --- | --- | --- |\n| VAR | 1.92 | 120ms |\n| Infinity | 1.54 | 85ms |"
	insertPaper(t, db, seedPaper{id: "p-read", seq: 1, title: "Bitwise Modeling", citationKey: "han2025inf", addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-read", "att-read", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Introduction", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "First page introduction paragraph.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockHeading, Level: 2, Text: "1.1 Motivation", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Sub-section motivation details.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockHeading, Level: 1, Text: "2 Results", Spans: []docjson.Span{{Page: 2}}},
		{Type: docjson.BlockCaption, Text: "Table 1: Image generation metrics.", Spans: []docjson.Span{{Page: 2}}},
		{Type: docjson.BlockTable, Markdown: tableMD, Spans: []docjson.Span{{Page: 2}}},
		{Type: docjson.BlockParagraph, Text: "Page four discussion line A.", Spans: []docjson.Span{{Page: 3}}},
		{Type: docjson.BlockParagraph, Text: "Page four discussion line B.", Spans: []docjson.Span{{Page: 3}}},
	},
		docjson.Page{Index: 0, Width: 612, Height: 792, Label: "i"},
		docjson.Page{Index: 1, Width: 612, Height: 792, Label: "ii"},
		docjson.Page{Index: 2, Width: 612, Height: 792, Label: "1"},
		docjson.Page{Index: 3, Width: 612, Height: 792, Label: "2"},
	)

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Outline with MaxDepth=1 filters out level-2 "1.1 Motivation".
	out1, err := s.Outline(ctx, search.OutlineRequest{PaperID: "p-read", MaxDepth: 1})
	if err != nil {
		t.Fatalf("Outline(MaxDepth=1): %v", err)
	}
	if len(out1.Attachments) != 1 || len(out1.Attachments[0].Nodes) != 2 || len(out1.Attachments[0].Tables) != 1 {
		t.Fatalf("unexpected outline(MaxDepth=1): %+v", out1)
	}
	if out1.Attachments[0].Pages[0].Label != "i" || out1.Attachments[0].Pages[2].Label != "1" {
		t.Fatalf("unexpected printed page labels: %+v", out1.Attachments[0].Pages)
	}

	// Full outline exposes all 3 nodes.
	outFull, err := s.Outline(ctx, search.OutlineRequest{PaperID: "p-read"})
	if err != nil {
		t.Fatalf("Outline(full): %v", err)
	}
	if len(outFull.Attachments[0].Nodes) != 3 {
		t.Fatalf("expected 3 nodes in full outline, got %d", len(outFull.Attachments[0].Nodes))
	}
	node0 := outFull.Attachments[0].Nodes[0]
	tbl0 := outFull.Attachments[0].Tables[0]

	// 2. GetContent by NodeID.
	cNode, err := s.GetContent(ctx, search.ContentRequest{PaperID: "p-read", NodeID: node0.ID})
	if err != nil {
		t.Fatalf("GetContent(node): %v", err)
	}
	if cNode.Unchanged || !strings.Contains(cNode.Text, "First page introduction paragraph.") || cNode.Hash != node0.Hash {
		t.Fatalf("unexpected GetContent(node): %+v", cNode)
	}
	if cNode.PageLabels[0] != "i" {
		t.Fatalf("expected page label 'i', got %+v", cNode.PageLabels)
	}

	// 3. Stateless known:[hash] deduplication returns Unchanged=true and empty Text.
	cKnown, err := s.GetContent(ctx, search.ContentRequest{
		PaperID: "p-read",
		NodeID:  node0.ID,
		Known:   []string{node0.Hash},
	})
	if err != nil {
		t.Fatalf("GetContent(known): %v", err)
	}
	if !cKnown.Unchanged || cKnown.Text != "" || cKnown.Hash != node0.Hash {
		t.Fatalf("expected Unchanged=true with empty Text, got %+v", cKnown)
	}

	// 4. GetContent by TableID in CSV format.
	cCSV, err := s.GetContent(ctx, search.ContentRequest{
		PaperID: "p-read",
		TableID: tbl0.ID,
		Format:  "csv",
	})
	if err != nil {
		t.Fatalf("GetContent(table csv): %v", err)
	}
	wantCSV := "Method,FID,Latency\nVAR,1.92,120ms\nInfinity,1.54,85ms"
	if cCSV.Text != wantCSV {
		t.Fatalf("CSV = %q, want %q", cCSV.Text, wantCSV)
	}

	// 5. GetContent by 1-based page range "1,4" with tiny MaxTokens pagination.
	cPages1, err := s.GetContent(ctx, search.ContentRequest{
		PaperID:   "p-read",
		Pages:     "1,4",
		MaxTokens: 12,
	})
	if err != nil {
		t.Fatalf("GetContent(pages): %v", err)
	}
	if !cPages1.Truncated || cPages1.NextCursor <= 0 {
		t.Fatalf("expected paginated pages result, got %+v", cPages1)
	}
	cPages2, err := s.GetContent(ctx, search.ContentRequest{
		PaperID:   "p-read",
		Pages:     "1,4",
		MaxTokens: 500,
		Cursor:    cPages1.NextCursor,
	})
	if err != nil {
		t.Fatalf("GetContent(pages cursor): %v", err)
	}
	if !strings.Contains(cPages1.Text+"\n"+cPages2.Text, "Page four discussion line B.") {
		t.Fatalf("paginated pages missed line B: p1=%q p2=%q", cPages1.Text, cPages2.Text)
	}

	// Out-of-bounds page range fails cleanly with ErrInvalidRange.
	if _, err := s.GetContent(ctx, search.ContentRequest{PaperID: "p-read", Pages: "99"}); !errors.Is(err, search.ErrInvalidRange) {
		t.Fatalf("expected ErrInvalidRange, got %v", err)
	}
}

func TestSearchV2_GrepRE2CaseReferencesLimitAndPrivacy(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{id: "p1", seq: 1, title: "Codec Paper", citationKey: "c1", addedAt: 1000})
	rect1 := model.Rect{50, 80, 300, 100}
	insertPaperDocBlocks(t, db, "p1", "att1", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "3 Experiments", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockParagraph, Text: "Context before line.", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockParagraph, Text: "Model RVQ-16 achieves 2.1 WER while rvq-8 gets 3.4 WER.", Spans: []docjson.Span{{Page: 1, Rect: &rect1}}},
		{Type: docjson.BlockParagraph, Text: "Context after line.", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockReference, Text: "[5] RVQ-32 reference benchmark paper.", Spans: []docjson.Span{{Page: 4}}},
	})

	insertPaper(t, db, seedPaper{id: "p-priv", seq: 2, title: "Secret Codec", private: true, addedAt: 2000})
	insertPaperDocBlocks(t, db, "p-priv", "att-priv", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Confidential RVQ-64 weights.", Spans: []docjson.Span{{Page: 0}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Case-insensitive RE2 regex, excluding references and private papers.
	g1, err := s.Grep(ctx, search.GrepRequest{
		PaperIDs:       []string{"p1", "p-priv"},
		Pattern:        `RVQ-[0-9]+`,
		ExcludePrivate: true,
	})
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if g1.ScannedPapers != 1 || len(g1.Matches) != 1 || g1.Truncated {
		t.Fatalf("unexpected grep result: %+v", g1)
	}
	m := g1.Matches[0]
	if m.PaperID != "p1" || m.Section != "3 Experiments" || len(m.Highlights) != 2 {
		t.Fatalf("unexpected grep match: %+v", m)
	}
	if m.ContextBefore != "Context before line." || m.ContextAfter != "Context after line." {
		t.Fatalf("unexpected grep context: before=%q after=%q", m.ContextBefore, m.ContextAfter)
	}
	if m.Locator == nil || m.Locator.PageIndex != 1 || len(m.Locator.Rects) != 1 {
		t.Fatalf("unexpected grep locator: %+v", m.Locator)
	}

	// Case-sensitive + IncludeReferences=true finds RVQ-16 and RVQ-32 (ref), skips lowercase rvq-8.
	g2, err := s.Grep(ctx, search.GrepRequest{
		PaperIDs:          []string{"p1"},
		Pattern:           `RVQ-[0-9]+`,
		CaseSensitive:     true,
		IncludeReferences: true,
	})
	if err != nil {
		t.Fatalf("Grep with refs: %v", err)
	}
	if len(g2.Matches) != 2 || len(g2.Matches[0].Highlights) != 1 {
		t.Fatalf("expected 2 matches (1 highlight on body line, 1 in refs), got %+v", g2.Matches)
	}

	// Limit=1 sets Truncated=true.
	g3, err := s.Grep(ctx, search.GrepRequest{
		PaperIDs:          []string{"p1"},
		Pattern:           `RVQ-[0-9]+`,
		IncludeReferences: true,
		Limit:             1,
	})
	if err != nil {
		t.Fatalf("Grep limit=1: %v", err)
	}
	if len(g3.Matches) != 1 || !g3.Truncated {
		t.Fatalf("expected 1 match with Truncated=true, got %+v", g3)
	}
}

func TestSearchV2_CJKNearAndOrFallback(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{id: "cn-near", seq: 1, title: "语音编解码器", addedAt: 1000})
	insertPaperDocBlocks(t, db, "cn-near", "att-cn1", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "神经语音编解码器使用残差向量量化实现高质量语音重建与高效离散表示。", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaper(t, db, seedPaper{id: "cn-partial", seq: 2, title: "图像合成", addedAt: 2000})
	insertPaperDocBlocks(t, db, "cn-partial", "att-cn2", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "残差向量量化广泛应用于高分辨率离散图像令牌生成与自回归视觉建模。", Spans: []docjson.Span{{Page: 0}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Strict AND + NEAR(150) matches only cn-near.
	rStrict, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           "语音 残差向量量化",
		DisableSemantic: true,
		Limit:           5,
	})
	if err != nil {
		t.Fatalf("strict CJK search: %v", err)
	}
	if len(rStrict.Hits) != 1 || rStrict.Hits[0].PaperID != "cn-near" {
		t.Fatalf("strict CJK hits = %+v, want [cn-near]", rStrict.Hits)
	}

	// With AllowOrFallback=true, because AND∪NEAR found 1 < Limit(5), OR fallback also retrieves cn-partial!
	rRelaxed, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           "语音 残差向量量化",
		DisableSemantic: true,
		AllowOrFallback: true,
		Limit:           5,
	})
	if err != nil {
		t.Fatalf("relaxed CJK search: %v", err)
	}
	if len(rRelaxed.Hits) != 2 || rRelaxed.Hits[0].PaperID != "cn-near" {
		t.Fatalf("relaxed CJK hits = %+v, want [cn-near, cn-partial]", rRelaxed.Hits)
	}
}

func TestSearchV2_MultiQueryInlineFilterAndCrossLegNegation(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/multi-neg#d=4"
	ensureModel(t, db, modelID, 4)

	insertPaper(t, db, seedPaper{id: "p-2024-ok", seq: 1, title: "Transformer Speech 2024", year: intPtr(2024), addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-2024-ok", "att-1", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Transformer acoustic architecture for speech synthesis.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaper(t, db, seedPaper{id: "p-2020-old", seq: 2, title: "Transformer Speech 2020", year: intPtr(2020), addedAt: 2000})
	insertPaperDocBlocks(t, db, "p-2020-old", "att-2", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Transformer acoustic model from an older year.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaper(t, db, seedPaper{id: "p-vec-excluded", seq: 3, title: "Semantic Hit With Vision", year: intPtr(2024), addedAt: 3000})
	insertPaperDocBlocks(t, db, "p-vec-excluded", "att-3", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Neural attention applied to computer vision benchmarks.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "p-vec-excluded", modelID, unitVec(4, map[int]float32{0: 1.0}))

	insertPaper(t, db, seedPaper{id: "p-vec-kept", seq: 4, title: "Semantic Hit Clean", year: intPtr(2024), addedAt: 4000})
	insertPaperDocBlocks(t, db, "p-vec-kept", "att-4", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Neural attention applied to speech audio synthesis.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "p-vec-kept", modelID, unitVec(4, map[int]float32{0: 0.99, 1: 0.1}))

	emb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		vectors: map[string][]float32{"neural attention": {1, 0, 0, 0}},
	}
	s, err := search.New(db, search.Options{Embedder: emb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Searches: []search.SubQuery{
			{Type: search.SubQueryLex, Query: "year:2024 transformer -vision"},
			{Type: search.SubQueryVec, Query: "neural attention"},
		},
	})
	if err != nil {
		t.Fatalf("SearchPapers multi: %v", err)
	}
	gotIDs := make(map[string]bool, len(res.Hits))
	for _, h := range res.Hits {
		gotIDs[h.PaperID] = true
	}
	if gotIDs["p-2020-old"] {
		t.Fatalf("inline filter year:2024 ignored in searches[] lex leg: got %+v", gotIDs)
	}
	if gotIDs["p-vec-excluded"] {
		t.Fatalf("negation -vision ignored on vec leg in searches[]: got %+v", gotIDs)
	}
	if !gotIDs["p-2024-ok"] || !gotIDs["p-vec-kept"] {
		t.Fatalf("expected p-2024-ok and p-vec-kept, got %+v", gotIDs)
	}
}

func TestSearchV2_SemanticFallbackGatedToVecHitsAndPerPageCap(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/fallback#d=4"
	ensureModel(t, db, modelID, 4)

	// Paper A: pure title/meta lexical match (no body term overlap, NOT in vector index).
	insertPaper(t, db, seedPaper{id: "p-meta-only", seq: 1, title: "Xylophone Acoustic Study", addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-meta-only", "att-meta", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Unrelated front matter paragraph on page zero.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Second unrelated paragraph on page zero.", Spans: []docjson.Span{{Page: 0}}},
	})

	// Paper B: pure semantic hit with 2 paragraphs on page 0, 1 paragraph on page 1, and a References section.
	insertPaper(t, db, seedPaper{id: "p-vec-only", seq: 2, title: "Unrelated Title", addedAt: 2000})
	insertPaperDocBlocks(t, db, "p-vec-only", "att-vec", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Introduction", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Lead body paragraph on page zero.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Second body paragraph also on page zero.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Body paragraph on page one.", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockReference, Text: "[1] Reference entry that must never appear in fallback.", Spans: []docjson.Span{{Page: 2}}},
	})
	insertPaperEmbedding(t, db, "p-vec-only", modelID, unitVec(4, map[int]float32{0: 1.0}))

	emb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		vectors: map[string][]float32{"xylophone": {1, 0, 0, 0}},
	}
	s, err := search.New(db, search.Options{Embedder: emb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "xylophone",
	})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	byID := make(map[string]search.PaperHit, len(res.Hits))
	for _, h := range res.Hits {
		byID[h.PaperID] = h
	}
	metaHit, ok := byID["p-meta-only"]
	if !ok {
		t.Fatalf("expected p-meta-only in hits, got %+v", res.Hits)
	}
	if len(metaHit.Snippets) != 0 {
		t.Fatalf("pure meta lexical hit must NOT receive semanticFallback front-matter snippets, got %+v", metaHit.Snippets)
	}

	vecHit, ok := byID["p-vec-only"]
	if !ok {
		t.Fatalf("expected p-vec-only in hits, got %+v", res.Hits)
	}
	if len(vecHit.Snippets) != 2 {
		t.Fatalf("expected 2 fallback snippets (per-page-cap=1 across page 0 & page 1, excluding refs), got %d: %+v", len(vecHit.Snippets), vecHit.Snippets)
	}
	seenPages := map[int]bool{}
	for _, sn := range vecHit.Snippets {
		if strings.Contains(sn.Text, "Reference entry") {
			t.Fatalf("fallback leaked reference line: %+v", sn)
		}
		if sn.Locator != nil {
			if seenPages[sn.Locator.PageIndex] {
				t.Fatalf("fallback violated per-page-cap=1 on page %d: %+v", sn.Locator.PageIndex, vecHit.Snippets)
			}
			seenPages[sn.Locator.PageIndex] = true
		}
	}
}

func TestReaderV2_TableFormatDistinctHash(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{id: "p-tbl", seq: 1, title: "Table Hash Paper", addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-tbl", "att-tbl", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Results", Spans: []docjson.Span{{Page: 0}}},
		{
			Type:     docjson.BlockTable,
			Text:     "Model\tScore\nOurs\t95.1",
			Markdown: "| Model | Score |\n| --- | --- |\n| Ours | 95.1 |",
			Spans:    []docjson.Span{{Page: 0, Rect: &model.Rect{72, 200, 500, 260}}},
		},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	mdRes, err := s.GetContent(ctx, search.ContentRequest{
		PaperID: "p-tbl",
		TableID: "t01",
		Format:  "markdown",
	})
	if err != nil || mdRes.Hash == "" || !strings.Contains(mdRes.Text, "| Ours | 95.1 |") {
		t.Fatalf("markdown table read: res=%+v err=%v", mdRes, err)
	}

	// Requesting CSV with markdown's hash in Known MUST NOT return Unchanged=true!
	csvRes, err := s.GetContent(ctx, search.ContentRequest{
		PaperID: "p-tbl",
		TableID: "t01",
		Format:  "csv",
		Known:   []string{mdRes.Hash},
	})
	if err != nil {
		t.Fatalf("csv table read with markdown hash: %v", err)
	}
	if csvRes.Unchanged || !strings.Contains(csvRes.Text, "Ours,95.1") {
		t.Fatalf("expected CSV text with Unchanged=false when passing markdown hash, got %+v", csvRes)
	}
	if csvRes.Hash == "" || csvRes.Hash == mdRes.Hash {
		t.Fatalf("expected distinct CSV hash, got csvHash=%q mdHash=%q", csvRes.Hash, mdRes.Hash)
	}

	// Passing CSV hash back to CSV request MUST return Unchanged=true.
	csvCached, err := s.GetContent(ctx, search.ContentRequest{
		PaperID: "p-tbl",
		TableID: "t01",
		Format:  "csv",
		Known:   []string{csvRes.Hash},
	})
	if err != nil {
		t.Fatalf("csv cached read: %v", err)
	}
	if !csvCached.Unchanged || csvCached.Text != "" {
		t.Fatalf("expected Unchanged=true with empty text for matching CSV hash, got %+v", csvCached)
	}
}

func TestSearchV2_IdentifierPinUnparsedL2AndSingleQueryNegation(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/b2-rank#d=4"
	ensureModel(t, db, modelID, 4)

	// 1. Exact citekey target WITHOUT paper_docs (unparsed) vs 3 parsed papers mentioning it in body.
	insertPaper(t, db, seedPaper{
		id:          "p-exact-key",
		seq:         1,
		citationKey: "smith2020deep",
		title:       "Deep Speech Synthesis Architecture",
		abstract:    "We introduce a neural speech synthesizer.",
		addedAt:     1000,
	})
	for i := 0; i < 3; i++ {
		pid := fmt.Sprintf("p-citing-%d", i)
		insertPaper(t, db, seedPaper{id: pid, seq: int64(2 + i), title: fmt.Sprintf("Follow-up Study %d", i), addedAt: int64(2000 + i)})
		insertPaperDocBlocks(t, db, pid, "att-"+pid, []docjson.Block{
			{Type: docjson.BlockParagraph, Text: "As shown in smith2020deep, smith2020deep improves baseline metrics.", Spans: []docjson.Span{{Page: 0}}},
		})
	}

	// 2. Unparsed metadata-only paper with exact title+abstract match vs parsed paper with casual body mention.
	insertPaper(t, db, seedPaper{
		id:       "p-meta-quantum",
		seq:      10,
		title:    "Quantum Cryptography Protocols",
		abstract: "Quantum cryptography protocols ensure unconditional key security.",
		addedAt:  1000,
	})
	insertPaper(t, db, seedPaper{id: "p-body-casual", seq: 11, title: "General Survey", addedAt: 2000})
	insertPaperDocBlocks(t, db, "p-body-casual", "att-casual", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "A brief mention of quantum cryptography appears in section 9.", Spans: []docjson.Span{{Page: 0}}},
	})

	// 3. Semantic hits for single-query negation with DisableKeyword=true (P1-4).
	insertPaper(t, db, seedPaper{id: "p-sem-clean", seq: 20, title: "Acoustic Tokens", abstract: "Pure audio modeling.", addedAt: 1000})
	insertPaperDocBlocks(t, db, "p-sem-clean", "att-sc", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Introduction", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "We present a neural audio tokenizer for streaming speech.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "p-sem-clean", modelID, unitVec(4, map[int]float32{0: 1.0}))

	insertPaper(t, db, seedPaper{id: "p-sem-vision", seq: 21, title: "Multimodal Model", abstract: "Covers vision tasks.", addedAt: 2000})
	insertPaperDocBlocks(t, db, "p-sem-vision", "att-sv", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Vision benchmarks and image generation.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "p-sem-vision", modelID, unitVec(4, map[int]float32{0: 0.99, 1: 0.1}))

	emb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		vectors: map[string][]float32{
			"semantic retrieval": {1, 0, 0, 0},
			"smith2020deep":      {0, 1, 0, 0},
		},
	}
	s, err := search.New(db, search.Options{Embedder: emb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Exact citation_key MUST pin to #1 even without paper_docs (P1-3).
	resKey, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "smith2020deep", DisableSemantic: true})
	if err != nil {
		t.Fatalf("citekey search: %v", err)
	}
	if len(resKey.Hits) == 0 || resKey.Hits[0].PaperID != "p-exact-key" {
		t.Fatalf("expected exact citekey p-exact-key at #1, got %+v", resKey.Hits)
	}

	// Metadata-only title+abstract match MUST beat casual body mention via L2 pseudo-blocks (P1-3).
	resMeta, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "quantum cryptography", DisableSemantic: true})
	if err != nil {
		t.Fatalf("meta-only search: %v", err)
	}
	if len(resMeta.Hits) < 2 || resMeta.Hits[0].PaperID != "p-meta-quantum" {
		t.Fatalf("expected metadata-only p-meta-quantum at #1, got %+v", resMeta.Hits)
	}

	// Single-query negation with DisableKeyword=true keeps semantic match without negated term (P1-4).
	resNeg, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "semantic retrieval -vision",
		DisableKeyword: true,
	})
	if err != nil {
		t.Fatalf("semantic negation search: %v", err)
	}
	if len(resNeg.Hits) != 1 || resNeg.Hits[0].PaperID != "p-sem-clean" {
		t.Fatalf("expected only p-sem-clean under DisableKeyword + -vision, got %+v", resNeg.Hits)
	}

	// Pure semantic forest mode MUST return lead outline node instead of empty forest (§3.5).
	resForest, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "semantic retrieval -vision",
		Mode:           search.SearchModeForest,
		DisableKeyword: true,
	})
	if err != nil {
		t.Fatalf("pure semantic forest: %v", err)
	}
	if len(resForest.Forest) != 1 || resForest.Forest[0].PaperID != "p-sem-clean" || len(resForest.Forest[0].Nodes) == 0 {
		t.Fatalf("expected pure semantic forest fallback node for p-sem-clean, got %+v", resForest.Forest)
	}
}

func TestSearchV2_AdaptiveInnerLimitTrashPrivateAndVocabTable(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Verify paper_body_vocab exists from 0002 migration (P1-2).
	var vocabCnt int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_vocab`).Scan(&vocabCnt); err != nil {
		t.Fatalf("paper_body_vocab missing or unreadable: %v", err)
	}

	// Seed 20 trashed/private high-TF papers + 4 visible papers; request Limit=4.
	// Adaptive inner-LIMIT doubling MUST still retrieve all 4 visible papers.
	for i := 1; i <= 20; i++ {
		pid := fmt.Sprintf("p-hidden-%02d", i)
		p := seedPaper{id: pid, seq: int64(i), title: "Hidden " + pid, addedAt: int64(5000 + i)}
		if i%2 == 0 {
			p.private = true
		} else {
			p.deletedAt = int64Ptr(99999)
		}
		insertPaper(t, db, p)
		insertPaperDocBlocks(t, db, pid, "att-"+pid, []docjson.Block{
			{Type: docjson.BlockParagraph, Text: strings.Repeat("diffraction ", 20), Spans: []docjson.Span{{Page: 0}}},
		})
	}
	for i := 1; i <= 4; i++ {
		pid := fmt.Sprintf("p-vis-%02d", i)
		insertPaper(t, db, seedPaper{id: pid, seq: int64(100 + i), title: "Visible " + pid, addedAt: int64(1000 + i)})
		insertPaperDocBlocks(t, db, pid, "att-"+pid, []docjson.Block{
			{Type: docjson.BlockParagraph, Text: "Single diffraction measurement in laboratory.", Spans: []docjson.Span{{Page: 0}}},
		})
	}

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           "diffraction",
		DisableSemantic: true,
		ExcludePrivate:  true,
		Limit:           4,
	})
	if err != nil {
		t.Fatalf("SearchPapers with heavy trash/private: %v", err)
	}
	if len(res.Hits) != 4 {
		t.Fatalf("expected all 4 visible hits past 20 trashed/private high-TF rows, got %d: %+v", len(res.Hits), res.Hits)
	}
	for _, h := range res.Hits {
		if !strings.HasPrefix(h.PaperID, "p-vis-") {
			t.Fatalf("leaked hidden paper: %s", h.PaperID)
		}
	}
}

func TestSearchV2_CursorKnownGrepRE2CorruptTextZAndLexOnlyMultiWarning(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/b2-edge#d=4"
	ensureModel(t, db, modelID, 4)

	// Paper 1 with multi-line section for pagination + known check (P2-9) and Grep RE2 (P2-10).
	insertPaper(t, db, seedPaper{id: "p-ok", seq: 1, title: "Healthy Paper", addedAt: 1000})
	var blocks []docjson.Block
	blocks = append(blocks, docjson.Block{Type: docjson.BlockHeading, Level: 1, Text: "1 Body", Spans: []docjson.Span{{Page: 0}}})
	for i := 0; i < 12; i++ {
		blocks = append(blocks, docjson.Block{
			Type:  docjson.BlockParagraph,
			Text:  fmt.Sprintf("Paragraph %02d contains spectroscopy foo and BAR tokens repeated enough to paginate cleanly.", i),
			Spans: []docjson.Span{{Page: 0}},
		})
	}
	insertPaperDocBlocks(t, db, "p-ok", "att-ok", blocks)

	// Paper 2 with CORRUPT text_z blob (P2-11): must be skipped instead of crashing search!
	insertPaper(t, db, seedPaper{id: "p-corrupt", seq: 2, title: "Corrupt Spectroscopy Paper", addedAt: 2000})
	if _, err := db.ExecContext(ctx, `
		INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('att-corrupt', 'p-corrupt', 'main', 'managed', 'c.pdf', 'application/pdf', 'shac', 10, 1000, 'ok', 1000)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO paper_docs(seq, attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, outline_json, text_z, updated_at)
		VALUES (2, 'att-corrupt', 'p-corrupt', 'shac', 'builtin', '2.0.0', 'cfg', 'ok', '{}', X'DEADBEEF00010203', 1000)
	`); err != nil {
		t.Fatal(err)
	}

	emb := &fakeEmbedder{modelID: modelID, dim: 4, vectors: map[string][]float32{"spectroscopy": {1, 0, 0, 0}}}
	s, err := search.New(db, search.Options{Embedder: emb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// P2-11: corrupt text_z must not fail SearchPapers.
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "spectroscopy", DisableSemantic: true})
	if err != nil {
		t.Fatalf("SearchPapers failed due to corrupt text_z row: %v", err)
	}
	if len(res.Hits) == 0 {
		t.Fatalf("expected healthy hit despite corrupt sibling doc")
	}

	// P2-15: lex-only searches[] must NOT falsely report SemanticAvailable=false when embedder is configured.
	resLexOnly, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Searches: []search.SubQuery{{Type: search.SubQueryLex, Query: "spectroscopy"}},
	})
	if err != nil {
		t.Fatalf("lex-only multi search: %v", err)
	}
	if !resLexOnly.SemanticAvailable {
		t.Fatalf("lex-only searches[] falsely reported SemanticAvailable=false (degraded=%q)", resLexOnly.DegradedReason)
	}

	// P2-9: GetContent page 2 with Cursor > 0 MUST ignore Known hash (never return Unchanged=true).
	p1, err := s.GetContent(ctx, search.ContentRequest{PaperID: "p-ok", NodeID: "s0001", MaxTokens: 30})
	if err != nil || !p1.Truncated || p1.NextCursor <= 0 {
		t.Fatalf("page 1 read: res=%+v err=%v", p1, err)
	}
	p2, err := s.GetContent(ctx, search.ContentRequest{
		PaperID:   "p-ok",
		NodeID:    "s0001",
		MaxTokens: 30,
		Cursor:    p1.NextCursor,
		Known:     []string{p1.Hash},
	})
	if err != nil {
		t.Fatalf("page 2 read: %v", err)
	}
	if p2.Unchanged || p2.Text == "" {
		t.Fatalf("cursor>0 with Known=[p1.Hash] falsely returned Unchanged=true: %+v", p2)
	}

	// P2-10: Grep must reject invalid regex "a)b" even when CaseSensitive=false.
	if _, err := s.Grep(ctx, search.GrepRequest{
		PaperIDs:      []string{"p-ok"},
		Pattern:       "a)b",
		CaseSensitive: false,
	}); !errors.Is(err, search.ErrInvalidQuery) {
		t.Fatalf("expected ErrInvalidQuery for invalid regex 'a)b' with CaseSensitive=false, got %v", err)
	}
	// Alternation must apply case-insensitivity to ALL branches.
	gr, err := s.Grep(ctx, search.GrepRequest{
		PaperIDs:      []string{"p-ok"},
		Pattern:       "nomatchxyz|bar",
		CaseSensitive: false,
	})
	if err != nil || len(gr.Matches) == 0 {
		t.Fatalf("expected case-insensitive alternation to match 'BAR', got res=%+v err=%v", gr, err)
	}
}

type countingErrEmbedder struct {
	modelID string
	dim     int
	calls   atomic.Int32
	failOn  func(q string) error
}

func (e *countingErrEmbedder) ModelID() string { return e.modelID }
func (e *countingErrEmbedder) Dim() int        { return e.dim }
func (e *countingErrEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, e.dim)
		out[i][0] = 1
	}
	return out, nil
}
func (e *countingErrEmbedder) EmbedQuery(_ context.Context, q string) ([]float32, error) {
	e.calls.Add(1)
	if e.failOn != nil {
		if err := e.failOn(q); err != nil {
			return nil, err
		}
	}
	v := make([]float32, e.dim)
	v[0] = 1
	return v, nil
}

// TestSearchV2_MultiQueryCircuitBreakerAndSemAvailMerge verifies:
//   - P1-12: when the first vec leg fails embedding, remaining vec legs skip
//     EmbedQuery via the shared circuit-breaker (calls == 1 instead of 3);
//   - Minor 18: when one vec leg succeeds and another fails, SemanticAvailable is
//     AND-merged (false) and degraded reason is preserved rather than overwritten.
func TestSearchV2_MultiQueryCircuitBreakerAndSemAvailMerge(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	const modelID = "m-cb"
	ensureModel(t, db, modelID, 4)
	insertPaper(t, db, seedPaper{id: "p1", seq: 1, title: "Acoustic Tokenizers", addedAt: 1000})
	insertPaperEmbedding(t, db, "p1", modelID, []float32{1, 0, 0, 0})

	// 1. P1-12: embedder always fails -> 3 vec legs must trigger only 1 EmbedQuery call.
	alwaysFail := &countingErrEmbedder{
		modelID: modelID,
		dim:     4,
		failOn:  func(string) error { return errors.New("upstream down") },
	}
	sFail, err := search.New(db, search.Options{Embedder: alwaysFail, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	resFail, err := sFail.SearchPapers(ctx, search.PaperSearchRequest{
		Searches: []search.SubQuery{
			{Type: search.SubQueryLex, Query: "acoustic"},
			{Type: search.SubQueryVec, Query: "vec leg 1"},
			{Type: search.SubQueryVec, Query: "vec leg 2"},
			{Type: search.SubQueryVec, Query: "vec leg 3"},
		},
	})
	if err != nil {
		t.Fatalf("multi search with failing embedder: %v", err)
	}
	if got := alwaysFail.calls.Load(); got != 1 {
		t.Fatalf("P1-12 circuit-breaker expected 1 EmbedQuery call across 3 failing vec legs, got %d", got)
	}
	if resFail.SemanticAvailable || !strings.Contains(resFail.DegradedReason, "upstream down") {
		t.Fatalf("expected degraded semantic status, got avail=%v reason=%q", resFail.SemanticAvailable, resFail.DegradedReason)
	}

	// 2. Minor 18: vec leg 1 succeeds, vec leg 2 fails, vec leg 3 succeeds -> AND-merged false + degraded reason preserved.
	partialFail := &countingErrEmbedder{
		modelID: modelID,
		dim:     4,
		failOn: func(q string) error {
			if q == "bad leg" {
				return errors.New("partial timeout")
			}
			return nil
		},
	}
	sPartial, err := search.New(db, search.Options{Embedder: partialFail, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	resPartial, err := sPartial.SearchPapers(ctx, search.PaperSearchRequest{
		Searches: []search.SubQuery{
			{Type: search.SubQueryVec, Query: "good leg 1"},
			{Type: search.SubQueryVec, Query: "bad leg"},
			{Type: search.SubQueryVec, Query: "good leg 3"},
		},
	})
	if err != nil {
		t.Fatalf("partial fail multi search: %v", err)
	}
	if resPartial.SemanticAvailable {
		t.Fatalf("Minor 18: expected SemanticAvailable=false when any vec leg fails, got true (degraded=%q)", resPartial.DegradedReason)
	}
	if !strings.Contains(resPartial.DegradedReason, "partial timeout") {
		t.Fatalf("Minor 18: expected degraded reason preserved, got %q", resPartial.DegradedReason)
	}
}

func TestSearchV2_NoHighDFMultiWordRecallCliffAt1000Docs(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Seed 1,000 parsed docs: 500 with "alpha" alone (df=50.5%), 495 with "beta"
	// alone (df=50.0%), and 5 needles with BOTH "alpha" and "beta" only in body
	// (neutral titles). Removing multi-word high-DF body skipping MUST keep R@10=1.0.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	const totalDocs = 1000
	needleSet := make(map[string]bool)
	for i := 1; i <= totalDocs; i++ {
		pid := fmt.Sprintf("p-df-%04d", i)
		attID := fmt.Sprintf("att-df-%04d", i)
		sha := fmt.Sprintf("sha-df-%04d", i)
		var body string
		switch {
		case i <= 5:
			body = "Deep experimental section combining alpha and beta together in one sentence."
			needleSet[pid] = true
		case i <= 505:
			body = "Discussion mentioning alpha parameter exclusively."
		default:
			body = "Discussion mentioning beta parameter exclusively."
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, added_at, updated_at)
			VALUES (?, ?, 'ok', 'article', 'Generic Study', ?, ?)
		`, pid, i, i, i); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 10, 1, 1, 'ok', 1)
		`, attID, pid, pid+".pdf", sha); err != nil {
			t.Fatal(err)
		}
		tz, cErr := paperdoc.Compress([]byte(body))
		if cErr != nil {
			t.Fatal(cErr)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO paper_docs(seq, attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, page_count, text_chars, outline_json, text_z, updated_at)
			VALUES (?, ?, ?, ?, 'builtin', '2.0.0', 'cfg', 'ok', 1, ?, '{}', ?, 1)
		`, i, attID, pid, sha, len(body), tz); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO paper_body_fts(rowid, headings, body) VALUES (?, '', ?)
		`, i, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           "alpha beta",
		DisableSemantic: true,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("SearchPapers at 1000 docs: %v", err)
	}
	found := 0
	for _, h := range res.Hits {
		if needleSet[h.PaperID] {
			found++
		}
	}
	if found != 5 {
		t.Fatalf("high-DF multi-word recall cliff at 1000 docs: recalled %d/5 needles (hits=%d)", found, len(res.Hits))
	}
}

func TestSearchV2_PureSemanticForestNoScoreMixingAndAccurateLocator(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/sem-forest#d=4"
	ensureModel(t, db, modelID, 4)

	// Paper A: best semantic cosine match [1,0,0,0], zero lexical overlap, Abstract on page 1 with CJK text & rect.
	insertPaper(t, db, seedPaper{id: "p-sem-best", seq: 1, title: "Semantic Leader", addedAt: 1000})
	rectPage1 := model.Rect{72, 120, 500, 180}
	longCJK := strings.Repeat("神经网络语音合成与残差量化表征", 35)
	insertPaperDocBlocks(t, db, "p-sem-best", "att-sem-best", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "Cover Note", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Front cover preamble.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockHeading, Level: 1, Text: "Abstract", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockParagraph, Text: longCJK, Spans: []docjson.Span{{Page: 1, Rect: &rectPage1}}},
	})
	insertPaperEmbedding(t, db, "p-sem-best", modelID, []float32{1, 0, 0, 0})

	// Paper B: weaker semantic match [0.6,0.8,0,0], happens to contain query words verbatim.
	insertPaper(t, db, seedPaper{id: "p-sem-weak", seq: 2, title: "Weaker Semantic With Exact Words", addedAt: 2000})
	insertPaperDocBlocks(t, db, "p-sem-weak", "att-sem-weak", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Introduction", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "acoustic codec acoustic codec acoustic codec", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "p-sem-weak", modelID, []float32{0.6, 0.8, 0, 0})

	emb := &fakeEmbedder{modelID: modelID, dim: 4, vectors: map[string][]float32{"acoustic codec": {1, 0, 0, 0}}}
	s, err := search.New(db, search.Options{Embedder: emb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "acoustic codec",
		Mode:           search.SearchModeForest,
		DisableKeyword: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("pure semantic forest: %v", err)
	}
	if len(res.Forest) != 2 {
		t.Fatalf("expected 2 forest papers, got %d", len(res.Forest))
	}
	if res.Forest[0].PaperID != "p-sem-best" {
		t.Fatalf("pure semantic forest mixed BM25 over RRF: got #1=%s (score=%v), want p-sem-best", res.Forest[0].PaperID, res.Forest[0].Score)
	}
	var leadNode *search.ForestNode
	for i := range res.Forest[0].Nodes {
		if res.Forest[0].Nodes[i].Title == "Abstract" {
			leadNode = &res.Forest[0].Nodes[i]
			break
		}
	}
	if leadNode == nil || leadNode.Snippet == nil || leadNode.Snippet.Locator == nil {
		t.Fatalf("expected Abstract fallback node with snippet+locator, got %+v", res.Forest[0].Nodes)
	}
	if leadNode.DirectHit {
		t.Fatalf("fallback lead node must report DirectHit=false, got true")
	}
	if !utf8.ValidString(leadNode.Snippet.Text) {
		t.Fatalf("fallback CJK snippet contains invalid UTF-8: %q", leadNode.Snippet.Text)
	}
	if leadNode.Snippet.Locator.PageIndex != 1 {
		t.Fatalf("fallback locator page = %d, want 1", leadNode.Snippet.Locator.PageIndex)
	}
	if len(leadNode.Snippet.Locator.Rects) != 1 || leadNode.Snippet.Locator.Rects[0] != rectPage1 {
		t.Fatalf("fallback locator rects = %+v, want [%+v]", leadNode.Snippet.Locator.Rects, rectPage1)
	}
}

func TestSearchV2_GetContentCrossPageLocatorAlignment(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{id: "p-xpage", seq: 1, title: "Cross-Page Section Paper", addedAt: 1000})
	rectP0 := model.Rect{50, 100, 500, 140}
	rectP1 := model.Rect{50, 220, 500, 280}
	longP0 := strings.Repeat("pagezero_word ", 40)
	longP1 := strings.Repeat("pageone_word ", 40)
	insertPaperDocBlocks(t, db, "p-xpage", "att-xpage", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Long Section", Spans: []docjson.Span{{Page: 0, Rect: &rectP0}}},
		{Type: docjson.BlockParagraph, Text: longP0, Spans: []docjson.Span{{Page: 0, Rect: &rectP0}}},
		{Type: docjson.BlockParagraph, Text: longP1, Spans: []docjson.Span{{Page: 1, Rect: &rectP1}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	outline, err := s.Outline(ctx, search.OutlineRequest{PaperID: "p-xpage"})
	if err != nil || len(outline.Attachments) == 0 || len(outline.Attachments[0].Nodes) == 0 {
		t.Fatalf("GetOutline: %+v err=%v", outline, err)
	}
	nodeID := outline.Attachments[0].Nodes[0].ID

	// 1. Node mode pagination across page 0 -> page 1.
	c1, err := s.GetContent(ctx, search.ContentRequest{PaperID: "p-xpage", NodeID: nodeID, MaxTokens: 80})
	if err != nil || !c1.Truncated || c1.NextCursor == 0 {
		t.Fatalf("Node page 1 expected truncated, got %+v err=%v", c1, err)
	}
	c2, err := s.GetContent(ctx, search.ContentRequest{PaperID: "p-xpage", NodeID: nodeID, MaxTokens: 80, Cursor: c1.NextCursor})
	if err != nil {
		t.Fatalf("Node page 2: %v", err)
	}
	if c2.Locator == nil || c2.Locator.PageIndex != 1 {
		t.Fatalf("Node mode cross-page locator PageIndex = %+v, want 1", c2.Locator)
	}
	if len(c2.Locator.Rects) != 1 || c2.Locator.Rects[0] != rectP1 {
		t.Fatalf("Node mode cross-page locator Rects = %+v, want [%+v]", c2.Locator.Rects, rectP1)
	}

	// 2. Pages mode ("1-2") pagination across page 0 -> page 1.
	p1, err := s.GetContent(ctx, search.ContentRequest{PaperID: "p-xpage", Pages: "1-2", MaxTokens: 80})
	if err != nil || !p1.Truncated || p1.NextCursor == 0 {
		t.Fatalf("Pages slice 1 expected truncated, got %+v err=%v", p1, err)
	}
	p2, err := s.GetContent(ctx, search.ContentRequest{PaperID: "p-xpage", Pages: "1-2", MaxTokens: 80, Cursor: p1.NextCursor})
	if err != nil {
		t.Fatalf("Pages slice 2: %v", err)
	}
	if p2.Locator == nil || p2.Locator.PageIndex != 1 {
		t.Fatalf("Pages mode cross-page locator PageIndex = %+v, want 1", p2.Locator)
	}
	if len(p2.Locator.Rects) != 1 || p2.Locator.Rects[0] != rectP1 {
		t.Fatalf("Pages mode cross-page locator Rects = %+v, want [%+v]", p2.Locator.Rects, rectP1)
	}
}

func TestSearchV2_AuditRegressions(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	yr2025 := 2025
	insertPaper(t, db, seedPaper{
		id: "p-qlora", seq: 1, title: "QLoRA: Efficient Finetuning of Quantized LLMs",
		venue: "Advances in Neural Information Processing Systems (NeurIPS)", year: &yr2025,
		citationKey: "dettmers2023qlora", addedAt: 1000,
	})
	if _, err := db.ExecContext(ctx, `UPDATE papers SET doi = ?, arxiv_id = ? WHERE id = ?`,
		"10.1000/qlora-test", "2305.14314", "p-qlora"); err != nil {
		t.Fatal(err)
	}
	insertPaperDocBlocks(t, db, "p-qlora", "att-qlora", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Introduction", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Quantized low rank adapters with residual quantization and speech codec evaluation.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaper(t, db, seedPaper{
		id: "p-diff", seq: 2, title: "Diffusion Forcing Policies",
		venue: "International Conference on Machine Learning (ICML)", year: &yr2025,
		citationKey: "wang2026msrl", addedAt: 2000,
	})
	insertPaperDocBlocks(t, db, "p-diff", "att-diff", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "1 Method", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Diffusion models generate high-fidelity sequences.", Spans: []docjson.Span{{Page: 0}}},
	})

	// Seed 450 competing wang20* papers so a global LIMIT 400 in searchPaperIdentifiers would truncate p-diff.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 450; i++ {
		id := fmt.Sprintf("p-wang-%04d", i)
		seq := int64(10 + i)
		ck := fmt.Sprintf("wang20%04d", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, status, type, title, abstract, citation_key, added_at, updated_at)
			VALUES (?, ?, 'ok', 'conference', ?, '', ?, ?, ?)`, id, seq, "Other Paper "+ck, ck, int64(5000+i), int64(5000+i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Scoped citationKey prefix must NEVER truncate on competing global matches.
	resIdent, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "wang20", PaperIDs: []string{"p-diff"}, DisableSemantic: true, Limit: 10,
	})
	if err != nil || len(resIdent.Hits) != 1 || resIdent.Hits[0].PaperID != "p-diff" {
		t.Fatalf("scoped citekey prefix wang20 got %+v err=%v, want [p-diff]", resIdent, err)
	}

	// 2. Small-set PaperIDs fast path hits both meta and body FTS cleanly.
	resScoped, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "residual quantization", PaperIDs: []string{"p-qlora"}, DisableSemantic: true, Limit: 10,
	})
	if err != nil || len(resScoped.Hits) != 1 || resScoped.Hits[0].PaperID != "p-qlora" {
		t.Fatalf("scoped body search got %+v err=%v, want [p-qlora]", resScoped, err)
	}

	// 3. Pure negation (-diffusion) uses non-correlated paper_docs/paper_body_fts rewrite and excludes p-diff.
	resNeg, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "-diffusion", PaperIDs: []string{"p-qlora", "p-diff"}, DisableSemantic: true, Limit: 10,
	})
	if err != nil || len(resNeg.Hits) != 1 || resNeg.Hits[0].PaperID != "p-qlora" {
		t.Fatalf("pure negation -diffusion got %+v err=%v, want [p-qlora]", resNeg, err)
	}

	// 4. Raw titles with colons, doi:, arXiv:, and https://doi.org/ queries parse and resolve cleanly.
	for _, q := range []string{
		`QLoRA: Efficient Finetuning`,
		`doi:10.1000/qlora-test`,
		`https://doi.org/10.1000/qlora-test`,
		`arXiv:2305.14314`,
	} {
		r, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: q, DisableSemantic: true, Limit: 5})
		if err != nil || len(r.Hits) == 0 || r.Hits[0].PaperID != "p-qlora" {
			t.Fatalf("colon/identifier query %q got %+v err=%v, want p-qlora #1", q, r, err)
		}
	}

	// 5. Malformed queries return ErrInvalidQuery (never raw parse error -> CodeInternal).
	for _, bad := range []string{`:::`, `((()))`, `"unclosed`} {
		_, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: bad, DisableSemantic: true})
		if !errors.Is(err, search.ErrInvalidQuery) {
			t.Fatalf("malformed query %q: err=%v, want ErrInvalidQuery", bad, err)
		}
	}

	// 6. PaperSearchRequest.Filter supports venue acronyms (#8) and explicit AND.
	resFlt, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "quantized", Filter: "venue:NeurIPS AND year:2025", DisableSemantic: true, Limit: 10,
	})
	if err != nil || len(resFlt.Hits) != 1 || resFlt.Hits[0].PaperID != "p-qlora" {
		t.Fatalf("Filter venue:NeurIPS AND year:2025 got %+v err=%v, want [p-qlora]", resFlt, err)
	}

	// 7. >32,766 PaperIDs succeeds via json_each(?) without SQLite parameter overflow.
	hugeIDs := make([]string, 35000)
	hugeIDs[0] = "p-qlora"
	for i := 1; i < len(hugeIDs); i++ {
		hugeIDs[i] = fmt.Sprintf("missing-%05d", i)
	}
	resHuge, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "quantized", PaperIDs: hugeIDs, DisableSemantic: true, Limit: 10,
	})
	if err != nil || len(resHuge.Hits) != 1 || resHuge.Hits[0].PaperID != "p-qlora" {
		t.Fatalf("35,000 PaperIDs search got %+v err=%v, want [p-qlora]", resHuge, err)
	}

	// 8. CJK glossary expansions for 残差量化 and 语音编解码器.
	for _, cq := range []string{"残差量化", "语音编解码器"} {
		r, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: cq, DisableSemantic: true, Limit: 5})
		if err != nil || len(r.Hits) == 0 || r.Hits[0].PaperID != "p-qlora" {
			t.Fatalf("CJK query %q got %+v err=%v, want p-qlora", cq, r, err)
		}
	}
}

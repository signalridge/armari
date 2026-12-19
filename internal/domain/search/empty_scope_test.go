package search_test

import (
	"context"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/search"
)

func TestSearchPapers_ExplicitEmptyPaperIDsReturnsEmpty(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{id: "p1", seq: 1, title: "Paper One", addedAt: 1000})
	insertPaper(t, db, seedPaper{id: "p2", seq: 2, title: "Paper Two", addedAt: 2000})
	insertPaperDocBlocks(t, db, "p1", "att-p1", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Quantum attention mechanism in paper one.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperDocBlocks(t, db, "p2", "att-p2", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Quantum attention mechanism in paper two.", Spans: []docjson.Span{{Page: 0}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Nil PaperIDs (omitted) must search across all visible papers.
	unrestricted, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:    "quantum",
		PaperIDs: nil,
	})
	if err != nil {
		t.Fatalf("SearchPapers nil PaperIDs: %v", err)
	}
	if len(unrestricted.Hits) != 2 {
		t.Fatalf("expected 2 hits when PaperIDs is nil, got %d", len(unrestricted.Hits))
	}

	// Explicit empty slice PaperIDs: []string{} must return empty results.
	emptyRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:    "quantum",
		PaperIDs: []string{},
	})
	if err != nil {
		t.Fatalf("SearchPapers empty PaperIDs: %v", err)
	}
	if len(emptyRes.Hits) != 0 {
		t.Fatalf("expected 0 hits for explicit empty PaperIDs, got %d (%+v)", len(emptyRes.Hits), emptyRes.Hits)
	}
}

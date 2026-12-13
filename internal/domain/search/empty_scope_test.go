package search_test

import (
	"context"
	"testing"

	"github.com/signalridge/armari/internal/domain/search"
)

func TestSearchPassages_ExplicitEmptyPaperIDsReturnsEmpty(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{id: "p1", seq: 1, title: "Paper One", addedAt: 1000})
	insertPaper(t, db, seedPaper{id: "p2", seq: 2, title: "Paper Two", addedAt: 2000})
	insertChunk(t, db, "", seedChunk{
		id: 1, paperID: "p1", ordinal: 0, text: "Quantum attention mechanism in paper one.", tokenCount: 8,
	})
	insertChunk(t, db, "", seedChunk{
		id: 2, paperID: "p2", ordinal: 0, text: "Quantum attention mechanism in paper two.", tokenCount: 8,
	})

	s, err := search.New(db, search.Options{})
	if err != nil {
		t.Fatal(err)
	}

	// Nil PaperIDs (omitted) must search across all visible papers.
	unrestricted, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:    "quantum",
		PaperIDs: nil,
	})
	if err != nil {
		t.Fatalf("SearchPassages nil PaperIDs: %v", err)
	}
	if len(unrestricted.Hits) != 2 {
		t.Fatalf("expected 2 hits when PaperIDs is nil, got %d", len(unrestricted.Hits))
	}

	// Explicit empty slice PaperIDs: []string{} must return empty results.
	emptyRes, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:    "quantum",
		PaperIDs: []string{},
	})
	if err != nil {
		t.Fatalf("SearchPassages empty PaperIDs: %v", err)
	}
	if len(emptyRes.Hits) != 0 {
		t.Fatalf("expected 0 hits for explicit empty PaperIDs, got %d (%+v)", len(emptyRes.Hits), emptyRes.Hits)
	}
}

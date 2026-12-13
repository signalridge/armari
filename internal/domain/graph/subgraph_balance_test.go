package graph_test

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/signalridge/armari/internal/domain/graph"
)

// seedSkewedCitations stores a seed paper with 40 references and 900 citing
// works whose years are heavily skewed to 2025-2026 (as newest-first upstream
// pages are), plus a thin tail of older papers.
func seedSkewedCitations(t *testing.T) *graph.Service {
	t.Helper()
	db := openTestDB(t)
	insertPaper(t, db, "seed", 1, "Seed Paper", "10.1000/seed", "", 2019, false, false, "Seed", "S")
	err := db.WithTx(context.Background(), func(tx *sql.Tx) error {
		ins := func(id string, year, cites int) error {
			_, err := tx.Exec(`INSERT INTO graph_nodes (id, title, authors, year, venue, doi, url, citation_count, updated_at)
				VALUES (?, ?, '[]', ?, 'V', ?, '', ?, 1000)`, id, "T "+id, year, id[4:], cites)
			return err
		}
		edge := func(n int, citing, cited string) error {
			_, err := tx.Exec(`INSERT INTO graph_edges (id, citing_node_id, cited_node_id, source, contexts, intents, is_influential, fetched_at)
				VALUES (?, ?, ?, 'semanticscholar', '[]', '[]', 0, 1000)`, fmt.Sprintf("e%d", n), citing, cited)
			return err
		}
		n := 0
		if err := ins("doi:10.1000/seed", 2019, 500); err != nil {
			return err
		}
		for i := 0; i < 40; i++ { // references: old papers
			id := fmt.Sprintf("doi:10.3000/ref%03d", i)
			if err := ins(id, 2005+i%12, 100+i); err != nil {
				return err
			}
			n++
			if err := edge(n, "doi:10.1000/seed", id); err != nil {
				return err
			}
		}
		for i := 0; i < 900; i++ { // citations: 85% from 2025-2026
			year := 2025 + i%2
			if i%100 >= 85 {
				year = 2016 + (i%100-85)%9
			}
			id := fmt.Sprintf("doi:10.2000/cite%04d", i)
			if err := ins(id, year, i%37); err != nil {
				return err
			}
			n++
			if err := edge(n, id, "doi:10.1000/seed"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed skewed graph: %v", err)
	}
	return graph.NewService(db, graph.ServiceOptions{})
}

func yearHistogram(sg graph.Subgraph) map[int]int {
	h := map[int]int{}
	for _, n := range sg.Nodes {
		y := 0
		if n.Year != nil {
			y = *n.Year
		}
		h[y]++
	}
	return h
}

func formatHist(h map[int]int) string {
	years := make([]int, 0, len(h))
	for y := range h {
		years = append(years, y)
	}
	sort.Ints(years)
	s := ""
	for _, y := range years {
		s += fmt.Sprintf("%d:%d ", y, h[y])
	}
	return s
}

func TestSubgraphTruncationIsYearBalanced(t *testing.T) {
	svc := seedSkewedCitations(t)
	opts := graph.SubgraphOptions{SeedPaperIDs: []string{"seed"}, Depth: 1, Direction: graph.DirectionBoth, IncludeExternal: true}
	sg, err := svc.GetSubgraph(context.Background(), opts)
	if err != nil {
		t.Fatalf("GetSubgraph: %v", err)
	}
	if !sg.Truncated || len(sg.Nodes) != graph.DefaultSubgraphMaxNodes {
		t.Fatalf("expected truncated graph of %d nodes, got truncated=%v n=%d", graph.DefaultSubgraphMaxNodes, sg.Truncated, len(sg.Nodes))
	}
	h := yearHistogram(sg)
	t.Logf("year histogram: %s", formatHist(h))

	// Seed is always kept.
	seedKept := false
	for _, n := range sg.Nodes {
		if n.PaperID == "seed" {
			seedKept = true
		}
	}
	if !seedKept {
		t.Fatal("seed node dropped by truncation")
	}
	// Direct references (all 40) are kept.
	refs := 0
	for _, n := range sg.Nodes {
		if len(n.ID) > 14 && n.ID[:14] == "doi:10.3000/re" {
			refs++
		}
	}
	if refs != 40 {
		t.Fatalf("direct references kept = %d, want 40", refs)
	}
	// Recent years must not crowd out the older citing papers: 2025-26 may not
	// exceed a third of the kept nodes, and every older citing year is present.
	recent := h[2025] + h[2026]
	if recent*3 > len(sg.Nodes) {
		t.Fatalf("recent years hold %d of %d nodes (histogram %s)", recent, len(sg.Nodes), formatHist(h))
	}
	for y := 2016; y <= 2024; y++ {
		if h[y] == 0 {
			t.Fatalf("year %d missing from truncated graph (histogram %s)", y, formatHist(h))
		}
	}

	// Deterministic: identical output across runs.
	for i := 0; i < 5; i++ {
		again, err := svc.GetSubgraph(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(sg, again) {
			t.Fatalf("run %d produced a different subgraph", i)
		}
	}
}

func TestSubgraphSmallCapKeepsSeedAndIsStable(t *testing.T) {
	svc := seedSkewedCitations(t)
	opts := graph.SubgraphOptions{SeedPaperIDs: []string{"seed"}, Depth: 1, Direction: graph.DirectionBoth, IncludeExternal: true, MaxNodes: 12}
	first, err := svc.GetSubgraph(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Nodes) != 12 || !first.Truncated {
		t.Fatalf("nodes=%d truncated=%v, want 12/true", len(first.Nodes), first.Truncated)
	}
	kept := false
	for _, n := range first.Nodes {
		kept = kept || n.PaperID == "seed"
	}
	if !kept {
		t.Fatal("seed dropped under a small cap")
	}
	second, _ := svc.GetSubgraph(context.Background(), opts)
	if !reflect.DeepEqual(first, second) {
		t.Fatal("small-cap subgraph differs across runs")
	}
}

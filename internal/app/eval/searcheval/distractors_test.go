package searcheval

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSeedWithDistractorsAddsUnlabeledPapersAndSkipsMissingChunks(t *testing.T) {
	dir := t.TempDir()
	gold := filepath.Join(dir, "gold.json")
	writeJSON(t, gold, ExternalDataset{
		Papers: []ExternalPaper{{ID: "gold-1", ArXivID: "2001.00001", Title: "Gold paper", Chunks: []string{"alpha gold passage about retrieval"}}},
		Queries: []EvalQuery{{
			ID: "q1", Query: "alpha retrieval", RelevantPapers: []string{"gold-1"}, ExpectedQuotes: []string{"alpha gold passage"},
		}},
	})

	chunks := filepath.Join(dir, "chunks")
	if err := os.MkdirAll(chunks, 0o755); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(chunks, "2301.00001.json"), ExternalPaper{SectionChunks: []ExternalChunk{{SectionPath: "Intro", Text: "alpha distractor passage about retrieval"}}})
	writeJSON(t, filepath.Join(chunks, "2301.00003.json"), ExternalPaper{}) // parsed but empty: skipped
	manifest := filepath.Join(dir, "distractors.json")
	writeJSON(t, manifest, map[string]any{"papers": []map[string]any{
		{"id": "arxiv-2301.00001", "arxiv_id": "2301.00001", "title": "Distractor one", "year": 2023},
		{"id": "arxiv-2301.00002", "arxiv_id": "2301.00002", "title": "Not downloaded", "year": 2023},
		{"id": "arxiv-2301.00003", "arxiv_id": "2301.00003", "title": "Empty parse", "year": 2023},
	}})

	dbPath := filepath.Join(dir, "eval.db")
	queries, _, stats, err := SeedExternalDatasetWithDistractors(context.Background(), dbPath, gold,
		DistractorSpec{ManifestPath: manifest, ChunksDir: chunks}, 64, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || queries[0].RelevantPapers[0] != "gold-1" {
		t.Fatalf("gold queries changed: %+v", queries)
	}
	if stats.Papers != 2 || stats.DistractorsLoaded != 1 || stats.DistractorsSkipped != 2 || stats.DBBytes <= 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM papers WHERE id = 'arxiv-2301.00001' AND title = 'Distractor one' AND year = 2023`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("distractor paper row: n=%d err=%v", n, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM paper_docs WHERE status = 'ok'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("paper_docs: n=%d err=%v", n, err)
	}
}

func TestLoadDistractorsRejectsGoldDuplicatesAndUnsafeIDs(t *testing.T) {
	dir := t.TempDir()
	chunks := filepath.Join(dir, "chunks")
	if err := os.MkdirAll(chunks, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, papers := range map[string][]map[string]any{
		"dup-gold":  {{"id": "arxiv-1706.03762", "arxiv_id": "1706.03762", "title": "x"}},
		"traversal": {{"id": "arxiv-x", "arxiv_id": "../evil", "title": "x"}},
		"dup-self":  {{"id": "a", "arxiv_id": "2301.1"}, {"id": "a", "arxiv_id": "2301.2"}},
	} {
		manifest := filepath.Join(dir, name+".json")
		writeJSON(t, manifest, map[string]any{"papers": papers})
		_, _, err := LoadDistractors(DistractorSpec{ManifestPath: manifest, ChunksDir: chunks},
			[]ExternalPaper{{ID: "arxiv-1706.03762", ArXivID: "1706.03762"}})
		if err == nil || strings.Contains(err.Error(), "no such file") {
			t.Fatalf("%s: want validation error, got %v", name, err)
		}
	}
	if _, _, err := LoadDistractors(DistractorSpec{ManifestPath: filepath.Join(dir, "dup-gold.json")}, nil); err == nil {
		t.Fatal("missing chunk dir must be an error")
	}
}

package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/domain/search"
)

func TestMetrics(t *testing.T) {
	rel := map[string]struct{}{"p2": {}, "p5": {}}
	ret := []string{"p1", "p2", "p3", "p2", "p5"}

	if got := searcheval.PaperRecallAtK(ret, rel, 3); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("PaperRecallAtK@3 = %v, want 0.5", got)
	}
	if got := searcheval.PaperRecallAtK(ret, rel, 5); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("PaperRecallAtK@5 = %v, want 1.0", got)
	}
	if got := searcheval.PaperMRR(ret, rel, 5); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("PaperMRR@5 = %v, want 0.5", got)
	}

	passages := []string{
		"Unrelated introduction paragraph.",
		"Our SCARF method   outperforms baseline using random feature masking.",
		"Another quote: InfoNCE objective improves accuracy.",
	}
	rec, mrr := searcheval.PassageRecallAndMRR(passages, []string{
		"outperforms baseline using random feature masking",
		"infonce objective",
	}, 10)
	if math.Abs(rec-1.0) > 1e-9 || math.Abs(mrr-0.5) > 1e-9 {
		t.Fatalf("PassageRecallAndMRR = (%v, %v), want (1.0, 0.5)", rec, mrr)
	}

	stats := searcheval.SummarizeLatencies([]time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		30 * time.Millisecond,
		40 * time.Millisecond,
		100 * time.Millisecond,
	})
	if stats.Count != 5 || math.Abs(stats.P50MS-30.0) > 1e-6 || stats.P95MS < 40.0 {
		t.Fatalf("unexpected LatencyStats: %+v", stats)
	}
}

func TestEvalQualityAndPerfSmallCorpus(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "eval.db")

	queries, emb, err := searcheval.SeedSyntheticCorpus(ctx, dbPath, searcheval.CorpusConfig{
		NumPapers:      60,
		NumFulltext:    36,
		ChunksPerPaper: 8,
		Dim:            256,
	})
	if err != nil {
		t.Fatalf("SeedSyntheticCorpus: %v", err)
	}
	if len(queries) == 0 {
		t.Fatal("expected generated queries")
	}

	db, err := searcheval.OpenEvalDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	searcher, err := search.New(db, search.Options{
		Embedder:   emb,
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	qrep, err := searcheval.RunQualityEval(ctx, searcher, queries)
	if err != nil {
		t.Fatalf("RunQualityEval: %v", err)
	}
	if len(qrep.Modes) < 4 {
		t.Fatalf("expected at least 4 modes, got %d", len(qrep.Modes))
	}

	byMode := map[string]searcheval.ModeMetrics{}
	for _, m := range qrep.Modes {
		byMode[m.Mode] = m
	}
	hyb := byMode["hybrid"]
	kw := byMode["keyword"]
	sem := byMode["semantic"]

	if hyb.PaperRecall10 < kw.PaperRecall10 || hyb.PaperRecall10 < sem.PaperRecall10 {
		t.Fatalf("expected hybrid recall >= single modes: hyb=%+v kw=%+v sem=%+v", hyb, kw, sem)
	}
	if hyb.PaperRecall10 < 0.99 || hyb.PassageRecall10 < 0.8 {
		t.Fatalf("unexpectedly low hybrid recall: %+v", hyb)
	}
	for _, cat := range []string{"identifier", "metadata_only", "broad_term"} {
		modes := qrep.ByCategory[cat]
		var catHyb *searcheval.ModeMetrics
		for i := range modes {
			if modes[i].Mode == "hybrid" {
				catHyb = &modes[i]
				break
			}
		}
		if catHyb == nil {
			t.Fatalf("missing hybrid metrics for category %q", cat)
		}
		if cat == "identifier" && catHyb.PaperRecall1 < 1.0 {
			t.Fatalf("identifier hybrid PaperRecall@1 = %.4f, want 1.0", catHyb.PaperRecall1)
		}
		if catHyb.PaperRecall10 < 1.0 {
			t.Fatalf("category %q hybrid PaperRecall@10 = %.4f, want 1.0", cat, catHyb.PaperRecall10)
		}
	}

	prep, err := searcheval.RunPerfBench(ctx, db, emb, 5, nil)
	if err != nil {
		t.Fatalf("RunPerfBench: %v", err)
	}
	if prep.Papers != 60 || prep.FulltextPapers != 36 || prep.Chunks != 36 {
		t.Fatalf("unexpected counts in PerfReport: %+v", prep)
	}
}

func TestSeedExternalDataset(t *testing.T) {
	ctx := context.Background()
	ds := searcheval.ExternalDataset{
		Papers: []searcheval.ExternalPaper{
			{
				ID:       "ext-1",
				Title:    "Attention Is All You Need",
				Abstract: "Transformer architecture using multi-head self-attention.",
				Year:     2017,
				Venue:    "NeurIPS",
				Authors:  []string{"Ashish Vaswani"},
				Tags:     []string{"transformer"},
				Chunks:   []string{"Scaled dot-product attention maps queries and key-value pairs."},
			},
		},
		Queries: []searcheval.EvalQuery{
			{
				ID:             "q1",
				Category:       "lexical",
				Query:          "scaled dot-product attention",
				RelevantPapers: []string{"ext-1"},
				ExpectedQuotes: []string{"dot-product attention maps queries"},
			},
		},
	}

	raw, err := json.Marshal(ds)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	jsonPath := filepath.Join(tmp, "ds.json")
	if err := os.WriteFile(jsonPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "ext.db")
	queries, emb, err := searcheval.SeedExternalDataset(ctx, dbPath, jsonPath, 256)
	if err != nil {
		t.Fatal(err)
	}
	db, err := searcheval.OpenEvalDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	searcher, err := search.New(db, search.Options{Embedder: emb, LibraryDir: tmp})
	if err != nil {
		t.Fatal(err)
	}
	qrep, err := searcheval.RunQualityEval(ctx, searcher, queries)
	if err != nil {
		t.Fatal(err)
	}
	if qrep.Modes[2].PaperRecall10 != 1.0 || qrep.Modes[2].PassageRecall10 != 1.0 {
		t.Fatalf("expected 1.0 recall on external dataset, got %+v", qrep.Modes[2])
	}
}

func TestLitSearchArXivSubsetQuality(t *testing.T) {
	ctx := context.Background()
	dsPath := filepath.Join("testdata", "litsearch_arxiv_subset.json")
	dbPath := filepath.Join(t.TempDir(), "litsearch.db")

	queries, emb, err := searcheval.SeedExternalDataset(ctx, dbPath, dsPath, 256)
	if err != nil {
		t.Fatalf("SeedExternalDataset(%s): %v", dsPath, err)
	}
	if len(queries) < 20 {
		t.Fatalf("expected >= 20 queries in bundled subset, got %d", len(queries))
	}

	db, err := searcheval.OpenEvalDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	searcher, err := search.New(db, search.Options{
		Embedder:   emb,
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	qrep, err := searcheval.RunQualityEval(ctx, searcher, queries)
	if err != nil {
		t.Fatalf("RunQualityEval: %v", err)
	}
	if len(qrep.Modes) < 4 {
		t.Fatalf("expected at least 4 modes, got %d", len(qrep.Modes))
	}
	for _, m := range qrep.Modes {
		if m.Mode == "hybrid" && (m.PaperRecall10 < 0.8 || m.PassageRecall10 < 0.8) {
			t.Fatalf("hybrid quality on bundled LitSearch/arXiv subset too low: %+v", m)
		}
	}
}

func TestEvalSearchCLILiveOllamaQualityMode(t *testing.T) {
	ctx := context.Background()
	var embedCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": "qwen3-embedding:0.6b", "digest": "sha256:clitest"},
				},
			})
		case "/api/embed":
			embedCalls.Add(1)
			var req struct {
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			embs := make([][]float32, len(req.Input))
			for i, in := range req.Input {
				v := make([]float32, 256)
				if strings.Contains(strings.ToLower(in), "alpha") || strings.Contains(strings.ToLower(in), "uniqueone") {
					v[0] = 1
				} else {
					v[1] = 1
				}
				embs[i] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ds := searcheval.ExternalDataset{
		Papers: []searcheval.ExternalPaper{
			{ID: "p1", Title: "Doc One", Year: 2025, Venue: "ICLR", Chunks: []string{"UniqueOne token body."}},
			{ID: "p2", Title: "Doc Two", Year: 2025, Venue: "ICLR", Chunks: []string{"UniqueTwo token body."}},
		},
		Queries: []searcheval.EvalQuery{
			{ID: "q1", Category: "semantic", Query: "alpha", RelevantPapers: []string{"p1"}, ExpectedQuotes: []string{"UniqueOne"}},
		},
	}
	raw, err := json.Marshal(ds)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	dsPath := filepath.Join(tmp, "ds.json")
	if err := os.WriteFile(dsPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(tmp, "report.json")

	if err := run(ctx, []string{
		"-mode=quality",
		"-dataset=" + dsPath,
		"-ollama-url=" + srv.URL,
		"-ollama-model=qwen3-embedding:0.6b",
		"-json-out=" + outPath,
	}); err != nil {
		t.Fatalf("eval/search -mode=quality -ollama-url failed: %v", err)
	}
	if embedCalls.Load() < 2 {
		t.Fatalf("expected >= 2 /api/embed calls, got %d", embedCalls.Load())
	}
}

func TestBilingualArXivDatasetLoadAndSynthSmoke(t *testing.T) {
	requireBilingualPapers(t)
	dsDir := filepath.Join("..", "datasets", "bilingual_arxiv")
	ds, err := searcheval.LoadExternalDataset(dsDir)
	if err != nil {
		t.Fatalf("LoadExternalDataset(%s): %v", dsDir, err)
	}
	if len(ds.Papers) != 84 {
		t.Fatalf("expected 84 papers, got %d", len(ds.Papers))
	}
	if len(ds.Queries) < 130 {
		t.Fatalf("expected >= 130 queries, got %d", len(ds.Queries))
	}
	langCounts := map[string]int{}
	for _, q := range ds.Queries {
		langCounts[q.Language]++
	}
	if langCounts["zh-native"] < 25 || langCounts["ja-native"] < 6 {
		t.Fatalf("expected >= 25 zh-native and >= 6 ja-native queries, got %v", langCounts)
	}
	for _, lang := range []string{"en", "zh", "ja"} {
		if langCounts[lang] < 10 {
			t.Fatalf("expected >= 10 %s queries, got %v", lang, langCounts)
		}
	}

	rep, err := searcheval.Run(context.Background(), searcheval.Options{
		Mode:        "quality",
		DatasetPath: dsDir,
		Dim:         128,
	})
	if err != nil {
		t.Fatalf("searcheval.Run(%s): %v", dsDir, err)
	}
	if rep.Quality == nil || len(rep.Quality.ByLanguage) != 5 {
		t.Fatalf("expected 5 language breakdowns (en/zh/ja/zh-native/ja-native), got %+v", rep.Quality)
	}
}

// TestBilingualArXivParsedChunksAreClean guards the committed builtin-parser
// output (regenerated by parse_pdfs.go): no PDFium line-end hyphen markers and
// no running header or footer line repeated across pages.
func TestBilingualArXivParsedChunksAreClean(t *testing.T) {
	requireBilingualPapers(t)
	files, err := filepath.Glob(filepath.Join("..", "datasets", "bilingual_arxiv", "papers", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("glob papers: %v (%d files)", err, len(files))
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var p struct {
			SectionChunks []struct {
				Text string `json:"text"`
			} `json:"section_chunks"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		headers := 0
		for i, c := range p.SectionChunks {
			if strings.ContainsAny(c.Text, "\ufffe\u00ad") {
				t.Errorf("%s chunk %d still has a hyphen break marker", filepath.Base(f), i)
			}
			if strings.Contains(c.Text, "Published as a conference paper") {
				headers++
			}
		}
		// A header sitting outside the top lines of a table-heavy page can
		// survive once; a header on many pages means the stripping broke.
		if headers > 2 {
			t.Errorf("%s: running header in %d chunks", filepath.Base(f), headers)
		}
	}
}

// TestBilingualArXivNativeCJKGoldQuotes machine-verifies that every expected
// quote of a native-CJK query occurs in a text chunk, note or annotation of its
// gold paper, so native-CJK labels cannot drift from the committed material.
func TestBilingualArXivNativeCJKGoldQuotes(t *testing.T) {
	requireBilingualPapers(t)
	ds, err := searcheval.LoadExternalDataset(filepath.Join("..", "datasets", "bilingual_arxiv"))
	if err != nil {
		t.Fatal(err)
	}
	papers := map[string]searcheval.ExternalPaper{}
	for _, p := range ds.Papers {
		papers[p.ID] = p
	}
	native := 0
	for _, q := range ds.Queries {
		if !strings.HasSuffix(q.Language, "-native") {
			continue
		}
		native++
		if len(q.RelevantPapers) != 1 {
			t.Errorf("%s: want exactly one gold paper, got %v", q.ID, q.RelevantPapers)
			continue
		}
		p, ok := papers[q.RelevantPapers[0]]
		if !ok {
			t.Errorf("%s: unknown gold paper %s", q.ID, q.RelevantPapers[0])
			continue
		}
		var texts []string
		for _, c := range p.SectionChunks {
			texts = append(texts, c.Text)
		}
		texts = append(texts, p.Notes...)
		for _, a := range p.Annotations {
			texts = append(texts, a.Text+"\n"+a.Comment)
		}
		for _, quote := range q.ExpectedQuotes {
			found := false
			for _, text := range texts {
				if searcheval.PassageMatchesQuotes(text, []string{quote}) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: gold quote %q not found in %s", q.ID, quote, p.ID)
			}
		}
	}
	if native < 30 {
		t.Fatalf("expected >= 30 native-CJK queries, got %d", native)
	}
}

// requireBilingualPapers skips tests that need the local-only parsed paper
// texts (not committed; rebuild with eval/datasets/bilingual_arxiv/fetch_pdfs.py
// then parse_pdfs.go, see that directory's README).
func requireBilingualPapers(t *testing.T) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join("..", "datasets", "bilingual_arxiv", "papers", "*.json"))
	if len(files) == 0 {
		t.Skip("bilingual_arxiv papers/ not present (local-only third-party texts); see eval/datasets/bilingual_arxiv/README.md to rebuild")
	}
}

package searcheval_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
)

func TestSeedExternalDatasetWithLiveEmbedderHTTPTest(t *testing.T) {
	ctx := context.Background()

	// Orthogonal unit vectors in 256 dims so semantic retrieval only succeeds
	// if both document chunks and queries use the HTTP embedder (never SynthEmbedder).
	vecForText := func(text string) []float32 {
		v := make([]float32, 256)
		lower := strings.ToLower(text)
		switch {
		case strings.Contains(lower, "alpha") || strings.Contains(lower, "first concept"):
			v[0] = 1.0
		case strings.Contains(lower, "beta") || strings.Contains(lower, "second concept"):
			v[1] = 1.0
		default:
			v[2] = 1.0
		}
		return v
	}

	var embedCalls atomic.Int32
	var tagsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			tagsCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": "qwen3-embedding:0.6b", "digest": "sha256:testdigest"},
				},
			})
		case "/api/embed":
			embedCalls.Add(1)
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			embs := make([][]float32, len(req.Input))
			for i, in := range req.Input {
				embs[i] = vecForText(in)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"embeddings": embs,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ds := searcheval.ExternalDataset{
		Papers: []searcheval.ExternalPaper{
			{
				ID:       "p-alpha",
				Title:    "Alpha Paper",
				Abstract: "Unrelated abstract one.",
				Year:     2025,
				Venue:    "ICLR",
				Chunks:   []string{"First concept completely disjoint lexically."},
			},
			{
				ID:       "p-beta",
				Title:    "Beta Paper",
				Abstract: "Unrelated abstract two.",
				Year:     2025,
				Venue:    "NeurIPS",
				Chunks:   []string{"Second concept completely disjoint lexically."},
			},
		},
		Queries: []searcheval.EvalQuery{
			{
				ID:             "q-alpha",
				Category:       "semantic",
				Query:          "alpha",
				RelevantPapers: []string{"p-alpha"},
				ExpectedQuotes: []string{"First concept"},
			},
			{
				ID:             "q-beta",
				Category:       "semantic",
				Query:          "beta",
				RelevantPapers: []string{"p-beta"},
				ExpectedQuotes: []string{"Second concept"},
			},
		},
	}

	raw, err := json.Marshal(ds)
	if err != nil {
		t.Fatal(err)
	}
	dsPath := filepath.Join(t.TempDir(), "ds.json")
	if err := os.WriteFile(dsPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "quality",
		DatasetPath: dsPath,
		OllamaURL:   srv.URL,
		OllamaModel: "qwen3-embedding:0.6b",
	})
	if err != nil {
		t.Fatalf("searcheval.Run: %v", err)
	}
	if tagsCalls.Load() == 0 || embedCalls.Load() < 2 {
		t.Fatalf("expected live Ollama HTTP embedder calls for chunks and queries, got tags=%d embed=%d", tagsCalls.Load(), embedCalls.Load())
	}
	if rep.Quality == nil {
		t.Fatal("expected quality report")
	}
	byMode := make(map[string]searcheval.ModeMetrics)
	for _, m := range rep.Quality.Modes {
		byMode[m.Mode] = m
	}
	if byMode["semantic"].PaperRecall10 != 1.0 || byMode["semantic"].PassageRecall10 != 1.0 {
		t.Fatalf("expected semantic recall 1.0 via live HTTP embedder, got %+v", byMode["semantic"])
	}
	if byMode["hybrid"].PaperRecall10 != 1.0 || byMode["hybrid"].PassageRecall10 != 1.0 {
		t.Fatalf("expected hybrid recall 1.0 via live HTTP embedder, got %+v", byMode["hybrid"])
	}

	// Also verify OpenAI-compatible EmbedURL (/v1/embeddings) with Bearer auth.
	var oaiCalls atomic.Int32
	var seenAuth string
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		oaiCalls.Add(1)
		seenAuth = r.Header.Get("Authorization")
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i, in := range req.Input {
			data[i] = item{Index: i, Embedding: vecForText(in)}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer oaiSrv.Close()

	repOAI, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "quality",
		DatasetPath: dsPath,
		EmbedURL:    oaiSrv.URL,
		EmbedModel:  "text-embedding-3-small",
		EmbedAPIKey: "test-token-123",
	})
	if err != nil {
		t.Fatalf("searcheval.Run EmbedURL: %v", err)
	}
	if oaiCalls.Load() < 2 || seenAuth != "Bearer test-token-123" {
		t.Fatalf("expected OpenAI-compatible calls with Bearer auth, got calls=%d auth=%q", oaiCalls.Load(), seenAuth)
	}
	for _, m := range repOAI.Quality.Modes {
		if (m.Mode == "semantic" || m.Mode == "hybrid") && m.PaperRecall10 != 1.0 {
			t.Fatalf("expected 1.0 recall for %s via EmbedURL, got %+v", m.Mode, m)
		}
	}

	// Verify provenance fields & synthetic PrintReport banner.
	rawLive, err := json.Marshal(repOAI)
	if err != nil {
		t.Fatal(err)
	}
	var liveMap map[string]any
	if err := json.Unmarshal(rawLive, &liveMap); err != nil {
		t.Fatal(err)
	}
	if embVal, ok := liveMap["embedder"].(string); !ok || embVal == "" {
		t.Fatalf("expected non-empty embedder provenance in live report, got %v", liveMap)
	}
	if synVal, ok := liveMap["synthetic"].(bool); !ok || synVal {
		t.Fatalf("expected synthetic=false in live report, got %v", liveMap)
	}

	synthRep, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "quality",
		Papers:      12,
		Fulltext:    6,
		ChunksPaper: 2,
		Dim:         64,
		Iters:       1,
	})
	if err != nil {
		t.Fatalf("synthetic searcheval.Run: %v", err)
	}
	rawSynth, err := json.Marshal(synthRep)
	if err != nil {
		t.Fatal(err)
	}
	var synthMap map[string]any
	if err := json.Unmarshal(rawSynth, &synthMap); err != nil {
		t.Fatal(err)
	}
	if synVal, ok := synthMap["synthetic"].(bool); !ok || !synVal {
		t.Fatalf("expected synthetic=true in synthetic report, got %v", synthMap)
	}
	var reportBuf bytes.Buffer
	searcheval.PrintReport(&reportBuf, synthRep)
	if !strings.Contains(reportBuf.String(), "SYNTHETIC") {
		t.Fatalf("expected PrintReport to emit SYNTHETIC warning banner, got:\n%s", reportBuf.String())
	}
}

func TestReuseDBRejectsModelMismatchAndEmptyVectorIndex(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "reuse.db")

	// Seed a synthetic DB with 64-dim embeddings.
	if _, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "perf",
		Papers:      8,
		Fulltext:    6,
		ChunksPaper: 2,
		Dim:         64,
		Iters:       1,
		DBPath:      dbPath,
	}); err != nil {
		t.Fatalf("initial seed Run: %v", err)
	}

	// 1. Reusing the DB with a different live embedder model/dim must fail instead of loading 0 vectors.
	srv128 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/tags" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{{"name": "qwen3-embedding:0.6b", "digest": "sha256:other"}},
			})
			return
		}
		if r.URL.Path == "/api/embed" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"embeddings": [][]float32{make([]float32, 128)},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv128.Close()

	if _, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "perf",
		DBPath:      dbPath,
		ReuseDB:     true,
		Dim:         128,
		Iters:       1,
		OllamaURL:   srv128.URL,
		OllamaModel: "qwen3-embedding:0.6b",
	}); err == nil {
		t.Fatalf("expected ReuseDB with mismatched model/dim to return error, got nil")
	}

	// 2. Delete all stored paper embeddings while keeping papers; ReuseDB perf must fail loudly when idx.Len() == 0.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `DELETE FROM paper_embeddings`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	if _, err := searcheval.Run(ctx, searcheval.Options{
		Mode:    "perf",
		DBPath:  dbPath,
		ReuseDB: true,
		Dim:     64,
		Iters:   1,
	}); err == nil {
		t.Fatalf("expected ReuseDB perf with 0 loaded vectors for populated chunks to return error, got nil")
	}
}

func TestRunPerfBenchOllamaEndToEndPreservesPreloadedVectors(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "e2e-perf.db")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{{"name": "qwen3-embedding:0.6b", "digest": "sha256:test"}},
			})
		case "/api/embed":
			http.Error(w, "simulated embed failure", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// If OllamaEndToEnd returns HTTP 500 during query embedding, Run must return an error
	// instead of silently wiping idx or continuing with degraded semantic results.
	if _, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "perf",
		Papers:      8,
		Fulltext:    6,
		ChunksPaper: 2,
		Dim:         64,
		Iters:       1,
		DBPath:      dbPath,
		OllamaURL:   srv.URL,
		OllamaModel: "qwen3-embedding:0.6b",
	}); err == nil {
		t.Fatalf("expected RunPerfBench to fail when OllamaEndToEnd embed call fails, got nil")
	}

	// If OllamaEndToEnd succeeds with matching dim (64) on a synthetically seeded DB,
	// preloaded vectors are preserved (and mismatched dims fail loudly instead of wiping idx).
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{{"name": "qwen3-embedding:0.6b", "digest": "sha256:test"}},
			})
		case "/api/embed":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			embs := make([][]float32, len(req.Input))
			for i := range embs {
				v := make([]float32, 64)
				v[0] = 1.0
				embs[i] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer goodSrv.Close()

	rep, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "perf",
		Papers:      8,
		Fulltext:    6,
		ChunksPaper: 2,
		Dim:         64,
		Iters:       1,
		OllamaURL:   goodSrv.URL,
		OllamaModel: "qwen3-embedding:0.6b",
	})
	if err != nil {
		t.Fatalf("expected matching-dim OllamaEndToEnd on synthetic DB to succeed, got: %v", err)
	}
	if rep.Perf == nil || rep.Perf.OllamaEndToEnd == nil || rep.Perf.OllamaEndToEnd.Count != 5 {
		t.Fatalf("expected OllamaEndToEnd with 5 samples, got %+v", rep.Perf)
	}
}

func TestRunQualityEvalFailsOnDegradedSemanticSearch(t *testing.T) {
	ctx := context.Background()
	var embedCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{{"name": "qwen3-embedding:0.6b", "digest": "sha256:test"}},
			})
		case "/api/embed":
			// First call seeds chunks; subsequent calls are query embeddings during quality eval.
			if embedCount.Add(1) > 1 {
				http.Error(w, "query embed outage", http.StatusInternalServerError)
				return
			}
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			embs := make([][]float32, len(req.Input))
			for i := range embs {
				v := make([]float32, 64)
				v[0] = 1.0
				embs[i] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ds := searcheval.ExternalDataset{
		Papers: []searcheval.ExternalPaper{{
			ID: "p1", Title: "Alpha", Abstract: "Desc", Year: 2025, Venue: "ICLR", Chunks: []string{"chunk text"},
		}},
		Queries: []searcheval.EvalQuery{{
			ID: "q1", Category: "semantic", Query: "concept", RelevantPapers: []string{"p1"}, ExpectedQuotes: []string{"chunk text"},
		}},
	}
	raw, _ := json.Marshal(ds)
	dsPath := filepath.Join(t.TempDir(), "ds.json")
	if err := os.WriteFile(dsPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "quality",
		DatasetPath: dsPath,
		Dim:         64,
		OllamaURL:   srv.URL,
		OllamaModel: "qwen3-embedding:0.6b",
	}); err == nil {
		t.Fatalf("expected RunQualityEval to fail when query embedding degrades during semantic/hybrid eval, got nil")
	}
}

type mockReranker struct {
	calls int
}

func (m *mockReranker) Rerank(_ context.Context, query string, docs []string) ([]float64, error) {
	m.calls++
	qLow := strings.ToLower(query)
	scores := make([]float64, len(docs))
	for i, d := range docs {
		dLow := strings.ToLower(d)
		switch {
		case strings.Contains(qLow, "c-eval") && strings.Contains(dLow, "c-eval"):
			scores[i] = 10.0
		case strings.Contains(qLow, "100 languages") && strings.Contains(dLow, "target-rerank-hit"):
			scores[i] = 10.0
		default:
			scores[i] = 0.1
		}
	}
	return scores, nil
}

func TestRecallAtKLanguageBreakdownAndDirectoryDataset(t *testing.T) {
	ctx := context.Background()
	dsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dsDir, "papers"), 0o755); err != nil {
		t.Fatal(err)
	}

	manifest := map[string]any{
		"papers": []map[string]any{
			{
				"id":       "arxiv-2402.03216",
				"arxiv_id": "2402.03216",
				"title":    "BGE M3-Embedding",
				"abstract": "Multilingual retrieval embedding model.",
				"year":     2024,
				"venue":    "arXiv",
				"authors":  []string{"Jianlv Chen"},
				"tags":     []string{"multilingual"},
			},
			{
				"id":       "arxiv-2305.08322",
				"arxiv_id": "2305.08322",
				"title":    "C-Eval Chinese Suite",
				"abstract": "Chinese evaluation benchmark.",
				"year":     2023,
				"venue":    "arXiv",
				"authors":  []string{"Yuzhen Huang"},
				"tags":     []string{"zh"},
			},
		},
	}
	mRaw, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(dsDir, "manifest.json"), mRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	p1 := map[string]any{
		"id": "arxiv-2402.03216",
		"section_chunks": []map[string]any{
			{"section_path": "Abstract", "page_start": 0, "page_end": 0, "text": "BGE M3 supports over 100 languages with multi-granularity retrieval. target-rerank-hit"},
		},
	}
	p2 := map[string]any{
		"id": "arxiv-2305.08322",
		"section_chunks": []map[string]any{
			{"section_path": "Abstract", "page_start": 0, "page_end": 0, "text": "C-Eval evaluates Chinese foundation models across 52 disciplines."},
		},
	}
	b1, _ := json.Marshal(p1)
	b2, _ := json.Marshal(p2)
	if err := os.WriteFile(filepath.Join(dsDir, "papers", "2402.03216.json"), b1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dsDir, "papers", "2305.08322.json"), b2, 0o644); err != nil {
		t.Fatal(err)
	}

	queries := []searcheval.EvalQuery{
		{
			ID:             "q-en",
			Language:       "en",
			Category:       "hybrid",
			Query:          "multi-granularity retrieval 100 languages",
			RelevantPapers: []string{"arxiv-2402.03216"},
			ExpectedQuotes: []string{"BGE M3 supports over 100 languages"},
		},
		{
			ID:             "q-zh",
			Language:       "zh",
			Category:       "hybrid",
			Query:          "C-Eval 52 disciplines",
			RelevantPapers: []string{"arxiv-2305.08322"},
			ExpectedQuotes: []string{"52 disciplines"},
		},
	}
	qRaw, _ := json.Marshal(map[string]any{"queries": queries})
	if err := os.WriteFile(filepath.Join(dsDir, "queries.json"), qRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	rr := &mockReranker{}
	rep, err := searcheval.Run(ctx, searcheval.Options{
		Mode:        "quality",
		DatasetPath: dsDir,
		Dim:         64,
		Reranker:    rr,
		RerankTopK:  5,
	})
	if err != nil {
		t.Fatalf("searcheval.Run dir dataset: %v", err)
	}
	if rep.Quality == nil || len(rep.Quality.ByLanguage) != 2 {
		t.Fatalf("expected ByLanguage for en and zh, got %+v", rep.Quality)
	}
	if rep.IndexingMS <= 0 {
		t.Fatalf("expected positive IndexingMS, got %v", rep.IndexingMS)
	}
	for _, m := range rep.Quality.Modes {
		if m.Mode == "hybrid" {
			if m.PaperRecall1 != 1.0 || m.PaperRecall5 != 1.0 || m.PaperRecall10 != 1.0 {
				t.Fatalf("expected Recall@1/5/10 = 1.0, got %+v", m)
			}
			if m.PassageRecall1 != 1.0 || m.PassageRecall5 != 1.0 {
				t.Fatalf("expected PassageRecall@1/5 = 1.0, got %+v", m)
			}
		}
	}

	// Verify CompareProfiles compares multiple profile configs and reuses seeded DBs cleanly.
	cmpRep, err := searcheval.Run(ctx, searcheval.Options{
		DatasetPath:     dsDir,
		Dim:             64,
		Reranker:        &mockReranker{},
		RerankTopK:      5,
		CompareProfiles: []string{"synth", "synth+rerank"},
	})
	if err != nil {
		t.Fatalf("RunCompareProfiles: %v", err)
	}
	if len(cmpRep.Comparisons) != 2 {
		t.Fatalf("expected 2 profile comparisons, got %d", len(cmpRep.Comparisons))
	}
	if cmpRep.Comparisons[0].Reranker != "" || cmpRep.Comparisons[1].Reranker == "" {
		t.Fatalf("unexpected reranker provenance in comparisons: %+v", cmpRep.Comparisons)
	}
	if cmpRep.Comparisons[0].IndexingMS <= 0 || cmpRep.Comparisons[0].EmbedMS != cmpRep.Comparisons[1].EmbedMS {
		t.Fatalf("expected shared indexing/embed timings for base profile reuse, got %+v", cmpRep.Comparisons)
	}
	var cmpBuf bytes.Buffer
	searcheval.PrintReport(&cmpBuf, cmpRep)
	if !strings.Contains(cmpBuf.String(), "Embedding Profile Comparison") || !strings.Contains(cmpBuf.String(), "synth+rerank") {
		t.Fatalf("expected comparison table in PrintReport output:\n%s", cmpBuf.String())
	}
}

package search_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/store"
)

type stubReranker struct {
	scoreFn  func(query string, docs []string) ([]float64, error)
	gotCount int
}

func (r *stubReranker) Rerank(_ context.Context, query string, docs []string) ([]float64, error) {
	r.gotCount = len(docs)
	return r.scoreFn(query, docs)
}

type stubLocalityReranker struct {
	loopback bool
	calls    atomic.Int32
	fn       func(ctx context.Context, query string, docs []string) ([]float64, error)
}

func (s *stubLocalityReranker) IsLoopback() bool { return s.loopback }
func (s *stubLocalityReranker) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	s.calls.Add(1)
	return s.fn(ctx, query, docs)
}

func TestSearchRerankerTopKCapAndFailOpen(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Seed 35 papers so RerankTopK=99 is strictly capped at MaxRerankTopK (30).
	for i := 0; i < 35; i++ {
		pid := fmt.Sprintf("paper-%02d", i)
		title := fmt.Sprintf("Paper %02d on retrieval", i)
		body := fmt.Sprintf("alpha baseline passage %d retrieval retrieval", i)
		if i >= 20 {
			body = fmt.Sprintf("alpha beta gamma delta epsilon zeta eta %d retrieval retrieval", i)
		}
		if i == 15 {
			body = "alpha retrieval retrieval goldanswer"
		}
		insertPaper(t, db, seedPaper{
			id:      pid,
			seq:     int64(i + 1),
			title:   title,
			addedAt: int64(1000 + i),
		})
		insertPaperDocBlocks(t, db, pid, fmt.Sprintf("att-%02d", i), []docjson.Block{
			{Type: docjson.BlockParagraph, Text: body, Spans: []docjson.Span{{Page: 0}}},
		})
	}

	rr := &stubReranker{
		scoreFn: func(_ string, docs []string) ([]float64, error) {
			scores := make([]float64, len(docs))
			for i, d := range docs {
				if strings.Contains(d, "goldanswer") {
					scores[i] = 100.0
				} else {
					scores[i] = float64(i) * 0.1
				}
			}
			return scores, nil
		},
	}

	s, err := search.New(db, search.Options{
		Embedder:   &stubSearchEmbedder{dim: 4},
		Reranker:   rr,
		RerankTopK: 99, // exceeds hard cap 30
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "retrieval",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("SearchPapers failed: %v", err)
	}
	if rr.gotCount > search.MaxRerankTopK || rr.gotCount == 0 {
		t.Fatalf("reranker received %d candidates, want (0, %d]", rr.gotCount, search.MaxRerankTopK)
	}
	if len(res.Hits) == 0 || res.Hits[0].PaperID != "paper-15" {
		t.Fatalf("expected paper-15 reranked to #1, got %+v", res.Hits)
	}

	// Fail-open when reranker returns a transient runtime error.
	failingRR := &stubReranker{
		scoreFn: func(_ string, _ []string) ([]float64, error) {
			return nil, errors.New("temporary inference failure")
		},
	}
	sFailOpen, err := search.New(db, search.Options{
		Embedder:   &stubSearchEmbedder{dim: 4},
		Reranker:   failingRR,
		RerankTopK: 0, // defaults to 10
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	resFallback, err := sFailOpen.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "retrieval",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("expected fail-open fallback on reranker error, got %v", err)
	}
	if len(resFallback.Hits) == 0 {
		t.Fatalf("expected non-empty RRF results when reranker fails open")
	}
	if failingRR.gotCount != search.DefaultRerankTopK {
		t.Fatalf("expected default RerankTopK %d, got %d", search.DefaultRerankTopK, failingRR.gotCount)
	}

	// Canceled context must propagate instead of failing open.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sFailOpen.SearchPapers(canceledCtx, search.PaperSearchRequest{Query: "retrieval", Limit: 5}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled propagation, got %v", err)
	}
}

func TestSearchPapersRerankPrivacyAndGracefulDegradation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	nextSeq := 0
	insertPaperAndDoc := func(id, title, text string, priv int) {
		t.Helper()
		nextSeq++
		attID := "att-" + id
		sha := strings.Repeat("a", 60) + fmt.Sprintf("%04d", nextSeq)
		if _, err := db.Writer().ExecContext(ctx, `
			INSERT INTO papers (id, seq, title, type, private, added_at, updated_at)
			VALUES (?, ?, ?, 'article', ?, 1700000000000, 1700000000000)
		`, id, nextSeq, title, priv); err != nil {
			t.Fatalf("insert paper: %v", err)
		}
		if _, err := db.Writer().ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 100, 1000, 1, 'ok', 1000)
		`, attID, id, id+"/main.pdf", sha); err != nil {
			t.Fatalf("insert attachment: %v", err)
		}
		doc := &docjson.Document{
			AttachmentSHA256: sha,
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "cfg",
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792, Label: "1"}},
			Blocks: []docjson.Block{
				{ID: "b1", Type: docjson.BlockParagraph, Text: text, Spans: []docjson.Span{{Page: 0}}},
			},
		}
		prep, err := paperdoc.PrepareFromDoc(id, attID, sha, doc, 1700000000000)
		if err != nil {
			t.Fatalf("PrepareFromDoc: %v", err)
		}
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
			return err
		}); err != nil {
			t.Fatalf("UpsertTx: %v", err)
		}
	}

	insertPaperAndDoc("p1", "Paper One", "transformer attention mechanisms baseline", 0)
	insertPaperAndDoc("p2", "Paper Two", "transformer attention mechanisms rerank target", 0)

	libDir := t.TempDir()
	// Baseline order before reranking.
	sBase, err := search.New(db.Reader(), search.Options{LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	baseRes, err := sBase.SearchPapers(ctx, search.PaperSearchRequest{Query: "transformer attention", ExcludePrivate: true})
	if err != nil || len(baseRes.Hits) != 2 {
		t.Fatalf("baseline SearchPapers: hits=%d err=%v", len(baseRes.Hits), err)
	}

	// 1. Reranker reverses order without mixing raw scores.
	rr := &stubLocalityReranker{
		loopback: false,
		fn: func(_ context.Context, _ string, docs []string) ([]float64, error) {
			scores := make([]float64, len(docs))
			for i := range docs {
				scores[i] = float64(i + 1)
			}
			return scores, nil
		},
	}
	s, err := search.New(db.Reader(), search.Options{Reranker: rr, RerankTopK: 10, LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "transformer attention", ExcludePrivate: true})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if len(res.Hits) != 2 || rr.calls.Load() != 1 {
		t.Fatalf("expected 2 hits and 1 rerank call, got hits=%d calls=%d", len(res.Hits), rr.calls.Load())
	}
	if res.Hits[0].PaperID != baseRes.Hits[1].PaperID || res.Hits[1].PaperID != baseRes.Hits[0].PaperID {
		t.Fatalf("expected reranker to reverse order: base=[%s,%s] got=[%s,%s]",
			baseRes.Hits[0].PaperID, baseRes.Hits[1].PaperID, res.Hits[0].PaperID, res.Hits[1].PaperID)
	}
	if res.Hits[0].Score != baseRes.Hits[1].Score || res.Hits[1].Score != baseRes.Hits[0].Score {
		t.Fatalf("expected pure RRF scores preserved: base=[%v,%v] got=[%v,%v]",
			baseRes.Hits[1].Score, baseRes.Hits[0].Score, res.Hits[0].Score, res.Hits[1].Score)
	}

	// 2. Reranker error gracefully degrades to RRF order without failing search.
	rrErr := &stubLocalityReranker{
		loopback: true,
		fn: func(context.Context, string, []string) ([]float64, error) {
			return nil, errors.New("upstream unavailable")
		},
	}
	sErr, err := search.New(db.Reader(), search.Options{Reranker: rrErr, LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	resDeg, err := sErr.SearchPapers(ctx, search.PaperSearchRequest{Query: "transformer attention"})
	if err != nil || len(resDeg.Hits) != 2 || resDeg.DegradedReason == "" {
		t.Fatalf("expected graceful degradation with 2 hits, got hits=%d degraded=%q err=%v", len(resDeg.Hits), resDeg.DegradedReason, err)
	}

	// 3. Remote reranker MUST NOT be called when candidate window includes a private paper.
	insertPaperAndDoc("p3-priv", "Private Manuscript", "transformer attention confidential draft", 1)
	rrRemote := &stubLocalityReranker{
		loopback: false,
		fn: func(context.Context, string, []string) ([]float64, error) {
			t.Fatal("remote reranker must not receive private paper text")
			return nil, nil
		},
	}
	sPriv, err := search.New(db.Reader(), search.Options{Reranker: rrRemote, LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	resPriv, err := sPriv.SearchPapers(ctx, search.PaperSearchRequest{Query: "transformer attention", ExcludePrivate: false})
	if err != nil || len(resPriv.Hits) != 3 {
		t.Fatalf("expected 3 hits without remote rerank call, got %d err=%v", len(resPriv.Hits), err)
	}
	if rrRemote.calls.Load() != 0 {
		t.Fatalf("remote reranker was called %d times on private candidate set", rrRemote.calls.Load())
	}

	// 4. Built-in (in-process) reranker MAY still run on private papers.
	rrBuiltin := &stubReranker{
		scoreFn: func(_ string, docs []string) ([]float64, error) {
			scores := make([]float64, len(docs))
			for i, d := range docs {
				if strings.Contains(d, "confidential") {
					scores[i] = 10.0
				}
			}
			return scores, nil
		},
	}
	sBuiltinPriv, err := search.New(db.Reader(), search.Options{Reranker: rrBuiltin, LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	resBuiltinPriv, err := sBuiltinPriv.SearchPapers(ctx, search.PaperSearchRequest{Query: "transformer attention", ExcludePrivate: false})
	if err != nil || len(resBuiltinPriv.Hits) != 3 || resBuiltinPriv.Hits[0].PaperID != "p3-priv" {
		t.Fatalf("expected built-in reranker to run on private papers and promote p3-priv, got %+v err=%v", resBuiltinPriv.Hits, err)
	}
}

func TestRegression_SearchPapersRerankScoreScaleDoesNotInvertRanking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	nextSeq := 0
	insert := func(id, title, text string) {
		t.Helper()
		nextSeq++
		attID := "att-" + id
		sha := strings.Repeat("b", 60) + fmt.Sprintf("%04d", nextSeq)
		if _, err := db.Writer().ExecContext(ctx, `
			INSERT INTO papers (id, seq, title, type, private, added_at, updated_at)
			VALUES (?, ?, ?, 'article', 0, 1700000000000, 1700000000000)
		`, id, nextSeq, title); err != nil {
			t.Fatalf("insert paper %s: %v", id, err)
		}
		if _, err := db.Writer().ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 100, 1000, 1, 'ok', 1000)
		`, attID, id, id+"/main.pdf", sha); err != nil {
			t.Fatalf("insert attachment %s: %v", id, err)
		}
		doc := &docjson.Document{
			AttachmentSHA256: sha,
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "cfg",
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792, Label: "1"}},
			Blocks: []docjson.Block{
				{ID: "b1", Type: docjson.BlockParagraph, Text: text, Spans: []docjson.Span{{Page: 0}}},
			},
		}
		prep, err := paperdoc.PrepareFromDoc(id, attID, sha, doc, 1700000000000)
		if err != nil {
			t.Fatalf("PrepareFromDoc: %v", err)
		}
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
			return err
		}); err != nil {
			t.Fatalf("UpsertTx %s: %v", id, err)
		}
	}

	insert("p_tail", "Alpha", "sparse attention kernel benchmark alpha")
	insert("p_second", "Beta", "sparse attention kernel benchmark beta")
	insert("p_best", "Gamma", "sparse attention kernel benchmark gamma")

	rr := &stubLocalityReranker{
		loopback: true,
		fn: func(_ context.Context, _ string, docs []string) ([]float64, error) {
			scores := make([]float64, len(docs))
			for i, d := range docs {
				switch {
				case strings.Contains(d, "gamma"):
					scores[i] = -0.05
				case strings.Contains(d, "beta"):
					scores[i] = -0.20
				default:
					scores[i] = math.Inf(-1)
				}
			}
			return scores, nil
		},
	}

	s, err := search.New(db.Reader(), search.Options{Reranker: rr, RerankTopK: 3, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "sparse attention kernel", Limit: 10})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if len(res.Hits) != 3 {
		t.Fatalf("expected 3 paper hits, got %d", len(res.Hits))
	}
	if res.Hits[0].PaperID != "p_best" || res.Hits[1].PaperID != "p_second" || res.Hits[2].PaperID != "p_tail" {
		t.Fatalf("score scale inversion regression: got order [%s, %s, %s], want [p_best, p_second, p_tail]",
			res.Hits[0].PaperID, res.Hits[1].PaperID, res.Hits[2].PaperID)
	}
}

type stubSearchEmbedder struct{ dim int }

func (e *stubSearchEmbedder) ModelID() string { return "stub" }
func (e *stubSearchEmbedder) Dim() int        { return e.dim }
func (e *stubSearchEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, e.dim)
		out[i][0] = 1
	}
	return out, nil
}
func (e *stubSearchEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	v := make([]float32, e.dim)
	v[0] = 1
	return v, nil
}

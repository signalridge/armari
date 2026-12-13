package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/sched"
)

func setupOpenAIEmbedContainer(t *testing.T, handler http.HandlerFunc) (*wire.Container, string, <-chan struct{}) {
	t.Helper()
	ctx := testContext(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c, _, libDir, wake := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureEmbedding: %v", err)
	}
	return c, libDir, wake
}

func makeOpenAIEmbedResp(inputs []string) map[string]any {
	type item struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	data := make([]item, len(inputs))
	for i := range inputs {
		v := make([]float32, 256)
		v[0] = 1.0
		v[1] = float32(i+1) * 0.01
		data[i] = item{Index: i, Embedding: v}
	}
	return map[string]any{"data": data}
}

func TestEmbedSched_BatchSizeCappedAt16(t *testing.T) {
	ctx := testContext(t)

	var (
		mu         sync.Mutex
		batchSizes []int
	)
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(req.Input))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Large Paper", CitationKey: "l2026batch"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	const totalChunks = 45
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for i := 0; i < totalChunks; i++ {
			txt := fmt.Sprintf("chunk body paragraph %d with distinct content", i)
			res, err := tx.ExecContext(ctx, `
				INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count)
				VALUES (?, 'text', '1 Intro', ?, ?, 8)
			`, p.ID, i, txt)
			if err != nil {
				return err
			}
			cid, _ := res.LastInsertId()
			if err := ftsindex.InsertChunk(ctx, tx, cid, txt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)

	mu.Lock()
	sizes := append([]int(nil), batchSizes...)
	mu.Unlock()
	if len(sizes) < 3 {
		t.Fatalf("expected at least 3 batches for %d chunks (<= %d each), got %v", totalChunks, sched.MaxEmbedBatchSize, sizes)
	}
	sum := 0
	for _, sz := range sizes {
		if sz <= 0 || sz > sched.MaxEmbedBatchSize {
			t.Fatalf("batch size %d out of allowed bounds [1, %d]: all=%v", sz, sched.MaxEmbedBatchSize, sizes)
		}
		sum += sz
	}
	if sum != totalChunks {
		t.Fatalf("embedded total = %d, want %d", sum, totalChunks)
	}
}

func TestEmbedSched_RechunkingReusesVectorsByContentHash(t *testing.T) {
	ctx := testContext(t)

	var (
		mu         sync.Mutex
		inputCount int
		allInputs  []string
	)
	c, libDir, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		inputCount += len(req.Input)
		allInputs = append(allInputs, req.Input...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Rechunk Reuse Paper", CitationKey: "r2026reuse"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}

	attID := "att-rechunk-1"
	docID := "doc-rechunk-1"
	sha := strings.Repeat("a", 64)
	artDirRel := filepath.ToSlash(filepath.Join("parsed", attID, docID))
	artDirAbs := filepath.Join(libDir, filepath.FromSlash(artDirRel))
	if err := os.MkdirAll(artDirAbs, 0o755); err != nil {
		t.Fatal(err)
	}

	writeDocJSON := func(paragraphs []string) {
		blocks := make([]docjson.Block, 0, len(paragraphs))
		for i, text := range paragraphs {
			sec := fmt.Sprintf("Section %d", i+1)
			blocks = append(blocks, docjson.Block{
				ID:          fmt.Sprintf("b%d", i+1),
				Type:        docjson.BlockParagraph,
				SectionPath: []string{sec},
				Text:        text,
				Spans:       []docjson.Span{docjson.PageSpan(i)},
			})
		}
		doc := &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "1",
			ConfigHash:       "cfg1",
			AttachmentSHA256: sha,
			Pages: []docjson.Page{
				{Index: 0, Width: 612, Height: 792},
				{Index: 1, Width: 612, Height: 792},
				{Index: 2, Width: 612, Height: 792},
			},
			Blocks: blocks,
		}
		raw, err := docjson.Encode(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(artDirAbs, "doc.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	initialParas := []string{
		"First unchanged scientific paragraph discussing neural retrieval architecture.",
		"Second unchanged scientific paragraph discussing sparse lexical scoring.",
		"Third paragraph that will be edited during rechunking.",
	}
	writeDocJSON(initialParas)

	now := time.Now().UnixMilli()
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', 'dummy.pdf', 'application/pdf', ?, 100, ?, 'ok', ?)
		`, attID, p.ID, sha, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
			VALUES (?, ?, ?, 'builtin', '1', 'cfg1', 'ok', 1, ?, ?)
		`, docID, attID, sha, artDirRel, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	// Run initial chunk -> embed.
	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ChunkJobArgs{
		PaperID:      p.ID,
		AttachmentID: attID,
		DocID:        docID,
	}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindChunk, p.ID, "v1"),
		Priority:  sched.PriorityBackground,
	}, nil); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobChunk, model.JobDone)
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)

	mu.Lock()
	firstRunInputs := inputCount
	inputCount = 0
	allInputs = nil
	mu.Unlock()
	if firstRunInputs == 0 {
		t.Fatalf("expected initial embed run to send chunks, got 0")
	}

	// Update doc.json so 2 chunks stay identical and 1 changes, then trigger re-chunking.
	updatedParas := []string{
		initialParas[0],
		initialParas[1],
		"Third paragraph has been revised with brand new phrasing.",
	}
	writeDocJSON(updatedParas)

	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ChunkJobArgs{
		PaperID:        p.ID,
		AttachmentID:   attID,
		DocID:          docID,
		ChunkerVersion: "v2",
	}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindChunk, p.ID, "v2"),
		Priority:  sched.PriorityBackground,
	}, nil); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, ctx, wake, "rechunked embed complete", func() (bool, error) {
		var cnt int
		err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM embeddings e
			JOIN chunks c ON c.id = e.chunk_id
			WHERE c.paper_id = ? AND c.text LIKE '%brand new phrasing%'
		`, p.ID).Scan(&cnt)
		return cnt == 1, err
	})

	mu.Lock()
	secondRunInputs := inputCount
	reEmbedded := append([]string(nil), allInputs...)
	mu.Unlock()

	if secondRunInputs >= firstRunInputs {
		t.Fatalf("expected vector reuse on re-chunking: first=%d inputs, second=%d inputs (%v)", firstRunInputs, secondRunInputs, reEmbedded)
	}
	if secondRunInputs != 1 {
		t.Fatalf("expected only 1 changed chunk sent to embedder after re-chunking, got %d (%v)", secondRunInputs, reEmbedded)
	}
}

func TestEmbedSched_429PausesProviderPoolAndSnoozesWithoutBurningAttempts(t *testing.T) {
	ctx := testContext(t)

	var (
		hit429   atomic.Bool
		calls    atomic.Int32
		calls429 atomic.Int32
	)
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if hit429.CompareAndSwap(false, true) {
			calls429.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Rate Limit P1", CitationKey: "rl2026a"}
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Rate Limit P2", CitationKey: "rl2026b"}
	if err := c.Library.CreatePaper(ctx, &p1); err != nil {
		t.Fatal(err)
	}
	if err := c.Library.CreatePaper(ctx, &p2); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count) VALUES (?, 'text', '', 0, 'rate limit chunk one', 4), (?, 'text', '', 0, 'rate limit chunk two', 4)`, p1.ID, p2.ID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	j1, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p1.ID}, sched.PriorityBackground, false)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p2.ID}, sched.PriorityBackground, false)
	if err != nil {
		t.Fatal(err)
	}

	waitJobStatus(t, ctx, c, wake, p1.ID, model.JobEmbed, model.JobDone)
	waitJobStatus(t, ctx, c, wake, p2.ID, model.JobEmbed, model.JobDone)

	v1, _ := c.Sched.GetJob(ctx, j1.ID)
	v2, _ := c.Sched.GetJob(ctx, j2.ID)
	if v1.Attempt != 1 || v2.Attempt != 1 {
		t.Fatalf("expected 429 defer/snooze to not consume attempts, got attempts p1=%d p2=%d", v1.Attempt, v2.Attempt)
	}
	if calls429.Load() != 1 {
		t.Fatalf("expected single 429 response to pause pool, got %d", calls429.Load())
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 total HTTP calls (1x 429 + 2x ok), got %d", calls.Load())
	}
}

func TestEmbedSched_CancelByPaperPreventsLanding(t *testing.T) {
	ctx := testContext(t)

	inHTTP := make(chan struct{})
	releaseHTTP := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseHTTP) }) }
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case inHTTP <- struct{}{}:
		default:
		}
		// Wait for release (ignoring request context to exercise FenceTx).
		<-releaseHTTP
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})
	defer closeRelease()

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Cancel Paper", CitationKey: "c2026p"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count) VALUES (8801, ?, 'text', '', 0, 'canceled paper chunk', 4)`, p.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	<-inHTTP

	canceledIDs, err := c.Sched.CancelByPaper(ctx, p.ID)
	if err != nil {
		t.Fatalf("CancelByPaper: %v", err)
	}
	if len(canceledIDs) != 1 {
		t.Fatalf("canceledIDs = %v, want 1", canceledIDs)
	}

	// Unblock the in-flight HTTP call AFTER CancelByPaper committed: FenceTx must reject landing results.
	closeRelease()
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobCanceled)

	var embCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings WHERE chunk_id = 8801`).Scan(&embCount); err != nil {
		t.Fatal(err)
	}
	if embCount != 0 {
		t.Fatalf("cancelled embed job landed %d rows in embeddings, want 0", embCount)
	}
}

type stubParserForTest struct {
	name, version, cfgHash string
}

func (s stubParserForTest) Name() string                                         { return s.name }
func (s stubParserForTest) Version(context.Context) (string, error)              { return s.version, nil }
func (s stubParserForTest) ConfigHash() string                                   { return s.cfgHash }
func (s stubParserForTest) Available(context.Context) bool                       { return true }
func (s stubParserForTest) Capabilities() parse.Capabilities                     { return parse.Capabilities{} }
func (s stubParserForTest) Parse(context.Context, string) (*parse.Result, error) { return nil, nil }

type testSchedChunkEnqueuer struct {
	s *sched.Scheduler
}

func (e testSchedChunkEnqueuer) EnqueueChunkJobTx(ctx context.Context, tx *sql.Tx, paperID, attachmentID, docID, docSHA256, parser, parserVersion, configHash string, _ int64) error {
	args := pipeline.ChunkJobArgs{
		PaperID:      paperID,
		AttachmentID: attachmentID,
		DocID:        docID,
	}
	_, err := e.s.InsertTx(ctx, tx, args, sched.JobMeta{
		PaperID:   paperID,
		DocKey:    args.GetDocKey(),
		DedupeKey: sched.DedupeKey(pipeline.KindChunk, attachmentID, docID, parser, parserVersion, configHash),
		Priority:  sched.PriorityInteractive,
	}, nil)
	return err
}

func TestEmbedSched_ParserUpgradeReusesEmbeddingsByContentHash(t *testing.T) {
	ctx := testContext(t)

	var (
		mu             sync.Mutex
		embeddedInputs []string
	)
	c, libDir, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		embeddedInputs = append(embeddedInputs, req.Input...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Parser Upgrade Paper", CitationKey: "upgrade2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("d", 64)
	now := time.Now().UnixMilli()
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-upg', ?, 'main', 'managed', 'upgrade.pdf', 'application/pdf', ?, 1234, ?, 'ok', ?)
		`, p.ID, sha, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	sharedText := "Shared body paragraph whose content remains identical across parser upgrades for vector reuse verification."
	enq := testSchedChunkEnqueuer{s: c.Sched}

	// 1. Save builtin parse result -> becomes current, runs chunk -> embed.
	builtinDoc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "1.0.0",
		ConfigHash:       "b1",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "b1", Type: docjson.BlockParagraph, Text: sharedText, Spans: []docjson.Span{docjson.PageSpan(0)}},
		},
	}
	prepBuiltin, err := parse.PrepareOutcome(ctx, libDir, "att-upg", sha, stubParserForTest{"builtin", "1.0.0", "b1"}, &parse.Result{Doc: builtinDoc}, nil, parse.SaveOptions{JobEnqueuer: enq})
	if err != nil {
		t.Fatalf("PrepareOutcome builtin: %v", err)
	}
	var builtinDocID string
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		doc, switched, err := parse.SavePreparedTx(ctx, tx, prepBuiltin, parse.SaveOptions{JobEnqueuer: enq})
		if err != nil {
			return err
		}
		if !switched || !doc.IsCurrent {
			return fmt.Errorf("expected builtin to become current: switched=%v current=%v", switched, doc.IsCurrent)
		}
		builtinDocID = doc.ID
		return nil
	}); err != nil {
		t.Fatalf("SavePreparedTx builtin: %v", err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobChunk, model.JobDone)
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)

	mu.Lock()
	initialEmbeds := len(embeddedInputs)
	mu.Unlock()
	if initialEmbeds != 1 {
		t.Fatalf("initial embedded inputs = %d, want 1", initialEmbeds)
	}

	// 2. Upgrade to docling with identical chunk text (plus coordinates so SelectBest upgrades).
	// SavePreparedTx must NOT delete existing chunks/embeddings before the chunk job runs,
	// so the chunk job snapshots and reuses the existing embedding with zero new embed API calls.
	doclingDoc := &docjson.Document{
		Parser:           "docling",
		ParserVersion:    "2.0.0",
		ConfigHash:       "d1",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{
				ID:    "d1",
				Type:  docjson.BlockParagraph,
				Text:  sharedText,
				Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 100, 500, 140})},
			},
		},
	}
	prepDocling, err := parse.PrepareOutcome(ctx, libDir, "att-upg", sha, stubParserForTest{"docling", "2.0.0", "d1"}, &parse.Result{Doc: doclingDoc}, nil, parse.SaveOptions{JobEnqueuer: enq})
	if err != nil {
		t.Fatalf("PrepareOutcome docling: %v", err)
	}
	var doclingDocID string
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		doc, switched, err := parse.SavePreparedTx(ctx, tx, prepDocling, parse.SaveOptions{JobEnqueuer: enq})
		if err != nil {
			return err
		}
		if !switched || !doc.IsCurrent {
			return fmt.Errorf("expected docling to become current: switched=%v current=%v", switched, doc.IsCurrent)
		}
		doclingDocID = doc.ID
		// Verify inside the switch tx that old builtin chunk and its embedding were NOT deleted.
		var oldChunks, oldEmbs int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE doc_id = ?`, builtinDocID).Scan(&oldChunks); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings e JOIN chunks c ON c.id = e.chunk_id WHERE c.doc_id = ?`, builtinDocID).Scan(&oldEmbs); err != nil {
			return err
		}
		if oldChunks != 1 || oldEmbs != 1 {
			return fmt.Errorf("switch prematurely deleted chunks/embeddings: chunks=%d embs=%d", oldChunks, oldEmbs)
		}
		return nil
	}); err != nil {
		t.Fatalf("SavePreparedTx docling: %v", err)
	}

	// Wait until the new docling chunk exists and the follow-up embed job finishes.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var newChunks, newEmbs, activeJobs int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE doc_id = ?`, doclingDocID).Scan(&newChunks)
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings e JOIN chunks c ON c.id = e.chunk_id WHERE c.doc_id = ?`, doclingDocID).Scan(&newEmbs)
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job rj JOIN sched_jobs sj ON sj.river_job_id = rj.id WHERE sj.paper_id = ? AND rj.state NOT IN ('completed','discarded','cancelled')`, p.ID).Scan(&activeJobs)
		if newChunks == 1 && newEmbs == 1 && activeJobs == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	var oldChunksAfter, newChunksAfter, newEmbsAfter int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE doc_id = ?`, builtinDocID).Scan(&oldChunksAfter)
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE doc_id = ?`, doclingDocID).Scan(&newChunksAfter)
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings e JOIN chunks c ON c.id = e.chunk_id WHERE c.doc_id = ?`, doclingDocID).Scan(&newEmbsAfter)
	if oldChunksAfter != 0 {
		t.Fatalf("old builtin chunks after rechunk = %d, want 0", oldChunksAfter)
	}
	if newChunksAfter != 1 || newEmbsAfter != 1 {
		t.Fatalf("docling chunks=%d embs=%d, want 1/1", newChunksAfter, newEmbsAfter)
	}

	mu.Lock()
	afterUpgradeEmbeds := len(embeddedInputs)
	mu.Unlock()
	if afterUpgradeEmbeds != initialEmbeds {
		t.Fatalf("parser upgrade triggered %d new embedding calls (total %d vs initial %d), want 0 reused via content/input hash", afterUpgradeEmbeds-initialEmbeds, afterUpgradeEmbeds, initialEmbeds)
	}
}

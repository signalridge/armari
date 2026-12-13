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

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

func newTestContainer(t *testing.T) (*wire.Container, string, string, <-chan struct{}) {
	t.Helper()
	ctx := testContext(t)
	dataDir := t.TempDir()
	libDir := t.TempDir()
	wake := newJobWakeHook()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks:  wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close(context.Background())
	})
	return c, dataDir, libDir, wake.ch
}

func copySamplePDF(t *testing.T, dir, name string) string {
	t.Helper()
	src := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read sample pdf: %v", err)
	}
	dst := filepath.Join(dir, name)
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatalf("write pdf copy: %v", err)
	}
	return dst
}

func writeSimpleTestPDF(t *testing.T, path, title, author, body string) {
	t.Helper()
	escape := func(s string) string {
		s = strings.ReplaceAll(s, `\`, `\\`)
		s = strings.ReplaceAll(s, `(`, `\(`)
		return strings.ReplaceAll(s, `)`, `\)`)
	}
	stream := fmt.Sprintf("BT\n/F1 16 Tf 72 710 Td (%s) Tj\n/F1 11 Tf 0 -24 Td (%s) Tj\n0 -24 Td (%s) Tj\nET\n",
		escape(title), escape(author), escape(body))
	var buf strings.Builder
	var offsets [6]int
	writeObj := func(idx int, bodyStr string) {
		offsets[idx] = buf.Len()
		buf.WriteString(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", idx, bodyStr))
	}
	buf.WriteString("%PDF-1.4\n")
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>")
	writeObj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	writeObj(5, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	xrefPos := buf.Len()
	buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		buf.WriteString(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
	}
	buf.WriteString(fmt.Sprintf("trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefPos))
	if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
		t.Fatalf("write test pdf: %v", err)
	}
}

func waitJobStatus(t *testing.T, ctx context.Context, c *wire.Container, wake <-chan struct{}, paperID, kind string, wantStatuses ...string) model.Job {
	t.Helper()
	want := make(map[string]bool, len(wantStatuses))
	for _, s := range wantStatuses {
		want[s] = true
	}
	var out model.Job
	waitUntil(t, ctx, wake, fmt.Sprintf("job kind=%s statuses=%v", kind, wantStatuses), func() (bool, error) {
		if c.Sched == nil {
			return false, nil
		}
		views, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Kinds: []string{kind}, Limit: 20})
		if err != nil {
			return false, err
		}
		for _, v := range views {
			j := wire.SchedViewToModel(v)
			if want[j.Status] {
				out = j
				return true, nil
			}
		}
		return false, nil
	})
	return out
}

// I3: Duplicate PDF import must not leave an attachmentless active draft, while preserving user-edited drafts.
func TestFixPipeline_I3_DuplicateImportDiscardsUneditedDraftPreservesEdited(t *testing.T) {
	ctx := testContext(t)
	c, _, _, _ := newTestContainer(t)

	pdfPath := copySamplePDF(t, t.TempDir(), "dup.pdf")

	// Sequential duplicate import.
	r1 := mustImportTestFile(t, ctx, c, pdfPath)
	_ = r1
	r2, err := importTestFilesViaOps(t, ctx, c, []string{pdfPath}, model.LinkManaged)
	if err != nil {
		t.Fatalf("second import error: %v", err)
	}
	if r2.Duplicates != 1 || len(r2.Items) != 1 || r2.Items[0].Outcome != "duplicate" {
		t.Fatalf("second import unexpected: %+v", r2)
	}

	var activePapers, attCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE deleted_at IS NULL`).Scan(&activePapers); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments`).Scan(&attCount); err != nil {
		t.Fatal(err)
	}
	if activePapers != 1 || attCount != 1 {
		t.Fatalf("after sequential duplicate import: activePapers=%d attachments=%d, want 1 and 1", activePapers, attCount)
	}

	// Concurrent duplicate imports.
	const workers = 4
	var wg sync.WaitGroup
	outcomes := make([]ops.ImportResultOut, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			outcomes[idx], errs[idx] = importTestFilesViaOps(t, ctx, c, []string{pdfPath}, model.LinkManaged)
		}(i)
	}
	wg.Wait()
	for i, o := range outcomes {
		if errs[i] != nil || o.Duplicates != 1 || len(o.Items) != 1 || o.Items[0].Outcome != "duplicate" {
			t.Fatalf("concurrent import %d unexpected: out=%+v err=%v", i, o, errs[i])
		}
	}
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE deleted_at IS NULL`).Scan(&activePapers); err != nil {
		t.Fatal(err)
	}
	if activePapers != 1 {
		t.Fatalf("after concurrent duplicate imports: activePapers=%d, want 1", activePapers)
	}

	// Edited draft must be preserved when ResolveDuplicateDraft detects a duplicate.
	editedDraft := model.Paper{
		Status: model.StatusDraft,
		Type:   "article",
		Title:  "Temporary Draft",
		DOI:    "10.1000/i3-edited-dup",
	}
	existing := model.Paper{
		Status: model.StatusOK,
		Type:   "article",
		Title:  "Existing Target Paper",
		DOI:    "10.1000/i3-edited-dup",
	}
	if err := c.Library.CreatePaper(ctx, &existing); err != nil {
		t.Fatalf("CreatePaper existing: %v", err)
	}
	if err := c.Library.CreatePaper(ctx, &editedDraft); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	newTitle := "User Edited Title"
	if _, err := c.Library.UpdatePaper(ctx, editedDraft.ID, library.PaperUpdate{Title: &newTitle}); err != nil {
		t.Fatalf("UpdatePaper: %v", err)
	}
	dupRes, err := c.Library.ResolveDuplicateDraft(ctx, editedDraft.ID)
	if err != nil {
		t.Fatalf("ResolveDuplicateDraft: %v", err)
	}
	if dupRes.AutoMerged || !dupRes.MarkedDuplicate {
		t.Fatalf("expected user-edited draft to be preserved as suspected duplicate, got %+v", dupRes)
	}
	got, err := c.Library.GetPaper(ctx, editedDraft.ID)
	if err != nil || got.Title != newTitle {
		t.Fatalf("edited draft was not preserved: err=%v paper=%+v", err, got)
	}
}

// I4: Enqueue failure must prevent upstream completion, and fetch_pdf retry after attachment commit must still enqueue parse.builtin.
func TestFixPipeline_I4_EnqueueFailureAndFetchPDFCrashRecovery(t *testing.T) {
	ctx := testContext(t)
	c, _, libDir, wake := newTestContainer(t)

	pdfPath := copySamplePDF(t, t.TempDir(), "i4_test.pdf")

	// Part A: trigger rejects inserting scrape job; identify must NOT mark done while trigger is active,
	// and once trigger is dropped, retry succeeds and enqueues scrape.
	if _, err := c.DB.Writer().ExecContext(ctx, `
		CREATE TRIGGER block_scrape_insert
		BEFORE INSERT ON river_job
		WHEN NEW.kind = 'scrape'
		BEGIN
			SELECT RAISE(ABORT, 'inject scrape enqueue failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	res := mustImportTestFile(t, ctx, c, pdfPath)
	paperID := res.PaperID

	// Wait for identify to fail/backoff at least once (stay queued with attempts >= 1, NOT done).
	waitUntil(t, ctx, wake, "identify attempt under scrape trigger failure", func() (bool, error) {
		views, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Kinds: []string{model.JobIdentify}, Limit: 5})
		if err != nil {
			return false, err
		}
		if len(views) > 0 {
			j := wire.SchedViewToModel(views[0])
			if j.Status == model.JobDone {
				t.Fatalf("identify marked done despite scrape enqueue failure")
			}
			if j.Attempts >= 1 {
				return true, nil
			}
		}
		return false, nil
	})

	// Verify 0 scrape jobs exist while blocked.
	scrapes, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Kinds: []string{model.JobScrape}, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(scrapes) != 0 {
		t.Fatalf("expected 0 scrape jobs while blocked, got %d", len(scrapes))
	}

	// Drop trigger and manually retry identify (to avoid waiting full backoff) -> must succeed and enqueue scrape.
	if _, err := c.DB.Writer().ExecContext(ctx, `DROP TRIGGER block_scrape_insert`); err != nil {
		t.Fatal(err)
	}
	idViews, _ := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Kinds: []string{model.JobIdentify}, Limit: 5})
	_ = c.Sched.RetryJob(ctx, idViews[0].ID)

	waitJobStatus(t, ctx, c, wake, paperID, model.JobIdentify, model.JobDone)
	scrapes, err = c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Kinds: []string{model.JobScrape}, Limit: 5})
	if err != nil || len(scrapes) == 0 {
		t.Fatalf("expected scrape job after identify retry, got len=%d err=%v", len(scrapes), err)
	}

	// Part B: Crash between attachment commit and parse.builtin enqueue in fetch_pdf.
	// Simulate a paper with an already-committed main attachment (from fetch_pdf crash right after files.Import)
	// and a queued fetch_pdf job, with NO parse.builtin job yet.
	_ = c.Sched.Stop(ctx)
	p2 := model.Paper{
		Status:  model.StatusOK,
		Type:    "article",
		Title:   "Crash Recovery Paper",
		ArXivID: "2401.99999",
	}
	if err := c.Library.CreatePaper(ctx, &p2); err != nil {
		t.Fatalf("CreatePaper p2: %v", err)
	}
	pdf2 := copySamplePDF(t, t.TempDir(), "crash_fetch.pdf")
	// Import attachment directly (simulating files.Import completing right before crash).
	attPath := filepath.Join(libDir, "papers", "cr", p2.ID, "main.pdf")
	if err := os.MkdirAll(filepath.Dir(attPath), 0o755); err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(pdf2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attPath, b2, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Writer().ExecContext(ctx, `
		INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('att-crash-1', ?, 'main', 'managed', ?, 'application/pdf', 'deadbeef0000', ?, 1000, 'ok', 1000)
	`, p2.ID, filepath.ToSlash(filepath.Join("papers", "cr", p2.ID, "main.pdf")), len(b2)); err != nil {
		t.Fatalf("insert attachment: %v", err)
	}

	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.FetchPDFJobArgs{
		PaperID: p2.ID,
		RunTag:  "crash-recovery",
	}, sched.JobMeta{
		PaperID:   p2.ID,
		DocKey:    "net:" + p2.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindFetchPDF, p2.ID, "crash-recovery"),
		Priority:  sched.PriorityBackground,
	}, nil); err != nil {
		t.Fatalf("enqueue fetch_pdf: %v", err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	waitJobStatus(t, ctx, c, wake, p2.ID, model.JobFetchPDF, model.JobDone)

	parseJobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p2.ID, Kinds: []string{model.JobParseBuiltin}, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(parseJobs) == 0 {
		t.Fatalf("I4 bug: fetch_pdf retry saw existing attachment and skipped enqueuing parse.builtin")
	}
}

// I6: Local embedding configured -> text queries in Searcher and MCP must use hybrid semantic search (not missing RequestMeta),
// and disabling embedding makes 0 HTTP requests with SemanticAvailable=false.
func TestFixPipeline_I6_LocalEmbeddingHybridSearchDesktopAndMCP(t *testing.T) {
	ctx := testContext(t)

	var embedCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/embeddings":
			embedCalls.Add(1)
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			var data []item
			for i, txt := range req.Input {
				vec := make([]float32, 256)
				// Orthogonal vectors: "semantic target" aligns on dim 0; "other" aligns on dim 1.
				if strings.Contains(strings.ToLower(txt), "neural") || strings.Contains(strings.ToLower(txt), "semantic") {
					vec[0] = 1.0
				} else {
					vec[1] = 1.0
				}
				data = append(data, item{Index: i, Embedding: vec})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, _, _, wake := newTestContainer(t)
	// Configure local loopback OpenAI-compatible embedding (bge-m3 or text-embedding-3-small).
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureEmbedding: %v", err)
	}

	// Create two papers: paperA has NO keyword "semantic" in title/chunk, only matches via vector dim 0!
	pA := model.Paper{Status: model.StatusOK, Type: "article", Title: "Neural Retrieval Paper", CitationKey: "a2026neural"}
	pB := model.Paper{Status: model.StatusOK, Type: "article", Title: "Unrelated Baseline", CitationKey: "b2026other"}
	if err := c.Library.CreatePaper(ctx, &pA); err != nil {
		t.Fatal(err)
	}
	if err := c.Library.CreatePaper(ctx, &pB); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count) VALUES
			(1001, ?, 'text', '1 Intro', 1, 'neural architecture discussion without query word', 8),
			(1002, ?, 'text', '1 Intro', 1, 'other unrelated baseline text', 5)
		`, pA.ID, pB.ID); err != nil {
			return err
		}
		if err := ftsindex.InsertChunk(ctx, tx, 1001, "neural architecture discussion without query word"); err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, 1002, "other unrelated baseline text")
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []string{pA.ID, pB.ID} {
		if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: pid}, sched.PriorityInteractive, false); err != nil {
			t.Fatal(err)
		}
	}
	waitJobStatus(t, ctx, c, wake, pA.ID, model.JobEmbed, model.JobDone)
	waitJobStatus(t, ctx, c, wake, pB.ID, model.JobEmbed, model.JobDone)

	// Query "semantic" (NOT present in pA text -> ONLY semantic vector hit can find pA!).
	res, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{
		Query: "semantic",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if !res.SemanticAvailable {
		t.Fatalf("SemanticAvailable = false (reason=%q), want true", res.DegradedReason)
	}
	if len(res.Hits) == 0 || res.Hits[0].PaperID != pA.ID {
		t.Fatalf("expected semantic hit for %s, got %+v", pA.ID, res.Hits)
	}

	// Disable embedding -> 0 HTTP requests and SemanticAvailable=false.
	callsBefore := embedCalls.Load()
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "none",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	resOff, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "semantic", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if resOff.SemanticAvailable {
		t.Fatalf("expected SemanticAvailable=false when embedding disabled")
	}
	if embedCalls.Load() != callsBefore {
		t.Fatalf("expected 0 embedding calls when disabled, got %d", embedCalls.Load()-callsBefore)
	}
}

// I7: Ollama write and search must use the same resolved model ID including digest, and digest upgrade must not reuse old vectors.
func TestFixPipeline_I7_OllamaDigestUnifiedWriteAndSearch(t *testing.T) {
	ctx := testContext(t)

	var currentDigest atomic.Value
	currentDigest.Store("sha256:digest_v1_aaa")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		d := currentDigest.Load().(string)
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": "qwen3-embedding:0.6b", "model": "qwen3-embedding:0.6b", "digest": d},
				},
			})
		case "/api/embed":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			vecs := make([][]float32, len(req.Input))
			for i, txt := range req.Input {
				v := make([]float32, 256)
				if strings.Contains(strings.ToLower(txt), "quantum") {
					v[0] = 1.0
				} else {
					v[1] = 1.0
				}
				vecs[i] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vecs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, _, _, wake := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "ollama",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "qwen3-embedding:0.6b",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureEmbedding: %v", err)
	}

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Quantum Digest Paper", CitationKey: "q2026digest"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
			VALUES (2001, ?, 'text', '1 Intro', 1, 'hilbert space entanglement proof', 5)
		`, p.ID); err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, 2001, "hilbert space entanglement proof")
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

	var storedModelID string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT model_id FROM embeddings WHERE chunk_id = 2001`).Scan(&storedModelID); err != nil {
		t.Fatalf("query stored model_id: %v", err)
	}
	if !strings.Contains(storedModelID, "digest_v1_aaa") {
		t.Fatalf("I7 bug: stored embeddings.model_id = %q does not include resolved digest", storedModelID)
	}

	// Search must find p semantically ("quantum" is in paper title/query vector dim 0, not in chunk text).
	res, err := c.SearcherInstance().SearchPassages(ctx, search.PassageSearchRequest{
		Query: "quantum",
		Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.SemanticAvailable || len(res.Hits) == 0 || res.Hits[0].ChunkID != 2001 {
		t.Fatalf("I7 bug: semantic search failed to match Ollama-embedded chunk: avail=%v reason=%q hits=%+v",
			res.SemanticAvailable, res.DegradedReason, res.Hits)
	}

	// Upgrade digest -> ReconfigureEmbedding automatically schedules v2 recompute and
	// old v1 vectors must NOT be reused for v2.
	currentDigest.Store("sha256:digest_v2_bbb")
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureEmbedding v2: %v", err)
	}
	waitUntil(t, ctx, wake, "upgraded digest_v2_bbb embedding row", func() (bool, error) {
		var countV2 int
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings WHERE chunk_id = 2001 AND model_id LIKE '%digest_v2_bbb%'`).Scan(&countV2); err != nil {
			return false, err
		}
		return countV2 == 1, nil
	})
	// Verify v1 row was kept distinct and NOT overwritten/reused as v2.
	var totalRows int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings WHERE chunk_id = 2001`).Scan(&totalRows); err != nil {
		t.Fatal(err)
	}
	if totalRows != 2 {
		t.Fatalf("expected 2 distinct embedding rows (v1 + v2) for chunk 2001, got %d", totalRows)
	}
}

// I8: Switching embedding models keeps old model active until new model finishes recomputing all completed papers;
// if old model becomes unavailable mid-reindex, search degrades to keyword with progress message.
func TestFixPipeline_I8_EmbeddingModelSwitchRecomputeAndDegradation(t *testing.T) {
	ctx := testContext(t)

	var blockModelB atomic.Bool
	var failModelA atomic.Bool
	blockCh := make(chan struct{})
	// modelBInFlight is closed once model B's embedding request is parked on blockCh.
	modelBInFlight := make(chan struct{})
	var modelBInFlightOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Model == "text-embedding-3-small" && failModelA.Load() {
			http.Error(w, "model A retired", http.StatusServiceUnavailable)
			return
		}
		if req.Model == "text-embedding-3-large" && blockModelB.Load() {
			modelBInFlightOnce.Do(func() { close(modelBInFlight) })
			select {
			case <-blockCh:
			case <-r.Context().Done():
				return
			}
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		var data []item
		for i, txt := range req.Input {
			vec := make([]float32, 256)
			if strings.Contains(strings.ToLower(txt), "delta") {
				vec[0] = 1.0
			} else {
				vec[1] = 1.0
			}
			data = append(data, item{Index: i, Embedding: vec})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	c, _, _, wake := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Delta Paper", CitationKey: "d2026one"}
	if err := c.Library.CreatePaper(ctx, &p1); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
			VALUES (3001, ?, 'text', '1 Intro', 1, 'obscure proof without keyword', 5)
		`, p1.ID); err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, 3001, "obscure proof without keyword")
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p1.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p1.ID, model.JobEmbed, model.JobDone)

	// Switch to model B while blocking model B's embedding requests so we can inspect mid-migration state.
	blockModelB.Store(true)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-large",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	// Wait until model B's request is parked in the server. The provider pool
	// defaults to one slot per provider, so without this the old model's query
	// embeddings race the parked background request for that slot: when the
	// background request wins, they queue behind it until its 60 s HTTP timeout
	// and the test stalls (seen under -race with few CPUs). Give the pool a
	// second slot so old-model queries never depend on that ordering, and make
	// the "B in flight" state deterministic for every assertion below.
	c.Sched.Pool().SetLimit("openai-compatible", 2)
	select {
	case <-modelBInFlight:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for model B embedding request to start: %v", ctx.Err())
	}

	// Verify 1: pending embed job MUST be enqueued for completed paper p1!
	var pendingEmbed int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed' AND state IN ('available','running','scheduled','retryable')`).Scan(&pendingEmbed); err != nil {
		t.Fatal(err)
	}
	if pendingEmbed == 0 {
		t.Fatalf("I8 bug: after switching embedding model, pendingEmbedJobs=0 (existing papers not queued for new model)")
	}

	// Verify 2: old model remains active for search while model B is building!
	var activeModelID string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1`).Scan(&activeModelID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(activeModelID, "text-embedding-3-small") {
		t.Fatalf("I8 bug: old model deactivated prematurely before new model ready; active=%q", activeModelID)
	}
	resMid, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "delta", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !resMid.SemanticAvailable || len(resMid.Hits) == 0 || resMid.Hits[0].PaperID != p1.ID {
		t.Fatalf("expected old model semantic search to keep working mid-reindex; avail=%v reason=%q hits=%+v",
			resMid.SemanticAvailable, resMid.DegradedReason, resMid.Hits)
	}

	// Verify 3: if old model becomes unavailable mid-reindex, search degrades to keyword with progress hint!
	failModelA.Store(true)
	resDegraded, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "delta", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if resDegraded.SemanticAvailable || !strings.Contains(resDegraded.DegradedReason, "正在为新模型建立索引") {
		t.Fatalf("expected degraded progress message when old model unavailable, got avail=%v reason=%q",
			resDegraded.SemanticAvailable, resDegraded.DegradedReason)
	}

	// Unblock model B -> recompute finishes and atomically switches active model to model B!
	blockModelB.Store(false)
	close(blockCh)

	waitUntil(t, ctx, wake, "atomic switch to model B", func() (bool, error) {
		var curActive string
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1`).Scan(&curActive); err != nil {
			return false, err
		}
		return strings.Contains(curActive, "text-embedding-3-large"), nil
	})

	resAfter, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "delta", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !resAfter.SemanticAvailable || len(resAfter.Hits) == 0 || resAfter.Hits[0].PaperID != p1.ID {
		t.Fatalf("expected semantic search with new model B after switch; avail=%v reason=%q hits=%+v",
			resAfter.SemanticAvailable, resAfter.DegradedReason, resAfter.Hits)
	}
}

// I9: Unverified body/citation DOI and arXiv IDs must NOT enter formal paper fields
// before cross-check; authoritative arXiv margin stamps/XMP/filenames may populate
// arxiv_id with source "identify" offline, and rejected candidates must not remain
// in database or citation export after online cross-check.
func TestFixPipeline_I9_IdentifyDoesNotWriteUnverifiedDOIOrArXiv(t *testing.T) {
	ctx := testContext(t)

	// Offline identify must NOT write unverified body DOI into papers, while
	// authoritative margin-stamp arXiv IDs populate arxiv_id with source "identify".
	c, _, _, wake := newTestContainer(t)
	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	// Subcase 1A: PDF with only body-text cited DOI & arXiv (no margin stamp / XMP / filename)
	// must leave both DOI and ArXivID empty offline.
	bodyOnlyPDF := filepath.Join(t.TempDir(), "i9_body_only.pdf")
	writeSimpleTestPDF(t, bodyOnlyPDF,
		"A Study on Related Benchmarks",
		"Alice Example",
		"We compare with prior work (doi: 10.1145/3442188.3445922 and arXiv:2401.12345v2).",
	)
	resBody := mustImportTestFile(t, ctx, c, bodyOnlyPDF)
	waitJobStatus(t, ctx, c, wake, resBody.PaperID, model.JobIdentify, model.JobDone)
	waitJobStatus(t, ctx, c, wake, resBody.PaperID, model.JobScrape, model.JobSkipped)
	bodyPaper, err := c.Library.GetPaper(ctx, resBody.PaperID)
	if err != nil {
		t.Fatal(err)
	}
	if bodyPaper.DOI != "" || bodyPaper.ArXivID != "" {
		t.Fatalf("I9 bug: offline identify polluted formal fields from body text: doi=%q arxiv=%q", bodyPaper.DOI, bodyPaper.ArXivID)
	}

	// Subcase 1B: sample_paper.pdf has a body DOI and an authoritative left-margin arXiv stamp.
	// DOI must stay empty offline; ArXivID from the margin stamp populates with source "identify".
	pdfPath := copySamplePDF(t, t.TempDir(), "i9_offline.pdf")
	res := mustImportTestFile(t, ctx, c, pdfPath)
	paperID := res.PaperID
	waitJobStatus(t, ctx, c, wake, paperID, model.JobIdentify, model.JobDone)
	waitJobStatus(t, ctx, c, wake, paperID, model.JobScrape, model.JobSkipped)

	offlinePaper, err := c.Library.GetPaper(ctx, paperID)
	if err != nil {
		t.Fatal(err)
	}
	if offlinePaper.DOI != "" {
		t.Fatalf("I9 bug: offline identify polluted formal DOI: doi=%q", offlinePaper.DOI)
	}
	if offlinePaper.ArXivID != "2401.12345" || offlinePaper.FieldSources["arxiv_id"] != "identify" {
		t.Fatalf("expected stamp arxiv_id=2401.12345 with source=identify, got arxiv=%q fs=%v", offlinePaper.ArXivID, offlinePaper.FieldSources)
	}

	// Online scrape where candidate DOI/arXiv returns a mismatched title (rejected by cross-check):
	// rejected candidates must NOT remain in DB or BibTeX export.
	_ = c.Sched.Stop(ctx)
	c2, _, _, wake2 := newTestContainer(t)
	c2.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			stubIdentScraper{
				name: "crossref",
				fn: func(_ context.Context, d scrape.Draft) (scrape.Patch, error) {
					return scrape.Patch{
						Source: "crossref",
						Title:  "Completely Unrelated Foreign Cited Paper Title",
						DOI:    d.DOI,
					}, nil
				},
			},
		}
	}
	setTestNetworkMode(t, ctx, c2, device.NetworkIdentifiersAndTitle)
	if err := c2.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c2.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	pdf2 := copySamplePDF(t, t.TempDir(), "i9_reject.pdf")
	res2 := mustImportTestFile(t, ctx, c2, pdf2)
	pid2 := res2.PaperID
	waitJobStatus(t, ctx, c2, wake2, pid2, model.JobScrape, model.JobDone)

	rejectedPaper, err := c2.Library.GetPaper(ctx, pid2)
	if err != nil {
		t.Fatal(err)
	}
	if rejectedPaper.DOI != "" || rejectedPaper.ArXivID != "" {
		t.Fatalf("I9 bug: rejected candidates remained in paper: doi=%q arxiv=%q", rejectedPaper.DOI, rejectedPaper.ArXivID)
	}
	bib, err := wire.ExportPapersCitations([]model.Paper{rejectedPaper}, "bibtex")
	if err != nil {
		t.Fatalf("ExportPapersCitations: %v", err)
	}
	if strings.Contains(bib, "10.1145/3442188.3445922") || strings.Contains(bib, "2401.12345") {
		t.Fatalf("I9 bug: rejected candidate leaked into BibTeX export:\n%s", bib)
	}
}

type stubIdentScraper struct {
	name string
	fn   func(ctx context.Context, d scrape.Draft) (scrape.Patch, error)
}

func (s stubIdentScraper) Name() string            { return s.name }
func (s stubIdentScraper) Sends() scrape.QueryKind { return scrape.QueryIdentifier }
func (s stubIdentScraper) Applies(d scrape.Draft) bool {
	return d.DOI != "" || d.ArXivID != ""
}
func (s stubIdentScraper) Scrape(ctx context.Context, d scrape.Draft) (scrape.Patch, error) {
	return s.fn(ctx, d)
}

// I20: Embedding 503/timeout must retry via transient backoff (NOT skipped) and complete once recovered;
// 401/403 must fail as needs_user (NOT skipped).
func TestFixPipeline_I20_EmbeddingErrorsRetryAndRecover(t *testing.T) {
	ctx := testContext(t)

	var mode atomic.Int32 // 0 = 503 overload, 1 = 200 ok, 2 = 401 unauthorized
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		switch mode.Load() {
		case 0:
			http.Error(w, `{"error":{"message":"overloaded"}}`, http.StatusServiceUnavailable)
		case 2:
			http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
		default:
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			var data []item
			for i := range req.Input {
				v := make([]float32, 256)
				v[0] = 1.0
				data = append(data, item{Index: i, Embedding: v})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}
	}))
	defer srv.Close()

	c, _, _, wake := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Retry Paper", CitationKey: "r2026one"}
	if err := c.Library.CreatePaper(ctx, &p1); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
			VALUES (4001, ?, 'text', '1 Intro', 1, 'retryable embedding chunk', 4)
		`, p1.ID); err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, 4001, "retryable embedding chunk")
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	job1, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p1.ID}, sched.PriorityInteractive, false)
	if err != nil {
		t.Fatal(err)
	}

	// Wait until attempt 1 hits 503 -> must be retryable with attempt >= 1 (NOT skipped!).
	waitUntil(t, ctx, wake, "transient backoff on 503", func() (bool, error) {
		j, err := c.Sched.GetJob(ctx, job1.ID)
		if err != nil {
			return false, err
		}
		if j.ErrorClass == string(sched.ClassSkipped) {
			t.Fatalf("I20 bug: 503 overload error turned embed job into skipped: reason=%q", j.SkipReason)
		}
		return j.Attempt >= 1 && j.State == "retryable", nil
	})

	// Recover service -> allow immediate retry -> must succeed!
	mode.Store(1)
	if err := c.Sched.RetryJob(ctx, job1.ID); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p1.ID, model.JobEmbed, model.JobDone)

	// Test 401 credential error -> must transition to failed with error_class=needs_user (NOT skipped!).
	mode.Store(2)
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Auth Error Paper", CitationKey: "a2026err"}
	if err := c.Library.CreatePaper(ctx, &p2); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
			VALUES (4002, ?, 'text', '1 Intro', 1, 'auth failing chunk', 4)
		`, p2.ID); err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, 4002, "auth failing chunk")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p2.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}

	j2 := waitJobStatus(t, ctx, c, wake, p2.ID, model.JobEmbed, model.JobFailed, model.JobSkipped)
	if j2.Status != model.JobFailed || j2.ErrorClass != model.ErrNeedsUser {
		t.Fatalf("expected 401 to fail with needs_user, got status=%s class=%s err=%q", j2.Status, j2.ErrorClass, j2.Error)
	}
	_ = fmt.Sprint()
}

// E2E #5: Offline identify must extract PDF Info /Author and/or page-1 author lines
// (and reliable year) into paper Creators/Year marked with local source "identify",
// while never overwriting user-confirmed fields.
func TestFixPipeline_E2E5_OfflineIdentifyExtractsCreatorsAndYearWithoutOverwritingUser(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newTestContainer(t)
	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("ReconfigureNetwork: %v", err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	// Subcase A: Offline import of sample_paper.pdf populates Creators and Year locally.
	pdfPath := copySamplePDF(t, t.TempDir(), "e2e5_sample.pdf")
	impRes := mustImportTestFile(t, ctx, c, pdfPath)
	paperID := impRes.PaperID
	waitJobStatus(t, ctx, c, wake, paperID, model.JobIdentify, model.JobDone)

	paper, err := c.Library.GetPaper(ctx, paperID)
	if err != nil {
		t.Fatalf("GetPaper: %v", err)
	}
	if len(paper.Creators) == 0 {
		t.Fatalf("E2E #5 bug: offline identify left Creators empty (FieldSources=%v)", paper.FieldSources)
	}
	var names []string
	for _, cr := range paper.Creators {
		if cr.Family != "" || cr.Given != "" {
			names = append(names, strings.TrimSpace(cr.Given+" "+cr.Family))
		} else if cr.Literal != "" {
			names = append(names, cr.Literal)
		}
	}
	joined := strings.Join(names, ", ")
	if !strings.Contains(joined, "Alice Smith") {
		t.Fatalf("expected Alice Smith in Creators, got %+v (%q)", paper.Creators, joined)
	}
	if !strings.Contains(joined, "Bob Jones") {
		t.Fatalf("expected Bob Jones in Creators, got %+v (%q)", paper.Creators, joined)
	}
	if paper.FieldSources["creators"] != "identify" {
		t.Fatalf("expected FieldSources[creators]=identify, got %q (%v)", paper.FieldSources["creators"], paper.FieldSources)
	}
	if paper.Year == nil || *paper.Year != 2024 {
		t.Fatalf("expected Year=2024, got %v", paper.Year)
	}
	if paper.FieldSources["year"] != "identify" {
		t.Fatalf("expected FieldSources[year]=identify, got %q (%v)", paper.FieldSources["year"], paper.FieldSources)
	}

	// Subcase B: User-locked creators & year must NEVER be overwritten by identify.
	_ = c.Sched.Stop(ctx)
	c2, _, _, wake2 := newTestContainer(t)
	setTestNetworkMode(t, ctx, c2, device.NetworkOffline)
	if err := c2.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	pdf2 := copySamplePDF(t, t.TempDir(), "e2e5_locked.pdf")
	impLocked := mustImportTestFile(t, ctx, c2, pdf2)
	lockedID := impLocked.PaperID
	lockedTitle := "User Locked Draft"
	lockedCreators := []model.Creator{{Given: "Custom", Family: "UserAuthor", Role: "author"}}
	if _, err := c2.Library.UpdatePaper(ctx, lockedID, library.PaperUpdate{
		Title:    &lockedTitle,
		Year:     library.IntOpt(1999),
		Creators: &lockedCreators,
	}); err != nil {
		t.Fatalf("UpdatePaper locked: %v", err)
	}
	if err := c2.StartSched(ctx); err != nil {
		t.Fatalf("StartSched c2: %v", err)
	}
	waitJobStatus(t, ctx, c2, wake2, lockedID, model.JobIdentify, model.JobDone)

	gotLocked, err := c2.Library.GetPaper(ctx, lockedID)
	if err != nil {
		t.Fatalf("GetPaper locked: %v", err)
	}
	if gotLocked.Title != lockedTitle {
		t.Fatalf("user title overwritten: %q", gotLocked.Title)
	}
	if gotLocked.Year == nil || *gotLocked.Year != 1999 || gotLocked.FieldSources["year"] != "user" {
		t.Fatalf("user year overwritten: year=%v fs=%v", gotLocked.Year, gotLocked.FieldSources)
	}
	if len(gotLocked.Creators) != 1 || gotLocked.Creators[0].Family != "UserAuthor" || gotLocked.FieldSources["creators"] != "user" {
		t.Fatalf("user creators overwritten: creators=%+v fs=%v", gotLocked.Creators, gotLocked.FieldSources)
	}
}

// Verifies that an arXiv PDF imported in offline mode extracts its arXiv ID from
// the left-margin watermark stamp, normalizes ALL-CAPS titles, and extracts authors,
// and that when upstream is later allowed, that arXiv ID triggers normal enrichment.
func TestIdentifyStage_ArXivStampOfflineAndOnlineEnrichment(t *testing.T) {
	ctx := testContext(t)

	writeArXivPDF := func(path string) {
		stream := "BT\n" +
			"/F1 20 Tf 0 1 -1 0 28 240 Tm (arXiv:2010.11929v2 [cs.CV] 3 Jun 2021) Tj\n" +
			"1 0 0 1 108 700 Tm /F1 17 Tf (AN IMAGE IS WORTH 16X16 WORDS:) Tj\n" +
			"0 -20 Td (TRANSFORMERS FOR IMAGE RECOGNITION AT SCALE) Tj\n" +
			"/F1 10 Tf 0 -24 Td (Alexey Dosovitskiy, Lucas Beyer) Tj\n" +
			"ET\n"
		var buf strings.Builder
		var offsets [5]int
		writeObj := func(idx int, body string) {
			offsets[idx] = buf.Len()
			buf.WriteString(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", idx, body))
		}
		buf.WriteString("%PDF-1.4\n")
		writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
		writeObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
		writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> >> >> /Contents 4 0 R >>")
		writeObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
		xrefPos := buf.Len()
		buf.WriteString("xref\n0 5\n0000000000 65535 f \n")
		for i := 1; i <= 4; i++ {
			buf.WriteString(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
		}
		buf.WriteString(fmt.Sprintf("trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefPos))
		if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
			t.Fatalf("write arxiv pdf: %v", err)
		}
	}

	// 1. Offline import with renamed filename (no ID in filename): stamp still populates ArXivID.
	c, _, _, wake := newTestContainer(t)
	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	pdfOff := filepath.Join(t.TempDir(), "renamed_vit.pdf")
	writeArXivPDF(pdfOff)
	impOff := mustImportTestFile(t, ctx, c, pdfOff)
	waitJobStatus(t, ctx, c, wake, impOff.PaperID, model.JobIdentify, model.JobDone)
	waitJobStatus(t, ctx, c, wake, impOff.PaperID, model.JobScrape, model.JobSkipped)

	gotOff, err := c.Library.GetPaper(ctx, impOff.PaperID)
	if err != nil {
		t.Fatal(err)
	}
	if gotOff.ArXivID != "2010.11929" || gotOff.FieldSources["arxiv_id"] != "identify" {
		t.Fatalf("offline ArXivID = %q (fs=%v), want 2010.11929 (identify)", gotOff.ArXivID, gotOff.FieldSources)
	}
	if gotOff.Extra["arxiv_version"] != "v2" {
		t.Fatalf("offline Extra[arxiv_version] = %v, want v2", gotOff.Extra["arxiv_version"])
	}
	if gotOff.Title != "An Image Is Worth 16x16 Words: Transformers for Image Recognition at Scale" {
		t.Fatalf("offline Title = %q", gotOff.Title)
	}
	if len(gotOff.Creators) != 2 {
		t.Fatalf("offline Creators = %+v, want 2 authors", gotOff.Creators)
	}
	if gotOff.Year == nil || *gotOff.Year != 2020 {
		t.Fatalf("offline Year = %v, want 2020", gotOff.Year)
	}
	_ = c.Sched.Stop(ctx)

	// 2. With upstream allowed, arXiv ID triggers normal metadata enrichment.
	c2, _, _, wake2 := newTestContainer(t)
	var queriedArXiv atomic.Value
	c2.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			stubIdentScraper{
				name: "arxiv",
				fn: func(_ context.Context, d scrape.Draft) (scrape.Patch, error) {
					queriedArXiv.Store(d.ArXivID)
					y := 2021
					return scrape.Patch{
						Source:     "arxiv",
						IsPreprint: true,
						Type:       "preprint",
						Title:      "An Image is Worth 16x16 Words: Transformers for Image Recognition at Scale",
						Abstract:   "Enriched ViT abstract from arXiv.",
						Venue:      "arXiv",
						VenueShort: "arXiv",
						Year:       &y,
						ArXivID:    d.ArXivID,
						Creators: []model.Creator{
							{Given: "Alexey", Family: "Dosovitskiy", Role: "author"},
							{Given: "Lucas", Family: "Beyer", Role: "author"},
						},
					}, nil
				},
			},
		}
	}
	setTestNetworkMode(t, ctx, c2, device.NetworkIdentifiersOnly)
	if err := c2.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c2.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	pdfOn := filepath.Join(t.TempDir(), "renamed_vit_online.pdf")
	writeArXivPDF(pdfOn)
	impOn := mustImportTestFile(t, ctx, c2, pdfOn)
	waitJobStatus(t, ctx, c2, wake2, impOn.PaperID, model.JobScrape, model.JobDone)

	gotOn, err := c2.Library.GetPaper(ctx, impOn.PaperID)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := queriedArXiv.Load().(string); v != "2010.11929" {
		t.Fatalf("upstream queried ArXivID = %q, want 2010.11929", v)
	}
	if gotOn.Status != model.StatusOK || gotOn.FieldSources["arxiv_id"] != "arxiv" {
		t.Fatalf("online status=%q fs=%v, want ok + arxiv", gotOn.Status, gotOn.FieldSources)
	}
	if gotOn.Abstract != "Enriched ViT abstract from arXiv." {
		t.Fatalf("online Abstract = %q", gotOn.Abstract)
	}
}

func TestFixPipeline_StaleIdentifyArXivClearedOnStatusOKAndExport(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newTestContainer(t)

	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			stubIdentScraper{
				name: "arxiv",
				fn: func(_ context.Context, d scrape.Draft) (scrape.Patch, error) {
					return scrape.Patch{
						Source:  "arxiv",
						ArXivID: d.ArXivID,
						Title:   "Deep Residual Learning for Image Recognition",
					}, nil
				},
			},
			&stubScraper{
				name:   "crossref",
				sends:  scrape.QueryTitle,
				called: new(atomic.Int32),
				patch: scrape.Patch{
					Source: "crossref",
					Type:   "conference",
					Title:  "Attention Is All You Need",
					DOI:    "10.5555/3295222.3295349",
				},
			},
		}
	}
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	// PDF has an identify-captured arXiv ID (wrong ResNet stamp) alongside real Attention title.
	pdfPath := filepath.Join(t.TempDir(), "stale_arxiv_on_real_paper.pdf")
	stream := "BT\n" +
		"/F1 20 Tf 0 1 -1 0 28 240 Tm (arXiv:1512.03385v1 [cs.CV] 10 Dec 2015) Tj\n" +
		"1 0 0 1 108 700 Tm /F1 17 Tf (Attention Is All You Need) Tj\n" +
		"/F1 10 Tf 0 -24 Td (Ashish Vaswani, Noam Shazeer) Tj\n" +
		"ET\n"
	var buf strings.Builder
	var offsets [5]int
	writeObj := func(idx int, body string) {
		offsets[idx] = buf.Len()
		buf.WriteString(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", idx, body))
	}
	buf.WriteString("%PDF-1.4\n")
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> >> >> /Contents 4 0 R >>")
	writeObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	xrefPos := buf.Len()
	buf.WriteString("xref\n0 5\n0000000000 65535 f \n")
	for i := 1; i <= 4; i++ {
		buf.WriteString(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
	}
	buf.WriteString(fmt.Sprintf("trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefPos))
	if err := os.WriteFile(pdfPath, []byte(buf.String()), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	imp := mustImportTestFile(t, ctx, c, pdfPath)
	waitJobStatus(t, ctx, c, wake, imp.PaperID, model.JobScrape, model.JobDone)

	got, err := c.Library.GetPaper(ctx, imp.PaperID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.StatusOK || got.DOI != "10.5555/3295222.3295349" {
		t.Fatalf("got status=%q doi=%q, want ok + DOI", got.Status, got.DOI)
	}
	if got.ArXivID != "" {
		t.Fatalf("stale identify ArXivID leaked onto status=ok paper: %q (fs=%v)", got.ArXivID, got.FieldSources)
	}
	if _, hasArXivSrc := got.FieldSources["arxiv_id"]; hasArXivSrc {
		t.Fatalf("stale identify field_sources[arxiv_id] survived: %v", got.FieldSources)
	}
	if v, hasVer := got.Extra["arxiv_version"]; hasVer && v != nil {
		t.Fatalf("stale identify extra.arxiv_version survived onto status=ok paper: %v", v)
	}
	bib, err := wire.ExportPapersCitations([]model.Paper{got}, "bibtex")
	if err != nil {
		t.Fatalf("ExportPapersCitations: %v", err)
	}
	if strings.Contains(bib, "1512.03385") || strings.Contains(strings.ToLower(bib), "eprint") {
		t.Fatalf("BibTeX export leaked stale identify arXiv ID:\n%s", bib)
	}
}

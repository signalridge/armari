package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// Repro #3a: A fenced worker resolving an Ollama model digest must NOT promote
// active or target embedding model state outside FenceTx.
func TestRepro03_StaleDigestCannotPromoteModel(t *testing.T) {
	ctx := testContext(t)

	tagsStarted := make(chan struct{})
	tagsRelease := make(chan struct{})
	defer close(tagsRelease)
	var held atomic.Bool
	var currentDigest atomic.Value
	currentDigest.Store("sha256:digest_v1_aaa")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		d := currentDigest.Load().(string)
		switch r.URL.Path {
		case "/api/tags":
			if held.CompareAndSwap(true, false) {
				close(tagsStarted)
				<-tagsRelease
			}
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
			for i := range req.Input {
				v := make([]float32, 256)
				v[0] = 1.0
				vecs[i] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vecs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, _, _, _ := newTestContainer(t)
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
	currentDigest.Store("sha256:from_stale")
	held.Store(true)
	j, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false)
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-tagsStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("tags unavailable")
	}
	_, err = c.DB.Writer().ExecContext(ctx, `UPDATE river_job SET attempt = attempt + 1 WHERE id = ?`, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	tagsRelease <- struct{}{}

	deadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(deadline) {
		var m string
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1`).Scan(&m); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(m, "from_stale") {
			t.Fatalf("stale worker promoted active model to %s", m)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// Repro #3b: If model promotion fails inside completion, the River job MUST NOT
// be marked completed (it must remain incomplete so it retries).
func TestRepro03_PromotionFailureKeepsJobIncomplete(t *testing.T) {
	ctx := testContext(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/embeddings":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
		default:
			http.NotFound(w, r)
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

	pOld := model.Paper{Status: model.StatusOK, Type: "article", Title: "Old Model Paper", CitationKey: "p2026old"}
	if err := c.Library.CreatePaper(ctx, &pOld); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Writer().ExecContext(ctx, `
		INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
		VALUES (2101, ?, 'text', '', 1, 'old text', 2)
	`, pOld.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: pOld.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, pOld.ID, model.JobEmbed, model.JobDone)
	var preSwitchMaxID int64
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM river_job WHERE kind = 'embed'`).Scan(&preSwitchMaxID); err != nil {
		t.Fatal(err)
	}

	// Switch to another model (creates pending target switch while old active model already has vectors).
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-large",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	// Inject a trigger blocking activation (UPDATE embedding_models SET active = 1).
	if _, err := c.DB.Writer().ExecContext(ctx, `
		CREATE TRIGGER block_promote BEFORE UPDATE OF active ON embedding_models
		WHEN NEW.active = 1 AND NEW.name = 'text-embedding-3-large'
		BEGIN
			SELECT RAISE(ABORT, 'simulated promotion failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}

	// Wait for the migration job (> preSwitchMaxID) to attempt promotion and retry rather than complete.
	waitUntil(t, ctx, wake, "migration job attempted and retried", func() (bool, error) {
		jobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: pOld.ID, Limit: 10})
		if err != nil {
			return false, err
		}
		for _, j := range jobs {
			if j.ID <= preSwitchMaxID {
				continue
			}
			if j.State == "completed" {
				t.Fatalf("migration job %d marked completed even though model promotion failed! job=%+v", j.ID, j)
			}
			if j.Attempt >= 2 || (len(j.LastError) > 0 && j.State != "completed") {
				return true, nil
			}
		}
		return false, nil
	})
}

// Repro #4: Re-chunking a canceled paper must NOT insert reused embeddings.
func TestRepro04_CanceledPaperRechunkNoReusedUpserts(t *testing.T) {
	ctx := testContext(t)

	c, libDir, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Rechunk Cancel Paper", CitationKey: "r2026cancel"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}

	attID := "att-rechunk-cancel"
	docID := "doc-rechunk-cancel"
	sha := strings.Repeat("b", 64)
	artDirRel := filepath.ToSlash(filepath.Join("parsed", attID, docID))
	artDirAbs := filepath.Join(libDir, filepath.FromSlash(artDirRel))
	if err := os.MkdirAll(artDirAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "1",
		ConfigHash:       "cfg1",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{{
			ID:          "b1",
			Type:        docjson.BlockParagraph,
			SectionPath: []string{"1 Intro"},
			Text:        "First unchanged scientific paragraph discussing neural retrieval architecture.",
			Spans:       []docjson.Span{docjson.PageSpan(0)},
		}},
	}
	raw, err := docjson.Encode(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDirAbs, "doc.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', 'dummy.pdf', 'application/pdf', ?, 100, ?, 'ok', ?)
		`, attID, p.ID, sha, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
			VALUES (?, ?, ?, 'builtin', '1', 'cfg1', 'ok', 1, ?, ?)
		`, docID, attID, sha, artDirRel, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ChunkJobArgs{PaperID: p.ID, AttachmentID: attID, DocID: docID, ChunkerVersion: "v1"}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindChunk, p.ID, "v1"),
		Priority:  sched.PriorityBackground,
	}, nil); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobChunk, model.JobDone)
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)

	if _, err := c.Sched.CancelByPaper(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	var beforeChunkID int64
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT chunk_id FROM embeddings ORDER BY chunk_id DESC LIMIT 1`).Scan(&beforeChunkID); err != nil {
		t.Fatal(err)
	}
	// Reset paper cancel on a fresh chunk job with same paper: CancelByPaper hold blocks older work,
	// or without ResetPaperCancel Wait check returns ErrCanceled.
	resPost, err := sched.Enqueue(ctx, c.Sched, pipeline.ChunkJobArgs{PaperID: p.ID, AttachmentID: attID, DocID: docID, ChunkerVersion: "v2"}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: "post-cancel-chunk",
		Priority:  sched.PriorityBackground,
	}, nil)
	if err != nil {
		if !errors.Is(err, sched.ErrCanceled) {
			t.Fatal(err)
		}
	} else {
		waitUntil(t, ctx, wake, "post-cancel chunk finished", func() (bool, error) {
			v, err := c.Sched.GetJob(ctx, resPost.Job.ID)
			j := wire.SchedViewToModel(v)
			return err == nil && (j.Status == model.JobDone || j.Status == model.JobSkipped || j.Status == model.JobCanceled), err
		})
	}
	var afterChunkID int64
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT chunk_id FROM embeddings ORDER BY chunk_id DESC LIMIT 1`).Scan(&afterChunkID); err != nil {
		t.Fatal(err)
	}
	if beforeChunkID != afterChunkID {
		t.Fatalf("latest embedded chunk_id before cancel=%d, after post-cancel rechunk=%d", beforeChunkID, afterChunkID)
	}
}

// Repro #5: Terminal failures (e.g. 401 unauthorized) must not be endlessly
// re-enqueued by reconcile sweep until inputs, config/credentials, or explicit retry occur.
func TestRepro05_TerminalFailureSkippedBySweep(t *testing.T) {
	ctx := testContext(t)
	var calls atomic.Int32
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
	})
	paper := model.Paper{Status: model.StatusOK, Type: "article", Title: "terminal", CitationKey: "term"}
	if err := c.Library.CreatePaper(ctx, &paper); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Writer().ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count) VALUES (?, 'text', '', 0, 'unchanged', 1)`, paper.ID); err != nil {
		t.Fatal(err)
	}
	var modelID string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1`).Scan(&modelID); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: paper.ID, ModelID: modelID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, paper.ID, model.JobEmbed, model.JobFailed)

	before := calls.Load()
	if _, err := sched.Enqueue(ctx, c.Sched, wire.ReconcileEmbedArgs{}, sched.JobMeta{}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if calls.Load() > before {
		t.Fatalf("401 paper sent %d extra request(s) after sweep without input/credential change or manual retry", calls.Load()-before)
	}

	// Changing credentials (API key secret) changes config_gen, so reconcile resumes.
	if err := c.Secrets.Set(ctx, secret.SlotEmbeddingAPIKey, "sk-updated-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Enqueue(ctx, c.Sched, wire.ReconcileEmbedArgs{}, sched.JobMeta{}, nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "sweep retries after credential change", func() (bool, error) {
		return calls.Load() > before, nil
	})
}

// Repro #6: Search EmbedQuery must share the outbound ProviderPool (pause + concurrency)
// and 429 from EmbedDocuments must pause the pool BEFORE releasing the slot.
func TestRepro06_SearchEmbedQueryUsesSharedPool(t *testing.T) {
	ctx := testContext(t)

	var embedCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/embeddings" {
			embedCalls.Add(1)
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
			return
		}
		http.NotFound(w, r)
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

	pA := model.Paper{Status: model.StatusOK, Type: "article", Title: "Neural Retrieval Paper", CitationKey: "a2026neural"}
	if err := c.Library.CreatePaper(ctx, &pA); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
			VALUES (1001, ?, 'text', '1 Intro', 1, 'neural architecture discussion', 4)
		`, pA.ID); err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, 1001, "neural architecture discussion")
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: pA.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, pA.ID, model.JobEmbed, model.JobDone)

	c.Sched.Pool().Pause("openai-compatible", time.Minute)
	before := embedCalls.Load()
	if _, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{
		Query: "semantic",
		Limit: 10,
	}); err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if _, qErr := c.EmbedQuery(ctx, "semantic"); qErr == nil {
		t.Fatalf("Container.EmbedQuery succeeded while provider paused")
	}
	if got := embedCalls.Load() - before; got > 0 {
		t.Fatalf("paused provider received %d search query request(s); want 0", got)
	}
}

// Repro #8: chunker_version mismatch on current doc chunks must trigger re-chunking
// rather than re-embedding stale chunks, and title change must invalidate/update hashes.
func TestRepro08_ChunkerVersionAndTitleChangeSweep(t *testing.T) {
	ctx := testContext(t)
	var embeddedTexts []string
	var mu sync.Mutex
	c, libDir, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		embeddedTexts = append(embeddedTexts, req.Input...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Original Title", CitationKey: "r2026ver"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	attID := "att-ver-1"
	docID := "doc-ver-1"
	sha := strings.Repeat("c", 64)
	artDirRel := filepath.ToSlash(filepath.Join("parsed", attID, docID))
	artDirAbs := filepath.Join(libDir, filepath.FromSlash(artDirRel))
	if err := os.MkdirAll(artDirAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "1",
		ConfigHash:       "cfg1",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{{
			ID:          "b1",
			Type:        docjson.BlockParagraph,
			SectionPath: []string{"1 Intro"},
			Text:        "Updated paragraph from doc.json",
			Spans:       []docjson.Span{docjson.PageSpan(0)},
		}},
	}
	raw, _ := docjson.Encode(doc)
	if err := os.WriteFile(filepath.Join(artDirAbs, "doc.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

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
		// Seed a chunk from an older chunker_version ('0').
		_, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, token_count, chunker_version, content_hash)
			VALUES (9001, ?, ?, ?, 'text', '1 Intro', 0, 'STALE OLD CHUNK', 3, '0', '')
		`, p.ID, attID, docID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	rec1, err := sched.Enqueue(ctx, c.Sched, wire.ReconcileEmbedArgs{}, sched.JobMeta{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Expect re-chunking to run first and embed the updated doc.json paragraph rather than 'STALE OLD CHUNK'.
	waitUntil(t, ctx, wake, "rechunked embed finished", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, txt := range embeddedTexts {
			if strings.Contains(txt, "STALE OLD CHUNK") {
				t.Fatalf("sweep embedded stale chunk %q instead of routing chunker_version mismatch to JobChunk", txt)
			}
			if strings.Contains(txt, "Updated paragraph from doc.json") {
				return true, nil
			}
		}
		return false, nil
	})
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)
	waitUntil(t, ctx, wake, "first reconcile finished", func() (bool, error) {
		j, err := c.Sched.GetJob(ctx, rec1.Job.ID)
		return err == nil && j.State == "completed", nil
	})

	// Title change via UpdatePaper must also update chunk content_hash in SQL.
	newTitle := "Renamed Paper Title"
	if _, err := c.Library.UpdatePaper(ctx, p.ID, library.PaperUpdate{Title: &newTitle}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Enqueue(ctx, c.Sched, wire.ReconcileEmbedArgs{}, sched.JobMeta{}, nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "renamed title re-embedded", func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, txt := range embeddedTexts {
			if strings.Contains(txt, "Renamed Paper Title") {
				return true, nil
			}
		}
		return false, nil
	})
	_ = fmt.Sprintf("")
}

func TestGate2_Disposition(t *testing.T) {
	for _, mode := range []string{"exhausted", "input-changed-in-flight"} {
		t.Run(mode, func(t *testing.T) {
			ctx := testContext(t)
			var calls atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 && mode == "input-changed-in-flight" {
					close(started)
					<-release
				}
				code := 503
				if mode == "input-changed-in-flight" {
					code = 400
				}
				http.Error(w, "provider failure", code)
			})
			p := model.Paper{Status: model.StatusOK, Type: "article", Title: "input v1", CitationKey: "fp"}
			if err := c.Library.CreatePaper(ctx, &p); err != nil {
				t.Fatal(err)
			}
			if _, err := c.DB.Writer().ExecContext(ctx, "INSERT INTO chunks(paper_id,kind,text,ordinal,token_count) VALUES (?,'text','abc',0,1)", p.ID); err != nil {
				t.Fatal(err)
			}
			var mid string
			if err := c.DB.Reader().QueryRowContext(ctx, "SELECT id FROM embedding_models WHERE active=1").Scan(&mid); err != nil {
				t.Fatal(err)
			}
			job, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID, ModelID: mid}, sched.PriorityInteractive, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.DB.Writer().ExecContext(ctx, "UPDATE river_job SET max_attempts=1 WHERE id=?", job.ID); err != nil {
				t.Fatal(err)
			}
			if err := c.StartSched(ctx); err != nil {
				t.Fatal(err)
			}
			if mode == "input-changed-in-flight" {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatal("no request")
				}
				v := "input v2"
				_, err := c.Library.UpdatePaper(ctx, p.ID, library.PaperUpdate{Title: &v})
				close(release)
				if err != nil {
					t.Fatal(err)
				}
			}
			waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobFailed)
			rec, err := sched.Enqueue(ctx, c.Sched, wire.ReconcileEmbedArgs{}, sched.JobMeta{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			waitUntil(t, ctx, wake, "sweep terminal", func() (bool, error) {
				v, err := c.Sched.GetJob(ctx, rec.Job.ID)
				return v.State == "completed", err
			})
			var jobs int
			if err := c.DB.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM river_job WHERE kind='embed'").Scan(&jobs); err != nil {
				t.Fatal(err)
			}
			if mode == "exhausted" && jobs != 1 || mode == "input-changed-in-flight" && jobs != 2 {
				t.Fatalf("%s: embed jobs after sweep=%d, provider calls=%d", mode, jobs, calls.Load())
			}
		})
	}
}

type gatedGate2Secret struct {
	secret.Backend
	start, release chan struct{}
	taken          atomic.Bool
}

func (g *gatedGate2Secret) Get(ctx context.Context, k string) (string, error) {
	if k == secret.SlotEmbeddingAPIKey && g.taken.CompareAndSwap(false, true) {
		close(g.start)
		<-g.release
	}
	return g.Backend.Get(ctx, k)
}

func TestGate2_StaleSweep(t *testing.T) {
	ctx := testContext(t)
	calls := atomic.Int32{}
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "no key", 401)
	})
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "stale sweep", CitationKey: "stalesweep"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Writer().ExecContext(ctx, "INSERT INTO chunks(paper_id,kind,text,ordinal,token_count) VALUES (?,'text','abc',0,1)", p.ID); err != nil {
		t.Fatal(err)
	}
	g := &gatedGate2Secret{Backend: secret.NewMemoryBackend(), start: make(chan struct{}), release: make(chan struct{})}
	c.Secrets = secret.NewStore(g)
	j, err := sched.Enqueue(ctx, c.Sched, wire.ReconcileEmbedArgs{}, sched.JobMeta{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-g.start:
	case <-time.After(3 * time.Second):
		close(g.release)
		t.Fatal("sweep did not read config")
	}
	_, err = c.DB.Writer().ExecContext(ctx, "UPDATE sched_jobs SET claim_gen=claim_gen+1 WHERE river_job_id=?", j.Job.ID)
	close(g.release)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second * 2)
	for time.Now().Before(deadline) {
		var n int
		if err := c.DB.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM river_job WHERE kind='embed'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			t.Fatalf("superseded reconcile enqueued %d child", n)
		}
		select {
		case <-wake:
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestGate2_MergeTitle(t *testing.T) {
	ctx := testContext(t)
	var calls atomic.Int32
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "payload", 400)
			return
		}
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "original", CitationKey: "orig"}
	src := model.Paper{Status: model.StatusOK, Type: "article", Title: "replacement", CitationKey: "replace"}
	for _, v := range []*model.Paper{&p, &src} {
		if err := c.Library.CreatePaper(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DB.Writer().ExecContext(ctx, "INSERT INTO chunks(paper_id,kind,text,ordinal,token_count) VALUES (?,'text','abc',0,1)", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)
	got, err := c.Library.MergePapers(ctx, p.ID, src.ID, library.MergeOptions{TakeFromSource: []string{"title"}})
	if err != nil || got.Title != src.Title {
		t.Fatalf("merge: %s, %v", got.Title, err)
	}
	rec, err := sched.Enqueue(ctx, c.Sched, wire.ReconcileEmbedArgs{}, sched.JobMeta{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "reconcile completed", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, rec.Job.ID)
		return v.State == "completed", err
	})
	var jobs int
	if err := c.DB.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM river_job WHERE kind='embed'").Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs < 2 {
		t.Fatalf("title %q -> %q; embed jobs %d, HTTP requests %d after sweep", p.Title, got.Title, jobs, calls.Load())
	}
}

func TestGate2_DisableDuringEmbed(t *testing.T) {
	ctx := testContext(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		var req struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "disable mid-job", CitationKey: "disable"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Writer().ExecContext(ctx, "INSERT INTO chunks(paper_id,kind,text,ordinal,token_count) VALUES (?,'text','abc',0,1)", p.ID); err != nil {
		t.Fatal(err)
	}
	var mid string
	if err := c.DB.Reader().QueryRowContext(ctx, "SELECT id FROM embedding_models WHERE active=1").Scan(&mid); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID, ModelID: mid}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second * 5):
		close(release)
		t.Fatal("no request")
	}
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "none",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		close(release)
		t.Fatal(err)
	}
	if _, err := c.EmbedQuery(ctx, "while disabled"); err == nil {
		close(release)
		t.Fatal("disable did not take effect")
	}
	close(release)
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)
	if err := c.Sched.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	_, err := c.EmbedQuery(ctx, "after old worker exited")
	if calls.Load() != before {
		t.Fatalf("query after disable reached old endpoint; calls %d -> %d, error %v", before, calls.Load(), err)
	}
}

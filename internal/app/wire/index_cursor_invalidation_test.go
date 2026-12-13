package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
)

func readMetaGen(t *testing.T, ctx context.Context, c *wire.Container, key string) string {
	t.Helper()
	var val string
	err := c.DB.Reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "0"
	}
	if err != nil {
		t.Fatalf("read meta.%s: %v", key, err)
	}
	return val
}

func assertStaleCursor(t *testing.T, label string, err error) {
	t.Helper()
	if !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("%s: expected CodeStaleCursor, got %v", label, err)
	}
}

func seedSearchablePapersAndChunks(t *testing.T, ctx context.Context, c *wire.Container, n int, term string) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := range n {
		p := model.Paper{
			Status:      model.StatusOK,
			Type:        "article",
			Title:       fmt.Sprintf("%s Paper %d", term, i),
			Abstract:    fmt.Sprintf("Detailed %s analysis section %d.", term, i),
			CitationKey: fmt.Sprintf("key2026idx%d", i),
		}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatalf("CreatePaper %d: %v", i, err)
		}
		ids = append(ids, p.ID)
		text := fmt.Sprintf("%s retrieval passage content number %d", term, i)
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
				VALUES (?, 0, 'abstract', 'Abstract', ?, 6, ?)
			`, p.ID, text, fmt.Sprintf("chash-%d", i))
			if err != nil {
				return err
			}
			cid, err := res.LastInsertId()
			if err != nil {
				return err
			}
			return ftsindex.InsertChunk(ctx, tx, cid, text)
		}); err != nil {
			t.Fatalf("seed chunk %d: %v", i, err)
		}
	}
	return ids
}

func fetchCursors(t *testing.T, ctx context.Context, reg *op.Registry, caller op.Caller, query string) (listCur, paperCur, passageCur string) {
	t.Helper()
	listOut := invokeTestOp[ops.PaperListIn, op.PageResult[ops.PaperSummaryView]](t, ctx, reg, caller, "paper.list", ops.PaperListIn{
		Scope: op.Scope{Filter: query},
		Page:  op.Page{Limit: 1},
	})
	if listOut.NextCursor == "" {
		t.Fatalf("expected non-empty paper.list nextCursor, got %+v", listOut)
	}
	paperOut := invokeTestOp[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
		Query:           query,
		DisableSemantic: true,
		Page:            op.Page{Limit: 1},
	})
	if paperOut.NextCursor == "" {
		t.Fatalf("expected non-empty paper.search nextCursor, got %+v", paperOut)
	}
	passageOut := invokeTestOp[ops.PassageSearchIn, ops.PassageSearchOut](t, ctx, reg, caller, "passage.search", ops.PassageSearchIn{
		Query:           query,
		DisableSemantic: true,
		Page:            op.Page{Limit: 1},
	})
	if passageOut.NextCursor == "" {
		t.Fatalf("expected non-empty passage.search nextCursor, got %+v", passageOut)
	}
	return listOut.NextCursor, paperOut.NextCursor, passageOut.NextCursor
}

func TestIndexRebuildAndBuiltinProfileSwitchInvalidateSearchCursors(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newTestContainer(t)
	seedSearchablePapersAndChunks(t, ctx, c, 3, "QuantumCursor")

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	reg, caller := newTestOpRegistry(t, ctx, c)

	// 1. Direct RebuildPaperFTS must bump paper_fts_gen and invalidate paper.list + paper.search cursors.
	listCur1, paperCur1, _ := fetchCursors(t, ctx, reg, caller, "QuantumCursor")
	if err := c.Library.RebuildPaperFTS(ctx); err != nil {
		t.Fatalf("RebuildPaperFTS: %v", err)
	}
	if got := readMetaGen(t, ctx, c, "paper_fts_gen"); got != "1" {
		t.Fatalf("paper_fts_gen after RebuildPaperFTS = %q, want %q", got, "1")
	}

	_, err := reg.Invoke(ctx, caller, "paper.list", mustMarshalJSON(t, ops.PaperListIn{
		Scope: op.Scope{Filter: "QuantumCursor"},
		Page:  op.Page{Limit: 1, Cursor: listCur1},
	}))
	assertStaleCursor(t, "paper.list after RebuildPaperFTS", err)

	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshalJSON(t, ops.PaperSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: paperCur1},
	}))
	assertStaleCursor(t, "paper.search after RebuildPaperFTS", err)

	// 2. index.rebuild (AllDerived=false) runs runRebuildIndexStage, bumping paper_fts_gen & chunk_fts_gen.
	listCur2, paperCur2, passageCur2 := fetchCursors(t, ctx, reg, caller, "QuantumCursor")
	reb1 := invokeTestOp[ops.IndexRebuildIn, ops.IndexRebuildOut](t, ctx, reg, caller, "index.rebuild", ops.IndexRebuildIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "reb-fts-only"},
		AllDerived:     false,
	})
	_ = invokeTestOp[ops.JobWaitIn, ops.JobWaitOut](t, ctx, reg, caller, "job.wait", ops.JobWaitIn{
		IDs:       []string{reb1.Job.ID},
		TimeoutMs: 5000,
	})

	if got := readMetaGen(t, ctx, c, "paper_fts_gen"); got != "2" {
		t.Fatalf("paper_fts_gen after index.rebuild(fts) = %q, want %q", got, "2")
	}
	if got := readMetaGen(t, ctx, c, "chunk_fts_gen"); got != "1" {
		t.Fatalf("chunk_fts_gen after index.rebuild(fts) = %q, want %q", got, "1")
	}

	_, err = reg.Invoke(ctx, caller, "paper.list", mustMarshalJSON(t, ops.PaperListIn{
		Scope: op.Scope{Filter: "QuantumCursor"},
		Page:  op.Page{Limit: 1, Cursor: listCur2},
	}))
	assertStaleCursor(t, "paper.list after index.rebuild(fts)", err)

	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshalJSON(t, ops.PaperSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: paperCur2},
	}))
	assertStaleCursor(t, "paper.search after index.rebuild(fts)", err)

	_, err = reg.Invoke(ctx, caller, "passage.search", mustMarshalJSON(t, ops.PassageSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: passageCur2},
	}))
	assertStaleCursor(t, "passage.search after index.rebuild(fts)", err)

	// 3. index.rebuild (AllDerived=true) also bumps embeddings_gen.
	_, paperCur3, passageCur3 := fetchCursors(t, ctx, reg, caller, "QuantumCursor")
	embGenBeforeAll := readMetaGen(t, ctx, c, "embeddings_gen")
	reb2 := invokeTestOp[ops.IndexRebuildIn, ops.IndexRebuildOut](t, ctx, reg, caller, "index.rebuild", ops.IndexRebuildIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "reb-all-derived"},
		AllDerived:     true,
	})
	_ = invokeTestOp[ops.JobWaitIn, ops.JobWaitOut](t, ctx, reg, caller, "job.wait", ops.JobWaitIn{
		IDs:       []string{reb2.Job.ID},
		TimeoutMs: 5000,
	})

	if got := readMetaGen(t, ctx, c, "embeddings_gen"); got == embGenBeforeAll {
		t.Fatalf("embeddings_gen after index.rebuild(allDerived=true) did not increment (still %q)", got)
	}
	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshalJSON(t, ops.PaperSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: paperCur3},
	}))
	assertStaleCursor(t, "paper.search after index.rebuild(allDerived)", err)
	_, err = reg.Invoke(ctx, caller, "passage.search", mustMarshalJSON(t, ops.PassageSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: passageCur3},
	}))
	assertStaleCursor(t, "passage.search after index.rebuild(allDerived)", err)

	// 4. Builtin profile switch (fast -> quality) without prior vectors bumps embeddings_gen immediately.
	_, paperCur4, passageCur4 := fetchCursors(t, ctx, reg, caller, "QuantumCursor")
	prevEmbGen := readMetaGen(t, ctx, c, "embeddings_gen")

	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.profile": "quality",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(quality): %v", err)
	}
	if got := readMetaGen(t, ctx, c, "embeddings_gen"); got == prevEmbGen {
		t.Fatalf("embeddings_gen did not increment on builtin profile switch fast -> quality (still %q)", got)
	}
	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshalJSON(t, ops.PaperSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: paperCur4},
	}))
	assertStaleCursor(t, "paper.search after builtin profile switch fast->quality", err)
	_, err = reg.Invoke(ctx, caller, "passage.search", mustMarshalJSON(t, ops.PassageSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: passageCur4},
	}))
	assertStaleCursor(t, "passage.search after builtin profile switch fast->quality", err)

	// 5. Builtin profile switch A -> B -> A when both models already have vectors must still bump
	// embeddings_gen monotonically so pre-switch cursors from A cannot replay after returning to A.
	var qualModelID string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1 LIMIT 1`).Scan(&qualModelID); err != nil {
		t.Fatalf("query active quality model: %v", err)
	}
	_, fastSpec, err := embed.ResolveBuiltinSpec("fast", "", 0, "")
	if err != nil {
		t.Fatalf("ResolveBuiltinSpec(fast): %v", err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO embedding_models(id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
			VALUES (?, ?, ?, ?, ?, 0, ?, ?, 0)
			ON CONFLICT(id) DO NOTHING
		`, fastSpec.ID, fastSpec.Provider, fastSpec.Name, fastSpec.NativeDim, fastSpec.Dim, fastSpec.Quantization, fastSpec.QueryInstruction); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, content_hash FROM chunks`)
		if err != nil {
			return err
		}
		type chunkInfo struct {
			id   int64
			hash string
		}
		var chunks []chunkInfo
		for rows.Next() {
			var ci chunkInfo
			if err := rows.Scan(&ci.id, &ci.hash); err != nil {
				rows.Close()
				return err
			}
			chunks = append(chunks, ci)
		}
		rows.Close()
		for _, ch := range chunks {
			qvec := make([]int8, 384)
			qvec[0] = 127
			if err := vindex.UpsertEmbedding(ctx, tx, ch.id, qualModelID, "ihq", qvec); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE embeddings SET content_hash = ? WHERE chunk_id = ? AND model_id = ?`, ch.hash, ch.id, qualModelID); err != nil {
				return err
			}
			fvec := make([]int8, fastSpec.Dim)
			fvec[0] = 127
			if err := vindex.UpsertEmbedding(ctx, tx, ch.id, fastSpec.ID, "ihf", fvec); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE embeddings SET content_hash = ? WHERE chunk_id = ? AND model_id = ?`, ch.hash, ch.id, fastSpec.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed vectors for fast+quality: %v", err)
	}

	_, paperCurQual, passageCurQual := fetchCursors(t, ctx, reg, caller, "QuantumCursor")
	embGenBeforeRoundTrip := readMetaGen(t, ctx, c, "embeddings_gen")

	applyTestConfig(t, ctx, c, map[string]any{"services.embedding.profile": "fast"})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(fast): %v", err)
	}
	applyTestConfig(t, ctx, c, map[string]any{"services.embedding.profile": "quality"})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(quality round-trip): %v", err)
	}

	if got := readMetaGen(t, ctx, c, "embeddings_gen"); got == embGenBeforeRoundTrip {
		t.Fatalf("embeddings_gen did not bump across quality->fast->quality round-trip (still %q)", got)
	}
	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshalJSON(t, ops.PaperSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: paperCurQual},
	}))
	assertStaleCursor(t, "paper.search after quality->fast->quality", err)
	_, err = reg.Invoke(ctx, caller, "passage.search", mustMarshalJSON(t, ops.PassageSearchIn{
		Query:           "QuantumCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: passageCurQual},
	}))
	assertStaleCursor(t, "passage.search after quality->fast->quality", err)
	_ = wake
}

func TestReembedAndDeferredModelSwitchInvalidateSearchCursors(t *testing.T) {
	ctx := testContext(t)

	var vecVal atomic.Int32
	vecVal.Store(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		val := float32(vecVal.Load())
		for i := range req.Input {
			v := make([]float32, 8)
			v[0] = val
			data[i] = item{Index: i, Embedding: v}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	c, _, _, wake := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "embed-v1",
		"services.embedding.dim":      8,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(embed-v1): %v", err)
	}

	pids := seedSearchablePapersAndChunks(t, ctx, c, 3, "ReembedCursor")
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	// Enqueue and wait for initial embed-v1 jobs to finish.
	for _, pid := range pids {
		if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: pid}, sched.PriorityInteractive, false); err != nil {
			t.Fatalf("EnqueueEmbed(%s): %v", pid, err)
		}
		waitJobStatus(t, ctx, c, wake, pid, model.JobEmbed, model.JobDone)
	}

	reg, caller := newTestOpRegistry(t, ctx, c)

	// 1. Same-model re-embed after updating a paper's abstract/title must bump embeddings_gen
	// and invalidate pre-reembed cursors.
	_, paperCurReembed, passageCurReembed := fetchCursors(t, ctx, reg, caller, "ReembedCursor")
	genBeforeReembed := readMetaGen(t, ctx, c, "embeddings_gen")

	vecVal.Store(2)
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE chunks SET text = 'ReembedCursor updated passage text', content_hash = 'updated-hash' WHERE paper_id = ?`, pids[0]); err != nil {
		t.Fatalf("update chunk: %v", err)
	}
	jReembed, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: pids[0]}, sched.PriorityInteractive, false)
	if err != nil {
		t.Fatalf("EnqueueEmbed re-embed: %v", err)
	}
	_ = invokeTestOp[ops.JobWaitIn, ops.JobWaitOut](t, ctx, reg, caller, "job.wait", ops.JobWaitIn{
		IDs:       []string{fmt.Sprintf("river:%d", jReembed.ID)},
		TimeoutMs: 5000,
	})

	if got := readMetaGen(t, ctx, c, "embeddings_gen"); got == genBeforeReembed {
		t.Fatalf("embeddings_gen did not increment on same-model re-embed (still %q)", got)
	}
	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshalJSON(t, ops.PaperSearchIn{
		Query:           "ReembedCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: paperCurReembed},
	}))
	assertStaleCursor(t, "paper.search after same-model re-embed", err)
	_, err = reg.Invoke(ctx, caller, "passage.search", mustMarshalJSON(t, ops.PassageSearchIn{
		Query:           "ReembedCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: passageCurReembed},
	}))
	assertStaleCursor(t, "passage.search after same-model re-embed", err)

	// 2. Deferred model switch (embed-v1 -> embed-v2 while embed-v1 has vectors):
	// once migration completes and embed-v2 is promoted, pre-promotion cursors must be rejected.
	_, paperCurSwitch, passageCurSwitch := fetchCursors(t, ctx, reg, caller, "ReembedCursor")
	genBeforeSwitch := readMetaGen(t, ctx, c, "embeddings_gen")

	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "embed-v2",
		"services.embedding.dim":      8,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(embed-v2): %v", err)
	}

	waitUntil(t, ctx, wake, "embed-v2 promoted to active", func() (bool, error) {
		var name string
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT name FROM embedding_models WHERE active = 1 LIMIT 1`).Scan(&name)
		if err != nil {
			return false, nil
		}
		return name == "embed-v2", nil
	})

	if got := readMetaGen(t, ctx, c, "embeddings_gen"); got == genBeforeSwitch {
		t.Fatalf("embeddings_gen did not increment on deferred model switch promotion (still %q)", got)
	}
	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshalJSON(t, ops.PaperSearchIn{
		Query:           "ReembedCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: paperCurSwitch},
	}))
	assertStaleCursor(t, "paper.search after deferred model switch", err)
	_, err = reg.Invoke(ctx, caller, "passage.search", mustMarshalJSON(t, ops.PassageSearchIn{
		Query:           "ReembedCursor",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: passageCurSwitch},
	}))
	assertStaleCursor(t, "passage.search after deferred model switch", err)
	_ = time.Millisecond
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

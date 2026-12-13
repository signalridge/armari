package wire

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// openRemoteEmbedContainer opens a container whose active embedder is a remote
// (non-builtin) provider so the idle check consults the privacy manager.
func openRemoteEmbedContainer(t *testing.T) (*Container, context.Context) {
	t.Helper()
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	if c.Sched == nil {
		t.Fatal("container must have a scheduler for the idle check to run")
	}
	emb, spec, err := c.buildSingleEmbedder(ctx, "http://127.0.0.1:11434", "openai-compatible", "idle-embed", 4, config.SecretRef{})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.embedder = emb
	c.embedSpec = &spec
	c.embedURL = "https://embed.example.org"
	c.mu.Unlock()
	return c, ctx
}

func addChunk(t *testing.T, ctx context.Context, c *Container, paperID, hash string) int64 {
	t.Helper()
	return addChunkAt(t, ctx, c, paperID, 0, hash)
}

func addChunkAt(t *testing.T, ctx context.Context, c *Container, paperID string, ordinal int, hash string) int64 {
	t.Helper()
	res, err := c.DB.Writer().ExecContext(ctx, `
		INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
		VALUES(?, ?, 'abstract', 'Abstract', 'text', 2, ?)`, paperID, ordinal, hash)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// The single-EXISTS idle check must answer exactly what the per-paper scan
// (papersMissingEmbeddingsSQL) answers: missing, stale and complete vectors,
// plus dispositions that do or do not still suppress a paper.
func TestAnyEmbedWorkMatchesPerPaperScan(t *testing.T) {
	c, ctx := openRemoteEmbedContainer(t)
	spec := *c.embedSpec
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error { return ensureEmbeddingModelRowTx(ctx, tx, spec) }); err != nil {
		t.Fatal(err)
	}
	check := func(step string, want bool) {
		t.Helper()
		got, err := c.anyEmbedWorkSQL(ctx, spec)
		if err != nil {
			t.Fatalf("%s: anyEmbedWorkSQL: %v", step, err)
		}
		missing, err := c.papersMissingEmbeddingsSQL(ctx, spec, nil)
		if err != nil {
			t.Fatalf("%s: papersMissingEmbeddingsSQL: %v", step, err)
		}
		if legacy := len(missing) > 0; got != legacy || got != want {
			t.Fatalf("%s: anyEmbedWork=%v legacy=%v want=%v", step, got, legacy, want)
		}
	}
	setVec := func(chunkID int64, hash string) {
		t.Helper()
		if _, err := c.DB.Writer().ExecContext(ctx, `
			INSERT INTO embeddings(chunk_id, model_id, input_hash, content_hash, vec) VALUES(?, ?, 'i', ?, x'00')
			ON CONFLICT(chunk_id, model_id) DO UPDATE SET content_hash = excluded.content_hash`, chunkID, spec.ID, hash); err != nil {
			t.Fatal(err)
		}
	}
	dispose := func(paperID, configGen string) {
		t.Helper()
		fp, err := computePaperInputFingerprint(ctx, c.DB.Reader(), paperID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.DB.Writer().ExecContext(ctx, `
			INSERT INTO sched_embed_dispositions(paper_id, model_id, config_gen, input_fingerprint, error_class, updated_at)
			VALUES(?, ?, ?, ?, 'permanent', 1)
			ON CONFLICT(paper_id, model_id) DO UPDATE SET config_gen = excluded.config_gen, input_fingerprint = excluded.input_fingerprint`,
			paperID, spec.ID, configGen, fp); err != nil {
			t.Fatal(err)
		}
	}

	check("empty library", false)

	a := model.Paper{Status: model.StatusOK, Type: "article", Title: "A"}
	if err := c.Library.CreatePaper(ctx, &a); err != nil {
		t.Fatal(err)
	}
	ca := addChunk(t, ctx, c, a.ID, "ha1")
	check("missing vector", true)

	setVec(ca, "ha1")
	check("complete vector", false)

	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE chunks SET content_hash = 'ha2' WHERE id = ?`, ca); err != nil {
		t.Fatal(err)
	}
	check("stale vector", true)
	setVec(ca, "ha2")
	check("refreshed vector", false)

	b := model.Paper{Status: model.StatusOK, Type: "article", Title: "B"}
	if err := c.Library.CreatePaper(ctx, &b); err != nil {
		t.Fatal(err)
	}
	cb := addChunk(t, ctx, c, b.ID, "hb1")
	check("second paper missing", true)

	gen := c.currentEmbedConfigGen(ctx, spec)
	dispose(b.ID, gen)
	check("valid disposition suppresses", false)

	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE chunks SET content_hash = 'hb2' WHERE id = ?`, cb); err != nil {
		t.Fatal(err)
	}
	check("disposition with changed input fingerprint", true)

	dispose(b.ID, gen)
	check("disposition refreshed", false)

	dispose(b.ID, "some-other-config-gen")
	check("disposition from another config", true)
	dispose(b.ID, gen)
	check("single-chunk papers all settled", false)

	// Several papers with several chunks each: the per-paper grouping of the
	// chunk scan must compare each paper's own chunk list.
	var multi []model.Paper
	var multiChunks [][]int64
	for _, title := range []string{"M1", "M2", "M3"} {
		p := model.Paper{Status: model.StatusOK, Type: "article", Title: title}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		ids := []int64{
			addChunkAt(t, ctx, c, p.ID, 0, title+"-a"),
			addChunkAt(t, ctx, c, p.ID, 1, title+"-b"),
			addChunkAt(t, ctx, c, p.ID, 2, title+"-c"),
		}
		multi = append(multi, p)
		multiChunks = append(multiChunks, ids)
	}
	check("multi-chunk papers missing", true)
	for _, p := range multi {
		dispose(p.ID, gen)
	}
	check("multi-chunk papers all disposed", false)
	// Only the middle paper's second chunk changes: its fingerprint is stale
	// while its neighbours stay suppressed.
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE chunks SET content_hash = 'changed' WHERE id = ?`, multiChunks[1][1]); err != nil {
		t.Fatal(err)
	}
	check("middle multi-chunk paper stale", true)
	dispose(multi[1].ID, gen)
	check("middle paper re-disposed", false)

	// A chunk of a superseded parse (parsed_docs.is_current = 0) is never work.
	old := model.Paper{Status: model.StatusOK, Type: "article", Title: "Superseded"}
	if err := c.Library.CreatePaper(ctx, &old); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Writer().ExecContext(ctx, `
		INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('att-old', ?, 'main', 'managed', 'old.pdf', 'application/pdf', 'sha', 1, 1, 'ok', 1);
		INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
		VALUES ('doc-old', 'att-old', 'sha', 'builtin', '1', 'cfg', 'ok', 0, 'a', 1)`, old.ID); err != nil {
		t.Fatal(err)
	}
	chunkID := addChunk(t, ctx, c, old.ID, "hold")
	check("chunk of current-less doc without doc link", true)
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE chunks SET doc_id = 'doc-old' WHERE id = ?`, chunkID); err != nil {
		t.Fatal(err)
	}
	check("chunk of is_current=0 doc ignored", false)

	// A soft-deleted paper with missing vectors is never work.
	gone := model.Paper{Status: model.StatusOK, Type: "article", Title: "Gone"}
	if err := c.Library.CreatePaper(ctx, &gone); err != nil {
		t.Fatal(err)
	}
	addChunk(t, ctx, c, gone.ID, "hg")
	check("live paper without vectors", true)
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE papers SET deleted_at = 1 WHERE id = ?`, gone.ID); err != nil {
		t.Fatal(err)
	}
	check("soft-deleted paper ignored", false)
}

// A remote embedder blocked by privacy would only produce no-op jobs, so the
// idle check must skip it even though a paper lacks vectors; allowing the
// endpoint flips the answer.
func TestReconcileEmbedIdleCheckSkippedWhenPrivacyBlocksRemoteEmbedder(t *testing.T) {
	c, ctx := openRemoteEmbedContainer(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Needs vectors"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	addChunk(t, ctx, c, p.ID, "h1")

	c.Privacy = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	if c.reconcileEmbedHasWork(ctx) {
		t.Fatal("offline policy must make the remote embedder idle check skip")
	}

	pol := privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)
	if err := pol.ConfirmNonLoopback(privacy.KindEmbed, "https://embed.example.org"); err != nil {
		t.Fatal(err)
	}
	c.Privacy = privacy.NewManager(pol)
	if !c.reconcileEmbedHasWork(ctx) {
		t.Fatal("allowed remote embedder with a paper missing vectors must report work")
	}
}

// With thousands of candidates the missing-paper scan must stay a handful of
// queries (no per-paper disposition or fingerprint round trip).
func TestPapersMissingEmbeddingsManyCandidates(t *testing.T) {
	c, ctx := openRemoteEmbedContainer(t)
	spec := *c.embedSpec
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error { return ensureEmbeddingModelRowTx(ctx, tx, spec) }); err != nil {
		t.Fatal(err)
	}
	const n = 5000
	gen := c.currentEmbedConfigGen(ctx, spec)
	var ids []string
	for i := 0; i < n; i++ {
		p := model.Paper{Status: model.StatusOK, Type: "article", Title: fmt.Sprintf("P%d", i)}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		addChunkAt(t, ctx, c, p.ID, 0, fmt.Sprintf("h%d-a", i))
		addChunkAt(t, ctx, c, p.ID, 1, fmt.Sprintf("h%d-b", i))
		ids = append(ids, p.ID)
	}
	// Every even paper carries a valid disposition; paper 0 then goes stale.
	for i := 0; i < n; i += 2 {
		fp, err := computePaperInputFingerprint(ctx, c.DB.Reader(), ids[i])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.DB.Writer().ExecContext(ctx, `
			INSERT INTO sched_embed_dispositions(paper_id, model_id, config_gen, input_fingerprint, error_class, updated_at)
			VALUES(?, ?, ?, ?, 'permanent', 1)`, ids[i], spec.ID, gen, fp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE chunks SET content_hash = 'changed' WHERE paper_id = ? AND ordinal = 1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	missing, err := c.papersMissingEmbeddingsSQL(ctx, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("scan of %d candidates took %v, want under 5s", n, elapsed)
	}
	want := n/2 + 1 // odd papers plus the stale paper 0
	if len(missing) != want {
		t.Fatalf("missing = %d, want %d", len(missing), want)
	}
	if missing[0] != ids[0] {
		t.Fatalf("stale paper must be listed first in added_at order, got %q", missing[0])
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestModelSwitchPromotesWithPrivatePapersAndDispositions(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var failTitle atomic.Bool
	var embedRequests atomic.Int32
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/embeddings") {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}
		embedRequests.Add(1)
		bodyBytes, _ := io.ReadAll(r.Body)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.Unmarshal(bodyBytes, &req)
		for _, in := range req.Input {
			if strings.Contains(in, "Secret Private Paper") {
				return nil, fmt.Errorf("private paper leaked to remote embedder: %q", in)
			}
			if failTitle.Load() && strings.Contains(in, "Bad Paper") {
				errBody := `{"error":{"message":"invalid input","type":"invalid_request_error"}}`
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(errBody)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			}
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			data[i] = item{Index: i, Embedding: []float32{1, 0, 0, 0}}
		}
		out, _ := json.Marshal(map[string]any{"data": data})
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(out)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: transport,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// Seed an active old model with one embedded vector so switching enters migration mode.
	oldSpec := embed.ModelSpec{ID: "openai-compatible:old-model@4", Provider: "openai-compatible", Name: "old-model", NativeDim: 4, Dim: 4, Quantization: "int8"}
	seedPaper := model.Paper{Status: model.StatusOK, Type: "article", Title: "Seed Public Paper"}
	if err := c.Library.CreatePaper(ctx, &seedPaper); err != nil {
		t.Fatal(err)
	}
	seedChunk := addChunk(t, ctx, c, seedPaper.ID, "hs1")
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := activateEmbeddingModelTx(ctx, tx, oldSpec); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO embeddings(chunk_id, model_id, input_hash, content_hash, vec) VALUES (?, ?, 'i', 'hs1', x'00')`, seedChunk, oldSpec.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	privPaper := model.Paper{Status: model.StatusOK, Type: "article", Title: "Secret Private Paper", Private: true}
	if err := c.Library.CreatePaper(ctx, &privPaper); err != nil {
		t.Fatal(err)
	}
	addChunk(t, ctx, c, privPaper.ID, "hp1")

	badPaper := model.Paper{Status: model.StatusOK, Type: "article", Title: "Bad Paper"}
	if err := c.Library.CreatePaper(ctx, &badPaper); err != nil {
		t.Fatal(err)
	}
	addChunk(t, ctx, c, badPaper.ID, "hb1")

	// Allow remote non-loopback embedding endpoint.
	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersAndTitle); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Device.ApproveOutbound(ctx, c.LibraryID, device.PurposeEmbed, "https://embed.example.org"); err != nil {
		t.Fatal(err)
	}

	failTitle.Store(true)
	snap := c.Config.Snapshot()
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      "https://embed.example.org/v1",
		"services.embedding.model":    "new-model",
		"services.embedding.dim":      4,
	}, snap.Revision); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	c.mu.RLock()
	newSpec := *c.embedSpec
	c.mu.RUnlock()

	// Wait until all embed jobs settle and the target model promotes.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.RLock()
		target := c.targetModelID
		c.mu.RUnlock()
		jobs, _ := c.Sched.ListJobs(ctx, sched.ListFilter{Kinds: []string{model.JobEmbed}, Limit: 20})
		active := false
		for _, j := range jobs {
			if j.State == "available" || j.State == "running" || j.State == "retryable" || j.State == "scheduled" {
				active = true
				break
			}
		}
		if target == "" && !active {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify model switch promoted despite the private paper and terminal disposition paper.
	_, stillTarget, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel)
	if err != nil {
		t.Fatal(err)
	}
	if stillTarget {
		t.Fatalf("expected target embedding model to be promoted and cleared, but %s is still set", KeyTargetEmbeddingModel)
	}
	activeSpec, hasActive, _, err := c.loadActiveEmbeddingModel(ctx)
	if err != nil || !hasActive || activeSpec.ID != newSpec.ID {
		t.Fatalf("active model = %q (has=%v, err=%v), want %q", activeSpec.ID, hasActive, err, newSpec.ID)
	}

	// Reconcile must report no work (must not re-enqueue the private paper every 5 min).
	if c.reconcileEmbedHasWork(ctx) {
		t.Fatalf("reconcileEmbedHasWork reported true with only private/disposed papers left")
	}
	jobsBeforeReconcile, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: privPaper.ID, Kinds: []string{model.JobEmbed}, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.reconcileMissingEmbeddings(ctx, nil); err != nil {
		t.Fatalf("reconcileMissingEmbeddings: %v", err)
	}
	jobsAfterReconcile, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: privPaper.ID, Kinds: []string{model.JobEmbed}, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobsAfterReconcile) != len(jobsBeforeReconcile) {
		t.Fatalf("reconcileMissingEmbeddings enqueued %d new embed jobs for private paper (before=%d after=%d)",
			len(jobsAfterReconcile)-len(jobsBeforeReconcile), len(jobsBeforeReconcile), len(jobsAfterReconcile))
	}
	_ = embedRequests.Load()

	// Verify a manually enqueued skip job for a private paper also completes an active model switch when it is the last job.
	newSpec2 := embed.ModelSpec{ID: "openai-compatible:new-model-2@4", Provider: "openai-compatible", Name: "new-model-2", NativeDim: 4, Dim: 4, Quantization: "int8"}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := ensureEmbeddingModelRowTx(ctx, tx, newSpec2); err != nil {
			return err
		}
		if err := dbSettingSet(ctx, tx, KeyTargetEmbeddingModel, newSpec2.ID); err != nil {
			return err
		}
		// Copy seedPaper's embedding to newSpec2 and give badPaper a valid disposition for newSpec2 so only privPaper remains.
		if _, err := tx.ExecContext(ctx, `INSERT INTO embeddings(chunk_id, model_id, input_hash, content_hash, vec) VALUES (?, ?, 'i', 'hs1', x'00')`, seedChunk, newSpec2.ID); err != nil {
			return err
		}
		fp, err := computePaperInputFingerprint(ctx, tx, badPaper.ID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO sched_embed_dispositions(paper_id, model_id, config_gen, input_fingerprint, error_class, updated_at)
			VALUES (?, ?, ?, ?, 'permanent', 1)
		`, badPaper.ID, newSpec2.ID, c.currentEmbedConfigGen(ctx, newSpec2), fp)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.embedSpec = &newSpec2
	c.targetModelID = newSpec2.ID
	c.mu.Unlock()
	if _, err := c.EnqueueEmbed(ctx, EmbedJobArgs{PaperID: privPaper.ID, ModelID: newSpec2.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	deadline2 := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline2) {
		if _, stillTarget2, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel); err == nil && !stillTarget2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, stillTarget2, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel); err != nil || stillTarget2 {
		t.Fatalf("expected model switch to promote after private paper skip job finished (stillTarget=%v, err=%v)", stillTarget2, err)
	}
}

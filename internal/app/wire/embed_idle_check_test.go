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
	var clockMS int64 = time.Now().UnixMilli() + 10_000
	nextTS := func() int64 {
		clockMS += 100
		return clockMS
	}
	setVec := func(paperID, hash string) {
		t.Helper()
		ts := nextTS()
		if _, err := c.DB.Writer().ExecContext(ctx, `
			INSERT INTO paper_embeddings(paper_id, model_id, input_hash, vec, updated_at) VALUES(?, ?, ?, x'00000000', ?)
			ON CONFLICT(paper_id, model_id) DO UPDATE SET input_hash = excluded.input_hash, updated_at = excluded.updated_at`,
			paperID, spec.ID, hash, ts); err != nil {
			t.Fatal(err)
		}
	}
	bumpTitle := func(paperID, newTitle string) {
		t.Helper()
		ts := nextTS()
		if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE papers SET title = ?, updated_at = ? WHERE id = ?`, newTitle, ts, paperID); err != nil {
			t.Fatal(err)
		}
	}
	dispose := func(paperID, configGen string) {
		t.Helper()
		inp, err := BuildPaperEmbeddingInput(ctx, c.DB.Reader(), paperID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.DB.Writer().ExecContext(ctx, `
			INSERT INTO sched_embed_dispositions(paper_id, model_id, config_gen, input_fingerprint, error_class, updated_at)
			VALUES(?, ?, ?, ?, 'permanent', 1)
			ON CONFLICT(paper_id, model_id) DO UPDATE SET config_gen = excluded.config_gen, input_fingerprint = excluded.input_fingerprint`,
			paperID, spec.ID, configGen, inp.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}

	check("empty library", false)

	a := model.Paper{Status: model.StatusOK, Type: "article", Title: "A"}
	if err := c.Library.CreatePaper(ctx, &a); err != nil {
		t.Fatal(err)
	}
	check("missing vector", true)

	setVec(a.ID, "ha1")
	check("complete vector", false)

	bumpTitle(a.ID, "A updated")
	check("stale vector", true)
	setVec(a.ID, "ha2")
	check("refreshed vector", false)

	b := model.Paper{Status: model.StatusOK, Type: "article", Title: "B"}
	if err := c.Library.CreatePaper(ctx, &b); err != nil {
		t.Fatal(err)
	}
	check("second paper missing", true)

	gen := c.currentEmbedConfigGen(ctx, spec)
	dispose(b.ID, gen)
	check("valid disposition suppresses", false)

	bumpTitle(b.ID, "B updated")
	check("disposition with changed input fingerprint", true)

	dispose(b.ID, gen)
	check("disposition refreshed", false)

	dispose(b.ID, "some-other-config-gen")
	check("disposition from another config", true)
	dispose(b.ID, gen)
	check("single papers all settled", false)

	// Several papers: changing only the middle paper's title makes only its fingerprint stale.
	var multi []model.Paper
	for _, title := range []string{"M1", "M2", "M3"} {
		p := model.Paper{Status: model.StatusOK, Type: "article", Title: title}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		multi = append(multi, p)
	}
	check("multi papers missing", true)
	for _, p := range multi {
		dispose(p.ID, gen)
	}
	check("multi papers all disposed", false)
	bumpTitle(multi[1].ID, "M2 changed")
	check("middle paper stale", true)
	dispose(multi[1].ID, gen)
	check("middle paper re-disposed", false)

	// A soft-deleted paper with missing vectors is never work.
	gone := model.Paper{Status: model.StatusOK, Type: "article", Title: "Gone"}
	if err := c.Library.CreatePaper(ctx, &gone); err != nil {
		t.Fatal(err)
	}
	check("live paper without vectors", true)
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE papers SET deleted_at = 1 WHERE id = ?`, gone.ID); err != nil {
		t.Fatal(err)
	}
	check("soft-deleted paper ignored", false)
}

// A remote embedder blocked by privacy would only produce no-op jobs, so the
// idle check must skip it even though a paper lacks vectors; allowing the
// endpoint flips the answer, and disabling library semantic indexing suppresses it.
func TestReconcileEmbedIdleCheckSkippedWhenPrivacyBlocksRemoteEmbedder(t *testing.T) {
	c, ctx := openRemoteEmbedContainer(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Needs vectors"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}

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

	if _, err := c.DB.Writer().ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES ('indexing.semantic_enabled', 'false')
		ON CONFLICT(key) DO UPDATE SET value = 'false'
	`); err != nil {
		t.Fatal(err)
	}
	if c.reconcileEmbedHasWork(ctx) {
		t.Fatal("reconcileEmbedHasWork must return false when indexing.semantic_enabled=false")
	}
}

// With thousands of candidates the missing-paper scan must stay fast.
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
		ids = append(ids, p.ID)
	}
	// Every even paper carries a valid disposition; paper 0 then goes stale.
	for i := 0; i < n; i += 2 {
		inp, err := BuildPaperEmbeddingInput(ctx, c.DB.Reader(), ids[i])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.DB.Writer().ExecContext(ctx, `
			INSERT INTO sched_embed_dispositions(paper_id, model_id, config_gen, input_fingerprint, error_class, updated_at)
			VALUES(?, ?, ?, ?, 'permanent', 1)`, ids[i], spec.ID, gen, inp.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE papers SET title = 'P0 changed', updated_at = updated_at + 1000 WHERE id = ?`, ids[0]); err != nil {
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
	futureTS := time.Now().UnixMilli() + 60_000
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if err := activateEmbeddingModelTx(ctx, tx, oldSpec); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO paper_embeddings(paper_id, model_id, input_hash, vec, updated_at) VALUES (?, ?, 'i', x'00000000', ?)`, seedPaper.ID, oldSpec.ID, futureTS)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	privPaper := model.Paper{Status: model.StatusOK, Type: "article", Title: "Secret Private Paper", Private: true}
	if err := c.Library.CreatePaper(ctx, &privPaper); err != nil {
		t.Fatal(err)
	}

	badPaper := model.Paper{Status: model.StatusOK, Type: "article", Title: "Bad Paper"}
	if err := c.Library.CreatePaper(ctx, &badPaper); err != nil {
		t.Fatal(err)
	}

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
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_embeddings(paper_id, model_id, input_hash, vec, updated_at) VALUES (?, ?, 'i', x'00000000', ?)`, seedPaper.ID, newSpec2.ID, futureTS); err != nil {
			return err
		}
		inp, err := BuildPaperEmbeddingInput(ctx, tx, badPaper.ID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO sched_embed_dispositions(paper_id, model_id, config_gen, input_fingerprint, error_class, updated_at)
			VALUES (?, ?, ?, ?, 'permanent', 1)
		`, badPaper.ID, newSpec2.ID, c.currentEmbedConfigGen(ctx, newSpec2), inp.Fingerprint)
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

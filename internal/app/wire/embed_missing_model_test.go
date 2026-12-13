package wire

import (
	"context"
	"database/sql"
	"testing"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

func embedJobsForPaper(t *testing.T, ctx context.Context, c *Container, paperID string) []sched.JobView {
	t.Helper()
	jobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Kinds: []string{model.JobEmbed}, Limit: 50})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	return jobs
}

// With the built-in embedding model not installed, edits must not queue embed
// jobs that can only end as skipped, and the install-time backfill must still
// cover every paper that is missing embeddings.
func TestEmbedNotQueuedWhileBuiltinModelMissingAndBackfilledAfterInstall(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	if !c.builtinEmbedModelMissing() {
		t.Fatal("fresh data dir must report the built-in embedding model as missing")
	}

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Offline Edits", CitationKey: "offline2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	_, spec, err := embed.ResolveBuiltinSpec("", "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	// The paper already has a current vector from an earlier run of the model.
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
			VALUES(?, 0, 'abstract', 'Abstract', 'chunk text', 2, 'h-old')
		`, p.ID)
		if err != nil {
			return err
		}
		cid, _ := res.LastInsertId()
		if err := ensureEmbeddingModelRowTx(ctx, tx, spec); err != nil {
			return err
		}
		if err := vindex.UpsertEmbedding(ctx, tx, cid, spec.ID, "h-old", make([]int8, spec.Dim)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE embeddings SET content_hash = 'h-old' WHERE chunk_id = ? AND model_id = ?`, cid, spec.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Item 3 gate: a fully embedded paper needs no backfill.
	if err := c.enqueueMissingEmbedJobs(ctx, spec, 0); err != nil {
		t.Fatal(err)
	}
	if got := embedJobsForPaper(t, ctx, c, p.ID); len(got) != 0 {
		t.Fatalf("up-to-date paper must not be backfilled, got %+v", got)
	}

	// Edit paths (ops enqueuer and pipeline host) queue nothing while the model is missing.
	for range 3 {
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			job, enqueued, err := c.OpsJobEnqueuer().EnqueueEmbedTx(ctx, tx, p.ID)
			if enqueued || job.ID != "" {
				t.Fatalf("ops enqueuer queued %+v with the model missing", job)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			return pipelineHost{c: c}.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{PaperID: p.ID}, 0)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := embedJobsForPaper(t, ctx, c, p.ID); len(got) != 0 {
		t.Fatalf("expected no embed jobs while the model is missing, got %d: %+v", len(got), got)
	}

	// An edit while the model is missing changes the chunk (new content hash): the
	// stored vector is now stale.
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE chunks SET text = 'edited text', content_hash = 'h-new' WHERE paper_id = ?`, p.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := embedJobsForPaper(t, ctx, c, p.ID); len(got) != 0 {
		t.Fatalf("edit must queue no embed job while the model is missing, got %+v", got)
	}

	// Model install backfills every paper whose vectors are missing or stale, independent of any skipped job.
	if err := c.enqueueMissingEmbedJobs(ctx, spec, 0); err != nil {
		t.Fatalf("enqueueMissingEmbedJobs: %v", err)
	}
	if got := embedJobsForPaper(t, ctx, c, p.ID); len(got) != 1 {
		t.Fatalf("backfill must re-embed the stale paper once, got %d jobs: %+v", len(got), got)
	}
}

// The enqueue gate reads a cached flag: it must not consult the model store
// (flock, file opens, hashing) inside the write transaction.
func TestEmbedEnqueueGateReadsCachedFlagWithoutModelStoreIO(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	// The model is absent on disk in every case below; only the cached state may decide.
	svc := c.Config.Snapshot().Config.Services
	_, _, name, _ := resolveEffectiveEmbeddingConfig(svc.Embedding)
	c.mu.Lock()
	c.builtinModelMissingName = ""
	c.mu.Unlock()
	if c.builtinEmbedModelMissing() {
		t.Fatal("gate must follow the cached state (not missing), not the disk")
	}
	c.mu.Lock()
	c.builtinModelMissingName = name
	c.mu.Unlock()
	if !c.builtinEmbedModelMissing() {
		t.Fatal("gate must follow the cached state (missing)")
	}

	// Real config-change path: switching to a remote provider takes effect at once,
	// without waiting for the asynchronous reconfigure, so edits still queue embed jobs.
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai",
		"services.embedding.model":    "text-embedding-3-small",
	}, c.Config.Snapshot().Revision); err != nil {
		t.Fatalf("apply remote provider: %v", err)
	}
	if c.builtinEmbedModelMissing() {
		t.Fatal("stale missing flag must not suppress embed jobs after switching to a remote provider")
	}
}

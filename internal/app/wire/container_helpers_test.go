package wire

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

type noopHTTPTransport struct{}

func (noopHTTPTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, context.Canceled
}

// Verifies the three extracted container.go helpers:
// 1. notifyLibraryPapersChanged
// 2. completeModelSwitch
// (ChangeLibraryDir is covered in TestW1ContainerExtractedHelpers in wire_test).
func TestW1ExtractedInternalHelpers(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()

	var notified [][]string
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: noopHTTPTransport{},
		Callbacks: EventCallbacks{
			OnPapersChanged: func(ids []string) {
				notified = append(notified, append([]string(nil), ids...))
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// 1. notifyLibraryPapersChanged forwards IDs (and empty IDs) and runs RematchRefs when non-empty.
	c.notifyLibraryPapersChanged(nil)
	if len(notified) != 1 || notified[0] != nil {
		t.Fatalf("expected nil ID notification, got %v", notified)
	}
	p := model.Paper{Title: "Paper For Notify"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if len(notified) < 2 || len(notified[len(notified)-1]) != 1 || notified[len(notified)-1][0] != p.ID {
		t.Fatalf("expected paper ID notification [%s], got %v", p.ID, notified)
	}

	// 2. completeModelSwitch promotes targetModelID -> servingSpec, clears target marker, and rebuilds searcher.
	emb, spec, err := c.buildSingleEmbedder(ctx, "http://127.0.0.1:11434", "openai-compatible", "test-embed", 4, config.SecretRef{})
	if err != nil {
		t.Fatal(err)
	}
	if err := dbSettingSet(ctx, c.DB.Writer(), KeyTargetEmbeddingModel, spec.ID); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.embedder = emb
	c.embedSpec = &spec
	c.embedURL = "http://127.0.0.1:11434"
	c.targetModelID = spec.ID
	c.mu.Unlock()

	if err := c.completeModelSwitch(ctx, spec); err != nil {
		t.Fatalf("completeModelSwitch: %v", err)
	}

	c.mu.RLock()
	gotTarget := c.targetModelID
	gotServing := c.servingSpec
	c.mu.RUnlock()
	if gotTarget != "" {
		t.Fatalf("targetModelID = %q after completeModelSwitch, want empty", gotTarget)
	}
	if gotServing == nil || gotServing.ID != spec.ID {
		t.Fatalf("servingSpec = %+v, want ID %q", gotServing, spec.ID)
	}
	_, stillSet, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel)
	if err != nil {
		t.Fatal(err)
	}
	if stillSet {
		t.Fatalf("expected %s to be deleted after completeModelSwitch", KeyTargetEmbeddingModel)
	}
}

func TestW1F4ChangeLibraryDirCommitBoundaries(t *testing.T) {
	t.Run("pre_commit_validation_failure_keeps_old_db_and_rolls_back_target_files", func(t *testing.T) {
		t.Setenv(config.EnvLibraryDir, "")
		ctx := context.Background()
		root := t.TempDir()
		oldDir := filepath.Join(root, "lib-old")
		newDir := filepath.Join(root, "lib-new")

		c, err := Open(ctx, nil, ContainerOptions{
			DataDir:       filepath.Join(root, "data"),
			LibraryDir:    oldDir,
			Secrets:       secret.NewStore(secret.NewMemoryBackend()),
			HTTPTransport: noopHTTPTransport{},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = c.Close(context.Background()) }()

		samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
		impItem := mustImportTestFileInternal(t, ctx, c, samplePDF)
		var rel string
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id=? LIMIT 1`, impItem.PaperID).Scan(&rel); err != nil {
			t.Fatal(err)
		}

		// Attempting ChangeLibraryDir while ARMARI_LIBRARY_DIR is set must fail cleanly
		// without changing device.db or moving files.
		t.Setenv(config.EnvLibraryDir, oldDir)
		err = c.ChangeLibraryDir(ctx, newDir, true)
		if err == nil {
			t.Fatalf("expected error when ARMARI_LIBRARY_DIR is set")
		}

		t.Setenv(config.EnvLibraryDir, "")
		effective, err := c.LibraryDir(ctx)
		if err != nil {
			t.Fatal(err)
		}
		same, err := store.SameDirectory(effective, oldDir)
		if err != nil || !same {
			t.Fatalf("effective libraryDir = %q (same=%v, err=%v), want %q", effective, same, err, oldDir)
		}
		// Source PDF must still exist in oldDir, and target PDF must not exist in newDir.
		if _, err := os.Stat(filepath.Join(oldDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("source PDF missing after pre-commit failure: %v", err)
		}
		if _, err := os.Stat(filepath.Join(newDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("target PDF in newDir should not exist after rejected change, stat err=%v", err)
		}
	})

	t.Run("post_commit_runtime_failure_keeps_committed_db_and_migrated_files", func(t *testing.T) {
		t.Setenv(config.EnvLibraryDir, "")
		ctx := context.Background()
		root := t.TempDir()
		oldDir := filepath.Join(root, "lib-old")
		newDir := filepath.Join(root, "lib-new")

		c, err := Open(ctx, nil, ContainerOptions{
			DataDir:       filepath.Join(root, "data"),
			LibraryDir:    oldDir,
			Secrets:       secret.NewStore(secret.NewMemoryBackend()),
			HTTPTransport: noopHTTPTransport{},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = c.Close(context.Background()) }()

		samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
		impItem := mustImportTestFileInternal(t, ctx, c, samplePDF)
		var rel string
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id=? LIMIT 1`, impItem.PaperID).Scan(&rel); err != nil {
			t.Fatal(err)
		}

		// Inject failure during post-commit runtime refresh (searcher rebuild).
		c.testBeforeSearcherRebuild = func(context.Context) error {
			return context.Canceled
		}
		err = c.ChangeLibraryDir(ctx, newDir, true)
		if err == nil {
			t.Fatalf("expected post-commit RefreshLibraryRuntime error")
		}

		// DB must stay committed to newDir, and migrated PDF must remain in newDir.
		effective, err := c.LibraryDir(ctx)
		if err != nil {
			t.Fatal(err)
		}
		same, err := store.SameDirectory(effective, newDir)
		if err != nil || !same {
			t.Fatalf("effective libraryDir = %q (same=%v, err=%v), want %q", effective, same, err, newDir)
		}
		if _, err := os.Stat(filepath.Join(newDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("migrated PDF lost after post-commit runtime failure: %v", err)
		}
		if _, err := os.Stat(filepath.Join(oldDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("old PDF should have been cleaned up after commit, stat err=%v", err)
		}

		// Retrying RefreshLibraryRuntime once transient error clears succeeds.
		c.testBeforeSearcherRebuild = nil
		if err := c.RefreshLibraryRuntime(ctx); err != nil {
			t.Fatalf("retry RefreshLibraryRuntime: %v", err)
		}
	})

	t.Run("manual_switch_post_commit_runtime_failure_keeps_committed_db_and_target_files", func(t *testing.T) {
		t.Setenv(config.EnvLibraryDir, "")
		ctx := context.Background()
		root := t.TempDir()
		oldDir := filepath.Join(root, "lib-old")
		newDir := filepath.Join(root, "lib-new")

		c, err := Open(ctx, nil, ContainerOptions{
			DataDir:       filepath.Join(root, "data"),
			LibraryDir:    oldDir,
			Secrets:       secret.NewStore(secret.NewMemoryBackend()),
			HTTPTransport: noopHTTPTransport{},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = c.Close(context.Background()) }()

		samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
		impItem := mustImportTestFileInternal(t, ctx, c, samplePDF)
		var rel string
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id=? LIMIT 1`, impItem.PaperID).Scan(&rel); err != nil {
			t.Fatal(err)
		}
		srcBytes, err := os.ReadFile(filepath.Join(oldDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		dstFile := filepath.Join(newDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dstFile, srcBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		c.testBeforeSearcherRebuild = func(context.Context) error {
			return context.Canceled
		}
		err = c.ChangeLibraryDir(ctx, newDir, false)
		if err == nil {
			t.Fatalf("expected post-commit AfterCommit runtime refresh error")
		}

		effective, err := c.LibraryDir(ctx)
		if err != nil {
			t.Fatal(err)
		}
		same, err := store.SameDirectory(effective, newDir)
		if err != nil || !same {
			t.Fatalf("effective libraryDir = %q (same=%v, err=%v), want %q", effective, same, err, newDir)
		}
		if _, err := os.Stat(dstFile); err != nil {
			t.Fatalf("target PDF missing in newDir after manual switch post-commit error: %v", err)
		}

		c.testBeforeSearcherRebuild = nil
		if err := c.RefreshLibraryRuntime(ctx); err != nil {
			t.Fatalf("retry RefreshLibraryRuntime: %v", err)
		}
	})
}

// A rebuilt builtin embedder whose ID differs from the active model (e.g. after the
// +lc1 tag) must not serve a partial new index; the keyword fallback applies instead.
func TestResolveServingEmbedderRejectsChangedBuiltinID(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: noopHTTPTransport{},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	emb, spec, err := c.buildSingleEmbedderWithPreset(ctx, "", "builtin", "", "fast", 0, config.SecretRef{}, "")
	if err != nil {
		t.Fatal(err)
	}
	embedlife.CloseRetired(nil, nil, emb)
	save := func(id string) {
		t.Helper()
		if err := dbSettingSet(ctx, c.DB.Writer(), KeyServingEmbeddingConfig, servingEmbeddingConfig{
			Provider: "builtin", Model: "fast", ModelID: id,
		}); err != nil {
			t.Fatal(err)
		}
	}

	save(spec.ID)
	got := c.resolveServingEmbedder(ctx, spec, true, spec, "", config.SecretRef{})
	if got == nil {
		t.Fatal("matching model ID should keep serving")
	}
	embedlife.CloseRetired(nil, nil, got)

	old := spec
	old.ID = spec.ID + "-older"
	save(old.ID)
	if got := c.resolveServingEmbedder(ctx, old, true, spec, "", config.SecretRef{}); got != nil {
		t.Fatalf("changed builtin ID must not serve, got %v", got.ModelID())
	}
}

func TestResolveServingEmbedderAndSyncOllamaVersion(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"nomic-embed-text:latest","model":"nomic-embed-text:latest","digest":"sha256:abc123"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	emb, unresolvedSpec, err := c.buildSingleEmbedderWithPreset(ctx, srv.URL, "ollama", "", "nomic-embed-text", 4, config.SecretRef{}, "")
	if err != nil {
		t.Fatal(err)
	}
	vr, ok := emb.(interface {
		ResolveVersion(context.Context) (embed.ModelSpec, error)
	})
	if !ok {
		t.Fatal("ollama embedder must implement ResolveVersion")
	}
	resolvedSpec, err := vr.ResolveVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if resolvedSpec.ID == unresolvedSpec.ID {
		t.Fatalf("expected resolved Ollama ModelID to differ from unresolved %q", unresolvedSpec.ID)
	}
	embedlife.CloseRetired(nil, nil, emb)

	// 1. resolveServingEmbedder must resolve Ollama version before comparing ModelID against activeSpec.ID.
	if err := dbSettingSet(ctx, c.DB.Writer(), KeyServingEmbeddingConfig, servingEmbeddingConfig{
		URL:      srv.URL,
		Provider: "ollama",
		Model:    "nomic-embed-text",
		Dim:      4,
		ModelID:  resolvedSpec.ID,
	}); err != nil {
		t.Fatal(err)
	}
	newSpec := embed.ModelSpec{ID: "openai-compatible:other@4", Provider: "openai-compatible", Name: "other", Dim: 4}
	got := c.resolveServingEmbedder(ctx, resolvedSpec, true, newSpec, "https://embed.example.org", config.SecretRef{})
	if got == nil {
		t.Fatalf("resolveServingEmbedder returned nil for matching Ollama model %q", resolvedSpec.ID)
	}
	embedlife.CloseRetired(nil, nil, got)

	// 2. syncEmbedStateFromDB must use updated c.embedSpec (not stale curSpec) after resolving expectedModel.
	snap := c.Config.Snapshot()
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "ollama",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "nomic-embed-text",
		"services.embedding.dim":      4,
	}, snap.Revision); err != nil {
		t.Fatal(err)
	}
	if err := c.activateEmbeddingModel(ctx, resolvedSpec); err != nil {
		t.Fatal(err)
	}
	unresolvedEmb, unresolvedSpec2, err := c.buildSingleEmbedderWithPreset(ctx, srv.URL, "ollama", "", "nomic-embed-text", 4, config.SecretRef{}, "")
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.embedder = unresolvedEmb
	c.embedSpec = &unresolvedSpec2
	c.embedURL = srv.URL
	c.servingEmbedder = nil
	c.servingSpec = nil
	c.mu.Unlock()

	if err := c.syncEmbedStateFromDB(ctx, resolvedSpec, srv.URL); err != nil {
		t.Fatalf("syncEmbedStateFromDB: %v", err)
	}
	c.mu.RLock()
	gotServing := c.servingEmbedder
	gotSpec := c.embedSpec
	c.mu.RUnlock()
	if gotSpec == nil || gotSpec.ID != resolvedSpec.ID {
		t.Fatalf("c.embedSpec = %+v, want %q", gotSpec, resolvedSpec.ID)
	}
	if gotServing != unresolvedEmb {
		t.Fatalf("c.servingEmbedder was not set to existing c.embedder after resolving expectedModel (got %v, want %v)", gotServing, unresolvedEmb)
	}
}

func TestPDFAnnotEngineRecreatesAfterClose(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: noopHTTPTransport{},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	eng1, err := c.PDFAnnotEngine(ctx)
	if err != nil {
		t.Fatalf("PDFAnnotEngine 1: %v", err)
	}
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}

	eng2, err := c.PDFAnnotEngine(ctx)
	if err != nil {
		t.Fatalf("PDFAnnotEngine 2: %v", err)
	}
	if eng2 == nil || eng2 == eng1 {
		t.Fatalf("expected a fresh PDFAnnotEngine after close, got %p (old %p)", eng2, eng1)
	}
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	if _, err := eng2.ReadPageBoxes(ctx, samplePDF); err != nil {
		t.Fatalf("recreated PDFAnnotEngine ReadPageBoxes failed: %v", err)
	}
}

func TestModelDownloadManagerCloseWaitsAndRejectsPostCloseTracked(t *testing.T) {
	m := newModelDownloadManager(nil)

	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool
	if !m.startTracked(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		<-release
		finished.Store(true)
	}) {
		t.Fatal("expected startTracked to accept task before Close")
	}
	<-started

	closeDone := make(chan struct{})
	go func() {
		m.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
		t.Fatal("Close returned while tracked goroutine was still running")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	<-closeDone

	if !finished.Load() {
		t.Fatal("Close returned before tracked goroutine finished")
	}
	if m.startTracked(func(context.Context) {
		t.Error("post-Close tracked goroutine should not run")
	}) {
		t.Fatal("expected startTracked to reject new goroutines after Close")
	}
}

func TestPromoteEmbeddingModelPersistsPreset(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	snap := cfgMgr.Snapshot()
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.preset":   "vllm",
		"services.embedding.url":      "http://127.0.0.1:8000/v1",
		"services.embedding.model":    "bge-m3",
		"services.embedding.dim":      256,
	}, snap.Revision); err != nil {
		t.Fatalf("config.Apply: %v", err)
	}

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Config:        cfgMgr,
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: noopHTTPTransport{},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	spec := embed.ModelSpec{
		ID:           "openai-compatible:bge-m3@256",
		Provider:     "openai-compatible",
		Name:         "bge-m3",
		NativeDim:    256,
		Dim:          256,
		Quantization: "int8",
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return promoteEmbeddingModelTx(ctx, tx, "http://127.0.0.1:8000/v1", c.currentEmbedPreset(), spec)
	}); err != nil {
		t.Fatalf("promoteEmbeddingModelTx: %v", err)
	}

	saved, ok, err := dbSettingGet[servingEmbeddingConfig](ctx, c.DB.Reader(), KeyServingEmbeddingConfig)
	if err != nil || !ok {
		t.Fatalf("load KeyServingEmbeddingConfig: ok=%v err=%v", ok, err)
	}
	if saved.Preset != "vllm" {
		t.Fatalf("saved serving embedding config Preset = %q, want %q", saved.Preset, "vllm")
	}
}

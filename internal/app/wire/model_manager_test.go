package wire

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/secret"
)

func applyConfigChanges(t *testing.T, ctx context.Context, cfgMgr *config.Manager, changes map[string]any) {
	t.Helper()
	if _, err := cfgMgr.Apply(ctx, changes, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("cfgMgr.Apply: %v", err)
	}
}

func openLocalTestContainer(t *testing.T, transport http.RoundTripper) (*Container, *config.Manager, *device.Store) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")

	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, Validator: actions.ValidateConfig})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		AppVersion:    "1.0.0-test",
		Config:        cfgMgr,
		Device:        devStore,
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: transport,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c, cfgMgr, devStore
}

func desktopOwnerCaller(libID string) op.Caller {
	return op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    libID,
		Principal:    "owner",
		ClientID:     "model-manager-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
}

func TestContainer_ListAndDownloadModels(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, Validator: actions.ValidateConfig, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	startedCh := make(chan struct{})
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-startedCh:
		default:
			close(startedCh)
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		AppVersion:    "1.0.0-test",
		Config:        cfgMgr,
		Device:        devStore,
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		Events:        bus,
		HTTPTransport: transport,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, OpsDepsOptions{AppVersion: "1.0.0-test", MCPCLIPath: "armari"}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}
	caller := desktopOwnerCaller(c.LibraryID)

	resList, err := reg.Invoke(ctx, caller, "model.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("model.list: %v", err)
	}
	var listOut ops.ModelListOut
	if err := json.Unmarshal(resList.JSON, &listOut); err != nil {
		t.Fatalf("unmarshal ModelListOut: %v", err)
	}
	if len(listOut.Models) != 4 {
		t.Fatalf("expected 4 built-in catalog models, got %d", len(listOut.Models))
	}
	if listOut.LLMCatalog == nil || len(listOut.LLMCatalog.Presets) < 10 {
		t.Fatalf("expected llmCatalog with aisdk-go presets, got %+v", listOut.LLMCatalog)
	}

	// Offline download rejected cleanly by privacy gate even with consent=true.
	if _, err := reg.Invoke(ctx, caller, "model.download", []byte(`{"model":"quality","consent":true}`)); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied in offline mode, got %v", err)
	}

	// Online + consent starts non-blocking download and model.cancel stops it.
	if err := devStore.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	_ = c.ReconfigureNetwork(ctx)

	resDl, err := reg.Invoke(ctx, caller, "model.download", []byte(`{"model":"quality","consent":true}`))
	if err != nil {
		t.Fatalf("model.download online: %v", err)
	}
	var dlOut ops.ModelDownloadOut
	_ = json.Unmarshal(resDl.JSON, &dlOut)
	if !dlOut.Downloading {
		t.Fatalf("expected non-blocking download started, got %+v", dlOut)
	}

	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for model download goroutine to issue HTTP request")
	}

	resCancel, err := reg.Invoke(ctx, caller, "model.cancel", []byte(`{"model":"quality"}`))
	if err != nil {
		t.Fatalf("model.cancel: %v", err)
	}
	var cancelOut ops.ModelCancelOut
	_ = json.Unmarshal(resCancel.JSON, &cancelOut)
	if !cancelOut.Canceled {
		t.Fatalf("expected Canceled=true, got %+v", cancelOut)
	}

	// Uninstalled model validation reports Installed=false, Verified=false, and canceled context is respected.
	resVer, err := reg.Invoke(ctx, caller, "model.validate", []byte(`{"model":"fast"}`))
	if err != nil {
		t.Fatalf("model.validate: %v", err)
	}
	var verOut ops.ModelVerifyOut
	_ = json.Unmarshal(resVer.JSON, &verOut)
	if verOut.Verified {
		t.Fatalf("expected uninstalled model not verified, got %+v", verOut)
	}
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if _, err := c.VerifyModel(cctx, "fast", true, false); !errors.Is(err, errs.New(errs.CodeCanceled, "")) {
		t.Fatalf("expected CodeCanceled for canceled VerifyModel ctx, got %v", err)
	}
}

func TestContainer_UninstalledProfileNeverDownloadsSilentlyOrEnqueuesReindex(t *testing.T) {
	ctx := context.Background()
	var hfHits atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Host, "huggingface.co") {
			hfHits.Add(1)
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	c, cfgMgr, devStore := openLocalTestContainer(t, transport)
	if err := devStore.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatal(err)
	}

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "No Silent Download"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Writer().ExecContext(ctx, `INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash) VALUES(?, 0, 'abstract', 'Abstract', 'hello world', 2, 'h1')`, p.ID); err != nil {
		t.Fatal(err)
	}

	applyConfigChanges(t, ctx, cfgMgr, map[string]any{"services.embedding.profile": "quality"})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	// Direct EmbedDocuments through c.embedder must stay strictly offline and never download without consent.
	c.mu.RLock()
	emb := c.embedder
	c.mu.RUnlock()
	if emb != nil {
		if _, err := emb.EmbedDocuments(ctx, []string{"test"}); !errors.Is(err, modelstore.ErrNotInstalled) {
			t.Fatalf("expected ErrNotInstalled (offline) without consent, got %v", err)
		}
	}
	if hfHits.Load() != 0 {
		t.Fatalf("expected 0 huggingface hits without model.download consent, got %d", hfHits.Load())
	}

	// model.reindex must refuse with CodeConfirmationRequired instead of returning Enqueued=true.
	if _, err := c.TriggerEmbeddingReindex(ctx); !errors.Is(err, errs.New(errs.CodeConfirmationRequired, "")) {
		t.Fatalf("expected CodeConfirmationRequired for uninstalled builtin reindex, got %v", err)
	}
}

func TestContainer_ReconfigurePreservesUnchangedInstancesAndDrainsRetired(t *testing.T) {
	ctx := context.Background()
	c, cfgMgr, _ := openLocalTestContainer(t, nil)

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Paper"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}

	c.mu.RLock()
	origEmb := c.embedder
	c.mu.RUnlock()

	applyConfigChanges(t, ctx, cfgMgr, map[string]any{"services.rerank.provider": "builtin"})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.RLock()
	origRR := c.reranker
	c.mu.RUnlock()

	// Unrelated LLM config change or same-config ReconfigureServices must preserve unchanged embedder & reranker instances.
	applyConfigChanges(t, ctx, cfgMgr, map[string]any{
		"services.llm.provider": "ollama",
		"services.llm.url":      "http://127.0.0.1:11434",
		"services.llm.model":    "qwen3:8b",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.RLock()
	afterEmb := c.embedder
	afterRR := c.reranker
	c.mu.RUnlock()
	if afterEmb != origEmb {
		t.Fatalf("expected unchanged BuiltinEmbedder pointer preserved across unrelated reconfigure")
	}
	if afterRR != origRR {
		t.Fatalf("expected unchanged BuiltinReranker pointer preserved across unrelated reconfigure")
	}

	// Borrow lease via managedCloser before replacing embedder (fast -> quality) and verify old embedder stays open until release().
	me, ok := embedlife.UnwrapEmbedder(origEmb)
	if !ok {
		t.Fatalf("expected *embedlife.ManagedEmbedder, got %T", origEmb)
	}
	if !me.Closer().Acquire() {
		t.Fatalf("expected managedCloser acquire to succeed before retire")
	}
	applyConfigChanges(t, ctx, cfgMgr, map[string]any{"services.embedding.profile": "quality"})
	if err := c.ReconfigureServices(ctx); err != nil {
		me.Closer().Release()
		t.Fatal(err)
	}
	bOld, ok := me.Inner().(*embed.BuiltinEmbedder)
	if !ok {
		me.Closer().Release()
		t.Fatalf("expected *embed.BuiltinEmbedder, got %T", me.Inner())
	}
	if _, err := bOld.EmbedDocuments(ctx, []string{"probe"}); errors.Is(err, embed.ErrEmbedderClosed) {
		me.Closer().Release()
		t.Fatalf("retired embedder closed while lease still held!")
	}
	me.Closer().Release()
	// After release, retired embedder should now be closed.
	if _, err := bOld.EmbedDocuments(ctx, []string{"probe"}); !errors.Is(err, embed.ErrEmbedderClosed) {
		t.Fatalf("expected retired embedder closed after lease release, got %v", err)
	}
}

func TestContainer_NeedsReindexAndPathSanitization(t *testing.T) {
	ctx := context.Background()
	c, cfgMgr, _ := openLocalTestContainer(t, nil)

	// 1. Empty 0-chunk library must report NeedsReindex=false.
	_, idx0, err := c.ListModels(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if idx0.NeedsReindex || idx0.TotalChunks != 0 {
		t.Fatalf("expected empty library NeedsReindex=false, got %+v", idx0)
	}

	// 2. Seed one trashed paper with a completed/skipped embed job + one 100%-indexed live paper.
	pLive := model.Paper{Status: model.StatusOK, Type: "article", Title: "Live Paper"}
	pTrash := model.Paper{Status: model.StatusOK, Type: "article", Title: "Trash Paper"}
	if err := c.Library.CreatePaper(ctx, &pLive); err != nil {
		t.Fatal(err)
	}
	if err := c.Library.CreatePaper(ctx, &pTrash); err != nil {
		t.Fatal(err)
	}
	_, activeModelID := idx0.ActiveModelID, idx0.ActiveModelID
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash) VALUES(?, 0, 'abstract', 'Abstract', 'live text', 2, 'hlive')`, pLive.ID)
		if err != nil {
			return err
		}
		cid, _ := res.LastInsertId()
		if err := vindex.UpsertEmbedding(ctx, tx, cid, activeModelID, "ih", make([]int8, 256)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = 100 WHERE id = ?`, pTrash.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO river_job(state, kind, args, queue, attempt, max_attempts, priority, scheduled_at, created_at, finalized_at) VALUES('completed', 'embed', '{}', 'default', 1, 3, 1, datetime('now'), datetime('now'), datetime('now'))`); err != nil {
			return err
		}
		var jobID int64
		_ = tx.QueryRowContext(ctx, `SELECT last_insert_rowid()`).Scan(&jobID)
		_, err = tx.ExecContext(ctx, `INSERT INTO sched_jobs(river_job_id, kind, paper_id, error_class, created_at, updated_at) VALUES(?, 'embed', ?, 'skipped', 1, 1)`, jobID, pTrash.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	_, idx1, err := c.ListModels(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if idx1.SkippedEmbedJobs != 0 || idx1.NeedsReindex {
		t.Fatalf("expected trashed historical skipped job ignored & NeedsReindex=false, got %+v", idx1)
	}

	// 2b. A live unindexed paper whose latest embed job was skipped DOES increment SkippedEmbedJobs & NeedsReindex=true,
	//     then clears back to SkippedEmbedJobs=0 once its chunks are indexed.
	pSkip := model.Paper{Status: model.StatusOK, Type: "article", Title: "Skipped Live Paper"}
	if err := c.Library.CreatePaper(ctx, &pSkip); err != nil {
		t.Fatal(err)
	}
	var skipChunkID int64
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash) VALUES(?, 0, 'abstract', 'Abstract', 'skip text', 2, 'hskip')`, pSkip.ID)
		if err != nil {
			return err
		}
		skipChunkID, _ = res.LastInsertId()
		if _, err := tx.ExecContext(ctx, `INSERT INTO river_job(state, kind, args, queue, attempt, max_attempts, priority, scheduled_at, created_at, finalized_at) VALUES('completed', 'embed', '{}', 'default', 1, 3, 1, datetime('now'), datetime('now'), datetime('now'))`); err != nil {
			return err
		}
		var jobID int64
		_ = tx.QueryRowContext(ctx, `SELECT last_insert_rowid()`).Scan(&jobID)
		_, err = tx.ExecContext(ctx, `INSERT INTO sched_jobs(river_job_id, kind, paper_id, error_class, created_at, updated_at) VALUES(?, 'embed', ?, 'skipped', 1, 1)`, jobID, pSkip.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, idx2, err := c.ListModels(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if idx2.SkippedEmbedJobs != 1 || idx2.ConfiguredModelInstalled || idx2.NeedsReindex {
		t.Fatalf("when configured builtin model is uninstalled, expected SkippedEmbedJobs=1, ConfiguredModelInstalled=false, NeedsReindex=false; got %+v", idx2)
	}
	// Configure an available (non-builtin) provider or installed target -> NeedsReindex=true while unindexed chunks exist, then false once indexed.
	applyConfigChanges(t, ctx, cfgMgr, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.preset":   "vllm",
		"services.embedding.url":      "http://127.0.0.1:8000/v1",
		"services.embedding.model":    "nomic-embed",
		"services.embedding.dim":      256,
	})
	_ = c.ReconfigureServices(ctx)
	_, idx2Online, err := c.ListModels(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if idx2Online.PendingEmbedJobs != 2 || !idx2Online.ConfiguredModelInstalled || !idx2Online.NeedsReindex {
		t.Fatalf("expected NeedsReindex=true with installed/available model and unindexed chunks, got %+v", idx2Online)
	}
	// Indexing all live chunks for the active/measured model clears NeedsReindex & SkippedEmbedJobs to false/0.
	applyConfigChanges(t, ctx, cfgMgr, map[string]any{
		"services.embedding.provider": "builtin",
		"services.embedding.preset":   "",
		"services.embedding.url":      "",
		"services.embedding.profile":  "fast",
		"services.embedding.model":    "",
		"services.embedding.dim":      0,
	})
	_ = c.ReconfigureServices(ctx)
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return vindex.UpsertEmbedding(ctx, tx, skipChunkID, activeModelID, "ihskip", make([]int8, 256))
	}); err != nil {
		t.Fatal(err)
	}
	_, idx3, err := c.ListModels(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if idx3.SkippedEmbedJobs != 0 || idx3.NeedsReindex {
		t.Fatalf("expected SkippedEmbedJobs=0 & NeedsReindex=false once chunks indexed, got %+v", idx3)
	}

	// 3. Path sanitization scrubs EvalSymlinks + os.TempDir prefixes when exposePaths=false.
	realTmp, _ := filepath.EvalSymlinks(os.TempDir())
	if realTmp == "" {
		realTmp = os.TempDir()
	}
	sampleErr := "open " + filepath.Join(realTmp, "models", "bad.onnx") + ": no such file"
	scrubbed := sanitizeModelError(sampleErr, filepath.Join(t.TempDir(), "models"), false)
	if strings.Contains(scrubbed, realTmp) {
		t.Fatalf("sanitizeModelError left temp symlink path unredacted: %q", scrubbed)
	}
}

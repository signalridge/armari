package wire_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
)

func TestBuiltinProfilesPriorityCancelRerankerAndProfileSwitch(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newTestContainer(t)

	// 1. Default F-12 fast profile is active immediately.
	if !c.HasEmbedder() {
		t.Fatalf("expected F-12 builtin default embedder active")
	}

	var activeModelID string
	var activeDim int
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT id, dim FROM embedding_models WHERE active = 1 LIMIT 1
	`).Scan(&activeModelID, &activeDim); err != nil {
		t.Fatalf("query active embedding model: %v", err)
	}
	if activeDim != 256 {
		t.Fatalf("default fast activeDim = %d, want 256", activeDim)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	// Seed a paper + chunk + vector under the fast model so switching to quality exercises
	// target_embedding_model migration + low-priority background job creation.
	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Fast Model Seed", CitationKey: "k2026fast"}
	if err := c.Library.CreatePaper(ctx, &p1); err != nil {
		t.Fatalf("CreatePaper p1: %v", err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
			VALUES(?, 0, 'abstract', 'Abstract', 'seed body text', 3, 'h1')
		`, p1.ID)
		if err != nil {
			return err
		}
		cid, err := res.LastInsertId()
		if err != nil {
			return err
		}
		vec := make([]int8, 256)
		vec[0] = 127
		return vindex.UpsertEmbedding(ctx, tx, cid, activeModelID, "ih1", vec)
	}); err != nil {
		t.Fatalf("seed chunk & embedding: %v", err)
	}

	// Offline missing model gracefully skips when fast embed job runs without download consent.
	jFast, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p1.ID, ModelID: activeModelID}, 0, false)
	if err != nil {
		t.Fatalf("EnqueueEmbed fast: %v", err)
	}
	if jFast.Priority != sched.PriorityBackground {
		t.Fatalf("fast default embed priority = %d, want PriorityBackground (%d)", jFast.Priority, sched.PriorityBackground)
	}
	doneFast := waitJobStatus(t, ctx, c, wake, p1.ID, model.JobEmbed, model.JobSkipped, model.JobDone)
	if doneFast.Status != model.JobSkipped {
		t.Fatalf("expected skipped offline missing builtin model, got %+v", doneFast)
	}

	// 2. Switch profile to quality + enable reranker (top_k=15).
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.profile":        "quality",
		"services.embedding.rerank_enabled": true,
		"services.embedding.rerank_top_k":   15,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(quality): %v", err)
	}

	var targetJSON string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, wire.KeyTargetEmbeddingModel).Scan(&targetJSON); err != nil {
		t.Fatalf("read target_embedding_model: %v", err)
	}
	var targetID string
	_ = json.Unmarshal([]byte(targetJSON), &targetID)
	if targetID == "" || targetID == activeModelID {
		t.Fatalf("expected new target_embedding_model for quality profile, got %q (fast=%q)", targetID, activeModelID)
	}

	// Enqueue a new quality paper -> must be PriorityLow and cleanly cancellable.
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Cancellable Quality Job", CitationKey: "k2026qual"}
	if err := c.Library.CreatePaper(ctx, &p2); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
			VALUES(?, 0, 'abstract', 'Abstract', 'quality body text', 3, 'h2')
		`, p2.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	jQual, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p2.ID}, 0, false)
	if err != nil {
		t.Fatalf("EnqueueEmbed quality: %v", err)
	}
	if jQual.Priority != sched.PriorityLow {
		t.Fatalf("enqueued quality job Priority = %d, want PriorityLow (%d)", jQual.Priority, sched.PriorityLow)
	}
	if _, err := c.Sched.CancelByPaper(ctx, p2.ID); err != nil {
		t.Fatalf("CancelByPaper: %v", err)
	}

	// 3. Switch profile to max -> also runs at PriorityLow.
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.profile":        "max",
		"services.embedding.rerank_enabled": false,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(max): %v", err)
	}

	p3 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Max Low Priority", CitationKey: "k2026max"}
	if err := c.Library.CreatePaper(ctx, &p3); err != nil {
		t.Fatal(err)
	}
	jMax, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p3.ID}, 0, false)
	if err != nil {
		t.Fatalf("EnqueueEmbed max: %v", err)
	}
	if jMax.Priority != sched.PriorityLow {
		t.Fatalf("enqueued max job Priority = %d, want PriorityLow (%d)", jMax.Priority, sched.PriorityLow)
	}
}

func TestBuildModelDownloadClientFailClosedOnCorruptDeviceDBOrUnknownLibrary(t *testing.T) {
	ctx := testContext(t)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "config.toml")
	cfgBody := "config_version = 1\n[privacy]\ndefault_network_mode = \"identifiers_only\"\nembedding = true\n"
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Case A: corrupt device.db on disk MUST fail closed, never fall back to config.toml identifiers_only.
	if err := os.WriteFile(filepath.Join(dataDir, "device.db"), []byte("not-a-valid-sqlite-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if dlCtx, httpClient, err := wire.BuildModelDownloadClient(ctx, cfgPath, dataDir, "secret-offline-lib", "0.1.0"); err == nil && httpClient != nil {
		var leaks atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			leaks.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		req, _ := http.NewRequestWithContext(dlCtx, http.MethodGet, srv.URL+"/model.safetensors", nil)
		resp, reqErr := httpClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if reqErr == nil || leaks.Load() > 0 {
			t.Fatalf("fail-open on corrupt device.db leaked %d request(s)", leaks.Load())
		}
	}

	// Case B: valid device.db + unknown -L library MUST fail closed instead of falling back to online.
	dataDir2 := filepath.Join(tmp, "data2")
	libDataDir := filepath.Join(tmp, "libdata")
	libDir := filepath.Join(tmp, "library")
	for _, d := range []string{dataDir2, libDataDir, libDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	ds, err := device.Open(ctx, dataDir2, device.Options{AppVersion: "0.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "offline-lib",
		DBPath:        filepath.Join(libDataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = ds.Close()

	if _, _, err := wire.BuildModelDownloadClient(ctx, cfgPath, dataDir2, "typo-offline-lib", "0.1.0"); err == nil {
		t.Fatalf("expected error for unknown -L typo-offline-lib")
	}

	// Case C: valid device.db where offlineClient wraps modelstore -> EnsurePrepared returns ErrDownloadUnavailable (privacy.ErrDenied).
	offlineMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	offlineClient := privacy.WrapClient(&http.Client{}, offlineMgr)
	dlCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{Kind: privacy.KindModelDownload, Source: "huggingface"})
	if _, eErr := modelstore.EnsurePrepared(dlCtx, filepath.Join(tmp, "vault"), "fast", modelstore.EnsureOptions{HTTPClient: offlineClient}); !errors.Is(eErr, modelstore.ErrDownloadUnavailable) || !errors.Is(eErr, privacy.ErrDenied) {
		t.Fatalf("expected ErrDownloadUnavailable wrapping privacy.ErrDenied, got %v", eErr)
	}
}

func TestProfileSwitchToFastPrioritySupersedeAndOfflineRequeueAndInteractiveNoDownload(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newTestContainer(t)

	// Configure quality BEFORE starting scheduler and seed a 384d vector.
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.profile": "quality",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	var qualModelID string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1 LIMIT 1`).Scan(&qualModelID); err != nil {
		t.Fatal(err)
	}

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Switch Back To Fast", CitationKey: "k2026sw"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
			VALUES(?, 0, 'abstract', 'Abstract', 'body text', 2, 'hq')
		`, p.ID)
		if err != nil {
			return err
		}
		cid, _ := res.LastInsertId()
		vec := make([]int8, 384)
		vec[0] = 127
		return vindex.UpsertEmbedding(ctx, tx, cid, qualModelID, "ihq", vec)
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	// Switch profile quality -> fast while scheduler is running:
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.profile": "fast",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	jobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p.ID, Limit: 10})
	if err != nil || len(jobs) == 0 {
		t.Fatalf("expected migration embed job for %s, got jobs=%+v err=%v", p.ID, jobs, err)
	}
	for _, j := range jobs {
		if j.Priority != sched.PriorityLow {
			t.Fatalf("migration job %d priority = %d, want PriorityLow (%d)", j.ID, j.Priority, sched.PriorityLow)
		}
		if j.State == "completed" && j.ErrorClass == "" {
			t.Fatalf("migration job %d falsely completed as superseded (0 vectors) instead of keeping target active until run", j.ID)
		}
	}

	// Enqueue an embed job in offline mode -> skipped; ReconfigureNetwork in offline mode must NOT requeue it!
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Offline Skip Requeue", CitationKey: "k2026off"}
	if err := c.Library.CreatePaper(ctx, &p2); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
			VALUES(?, 0, 'abstract', 'Abstract', 'offline chunk', 2, 'ho')
		`, p2.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p2.ID}, 0, false); err != nil {
		t.Fatal(err)
	}
	done := waitJobStatus(t, ctx, c, wake, p2.ID, model.JobEmbed, model.JobSkipped, model.JobDone)
	if done.Status != model.JobSkipped {
		t.Fatalf("expected skipped in offline mode, got %+v", done)
	}

	_ = c.Sched.PauseAllQueues(ctx)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	afterReconf, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p2.ID, Limit: 10})
	if err != nil || len(afterReconf) == 0 {
		t.Fatal(err)
	}
	if uiState := sched.StateToUI(afterReconf[0].State, afterReconf[0].ErrorClass); uiState != model.JobSkipped {
		t.Fatalf("ReconfigureNetwork in offline mode falsely requeued skipped JobEmbed to state=%s (ui=%s)", afterReconf[0].State, uiState)
	}

	// Interactive search with missing local builtin model (even if online mode enabled) MUST degrade immediately without downloading!
	startSearch := time.Now()
	sRes, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{Query: "Offline Skip Requeue", Limit: 5})
	if err != nil {
		t.Fatalf("interactive SearchPapers failed on uninstalled model: %v", err)
	}
	if time.Since(startSearch) > 2*time.Second {
		t.Fatalf("interactive search took %v (expected instant keyword fallback)", time.Since(startSearch))
	}
	if sRes.SemanticAvailable {
		t.Fatalf("expected SemanticAvailable=false when model not installed locally")
	}
}

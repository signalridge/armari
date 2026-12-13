package shell

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

func copySamplePDFForApp(t *testing.T, dir, name string) string {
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

// I5: Periodic idle PDFium cleanup via default scheduler must NOT permanently close IdlePDFium.
func TestFixPipeline_I5_IdlePDFiumReacquirableAfterDefaultScheduler(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(config.EnvDataDir, dataDir)
	t.Setenv(config.EnvLibraryDir, libDir)

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	pdfPath := copySamplePDFForApp(t, t.TempDir(), "i5.pdf")

	// First use: warms IdlePDFium.
	pages1, err := c.IdlePDFium.PageCount(ctx, pdfPath)
	if err != nil || pages1 != 2 {
		t.Fatalf("first PageCount = (%d, %v), want (2, nil)", pages1, err)
	}
	if !c.IdlePDFium.Active() {
		t.Fatalf("expected IdlePDFium to be active immediately after use")
	}

	// Register default tasks on scheduler and execute one scheduler pass while pool is active and idle.
	s, err := resident.NewScheduler(c.DB, c.Sched)
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	if err := resident.RegisterDefaultTasks(s, c); err != nil {
		t.Fatalf("RegisterDefaultTasks: %v", err)
	}
	if err := s.RunOnce(ctx); err != nil {
		t.Fatalf("sched.RunOnce: %v", err)
	}

	// Second use after scheduler ran: must STILL succeed (never permanently closed!).
	res2, err := scrape.Identify(ctx, c.IdlePDFium, pdfPath, scrape.IdentifyOptions{})
	if err != nil {
		t.Fatalf("I5 bug: Identify failed after default scheduler pass: %v", err)
	}
	if res2.PageCount != 2 {
		t.Fatalf("second PageCount = %d, want 2", res2.PageCount)
	}

	// Also verify automatic idle release via release/closeIfIdle allows subsequent re-acquisition.
	shortPool := scrape.NewIdlePDFium(40 * time.Millisecond)
	defer func() { _ = shortPool.Close() }()
	if _, err := shortPool.PageCount(ctx, pdfPath); err != nil {
		t.Fatalf("shortPool initial PageCount: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for shortPool.Active() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if shortPool.Active() {
		t.Fatalf("expected shortPool to release idle PDFium automatically")
	}
	res3, err := scrape.Identify(ctx, shortPool, pdfPath, scrape.IdentifyOptions{})
	if err != nil || res3.PageCount != 2 {
		t.Fatalf("expected re-acquisition after idle release to succeed, got res=%+v err=%v", res3, err)
	}
}

// I6 (Desktop API): desktop.Search.SearchPapers must perform hybrid semantic search when local embedding is configured.
func TestFixPipeline_I6_DesktopAPISearchUsesHybridSemantic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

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
		var data []item
		for i, txt := range req.Input {
			vec := make([]float32, 256)
			if strings.Contains(strings.ToLower(txt), "semantic") || strings.Contains(strings.ToLower(txt), "neural") {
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

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	}, c.Config.Snapshot().Revision); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Neural Retrieval", CitationKey: "n2026api"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
			VALUES (5001, ?, 'text', '1 Intro', 1, 'neural architecture discussion', 4)
		`, p.ID); err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, 5001, "neural architecture discussion")
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		views, _ := c.Sched.ListJobs(ctx, sched.ListFilter{Kinds: []string{model.JobEmbed}, PaperID: p.ID, Limit: 50})
		if len(views) > 0 && wire.SchedViewToModel(views[0]).Status == model.JobDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for embed job; jobs=%+v", views)
		}
		time.Sleep(25 * time.Millisecond)
	}

	resp, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{
		Query: "semantic",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("Searcher.SearchPapers: %v", err)
	}
	if !resp.SemanticAvailable {
		t.Fatalf("I6 bug: SearchPapers SemanticAvailable=false reason=%q", resp.DegradedReason)
	}
	if len(resp.Hits) == 0 || resp.Hits[0].PaperID != p.ID {
		t.Fatalf("expected semantic hit %s, got %+v", p.ID, resp.Hits)
	}
}

// I26: Shutdown must wait for in-flight launch path imports (with timeout), and must not write to DB after DB closes.
func TestFixPipeline_I26_ShutdownWaitsForLaunchImportNoWriteAfterDBClose(t *testing.T) {
	newBlockingImportRegistry := func(
		t *testing.T,
		c *wire.Container,
		inCopy chan struct{},
		ctxCanceled chan struct{},
		unblock chan struct{},
		dbClosed *atomic.Bool,
		writeAfter *atomic.Bool,
		onDone func(error),
	) *op.Registry {
		t.Helper()
		realReg := op.NewRegistry()
		deps, err := c.BuildOpsDeps(context.Background(), wire.OpsDepsOptions{})
		if err != nil {
			t.Fatalf("BuildOpsDeps: %v", err)
		}
		if err := ops.RegisterAll(realReg, deps); err != nil {
			t.Fatalf("RegisterAll: %v", err)
		}
		reg := op.NewRegistry()
		if err := op.Register(reg, op.Spec{
			Name:        "import.file",
			Description: "test wrapper for import.file",
			Surfaces: op.Surfaces{
				CLI:     op.On(),
				MCP:     op.LocalOnly(),
				Desktop: op.On(),
				HTTP:    op.LocalOnly(),
			},
			MCPTool:        "import_file",
			Effect:         op.EffectWrite,
			RequiredScopes: []op.AuthScope{op.ScopeWrite},
		}, func(ctx context.Context, caller op.Caller, in ops.ImportFileIn) (ops.ImportResultOut, error) {
			select {
			case inCopy <- struct{}{}:
			default:
			}
			if ctxCanceled != nil {
				select {
				case <-ctx.Done():
					close(ctxCanceled)
					<-unblock
				case <-unblock:
				}
			} else {
				<-unblock
			}
			if dbClosed != nil && dbClosed.Load() && writeAfter != nil {
				writeAfter.Store(true)
			}
			raw, err := json.Marshal(in)
			if err != nil {
				return ops.ImportResultOut{}, err
			}
			outRaw, err := realReg.Invoke(ctx, caller, "import.file", raw)
			if onDone != nil {
				onDone(err)
			}
			if err != nil {
				return ops.ImportResultOut{}, err
			}
			var out ops.ImportResultOut
			if err := json.Unmarshal(outRaw.JSON, &out); err != nil {
				return ops.ImportResultOut{}, err
			}
			return out, nil
		}); err != nil {
			t.Fatalf("Register import.file wrapper: %v", err)
		}
		return reg
	}

	// Case A: Copy unblocks within shutdown timeout -> Stop waits for import + cleanup before closing DB.
	{
		dataDir := t.TempDir()
		libDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv(config.EnvDataDir, dataDir)
		t.Setenv(config.EnvLibraryDir, libDir)
		t.Setenv("ARMARI_SECRET_STORE", "memory")

		rt := NewDesktopRuntime()
		startCtx, cancelStart := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelStart()
		if err := rt.Start(startCtx, "1.0.0", false); err != nil {
			t.Fatalf("rt.Start: %v", err)
		}
		completeSetupForTest(t, rt)
		defer func() {
			_ = rt.Stop(context.Background())
		}()

		c := rt.Container()
		if c == nil {
			t.Fatal("nil container")
		}

		var dbClosed atomic.Bool
		var writeAfter atomic.Bool
		inCopy := make(chan struct{}, 1)
		ctxCanceled := make(chan struct{})
		unblock := make(chan struct{})
		regA := newBlockingImportRegistry(t, c, inCopy, ctxCanceled, unblock, &dbClosed, &writeAfter, nil)
		rt.mu.Lock()
		lib := *rt.active
		lib.Reg = regA
		rt.active = &lib
		rt.mu.Unlock()

		pdfPath := copySamplePDFForApp(t, t.TempDir(), "i26_a.pdf")
		if !rt.SubmitLaunchImport([]string{pdfPath}) {
			t.Fatal("SubmitLaunchImport returned false")
		}

		select {
		case <-inCopy:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for import to enter copy phase")
		}

		stopCtx, cancelStop := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelStop()
		stopErrCh := make(chan error, 1)
		go func() {
			stopErrCh <- rt.Stop(stopCtx)
		}()

		// Wait deterministically until rt.Stop has entered shutdown and canceled
		// launchCtx while still blocked waiting on the in-flight copy.
		select {
		case <-ctxCanceled:
		case err := <-stopErrCh:
			t.Fatalf("rt.Stop returned early (%v) before in-flight launch import finished", err)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for rt.Stop to cancel launch import context")
		}

		select {
		case err := <-stopErrCh:
			t.Fatalf("rt.Stop returned (%v) while copy was still blocked", err)
		default:
		}

		close(unblock)
		select {
		case err := <-stopErrCh:
			if err != nil {
				t.Fatalf("rt.Stop: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for rt.Stop after unblocking copy")
		}
		dbClosed.Store(true)

		if rt.SubmitLaunchImport([]string{pdfPath}) {
			t.Fatalf("SubmitLaunchImport accepted new import after shutdown")
		}
		if writeAfter.Load() {
			t.Fatalf("import op attempted write after DB closed")
		}
	}

	// Case B: Copy remains blocked past Stop timeout -> Stop returns timeout, closes DB,
	// and when copy unblocks later, canceled context prevents any DB commit.
	{
		dataDir := t.TempDir()
		libDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv(config.EnvDataDir, dataDir)
		t.Setenv(config.EnvLibraryDir, libDir)
		t.Setenv("ARMARI_SECRET_STORE", "memory")

		rt := NewDesktopRuntime()
		startCtx, cancelStart := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelStart()
		if err := rt.Start(startCtx, "1.0.0", false); err != nil {
			t.Fatalf("rt.Start: %v", err)
		}
		completeSetupForTest(t, rt)

		c := rt.Container()
		inCopy := make(chan struct{}, 1)
		unblock := make(chan struct{})
		var lateErrMu sync.Mutex
		var lateErr error
		lateDone := make(chan struct{}, 1)
		regB := newBlockingImportRegistry(t, c, inCopy, nil, unblock, nil, nil, func(err error) {
			lateErrMu.Lock()
			lateErr = err
			lateErrMu.Unlock()
			select {
			case lateDone <- struct{}{}:
			default:
			}
		})
		rt.mu.Lock()
		lib := *rt.active
		lib.Reg = regB
		rt.active = &lib
		rt.mu.Unlock()

		pdfPath := copySamplePDFForApp(t, t.TempDir(), "i26_b.pdf")
		if !rt.SubmitLaunchImport([]string{pdfPath}) {
			t.Fatal("SubmitLaunchImport returned false")
		}
		select {
		case <-inCopy:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for import to enter copy phase")
		}

		stopCtx, cancelStop := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancelStop()
		stopErr := rt.Stop(stopCtx)
		if stopErr == nil {
			t.Fatalf("expected Stop timeout error while copy blocked")
		}

		// Now unblock copy after Stop timed out -> canceled launchCtx must fail the op
		// cleanly instead of mutating a closed DB.
		close(unblock)
		select {
		case <-lateDone:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for late import.file completion")
		}

		lateErrMu.Lock()
		gotErr := lateErr
		lateErrMu.Unlock()
		if gotErr == nil {
			t.Fatalf("expected late import.file after shutdown to fail, got nil")
		}
	}
}

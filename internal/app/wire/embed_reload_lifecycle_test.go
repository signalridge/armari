package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

type hungEmbedRoundTripper struct {
	enteredCh chan struct{}
	unblockCh chan struct{}
	once      sync.Once
}

func (h *hungEmbedRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	h.once.Do(func() { close(h.enteredCh) })
	<-h.unblockCh
	return nil, errors.New("unblocked hung transport")
}

func TestContainerClose_BoundedDrainOnHungBatch(t *testing.T) {
	t.Run("hung_query_with_background_close", func(t *testing.T) {
		c, err := Open(context.Background(), nil, ContainerOptions{
			DataDir:       t.TempDir(),
			LibraryDir:    t.TempDir(),
			Secrets:       secret.NewStore(secret.NewMemoryBackend()),
			HTTPTransport: noopHTTPTransport{},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		hung := &blockingReloadEmbedder{
			spec:      embed.ModelSpec{ID: "hung-model", Dim: 4},
			enteredCh: make(chan struct{}),
			unblockCh: make(chan struct{}),
			ignoreCtx: true,
		}
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(hung.unblockCh) }) }

		managed := c.wrapManagedEmbedder(hung)
		c.mu.Lock()
		c.embedder = managed
		c.servingEmbedder = managed
		c.mu.Unlock()

		queryDone := make(chan struct{})
		go func() {
			defer close(queryDone)
			_, _ = c.EmbedQuery(context.Background(), "stuck query")
		}()
		<-hung.enteredCh

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- c.Close(context.Background())
		}()

		select {
		case err := <-closeDone:
			if !errors.Is(err, ErrEmbedderDrainTimeout) {
				unblock()
				<-queryDone
				t.Fatalf("Container.Close err = %v, want ErrEmbedderDrainTimeout", err)
			}
			hung.mu.Lock()
			closedWhileHung := hung.closed
			violated := hung.closedWhileInFlight
			hung.mu.Unlock()
			if violated || closedWhileHung {
				unblock()
				<-queryDone
				t.Fatalf("Close() must not run while refs > 0 (closed=%v, closedWhileInFlight=%v)", closedWhileHung, violated)
			}

			unblock()
			<-queryDone

			hung.mu.Lock()
			closedAfter := hung.closed
			violatedAfter := hung.closedWhileInFlight
			hung.mu.Unlock()
			if !closedAfter || violatedAfter {
				t.Fatalf("expected hung embedder closed by last release() without violation (closed=%v, closedWhileInFlight=%v)", closedAfter, violatedAfter)
			}
		case <-time.After(6500 * time.Millisecond):
			t.Errorf("Container.Close(context.Background()) deadlocked > 6.5s waiting on a hung embedder call")
			unblock()
			<-closeDone
			<-queryDone
		}
	})

	t.Run("hung_river_batch_with_background_close", func(t *testing.T) {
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

		spec := embed.ModelSpec{ID: "hung-river-model", Provider: "openai-compatible", Name: "m", Dim: 4}
		hung := &blockingReloadEmbedder{
			spec:      spec,
			enteredCh: make(chan struct{}),
			unblockCh: make(chan struct{}),
			ignoreCtx: true,
		}
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(hung.unblockCh) }) }

		managed := c.wrapManagedEmbedder(hung)
		c.mu.Lock()
		c.embedder = managed
		c.servingEmbedder = managed
		c.embedSpec = &spec
		c.embedURL = "http://127.0.0.1:11434"
		c.mu.Unlock()

		p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Hung Batch Paper", CitationKey: "hung2026"}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatalf("CreatePaper: %v", err)
		}
		_ = c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count) VALUES (?, 'text', '1', 0, 'hung chunk', 2)`, p.ID)
			return err
		})

		if err := c.StartSched(ctx); err != nil {
			t.Fatalf("StartSched: %v", err)
		}
		if _, err := c.EnqueueEmbed(ctx, EmbedJobArgs{PaperID: p.ID, ModelID: spec.ID}, sched.PriorityInteractive, false); err != nil {
			t.Fatalf("EnqueueEmbed: %v", err)
		}
		<-hung.enteredCh

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- c.Close(context.Background())
		}()

		select {
		case err := <-closeDone:
			if !errors.Is(err, ErrEmbedderDrainTimeout) {
				unblock()
				t.Fatalf("Container.Close err = %v, want ErrEmbedderDrainTimeout", err)
			}
			hung.mu.Lock()
			closedWhileHung := hung.closed
			violated := hung.closedWhileInFlight
			hung.mu.Unlock()
			if violated || closedWhileHung {
				unblock()
				t.Fatalf("Close() must not run while batch refs > 0 (closed=%v, closedWhileInFlight=%v)", closedWhileHung, violated)
			}

			unblock()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				hung.mu.Lock()
				closedAfter := hung.closed
				violatedAfter := hung.closedWhileInFlight
				hung.mu.Unlock()
				if violatedAfter {
					t.Fatalf("Close() ran while inFlight > 0")
				}
				if closedAfter {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("expected hung batch embedder to close via last release() after unblock")
		case <-time.After(12 * time.Second):
			t.Errorf("Container.Close(context.Background()) deadlocked > 12s after Sched.Stop")
			unblock()
			<-closeDone
		}
	})

	t.Run("real_builtin_embedder_hung_call", func(t *testing.T) {
		c, err := Open(context.Background(), nil, ContainerOptions{
			DataDir:       t.TempDir(),
			LibraryDir:    t.TempDir(),
			Secrets:       secret.NewStore(secret.NewMemoryBackend()),
			HTTPTransport: noopHTTPTransport{},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		hrt := &hungEmbedRoundTripper{
			enteredCh: make(chan struct{}),
			unblockCh: make(chan struct{}),
		}
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(hrt.unblockCh) }) }
		defer unblock()

		realBuiltin, err := embed.NewBuiltinEmbedder(embed.BuiltinConfig{
			DataDir:            t.TempDir(),
			Profile:            "fast",
			AllowLocalhost:     true,
			DownloadBaseURL:    "http://127.0.0.1:19999",
			DownloadHTTPClient: &http.Client{Transport: hrt},
		})
		if err != nil {
			t.Fatalf("NewBuiltinEmbedder: %v", err)
		}

		managed := c.wrapManagedEmbedder(realBuiltin)
		c.mu.Lock()
		c.embedder = managed
		c.servingEmbedder = managed
		c.mu.Unlock()

		qDone := make(chan struct{})
		go func() {
			defer close(qDone)
			_, _ = c.EmbedQuery(context.Background(), "stuck query on real BuiltinEmbedder")
		}()
		<-hrt.enteredCh

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- c.Close(context.Background())
		}()

		select {
		case closeErr := <-closeDone:
			if !errors.Is(closeErr, ErrEmbedderDrainTimeout) {
				unblock()
				<-qDone
				t.Fatalf("Container.Close err = %v, want ErrEmbedderDrainTimeout", closeErr)
			}
			unblock()
			<-qDone
			if err := realBuiltin.Warmup(context.Background()); !errors.Is(err, embed.ErrEmbedderClosed) {
				t.Fatalf("expected real BuiltinEmbedder to be closed after last release(), got %v", err)
			}
		case <-time.After(4500 * time.Millisecond):
			t.Errorf("Container.Close(context.Background()) deadlocked > 4.5s on real *embed.BuiltinEmbedder")
			unblock()
			<-closeDone
			<-qDone
		}
	})

	t.Run("real_hugot_reranker_hung_call", func(t *testing.T) {
		c, err := Open(context.Background(), nil, ContainerOptions{
			DataDir:       t.TempDir(),
			LibraryDir:    t.TempDir(),
			Secrets:       secret.NewStore(secret.NewMemoryBackend()),
			HTTPTransport: noopHTTPTransport{},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		hrt := &hungEmbedRoundTripper{
			enteredCh: make(chan struct{}),
			unblockCh: make(chan struct{}),
		}
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(hrt.unblockCh) }) }
		defer unblock()

		realRR, err := embed.NewHugotReranker(embed.RerankerConfig{
			DataDir:            t.TempDir(),
			AllowLocalhost:     true,
			DownloadBaseURL:    "http://127.0.0.1:19999",
			DownloadHTTPClient: &http.Client{Transport: hrt},
		})
		if err != nil {
			t.Fatalf("NewHugotReranker: %v", err)
		}

		managedRR := c.wrapManagedReranker(realRR)
		c.mu.Lock()
		c.reranker = managedRR
		c.mu.Unlock()

		rDone := make(chan struct{})
		go func() {
			defer close(rDone)
			_, _ = managedRR.Rerank(context.Background(), "q", []string{"doc1"})
		}()
		<-hrt.enteredCh

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- c.Close(context.Background())
		}()

		select {
		case closeErr := <-closeDone:
			if !errors.Is(closeErr, ErrEmbedderDrainTimeout) {
				unblock()
				<-rDone
				t.Fatalf("Container.Close err = %v, want ErrEmbedderDrainTimeout", closeErr)
			}
			unblock()
			<-rDone
			if err := realRR.Warmup(context.Background()); !errors.Is(err, embed.ErrEmbedderClosed) {
				t.Fatalf("expected real HugotReranker to be closed after last release(), got %v", err)
			}
		case <-time.After(4500 * time.Millisecond):
			t.Errorf("Container.Close(context.Background()) deadlocked > 4.5s on real *embed.HugotReranker")
			unblock()
			<-closeDone
			<-rDone
		}
	})
}

func TestSearcher_RetriesOnRetiredEmbedderAndRerankerDuringReload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	srv := newReloadMockOpenAIServer(t, 256, nil)
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	snap := c.Config.Snapshot()
	_, _ = c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	}, snap.Revision)
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices: %v", err)
	}

	c.mu.RLock()
	specID := c.embedSpec.ID
	c.mu.RUnlock()

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Semantic Search Target", CitationKey: "sem2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, content_hash, token_count) VALUES (?, 'text', '1', 0, 'neural theorem proving', 'h1', 3)`, p.ID)
		if err != nil {
			return err
		}
		cid, _ := res.LastInsertId()
		if err := ftsindex.InsertChunk(ctx, tx, cid, "neural theorem proving"); err != nil {
			return err
		}
		vec := make([]int8, 256)
		vec[0] = 127
		return vindex.UpsertEmbedding(ctx, tx, cid, specID, "ih1", vec)
	}); err != nil {
		t.Fatalf("seed chunk+embedding: %v", err)
	}

	reg, caller := newTestOpRegistryInternal(t, ctx, c)

	baseOut := invokeTestOpInternal[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
		Query: "unmatched_keyword_semantic_probe",
	})
	if semanticDegraded(baseOut.Warnings) || len(baseOut.Data) != 1 {
		t.Fatalf("baseline paper.search unexpected: warnings=%v items=%d", baseOut.Warnings, len(baseOut.Data))
	}

	// 1. In-flight Searcher instance captured before privacy.set reload swaps c.searcher.
	inFlightSearcher := c.SearcherInstance()
	_ = invokeTestOpInternal[ops.PrivacySetIn, ops.PrivacySetOut](t, ctx, reg, caller, "privacy.set", ops.PrivacySetIn{
		LibraryID:          c.LibraryID,
		LibraryNetworkMode: op.PatchValue(string(device.NetworkIdentifiersOnly)),
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("reload ReconfigureServices: %v", err)
	}
	res, err := inFlightSearcher.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "unmatched_keyword_semantic_probe",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("inFlightSearcher.SearchPapers error: %v", err)
	}
	if !res.SemanticAvailable || strings.Contains(res.DegradedReason, "embedder retired") || len(res.Hits) != 1 {
		t.Errorf("in-flight SearchPapers degraded on same-model reload: SemanticAvailable=%v DegradedReason=%q Hits=%d",
			res.SemanticAvailable, res.DegradedReason, len(res.Hits))
	}

	// 2. Live paper.search op invoked between configureEmbedder and rebuildSearcher.
	if err := c.configureEmbedder(ctx); err != nil {
		t.Fatalf("configureEmbedder: %v", err)
	}
	midReloadOut := invokeTestOpInternal[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
		Query: "unmatched_keyword_semantic_probe",
	})
	_ = c.rebuildSearcher(ctx)
	if semanticDegraded(midReloadOut.Warnings) || strings.Contains(fmt.Sprint(midReloadOut.Warnings), "embedder retired") || len(midReloadOut.Data) != 1 {
		t.Errorf("mid-reload paper.search op degraded before rebuildSearcher completed: Warnings=%v Items=%d",
			midReloadOut.Warnings, len(midReloadOut.Data))
	}

	// 3. Built-in managedReranker retries on replacement reranker across reload.
	snap = c.Config.Snapshot()
	_, _ = c.Config.Apply(ctx, map[string]any{
		"services.rerank.provider": "builtin",
	}, snap.Revision)
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices(builtin rerank): %v", err)
	}
	c.mu.RLock()
	capturedRR := c.reranker
	c.mu.RUnlock()
	if err := c.configureReranker(ctx); err != nil {
		t.Fatalf("reload configureReranker: %v", err)
	}
	if _, rrErr := capturedRR.Rerank(ctx, "query", []string{"doc a", "doc b"}); rrErr != nil && strings.Contains(rrErr.Error(), "embedder retired") {
		t.Errorf("in-flight Searcher reranker failed with retired error on same-model reload: %v", rrErr)
	}
}

func TestSearcher_NotPoisonedWhenSyncFailsAfterRetire(t *testing.T) {
	ctx := context.Background()
	srv := newReloadMockOpenAIServer(t, 256, nil)

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	snap := c.Config.Snapshot()
	_, _ = c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "model-a",
		"services.embedding.dim":      256,
	}, snap.Revision)
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices: %v", err)
	}
	c.mu.RLock()
	specA := *c.embedSpec
	c.mu.RUnlock()

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Poison Paper", CitationKey: "psn2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	var chunk1, chunk2 int64
	_ = c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		r1, _ := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, content_hash, token_count) VALUES (?, 'text', '1', 0, 'alpha beta', 'h1', 2)`, p.ID)
		chunk1, _ = r1.LastInsertId()
		_ = ftsindex.InsertChunk(ctx, tx, chunk1, "alpha beta")
		r2, _ := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, content_hash, token_count) VALUES (?, 'text', '1', 1, 'gamma delta', 'h2', 2)`, p.ID)
		chunk2, _ = r2.LastInsertId()
		_ = ftsindex.InsertChunk(ctx, tx, chunk2, "gamma delta")
		vec := make([]int8, 256)
		vec[0] = 127
		return vindex.UpsertEmbedding(ctx, tx, chunk1, specA.ID, "ih1", vec)
	})

	oldServ := c.wrapManagedEmbedder(&gatedClosableEmbedder{spec: specA})
	c.mu.Lock()
	prevServ := c.servingEmbedder
	c.servingEmbedder = oldServ
	c.mu.Unlock()
	embedlife.CloseRetired(c.embedder, oldServ, prevServ)
	if err := c.rebuildSearcher(ctx); err != nil {
		t.Fatalf("rebuildSearcher: %v", err)
	}

	nextEmb := c.wrapManagedEmbedder(&gatedClosableEmbedder{spec: specA})
	c.mu.Lock()
	prevEmb := c.embedder
	c.embedder = nextEmb
	c.mu.Unlock()
	embedlife.CloseRetired(nextEmb, oldServ, prevEmb)

	// Mixed-dim row causes vindex.EnsureLoaded to return an error during syncEmbedStateFromDB.
	_ = c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO embeddings(chunk_id, model_id, input_hash, content_hash, vec) VALUES (?, ?, 'ih2', 'h2', ?)`, chunk2, specA.ID, []byte{1, 2, 3})
		return err
	})
	if err := c.syncEmbedStateFromDB(ctx, specA, srv.URL); err == nil {
		t.Fatalf("expected syncEmbedStateFromDB to fail on mixed-dim vector row")
	}
	_ = c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM embeddings WHERE chunk_id = ?`, chunk2)
		return err
	})

	reg, caller := newTestOpRegistryInternal(t, ctx, c)
	afterSyncErr := invokeTestOpInternal[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
		Query: "unmatched_keyword_semantic_probe",
	})
	if semanticDegraded(afterSyncErr.Warnings) || strings.Contains(fmt.Sprint(afterSyncErr.Warnings), "embedder retired") {
		t.Errorf("Searcher permanently poisoned after syncEmbedStateFromDB error: Warnings=%v",
			afterSyncErr.Warnings)
	}
}

func TestContainerClose_PreventsLateRerankerAndEmbedderInstall(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: noopHTTPTransport{},
		ReadOnlyOnly:  true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	snap := c.Config.Snapshot()
	_, _ = c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "builtin",
		"services.embedding.profile":  "fast",
		"services.rerank.provider":    "builtin",
	}, snap.Revision)

	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_ = c.configureReranker(ctx)
	_ = c.configureEmbedder(ctx)
	_ = c.ReconfigureServices(ctx)

	c.mu.RLock()
	leakedRR := c.reranker
	leakedEmb := c.embedder
	leakedServ := c.servingEmbedder
	c.mu.RUnlock()
	if leakedRR != nil || leakedEmb != nil || leakedServ != nil {
		embedlife.CloseUnique(leakedRR, leakedEmb, leakedServ)
		t.Fatalf("late reconfigure installed live resources onto closed Container (rr=%v emb=%v serv=%v)",
			leakedRR != nil, leakedEmb != nil, leakedServ != nil)
	}
}

func TestContainerClose_ConcurrentReconfigureNoLeak(t *testing.T) {
	for iter := 0; iter < 8; iter++ {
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
		snap := c.Config.Snapshot()
		_, _ = c.Config.Apply(ctx, map[string]any{
			"services.embedding.provider": "builtin",
			"services.embedding.profile":  "fast",
			"services.rerank.provider":    "builtin",
		}, snap.Revision)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for j := 0; j < 4; j++ {
					if id%2 == 0 {
						_ = c.ReconfigureServices(ctx)
					} else {
						_ = c.RefreshLibraryRuntime(ctx)
					}
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(iter) * time.Millisecond)
			_ = c.Close(ctx)
		}()
		close(start)
		wg.Wait()

		c.mu.RLock()
		leakedEmb := c.embedder
		leakedServ := c.servingEmbedder
		leakedRR := c.reranker
		leakedSearcher := c.searcher
		c.mu.RUnlock()

		leakedPending := c.retired.Pending()

		if leakedEmb != nil || leakedServ != nil || leakedRR != nil || leakedSearcher != nil || leakedPending != 0 {
			t.Fatalf("iter %d: leaked resources after concurrent ReconfigureServices + Close: emb=%v serv=%v rr=%v searcher=%v retiredPending=%d",
				iter, leakedEmb != nil, leakedServ != nil, leakedRR != nil, leakedSearcher != nil, leakedPending)
		}
	}
}

// semanticDegraded reports whether search warnings say semantic retrieval fell back to keyword-only.
func semanticDegraded(ws []errs.Warning) bool {
	for _, w := range ws {
		if w.Code == errs.CodeSemanticUnavailable || w.Code == errs.CodeIndexBuilding {
			return true
		}
	}
	return false
}

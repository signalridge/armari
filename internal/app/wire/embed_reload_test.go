package wire

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

type gatedClosableEmbedder struct {
	spec embed.ModelSpec

	mu                  sync.Mutex
	closed              bool
	inFlight            int
	closedWhileInFlight bool
	closeCount          int

	batchCalls    atomic.Int32
	batch1Started chan struct{}
	releaseBatch1 chan struct{}
	onceStarted   sync.Once
}

func (e *gatedClosableEmbedder) ModelID() string { return e.spec.ID }
func (e *gatedClosableEmbedder) Dim() int        { return e.spec.Dim }
func (e *gatedClosableEmbedder) Spec() embed.ModelSpec {
	return e.spec
}

func (e *gatedClosableEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, embed.ErrEmbedderClosed
	}
	e.inFlight++
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.inFlight--
		e.mu.Unlock()
	}()

	callIdx := e.batchCalls.Add(1)
	if callIdx == 1 && e.batch1Started != nil && e.releaseBatch1 != nil {
		e.onceStarted.Do(func() {
			close(e.batch1Started)
		})
		select {
		case <-e.releaseBatch1:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	e.mu.Lock()
	closedNow := e.closed
	e.mu.Unlock()
	if closedNow {
		return nil, embed.ErrEmbedderClosed
	}

	vecs := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, e.spec.Dim)
		v[0] = 1.0
		vecs[i] = v
	}
	return vecs, nil
}

func (e *gatedClosableEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, embed.ErrEmbedderClosed
	}
	v := make([]float32, e.spec.Dim)
	v[0] = 1.0
	return v, nil
}

func (e *gatedClosableEmbedder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inFlight > 0 {
		e.closedWhileInFlight = true
	}
	e.closed = true
	e.closeCount++
	return nil
}

func TestEmbedSched_BuiltinClosedErrorIsRetryableNotPermanent(t *testing.T) {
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

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "ErrEmbedderClosed", err: embed.ErrEmbedderClosed},
		{name: "embedlife.ErrRetired", err: embedlife.ErrRetired},
	} {
		classified := c.classifySchedEmbedErr("builtin", tc.err)
		var se *sched.StageError
		if !errors.As(classified, &se) {
			t.Fatalf("%s: expected *sched.StageError, got %T (%v)", tc.name, classified, classified)
		}
		if se.Class == sched.ClassPermanent || se.Class == sched.ClassNeedsUser {
			t.Fatalf("%s classified as %q, want retryable (defer or transient)", tc.name, se.Class)
		}
	}
}

func TestEmbedSched_PrivacyReloadDuringBatchGracefulRetireAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wrapManaged bool
	}{
		{name: "managed_graceful_retire", wrapManaged: true},
		{name: "raw_closed_fallback_retry", wrapManaged: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			var srvCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/embeddings" {
					http.NotFound(w, r)
					return
				}
				srvCalls.Add(1)
				var req struct {
					Input []string `json:"input"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				type item struct {
					Index     int       `json:"index"`
					Embedding []float32 `json:"embedding"`
				}
				data := make([]item, len(req.Input))
				for i := range req.Input {
					v := make([]float32, 256)
					v[0] = 1.0
					data[i] = item{Index: i, Embedding: v}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer srv.Close()

			wakeCh := make(chan struct{}, 8)
			c, err := Open(ctx, nil, ContainerOptions{
				DataDir:    t.TempDir(),
				LibraryDir: t.TempDir(),
				Secrets:    secret.NewStore(secret.NewMemoryBackend()),
				Callbacks: EventCallbacks{
					OnJobsProgress: func(JobsProgressEvent) {
						select {
						case wakeCh <- struct{}{}:
						default:
						}
					},
				},
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = c.Close(context.Background()) }()

			snap := c.Config.Snapshot()
			if _, err := c.Config.Apply(ctx, map[string]any{
				"services.embedding.provider": "openai-compatible",
				"services.embedding.url":      srv.URL,
				"services.embedding.model":    "text-embedding-3-small",
				"services.embedding.dim":      256,
			}, snap.Revision); err != nil {
				t.Fatalf("Config.Apply: %v", err)
			}
			if err := c.ReconfigureServices(ctx); err != nil {
				t.Fatalf("ReconfigureServices: %v", err)
			}

			c.mu.RLock()
			specCopy := *c.embedSpec
			c.mu.RUnlock()

			gated := &gatedClosableEmbedder{
				spec:          specCopy,
				batch1Started: make(chan struct{}),
				releaseBatch1: make(chan struct{}),
			}
			var installed embed.Embedder = gated
			if tc.wrapManaged {
				installed = c.wrapManagedEmbedder(gated)
			}
			c.mu.Lock()
			c.embedder = installed
			c.servingEmbedder = installed
			c.mu.Unlock()

			p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Reload Race Paper", CitationKey: "reload2026"}
			if err := c.Library.CreatePaper(ctx, &p); err != nil {
				t.Fatalf("CreatePaper: %v", err)
			}
			// Insert 32 chunks (> sched.MaxEmbedBatchSize=16) so runSchedEmbedStage executes 2 batches.
			const totalChunks = 32
			if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
				for i := 0; i < totalChunks; i++ {
					txt := "reload race chunk content " + string(rune('a'+i%26))
					res, err := tx.ExecContext(ctx, `
						INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count)
						VALUES (?, 'text', '1 Intro', ?, ?, 5)
					`, p.ID, i, txt)
					if err != nil {
						return err
					}
					cid, _ := res.LastInsertId()
					if err := ftsindex.InsertChunk(ctx, tx, cid, txt); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("seed chunks: %v", err)
			}

			rt, err := c.StartRuntime(ctx, RuntimeOptions{})
			if err != nil {
				t.Fatalf("StartRuntime: %v", err)
			}
			defer func() { _ = rt.Stop(context.Background()) }()

			if _, err := c.EnqueueEmbed(ctx, EmbedJobArgs{PaperID: p.ID, ModelID: specCopy.ID}, sched.PriorityInteractive, false); err != nil {
				t.Fatalf("EnqueueEmbed: %v", err)
			}

			// Wait until batch 1 is actively inside EmbedDocuments.
			select {
			case <-gated.batch1Started:
			case <-ctx.Done():
				close(gated.releaseBatch1)
				t.Fatalf("timed out waiting for batch 1 to start")
			}

			// Trigger privacy.set via ops (emits event.DomainConfig -> StartRuntime -> ReconfigureServices -> configureEmbedder),
			// reproducing D-04 while batch 1 is mid-flight.
			reg, caller := newTestOpRegistryInternal(t, ctx, c)
			out := invokeTestOpInternal[ops.PrivacySetIn, ops.PrivacySetOut](t, ctx, reg, caller, "privacy.set", ops.PrivacySetIn{
				LibraryID:          c.LibraryID,
				LibraryNetworkMode: op.PatchValue(string(device.NetworkIdentifiersOnly)),
				DefaultNetworkMode: op.PatchValue(string(device.NetworkIdentifiersOnly)),
			})
			if out.State.LibraryNetworkMode != string(device.NetworkIdentifiersOnly) {
				close(gated.releaseBatch1)
				t.Fatalf("unexpected library network mode: %+v", out.State)
			}

			// Wait until ContainerRuntime has processed DomainConfig, swapped c.embedder
			// away from installed, and retired the old embedder.
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				c.mu.RLock()
				cur := c.embedder
				c.mu.RUnlock()
				retiredNow := false
				if tc.wrapManaged {
					retiredNow = unwrapManagedEmbedderOrNil(installed).Closer().IsRetired()
				} else {
					gated.mu.Lock()
					retiredNow = gated.closed
					gated.mu.Unlock()
				}
				if cur != nil && cur != installed && retiredNow {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			c.mu.RLock()
			swapped := c.embedder != nil && c.embedder != installed
			c.mu.RUnlock()
			if !swapped {
				close(gated.releaseBatch1)
				t.Fatalf("ContainerRuntime did not reload embedder after privacy.set")
			}

			if tc.wrapManaged {
				// Before batch 1 releases, Close() must NOT have been called on the in-flight embedder.
				gated.mu.Lock()
				closedEarly := gated.closedWhileInFlight || gated.closed
				gated.mu.Unlock()
				if closedEarly {
					close(gated.releaseBatch1)
					t.Fatalf("retired embedder was closed while batch 1 was still in flight")
				}
			}

			// Unblock batch 1; batch 2 sees retired/closed embedder, retries on the new embedder, and completes cleanly.
			close(gated.releaseBatch1)

			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				jobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p.ID, Kinds: []string{model.JobEmbed}, Limit: 10})
				if err != nil {
					t.Fatalf("ListJobs: %v", err)
				}
				if len(jobs) > 0 {
					st := sched.StateToUI(jobs[0].State, jobs[0].ErrorClass)
					if st == model.JobFailed || st == model.JobCanceled {
						t.Fatalf("embed job permanently failed/canceled after reload: state=%s errClass=%s lastErr=%q", jobs[0].State, jobs[0].ErrorClass, jobs[0].LastError)
					}
					if st == model.JobDone {
						break
					}
				}
				select {
				case <-ctx.Done():
					latest, _ := c.Sched.ListJobs(context.Background(), sched.ListFilter{PaperID: p.ID, Kinds: []string{model.JobEmbed}, Limit: 10})
					t.Fatalf("timed out waiting for embed job to complete after reload (latest=%+v, gatedClosed=%v, batchCalls=%d, srvCalls=%d)",
						latest, gated.closed, gated.batchCalls.Load(), srvCalls.Load())
				case <-wakeCh:
				case <-ticker.C:
				}
			}

			if tc.wrapManaged {
				gated.mu.Lock()
				inFlightViolation := gated.closedWhileInFlight
				wasClosed := gated.closed
				gated.mu.Unlock()
				if inFlightViolation {
					t.Fatalf("retired embedder Close() raced with in-flight batch")
				}
				if !wasClosed {
					t.Fatalf("retired embedder was never closed after in-flight batch finished")
				}
			}
			if srvCalls.Load() == 0 {
				t.Fatalf("expected job to re-run on the new embedder after retirement, got 0 server calls")
			}

			var embeddedCount int
			if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings WHERE model_id = ?`, specCopy.ID).Scan(&embeddedCount); err != nil {
				t.Fatalf("count embeddings: %v", err)
			}
			if embeddedCount != totalChunks {
				t.Fatalf("embedded chunks = %d, want %d", embeddedCount, totalChunks)
			}

			var dispCount int
			if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_embed_dispositions WHERE paper_id = ?`, p.ID).Scan(&dispCount); err != nil {
				t.Fatalf("count dispositions: %v", err)
			}
			if dispCount != 0 {
				t.Fatalf("expected 0 terminal dispositions after reload retry, got %d", dispCount)
			}
		})
	}
}

func TestCloseRetiredEmbedders_BuiltinEmbedderGracefulDrainUnderRace(t *testing.T) {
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

	// Construct a real *embed.BuiltinEmbedder and wrap it in managedEmbedder via Container.
	b, err := embed.NewBuiltinEmbedder(embed.BuiltinConfig{
		VaultRoot: t.TempDir(),
		Model:     embed.DefaultBuiltinModelName,
	})
	if err != nil {
		t.Fatalf("NewBuiltinEmbedder: %v", err)
	}
	managed := c.wrapManagedEmbedder(b)
	me := managed.(*embedlife.ManagedEmbedder)

	// Simulate an active in-flight batch holding a reference.
	if !me.Closer().Acquire() {
		t.Fatalf("expected acquire to succeed before retirement")
	}

	// Retire via closeRetiredEmbedders concurrently; must NOT close b while ref is held.
	embedlife.CloseRetired(nil, nil, managed)

	// New batch attempt must fail with embedlife.ErrRetired (not ErrEmbedderClosed or permanent error).
	if _, err := managed.EmbedDocuments(ctx, []string{"next batch"}); !errors.Is(err, embedlife.ErrRetired) {
		me.Closer().Release()
		t.Fatalf("EmbedDocuments after retire = %v, want embedlife.ErrRetired", err)
	}

	// While ref is held, b itself is NOT yet closed.
	if err := b.Warmup(ctx); errors.Is(err, embed.ErrEmbedderClosed) {
		me.Closer().Release()
		t.Fatalf("BuiltinEmbedder was closed prematurely while in-flight ref was held")
	}

	// Release in-flight ref -> Close() runs now, and subsequent Warmup on raw b sees ErrEmbedderClosed.
	me.Closer().Release()
	if err := b.Warmup(ctx); !errors.Is(err, embed.ErrEmbedderClosed) {
		t.Fatalf("expected BuiltinEmbedder to be closed after last ref released, got %v", err)
	}
}

func TestEmbedQuery_RetriesOnceOnRetiredEmbedderAndContainerCloseWaitsDrain(t *testing.T) {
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

	spec := embed.ModelSpec{ID: "test-model", Dim: 4}
	oldRaw := &gatedClosableEmbedder{spec: spec}
	newRaw := &gatedClosableEmbedder{spec: spec}
	oldManaged := c.wrapManagedEmbedder(oldRaw)
	newManaged := c.wrapManagedEmbedder(newRaw)

	// Install oldManaged, race EmbedQuery against retiring oldManaged and installing newManaged:
	// EmbedQuery must succeed transparently on every call without leaking embedlife.ErrRetired.
	c.mu.Lock()
	c.embedder = oldManaged
	c.servingEmbedder = oldManaged
	c.mu.Unlock()

	var qWG sync.WaitGroup
	qErrCh := make(chan error, 8)
	qWG.Add(1)
	go func() {
		defer qWG.Done()
		for i := 0; i < 20; i++ {
			if _, qErr := c.EmbedQuery(ctx, "concurrent query"); qErr != nil {
				qErrCh <- qErr
				return
			}
		}
	}()
	c.mu.Lock()
	c.embedder = newManaged
	c.servingEmbedder = newManaged
	c.mu.Unlock()
	embedlife.CloseRetired(newManaged, newManaged, oldManaged)
	qWG.Wait()
	close(qErrCh)
	for qErr := range qErrCh {
		t.Fatalf("EmbedQuery failed during concurrent embedder retirement: %v", qErr)
	}

	// Verify Container.Close waits for an active ref on a retired embedder before returning.
	holdRaw := &gatedClosableEmbedder{spec: spec}
	holdManaged := c.wrapManagedEmbedder(holdRaw)
	meHold := holdManaged.(*embedlife.ManagedEmbedder)
	if !meHold.Closer().Acquire() {
		t.Fatalf("acquire holdManaged failed")
	}
	embedlife.CloseRetired(newManaged, newManaged, holdManaged)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- c.Close(ctx)
	}()

	select {
	case err := <-closeDone:
		t.Fatalf("Container.Close returned prematurely while retired embedder ref was still held: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	meHold.Closer().Release()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Container.Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Container.Close after retired ref released")
	}

	if !oldRaw.closed || !holdRaw.closed || !newRaw.closed {
		t.Fatalf("expected all embedders closed on Container.Close (old=%v, hold=%v, new=%v)", oldRaw.closed, holdRaw.closed, newRaw.closed)
	}
}

type blockingReloadEmbedder struct {
	spec       embed.ModelSpec
	enteredCh  chan struct{}
	unblockCh  chan struct{}
	onceEnter  sync.Once
	ignoreCtx  bool
	timeoutErr error

	mu                  sync.Mutex
	inFlight            int
	closed              bool
	closedWhileInFlight bool
}

func (b *blockingReloadEmbedder) ModelID() string       { return b.spec.ID }
func (b *blockingReloadEmbedder) Dim() int              { return b.spec.Dim }
func (b *blockingReloadEmbedder) Spec() embed.ModelSpec { return b.spec }

func (b *blockingReloadEmbedder) wait(ctx context.Context) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return embed.ErrEmbedderClosed
	}
	b.inFlight++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.inFlight--
		b.mu.Unlock()
	}()

	if b.enteredCh != nil {
		b.onceEnter.Do(func() { close(b.enteredCh) })
	}
	if b.ignoreCtx {
		<-b.unblockCh
	} else {
		select {
		case <-b.unblockCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if b.timeoutErr != nil {
		return b.timeoutErr
	}
	return nil
}

func (b *blockingReloadEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	if err := b.wait(ctx); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, b.spec.Dim)
		v[0] = 1.0
		out[i] = v
	}
	return out, nil
}

func (b *blockingReloadEmbedder) EmbedQuery(ctx context.Context, _ string) ([]float32, error) {
	if err := b.wait(ctx); err != nil {
		return nil, err
	}
	v := make([]float32, b.spec.Dim)
	v[0] = 1.0
	return v, nil
}

func (b *blockingReloadEmbedder) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inFlight > 0 {
		b.closedWhileInFlight = true
	}
	b.closed = true
	return nil
}

func newReloadMockOpenAIServer(t *testing.T, dim int, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		if calls != nil {
			calls.Add(1)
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
		for i := range req.Input {
			v := make([]float32, dim)
			v[0] = 1.0
			data[i] = item{Index: i, Embedding: v}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func unwrapManagedEmbedderOrNil(emb embed.Embedder) *embedlife.ManagedEmbedder {
	me, _ := embedlife.UnwrapEmbedder(emb)
	return me
}

func TestEmbedSched_SnoozedEarlyReturnClearsDeferErrorClass(t *testing.T) {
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
	specCopy := *c.embedSpec
	c.mu.RUnlock()

	gated := &gatedClosableEmbedder{
		spec:          specCopy,
		batch1Started: make(chan struct{}),
		releaseBatch1: make(chan struct{}),
	}
	managed := c.wrapManagedEmbedder(gated)
	c.mu.Lock()
	oldE, oldS := c.embedder, c.servingEmbedder
	c.embedder = managed
	c.servingEmbedder = managed
	c.mu.Unlock()
	embedlife.CloseRetired(managed, managed, oldE, oldS)

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Early Return Clear Defer", CitationKey: "clr2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for i := 0; i < 32; i++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count) VALUES (?, 'text', '1', ?, 'text chunk', 2)`, p.ID, i); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed chunks: %v", err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	if _, err := c.EnqueueEmbed(ctx, EmbedJobArgs{PaperID: p.ID, ModelID: specCopy.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatalf("EnqueueEmbed: %v", err)
	}
	<-gated.batch1Started

	// Delete chunks while batch 1 is running, and retire gated so batch 2 snoozes via DeferError;
	// on the retry attempt, len(allChunks) == 0 takes the early return nil path.
	_ = c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE paper_id = ?`, p.ID)
		return err
	})
	_ = c.ReconfigureServices(ctx)
	close(gated.releaseBatch1)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p.ID, Kinds: []string{model.JobEmbed}, Limit: 5})
		if err != nil {
			t.Fatalf("ListJobs: %v", err)
		}
		if len(jobs) > 0 && jobs[0].State == "completed" {
			if jobs[0].ErrorClass != "" {
				t.Fatalf("completed early-return embed job retained stale error_class=%q", jobs[0].ErrorClass)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for early-return embed job to complete")
}

func TestEmbedSched_MultiReloadAdversarialAndBatchTimeout(t *testing.T) {
	t.Run("7_reloads_above_max_attempts_with_cjk_malformed_and_huge_chunks", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		var srvCalls atomic.Int32
		srv := newReloadMockOpenAIServer(t, 256, &srvCalls)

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
		specCopy := *c.embedSpec
		c.mu.RUnlock()

		pEmpty := model.Paper{Status: model.StatusOK, Type: "article", Title: "", CitationKey: "empty2026"}
		if err := c.Library.CreatePaper(ctx, &pEmpty); err != nil {
			t.Fatalf("CreatePaper empty: %v", err)
		}
		pAdv := model.Paper{
			Status:      model.StatusOK,
			Type:        "article",
			Title:       "多语言向量检索与热重载テスト🧪\xff\xfe",
			CitationKey: "adv2026",
		}
		if err := c.Library.CreatePaper(ctx, &pAdv); err != nil {
			t.Fatalf("CreatePaper adv: %v", err)
		}
		const totalChunks = 80
		hugeChunk := strings.Repeat("大规模文献向量索引与并发重载検証 ", 1300)
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			for i := 0; i < totalChunks; i++ {
				var txt string
				switch i % 4 {
				case 0:
					txt = ""
				case 1:
					txt = "中文段落检索テスト🧪 — 埋め込みモデルの再読み込み"
				case 2:
					txt = "malformed\xff\xfe\xfdutf8\xc3\x28bytes"
				case 3:
					txt = hugeChunk
				}
				res, err := tx.ExecContext(ctx, `
					INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count)
					VALUES (?, 'text', '§1 緒言', ?, ?, 16)
				`, pAdv.ID, i, txt)
				if err != nil {
					return err
				}
				cid, _ := res.LastInsertId()
				if txt != "" {
					if err := ftsindex.InsertChunk(ctx, tx, cid, strings.ToValidUTF8(txt, "\uFFFD")); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed chunks: %v", err)
		}

		const reloadCount = 7 // > DefaultMaxAttempts=6
		gatedList := make([]*gatedClosableEmbedder, reloadCount)
		for i := 0; i < reloadCount; i++ {
			gatedList[i] = &gatedClosableEmbedder{
				spec:          specCopy,
				batch1Started: make(chan struct{}),
				releaseBatch1: make(chan struct{}),
			}
		}

		firstManaged := c.wrapManagedEmbedder(gatedList[0])
		c.mu.Lock()
		oldE, oldS := c.embedder, c.servingEmbedder
		c.embedder = firstManaged
		c.servingEmbedder = firstManaged
		c.mu.Unlock()
		embedlife.CloseRetired(firstManaged, firstManaged, oldE, oldS)

		rt, err := c.StartRuntime(ctx, RuntimeOptions{})
		if err != nil {
			t.Fatalf("StartRuntime: %v", err)
		}
		defer func() { _ = rt.Stop(context.Background()) }()

		if _, err := c.EnqueueEmbed(ctx, EmbedJobArgs{PaperID: pEmpty.ID, ModelID: specCopy.ID}, sched.PriorityInteractive, false); err != nil {
			t.Fatalf("EnqueueEmbed empty: %v", err)
		}
		if _, err := c.EnqueueEmbed(ctx, EmbedJobArgs{PaperID: pAdv.ID, ModelID: specCopy.ID}, sched.PriorityInteractive, false); err != nil {
			t.Fatalf("EnqueueEmbed adv: %v", err)
		}

		for i := 0; i < reloadCount; i++ {
			cur := gatedList[i]
			select {
			case <-cur.batch1Started:
			case <-ctx.Done():
				close(cur.releaseBatch1)
				t.Fatalf("reload %d: timed out waiting for batch 1 to start", i)
			}
			if i+1 < reloadCount {
				nextEmb := c.wrapManagedEmbedder(gatedList[i+1])
				c.mu.Lock()
				oldE, oldS := c.embedder, c.servingEmbedder
				c.embedder = nextEmb
				c.servingEmbedder = nextEmb
				c.mu.Unlock()
				embedlife.CloseRetired(nextEmb, nextEmb, oldE, oldS)
			} else if err := c.ReconfigureServices(ctx); err != nil {
				close(cur.releaseBatch1)
				t.Fatalf("final ReconfigureServices: %v", err)
			}

			cur.mu.Lock()
			earlyClose := cur.closed || cur.closedWhileInFlight
			cur.mu.Unlock()
			if earlyClose {
				close(cur.releaseBatch1)
				t.Fatalf("reload %d: retired embedder closed while batch 1 still in flight", i)
			}
			close(cur.releaseBatch1)
		}

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			jobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: pAdv.ID, Kinds: []string{model.JobEmbed}, Limit: 5})
			if err != nil {
				t.Fatalf("ListJobs: %v", err)
			}
			if len(jobs) > 0 {
				ui := sched.StateToUI(jobs[0].State, jobs[0].ErrorClass)
				if ui == model.JobFailed || ui == model.JobCanceled {
					t.Fatalf("job failed/canceled after %d reloads: %+v", reloadCount, jobs[0])
				}
				if ui == model.JobDone {
					if jobs[0].Attempt != 1 {
						t.Fatalf("expected DeferError snoozes not to increment Attempt, got attempt=%d", jobs[0].Attempt)
					}
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}

		for i, g := range gatedList {
			g.mu.Lock()
			closed := g.closed
			violation := g.closedWhileInFlight
			g.mu.Unlock()
			if violation || !closed {
				t.Fatalf("gated[%d] closed=%v closedWhileInFlight=%v", i, closed, violation)
			}
		}

		var count int
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings WHERE model_id = ?`, specCopy.ID).Scan(&count); err != nil {
			t.Fatalf("count embeddings: %v", err)
		}
		if count != totalChunks {
			t.Fatalf("embedded count = %d, want %d", count, totalChunks)
		}
	})

	t.Run("batch_timeout_during_reload_recovers_without_deadlock", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		var srvCalls atomic.Int32
		srv := newReloadMockOpenAIServer(t, 256, &srvCalls)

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
		specCopy := *c.embedSpec
		c.mu.RUnlock()

		slowTimeout := &blockingReloadEmbedder{
			spec:       specCopy,
			enteredCh:  make(chan struct{}),
			unblockCh:  make(chan struct{}),
			timeoutErr: context.DeadlineExceeded,
		}
		managedSlow := c.wrapManagedEmbedder(slowTimeout)
		c.mu.Lock()
		oldE, oldS := c.embedder, c.servingEmbedder
		c.embedder = managedSlow
		c.servingEmbedder = managedSlow
		c.mu.Unlock()
		embedlife.CloseRetired(managedSlow, managedSlow, oldE, oldS)

		p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Timeout Paper", CitationKey: "timeout2026"}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatalf("CreatePaper: %v", err)
		}
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count) VALUES (?, 'text', '1', 0, 'timeout test chunk', 4)`, p.ID)
			return err
		}); err != nil {
			t.Fatalf("seed chunk: %v", err)
		}

		rt, err := c.StartRuntime(ctx, RuntimeOptions{})
		if err != nil {
			t.Fatalf("StartRuntime: %v", err)
		}
		defer func() { _ = rt.Stop(context.Background()) }()

		if _, err := c.EnqueueEmbed(ctx, EmbedJobArgs{PaperID: p.ID, ModelID: specCopy.ID}, sched.PriorityInteractive, false); err != nil {
			t.Fatalf("EnqueueEmbed: %v", err)
		}
		<-slowTimeout.enteredCh

		reconfStart := time.Now()
		if err := c.ReconfigureServices(ctx); err != nil {
			close(slowTimeout.unblockCh)
			t.Fatalf("ReconfigureServices during hung batch: %v", err)
		}
		if elapsed := time.Since(reconfStart); elapsed > 2*time.Second {
			close(slowTimeout.unblockCh)
			t.Fatalf("ReconfigureServices blocked for %v on hung batch", elapsed)
		}

		time.AfterFunc(60*time.Millisecond, func() {
			close(slowTimeout.unblockCh)
		})

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			jobs, _ := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p.ID, Kinds: []string{model.JobEmbed}, Limit: 5})
			if len(jobs) > 0 && sched.StateToUI(jobs[0].State, jobs[0].ErrorClass) == model.JobDone {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		slowTimeout.mu.Lock()
		closed := slowTimeout.closed
		violation := slowTimeout.closedWhileInFlight
		slowTimeout.mu.Unlock()
		if violation || !closed {
			t.Fatalf("expected timed-out retired embedder closed cleanly after exit (closed=%v, violation=%v)", closed, violation)
		}
		if srvCalls.Load() == 0 {
			t.Fatalf("expected timed-out job to succeed on new embedder after retry")
		}
	})
}

package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestWireGraphExpandRiverSchedulerApprovalQuotaCredsAnd429(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := filepath.Join(t.TempDir(), "library")
	devDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	libBinding, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "graph-test-lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	var oaHits atomic.Int32
	var force429 atomic.Bool
	var sawAPIKey, sawMailto atomic.Bool
	var reqTimes []time.Time
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oaHits.Add(1)
		reqTimes = append(reqTimes, time.Now())
		if r.URL.Query().Get("api_key") == "oa-secret-123" {
			sawAPIKey.Store(true)
		}
		if r.URL.Query().Get("mailto") == "polite@example.org" {
			sawMailto.Store(true)
		}
		if force429.Load() {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/works/") {
			_, _ = w.Write([]byte(`{
				"id":"https://openalex.org/W777",
				"doi":"https://doi.org/10.1000/wire-seed",
				"title":"Wire Seed Paper",
				"publication_year":2024,
				"referenced_works":["https://openalex.org/W888"]
			}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":"https://openalex.org/W888","doi":"https://doi.org/10.1000/wire-ref","title":"Wire Referenced Work","publication_year":2020}]}`))
	}))
	defer oaSrv.Close()

	secStore := secret.NewStore(secret.NewMemoryBackend())
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Config:     cfgMgr,
		Secrets:    secStore,
		Device:     devStore,
		LibraryID:  libBinding.ID,
		Events:     bus,
		HTTPTransport: roundTripRewrite{
			base:        http.DefaultTransport,
			rewriteHost: oaSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	if c.Quota == nil {
		t.Fatal("expected wire.Open to initialize c.Quota from Device store")
	}
	quotaTracker := c.Quota

	// Configure polite mailto and OpenAlex API key via real Config and Secrets stores.
	if _, err := c.Config.Apply(ctx, map[string]any{
		"privacy.crossref_mailto": "polite@example.org",
	}, c.Config.Snapshot().Revision); err != nil {
		t.Fatalf("Config.Apply crossref_mailto: %v", err)
	}
	if err := c.Secrets.Set(ctx, wire.SecretOpenAlexAPIKey, "oa-secret-123"); err != nil {
		t.Fatalf("Secrets.Set(openalex): %v", err)
	}
	c.Privacy.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))

	rt, err := c.StartRuntime(ctx, wire.RuntimeOptions{})
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })

	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`
			INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at)
			VALUES ('wp1', 1, 'ok', 'article', 'Wire Seed Paper', 2024, '10.1000/wire-seed', 'wire2024', 0, 1000, 1000)
		`); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at)
			VALUES ('wp2', 2, 'ok', 'article', 'Soon Private Paper', 2024, '10.1000/wire-soon-priv', 'soon2024', 0, 1000, 1000)
		`)
		return err
	}); err != nil {
		t.Fatalf("seed wire papers: %v", err)
	}

	reg := op.NewRegistry()
	jobBackend := &ops.SchedJobBackend{Sched: c.Sched}
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{
		AppVersion: "1.0.0-test",
		ShortWait:  5 * time.Second,
	}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}

	owner := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    libBinding.ID,
		Principal:    "owner",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeOnline, op.ScopeWrite),
		AllowPrivate: true,
	}

	// 1. Before approval -> denied, 0 HTTP requests.
	rawIn, _ := json.Marshal(ops.GraphExpandIn{
		Seeds:       []op.Selector{{ID: "wp1"}},
		Providers:   []string{graph.ProviderOpenAlex},
		Direction:   "references",
		MaxRequests: 4,
	})
	if _, err := reg.Invoke(ctx, owner, "graph.expand", rawIn); err == nil {
		t.Fatal("expected graph.expand to fail before device.db approval")
	}
	if oaHits.Load() != 0 {
		t.Fatalf("expected 0 hits before approval, got %d", oaHits.Load())
	}

	// 2. Grant approval -> runs through River with configured API key, mailto, and polite spacing (>=150ms)!
	app, err := devStore.ApproveOutbound(ctx, libBinding.ID, device.PurposeGraph, graph.DefaultOpenAlexBaseURL)
	if err != nil {
		t.Fatalf("ApproveOutbound: %v", err)
	}

	res, err := reg.Invoke(ctx, owner, "graph.expand", rawIn)
	if err != nil {
		t.Fatalf("approved graph.expand failed: %v", err)
	}
	var expOut ops.GraphExpandOut
	if err := json.Unmarshal(res.JSON, &expOut); err != nil {
		t.Fatalf("decode graph.expand output: %v", err)
	}
	if len(expOut.JobIDs) != 1 || expOut.JobIDs[0] == "" || len(expOut.PaperIDs) != 1 || expOut.PaperIDs[0] != "wp1" {
		t.Fatalf("unexpected graph.expand output: %+v", expOut)
	}
	if !sawAPIKey.Load() || !sawMailto.Load() {
		t.Fatalf("expected OpenAlex API key and mailto wired from secrets/settings: apiKey=%v mailto=%v", sawAPIKey.Load(), sawMailto.Load())
	}
	if len(reqTimes) >= 2 && reqTimes[1].Sub(reqTimes[0]) < 120*time.Millisecond {
		t.Fatalf("expected polite OpenAlex spacing (~150ms) between consecutive requests, got %s", reqTimes[1].Sub(reqTimes[0]))
	}
	if qc, ok := quotaTracker.Snapshot(graph.ProviderOpenAlex, ""); !ok || qc.RequestCount < 2 {
		t.Fatalf("expected QuotaTracker to record >=2 openalex requests, got ok=%v counter=%+v", ok, qc)
	}

	// 3. Revoke approval -> forced graph.expand fails immediately (M-C-17).
	if err := devStore.RevokeOutboundApproval(ctx, app.ID); err != nil {
		t.Fatalf("RevokeOutboundApproval: %v", err)
	}
	oaHits.Store(0)
	forceIn, _ := json.Marshal(ops.GraphExpandIn{
		Seeds:     []op.Selector{{ID: "wp1"}},
		Providers: []string{graph.ProviderOpenAlex},
		Direction: "references",
		Force:     true,
	})
	if _, err := reg.Invoke(ctx, owner, "graph.expand", forceIn); err == nil {
		t.Fatal("expected revoked approval to block forced graph.expand immediately")
	}
	if oaHits.Load() != 0 {
		t.Fatalf("revoked approval sent %d HTTP requests, want 0", oaHits.Load())
	}

	// 4. Re-approve, test no_upstream blocking.
	if _, err := devStore.ApproveOutbound(ctx, libBinding.ID, device.PurposeGraph, graph.DefaultOpenAlexBaseURL); err != nil {
		t.Fatalf("re-ApproveOutbound: %v", err)
	}
	if err := devStore.UpdateLibraryNetworkMode(ctx, libBinding.ID, device.NetworkNoUpstream); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode(no_upstream): %v", err)
	}
	if _, err := reg.Invoke(ctx, owner, "graph.expand", forceIn); err == nil {
		t.Fatal("expected no_upstream library mode to block graph.expand")
	}
	if err := devStore.UpdateLibraryNetworkMode(ctx, libBinding.ID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatalf("restore identifiers_only: %v", err)
	}

	// 5. Paper flipped to private AFTER enqueue -> worker skips with 0 HTTP hits AND
	// SchedJobBackend.GetJob(..., excludePrivate=true) hides the job completely!
	oaHits.Store(0)
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE papers SET private = 1 WHERE id = 'wp2'`)
		return err
	}); err != nil {
		t.Fatalf("mark wp2 private: %v", err)
	}
	insRes, err := sched.Enqueue(ctx, c.Sched, pipeline.GraphExpandJobArgs{
		LibraryID:   libBinding.ID,
		PaperID:     "wp2",
		Providers:   []string{graph.ProviderOpenAlex},
		Direction:   "references",
		MaxRequests: 2,
	}, sched.JobMeta{PaperID: "wp2", DocKey: "graph:wp2"}, nil)
	if err != nil {
		t.Fatalf("sched.Enqueue wp2: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		jv, err := c.Sched.GetJob(waitCtx, insRes.Job.ID)
		if err != nil {
			t.Fatalf("sched.GetJob wp2: %v", err)
		}
		if jv.State == "completed" || jv.State == "discarded" || jv.State == "cancelled" {
			if jv.ErrorClass != string(sched.ClassSkipped) {
				t.Fatalf("expected wp2 job skipped due to private paper, got state=%s errorClass=%s skip=%q", jv.State, jv.ErrorClass, jv.SkipReason)
			}
			break
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("timed out waiting for wp2 private job")
		case <-time.After(30 * time.Millisecond):
		}
	}
	if oaHits.Load() != 0 {
		t.Fatalf("post-enqueue private paper sent %d HTTP requests, want 0", oaHits.Load())
	}
	if _, err := jobBackend.GetJob(ctx, "river:"+formatInt64(insRes.Job.ID), true, true); err == nil {
		t.Fatal("expected private paper's graph_expand job hidden from excludePrivate=true caller")
	} else if !errors.Is(err, sched.ErrJobNotFound) {
		t.Fatalf("expected sched.ErrJobNotFound for hidden private job, got %v", err)
	}

	// 6. HTTP 429 pauses ProviderPool and records cooldown in QuotaTracker.
	force429.Store(true)
	oaHits.Store(0)
	ins429, err := sched.Enqueue(ctx, c.Sched, pipeline.GraphExpandJobArgs{
		LibraryID:   libBinding.ID,
		PaperID:     "wp1",
		Providers:   []string{graph.ProviderOpenAlex},
		Direction:   "references",
		MaxRequests: 2,
		Force:       true,
	}, sched.JobMeta{PaperID: "wp1", DocKey: "graph:wp1"}, nil)
	if err != nil {
		t.Fatalf("sched.Enqueue 429: %v", err)
	}
	wait429, cancel429 := context.WithTimeout(ctx, 5*time.Second)
	defer cancel429()
	for {
		if _, paused := c.Sched.Pool().PausedUntil(graph.ProviderOpenAlex); paused {
			break
		}
		select {
		case <-wait429.Done():
			jv, _ := c.Sched.GetJob(ctx, ins429.Job.ID)
			t.Fatalf("expected openalex ProviderPool paused after 429; job=%+v hits=%d", jv, oaHits.Load())
		case <-time.After(25 * time.Millisecond):
		}
	}
	if qc, ok := quotaTracker.Snapshot(graph.ProviderOpenAlex, ""); !ok || qc.CooldownUntil <= time.Now().UnixMilli() {
		t.Fatalf("expected QuotaTracker cooldown set after 429, got ok=%v counter=%+v", ok, qc)
	}
	_ = c.Sched.CancelJob(ctx, ins429.Job.ID)

	// 7. Backup clears derived graph cache tables cleanly (no graph_expand_runs table).
	backupDir := filepath.Join(t.TempDir(), "backup")
	manifest, err := c.DB.Backup(ctx, store.BackupOptions{DestDir: backupDir, LibraryDir: libDir})
	if err != nil || !manifest.Verification.OK {
		t.Fatalf("Backup failed: manifest=%+v err=%v", manifest, err)
	}
	restoredDataDir := t.TempDir()
	restoredLibDir := filepath.Join(t.TempDir(), "restored-lib")
	if err := store.Restore(ctx, backupDir, restoredDataDir, store.RestoreOptions{LibraryDir: restoredLibDir}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rdb, err := store.Open(ctx, restoredDataDir, store.Options{})
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	for _, tbl := range []string{"graph_nodes", "graph_edges", "graph_expansions"} {
		var cnt int
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT count(*) FROM "+tbl).Scan(&cnt); err != nil {
			t.Fatalf("count %s in restored db: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("expected derived table %s cleared in backup, got %d rows", tbl, cnt)
		}
	}
}

func formatInt64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

type roundTripRewrite struct {
	base        http.RoundTripper
	rewriteHost string
}

func (rt roundTripRewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	cp := req.Clone(req.Context())
	target, err := http.NewRequestWithContext(req.Context(), req.Method, rt.rewriteHost+req.URL.RequestURI(), req.Body)
	if err != nil {
		return nil, err
	}
	target.Header = cp.Header
	return rt.base.RoundTrip(target)
}

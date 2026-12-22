package ops_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/webdav"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

type syncMemSecrets struct {
	mu   sync.Mutex
	vals map[string]string
}

func newSyncMemSecrets() *syncMemSecrets {
	return &syncMemSecrets{vals: make(map[string]string)}
}

func (m *syncMemSecrets) Get(key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vals[key]
	if !ok {
		return "", os.ErrNotExist
	}
	return v, nil
}

func (m *syncMemSecrets) Set(key, val string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vals[key] = val
	return nil
}

func (m *syncMemSecrets) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.vals, key)
	return nil
}

type syncFakeJobs struct {
	mu      sync.Mutex
	jobs    map[string]model.Job
	nextSeq int
	onEnq   func(j model.Job)
}

func newSyncFakeJobs() *syncFakeJobs {
	return &syncFakeJobs{jobs: make(map[string]model.Job)}
}

func (f *syncFakeJobs) ListJobs(_ context.Context, _ ops.JobListFilter) ([]model.Job, model.JobStats, error) {
	return nil, model.JobStats{}, nil
}

func (f *syncFakeJobs) GetJob(_ context.Context, id string, _, _ bool) (model.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return model.Job{}, errs.New(errs.CodeNotFound, "job not found")
	}
	return j, nil
}

func (f *syncFakeJobs) CancelJob(_ context.Context, _ string, _, _ bool) (model.Job, error) {
	return model.Job{}, nil
}

func (f *syncFakeJobs) RetryJob(_ context.Context, _ string, _, _ bool) (model.Job, error) {
	return model.Job{}, nil
}

func (f *syncFakeJobs) RetryJobsByStatus(_ context.Context, _ string, _, _ bool) (sched.BatchRetryResult, error) {
	return sched.BatchRetryResult{}, nil
}

func (f *syncFakeJobs) PauseJobs(_ context.Context) error  { return nil }
func (f *syncFakeJobs) ResumeJobs(_ context.Context) error { return nil }

func (f *syncFakeJobs) EnqueueJob(ctx context.Context, in ops.EnqueueJobInput) (model.Job, error) {
	return f.EnqueueJobTx(ctx, nil, in)
}

func (f *syncFakeJobs) EnqueueJobTx(_ context.Context, _ *sql.Tx, in ops.EnqueueJobInput) (model.Job, error) {
	f.mu.Lock()
	f.nextSeq++
	id := "sync-job-" + string(rune('0'+f.nextSeq))
	j := model.Job{
		ID:        id,
		Kind:      in.Kind,
		Status:    model.JobQueued,
		Priority:  in.Priority,
		CreatedAt: time.Now().UTC().UnixMilli(),
	}
	f.jobs[id] = j
	cb := f.onEnq
	f.mu.Unlock()
	if cb != nil {
		cb(j)
	}
	return j, nil
}

func (f *syncFakeJobs) setStatus(id, status, errMsg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j, ok := f.jobs[id]; ok {
		j.Status = status
		j.Error = errMsg
		f.jobs[id] = j
	}
}

type syncTestPool struct {
	pool     *sched.ProviderPool
	acquires atomic.Int32
	pauses   atomic.Int32
}

func newSyncTestPool() *syncTestPool {
	p := sched.NewProviderPool(4, sched.DefaultProviderPause)
	p.SetLimit("sync", 1)
	return &syncTestPool{pool: p}
}

func (s *syncTestPool) Acquire(ctx context.Context, priority int) (func(), error) {
	s.acquires.Add(1)
	return s.pool.Acquire(ctx, "sync", priority)
}

func (s *syncTestPool) PauseOn429(err error) {
	var httpErr *armsync.HTTPStatusError
	if err != nil && errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests {
		delay := httpErr.RetryAfter
		if delay <= 0 {
			delay = sched.DefaultProviderPause
		}
		s.pauses.Add(1)
		s.pool.Pause("sync", delay)
	}
}

type syncTestHarness struct {
	Reg        *op.Registry
	DB         *store.DB
	Device     *device.Store
	LibraryID  string
	LibDir     string
	Secrets    *syncMemSecrets
	Engine     *armsync.Engine
	Jobs       *syncFakeJobs
	Pool       *syncTestPool
	Bus        *event.Bus
	Privacy    *privacy.Manager
	ProbeCalls *atomic.Int32
}

func newSyncTestHarness(t *testing.T, visChecker armsync.VisibilityChecker, httpClient *http.Client) *syncTestHarness {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	libDir := filepath.Join(root, "lib")
	devDir := filepath.Join(root, "device")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	lb, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "sync-ops-lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	secrets := newSyncMemSecrets()
	priv := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	eng, err := armsync.NewEngine(armsync.EngineOptions{
		DB:                db,
		LibraryDir:        libDir,
		DeviceName:        "test-device",
		Secrets:           secrets,
		HTTPClient:        httpClient,
		VisibilityChecker: visChecker,
		Backends: map[string]armsync.Backend{
			armsync.KindGit:    gitremote.New(),
			armsync.KindWebDAV: webdav.New(),
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	jobs := newSyncFakeJobs()
	pool := newSyncTestPool()
	bus := event.NewBus(event.Options{})
	probeCalls := &atomic.Int32{}
	reg := op.NewRegistry()
	if err := ops.RegisterSync(reg, ops.SyncDeps{
		CommonDeps: ops.CommonDeps{
			DB:      db,
			Privacy: priv,
			Events:  bus,
		},
		Engine:         eng,
		Jobs:           jobs,
		Approvals:      devStore,
		LibraryID:      lb.ID,
		Pool:           pool,
		ShortWait:      150 * time.Millisecond,
		FeatureEnabled: func() bool { return true },
		ProbeTools: func(_ context.Context) armsync.ToolStatus {
			probeCalls.Add(1)
			return armsync.ToolStatus{
				GitAvailable: true,
				GitVersion:   "git version 2.47.0",
				LFSAvailable: true,
				LFSVersion:   "git-lfs/3.6.0",
			}
		},
	}); err != nil {
		t.Fatalf("RegisterSync: %v", err)
	}

	return &syncTestHarness{
		Reg:        reg,
		DB:         db,
		Device:     devStore,
		LibraryID:  lb.ID,
		LibDir:     libDir,
		Secrets:    secrets,
		Engine:     eng,
		Jobs:       jobs,
		Pool:       pool,
		Bus:        bus,
		Privacy:    priv,
		ProbeCalls: probeCalls,
	}
}

func TestSyncOps_FeatureFlagAndSurfaceAuthorization(t *testing.T) {
	h := newSyncTestHarness(t, nil, nil)

	// Verify feature flag remote_sync is registered (M-A-24, M-S-06).
	foundFlag := false
	for _, f := range h.Reg.Features() {
		if f.Name == ops.FeatureRemoteSync && f.Owner != "" && f.RemovalCondition != "" {
			foundFlag = true
		}
	}
	if !foundFlag {
		t.Fatalf("expected registered feature flag %q, got %+v", ops.FeatureRemoteSync, h.Reg.Features())
	}

	// Remote HTTP and MCP callers must be rejected with policyDenied on every sync op.
	remoteHTTP := op.Caller{
		Transport: op.TransportHTTP,
		Locality:  op.LocalityRemote,
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeWrite, op.ScopeOnline),
	}
	mcpCaller := op.Caller{
		Transport: op.TransportMCPStdio,
		Locality:  op.LocalityLocal,
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeWrite, op.ScopeOnline),
	}
	for _, entry := range h.Reg.List() {
		if entry.Spec.Feature != ops.FeatureRemoteSync {
			t.Fatalf("op %s missing Feature=%q", entry.Spec.Name, ops.FeatureRemoteSync)
		}
		if _, err := h.Reg.Invoke(context.Background(), remoteHTTP, entry.Spec.Name, []byte(`{}`)); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
			t.Fatalf("remote HTTP invoke %s: got %v, want policyDenied", entry.Spec.Name, err)
		}
		if _, err := h.Reg.Invoke(context.Background(), mcpCaller, entry.Spec.Name, []byte(`{}`)); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
			t.Fatalf("MCP invoke %s: got %v, want policyDenied", entry.Spec.Name, err)
		}
	}
}

func TestSyncOps_GetProbeGuardAndRemoteCRUDAndVisibility(t *testing.T) {
	ctx := context.Background()
	visSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/alice/public-lib":
			_, _ = w.Write([]byte(`{"private":false,"visibility":"public"}`))
		case "/api/datasets/alice/private-ds":
			_, _ = w.Write([]byte(`{"id":"alice/private-ds","private":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer visSrv.Close()

	vc := &armsync.HTTPVisibilityChecker{
		Client:          visSrv.Client(),
		GitHubAPIBase:   visSrv.URL,
		HuggingFaceBase: visSrv.URL,
	}
	h := newSyncTestHarness(t, vc, visSrv.Client())
	owner := localOwnerOnlineCaller()

	// 1. sync.get with probeTools=false MUST NOT probe git (M-S-06).
	getOut1, err := invokeOp[ops.SyncGetOut](t, h.Reg, owner, "sync.get", ops.SyncGetIn{})
	if err != nil {
		t.Fatalf("sync.get: %v", err)
	}
	if h.ProbeCalls.Load() != 0 || getOut1.Tools != nil {
		t.Fatalf("expected zero git probes when probeTools=false, calls=%d tools=%+v", h.ProbeCalls.Load(), getOut1.Tools)
	}

	// 2. sync.get with probeTools=true probes git and returns tool versions.
	getOut2, err := invokeOp[ops.SyncGetOut](t, h.Reg, owner, "sync.get", ops.SyncGetIn{ProbeTools: true})
	if err != nil {
		t.Fatalf("sync.get(probeTools=true): %v", err)
	}
	if h.ProbeCalls.Load() != 1 || getOut2.Tools == nil || !getOut2.Tools.GitAvailable || !getOut2.Tools.LFSAvailable {
		t.Fatalf("expected git+lfs tool status, got calls=%d tools=%+v", h.ProbeCalls.Load(), getOut2.Tools)
	}

	// 3. sync-remote.create rejects embedded URL credentials even on dryRun and never echoes them (#2).
	if res, invErr := h.Reg.Invoke(ctx, owner, "sync-remote.create", mustJSONBytes(t, map[string]any{
		"dryRun": true,
		"kind":   "git",
		"url":    "HTTPS://alice:my_plaintext_password_777@github.com/alice/repo.git",
	})); invErr == nil || errs.FromError(invErr).Code != errs.CodeInvalidArgument || strings.Contains(string(res.JSON), "my_plaintext_password_777") {
		t.Fatalf("sync-remote.create with embedded creds: err=%v json=%s", invErr, res.JSON)
	}
	if res, invErr := h.Reg.Invoke(ctx, owner, "sync-remote.check", mustJSONBytes(t, map[string]any{
		"url": "https://alice:my_plaintext_password_777@github.com/alice/repo.git",
	})); invErr == nil || errs.FromError(invErr).Code != errs.CodeInvalidArgument || strings.Contains(string(res.JSON), "my_plaintext_password_777") {
		t.Fatalf("sync-remote.check with embedded creds: err=%v json=%s", invErr, res.JSON)
	}

	// 3b. sync-remote.create dryRun previews without creating.
	dryOut, err := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		IdempotentMeta:  ops.IdempotentMeta{DryRun: true},
		Kind:            armsync.KindGit,
		HuggingFaceUser: "alice",
		HuggingFaceRepo: "private-ds",
		Token:           "hf_super_secret_token",
	})
	if err != nil || !dryOut.DryRun || dryOut.Remote != nil {
		t.Fatalf("sync-remote.create dryRun = %+v, err=%v", dryOut, err)
	}

	// 4. sync-remote.create with Hugging Face shorthand + secret token.
	secretTok := "hf_super_secret_token_xyz"
	createRes, invokeErr := h.Reg.Invoke(ctx, owner, "sync-remote.create", mustJSONBytes(t, map[string]any{
		"requestId":       "req-create-hf-1",
		"kind":            "git",
		"huggingFaceUser": "alice",
		"huggingFaceRepo": "private-ds",
		"onDemandPdf":     true,
		"token":           secretTok,
	}))
	if invokeErr != nil {
		t.Fatalf("sync-remote.create: %v", invokeErr)
	}
	if strings.Contains(string(createRes.JSON), secretTok) {
		t.Fatalf("sync-remote.create leaked token in JSON response: %s", createRes.JSON)
	}
	var created ops.SyncRemoteWriteOut
	if err := json.Unmarshal(createRes.JSON, &created); err != nil {
		t.Fatal(err)
	}
	if created.Remote == nil || created.Remote.URL != "https://huggingface.co/datasets/alice/private-ds" || !created.Remote.IsHuggingFace || created.Remote.TokenStatus != armsync.TokenStatusConfigured || !created.Remote.OnDemandPDF {
		t.Fatalf("unexpected created remote: %+v", created.Remote)
	}

	// Verify secret token was NOT persisted in idempotency_receipts table.
	var receiptLeak int
	if err := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM idempotency_receipts WHERE result_json LIKE ?`, "%"+secretTok+"%").Scan(&receiptLeak); err != nil || receiptLeak != 0 {
		t.Fatalf("secret token leaked into idempotency_receipts: count=%d err=%v", receiptLeak, err)
	}

	// Idempotent replay returns same remote ID without creating a second remote.
	replayOut, err := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		IdempotentMeta:  ops.IdempotentMeta{RequestID: "req-create-hf-1"},
		Kind:            "git",
		HuggingFaceUser: "alice",
		HuggingFaceRepo: "private-ds",
		OnDemandPDF:     true,
		Token:           secretTok,
	})
	if err != nil || replayOut.Remote == nil || replayOut.Remote.ID != created.Remote.ID {
		t.Fatalf("idempotent replay mismatch: %+v err=%v", replayOut, err)
	}

	// 5. sync-remote.check enforces device outbound approval (M-C-04, #12), then checks HF, GitHub, and self-hosted.
	if _, err := invokeOp[ops.SyncRemoteCheckOut](t, h.Reg, owner, "sync-remote.check", ops.SyncRemoteCheckIn{ID: created.Remote.ID}); err == nil || err.Code != errs.CodePolicyDenied {
		t.Fatalf("sync-remote.check without device approval = %v, want policyDenied", err)
	}
	for _, approveURL := range []string{
		"https://huggingface.co",
		"https://github.com",
		"https://git.selfhosted.example",
	} {
		if _, err := h.Device.ApproveOutbound(ctx, h.LibraryID, device.PurposeSync, approveURL); err != nil {
			t.Fatal(err)
		}
	}

	chkHF, err := invokeOp[ops.SyncRemoteCheckOut](t, h.Reg, owner, "sync-remote.check", ops.SyncRemoteCheckIn{ID: created.Remote.ID})
	if err != nil || chkHF.Visibility != "private" || !chkHF.IsHuggingFace || chkHF.PublicPDFBlocked || chkHF.RequiresConfirmation {
		t.Fatalf("sync-remote.check HF = %+v, err=%v", chkHF, err)
	}
	chkGH, err := invokeOp[ops.SyncRemoteCheckOut](t, h.Reg, owner, "sync-remote.check", ops.SyncRemoteCheckIn{URL: "https://github.com/alice/public-lib.git"})
	if err != nil || chkGH.Visibility != "public" || !chkGH.PublicPDFBlocked {
		t.Fatalf("sync-remote.check GH public = %+v, err=%v", chkGH, err)
	}
	chkSelf, err := invokeOp[ops.SyncRemoteCheckOut](t, h.Reg, owner, "sync-remote.check", ops.SyncRemoteCheckIn{URL: "https://git.selfhosted.example/u/lib.git"})
	if err != nil || chkSelf.Visibility != "unknown" || !chkSelf.RequiresConfirmation {
		t.Fatalf("sync-remote.check self-hosted = %+v, err=%v", chkSelf, err)
	}

	h.Privacy.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	if _, err := invokeOp[ops.SyncRemoteCheckOut](t, h.Reg, owner, "sync-remote.check", ops.SyncRemoteCheckIn{ID: created.Remote.ID}); err == nil || err.Code != errs.CodePolicyDenied {
		t.Fatalf("sync-remote.check offline = %v, want policyDenied", err)
	}
	h.Privacy.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))

	// 6. sync-remote.update enforces expectedRevision, rejects null on non-nullable fields (#11.3),
	// supports autoSyncIntervalMinutes (#11.5), and clears token when token=null.
	if _, uErr := h.Reg.Invoke(ctx, owner, "sync-remote.update", mustJSONBytes(t, map[string]any{
		"id":               created.Remote.ID,
		"expectedRevision": 1,
		"onDemandPdf":      nil,
	})); uErr == nil || errs.FromError(uErr).Code != errs.CodeInvalidArgument {
		t.Fatalf("sync-remote.update with null bool = %v, want invalidArgument", uErr)
	}
	if _, uErr := h.Reg.Invoke(ctx, owner, "sync-remote.update", mustJSONBytes(t, map[string]any{
		"id":               created.Remote.ID,
		"expectedRevision": 99,
		"branch":           "sync-v2",
	})); uErr == nil || errs.FromError(uErr).Code != errs.CodeConflict {
		t.Fatalf("sync-remote.update with stale expectedRevision = %v, want conflict", uErr)
	}
	updRes, uErr := h.Reg.Invoke(ctx, owner, "sync-remote.update", mustJSONBytes(t, map[string]any{
		"id":                      created.Remote.ID,
		"expectedRevision":        created.Remote.Revision,
		"branch":                  "sync-v2",
		"includePrivate":          true,
		"autoSyncIntervalMinutes": 30,
		"token":                   nil,
	}))
	if uErr != nil {
		t.Fatalf("sync-remote.update: %v", uErr)
	}
	var updated ops.SyncRemoteWriteOut
	if err := json.Unmarshal(updRes.JSON, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Remote == nil || updated.Remote.Branch != "sync-v2" || !updated.Remote.IncludePrivate || updated.Remote.TokenStatus != armsync.TokenStatusAbsent || updated.Remote.AutoSyncIntervalMinutes != 30 || updated.Remote.Revision != 2 {
		t.Fatalf("unexpected updated remote: %+v", updated.Remote)
	}

	// 7. sync-remote.list & sync-remote.delete.
	listOut, err := invokeOp[ops.SyncRemoteListOut](t, h.Reg, owner, "sync-remote.list", ops.SyncRemoteListIn{})
	if err != nil || len(listOut.Items) != 1 {
		t.Fatalf("sync-remote.list = %+v, err=%v", listOut, err)
	}
	delOut, err := invokeOp[ops.SyncRemoteDeleteOut](t, h.Reg, owner, "sync-remote.delete", ops.SyncRemoteDeleteIn{ID: created.Remote.ID})
	if err != nil || !delOut.Deleted {
		t.Fatalf("sync-remote.delete = %+v, err=%v", delOut, err)
	}
	listAfter, err := invokeOp[ops.SyncRemoteListOut](t, h.Reg, owner, "sync-remote.list", ops.SyncRemoteListIn{})
	if err != nil || len(listAfter.Items) != 0 {
		t.Fatalf("sync-remote.list after delete = %+v, err=%v", listAfter, err)
	}
}

func TestSyncOps_RunAsyncShortWaitAndOfflinePolicy(t *testing.T) {
	ctx := context.Background()
	h := newSyncTestHarness(t, nil, nil)
	owner := localOwnerOnlineCaller()

	rem, err := h.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     "https://dav.example.com/lib",
		Enabled: true,
	}, "tok")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Offline mode denies sync.run before enqueuing any job.
	h.Privacy.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	if _, invErr := h.Reg.Invoke(ctx, owner, "sync.run", mustJSONBytes(t, map[string]any{
		"remoteId": rem.ID,
	})); invErr == nil || errs.FromError(invErr).Code != errs.CodePolicyDenied {
		t.Fatalf("offline sync.run = %v, want policyDenied", invErr)
	}
	h.Privacy.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))

	// 1b. Online mode without device outbound approval for PurposeSync still denies fail-closed (#12).
	if _, invErr := h.Reg.Invoke(ctx, owner, "sync.run", mustJSONBytes(t, map[string]any{
		"remoteId": rem.ID,
	})); invErr == nil || errs.FromError(invErr).Code != errs.CodePolicyDenied {
		t.Fatalf("unapproved sync.run = %v, want policyDenied", invErr)
	}
	if _, err := h.Device.ApproveOutbound(ctx, h.LibraryID, device.PurposeSync, rem.URL); err != nil {
		t.Fatal(err)
	}

	// 2. sync.run WITHOUT requestId auto-generates one (M-I-18, #11.1) and completes within ShortWait.
	h.Jobs.onEnq = func(j model.Job) {
		go func() {
			time.Sleep(15 * time.Millisecond)
			h.Jobs.setStatus(j.ID, model.JobDone, "")
			h.Bus.Publish(event.DomainJob, j.ID)
		}()
	}
	fastRes, invErr := h.Reg.Invoke(ctx, owner, "sync.run", mustJSONBytes(t, map[string]any{
		"remoteId": rem.ID,
	}))
	if invErr != nil {
		t.Fatalf("fast sync.run: %v", invErr)
	}
	if fastRes.Accepted {
		t.Fatalf("expected fast sync.run to complete within ShortWait, got Accepted=true JSON=%s", fastRes.JSON)
	}
	var runOut ops.SyncRunOut
	if err := json.Unmarshal(fastRes.JSON, &runOut); err != nil {
		t.Fatal(err)
	}
	if runOut.JobID == "" || runOut.RemoteID != rem.ID || runOut.Status != model.JobDone {
		t.Fatalf("unexpected fast SyncRunOut: %+v", runOut)
	}

	// 3. Slow job exceeds ShortWait and returns Accepted=true JobRef (HTTP 202 semantics).
	h.Jobs.onEnq = nil
	slowRes, invErr := h.Reg.Invoke(ctx, owner, "sync.run", mustJSONBytes(t, map[string]any{
		"requestId": "req-slow",
		"remoteId":  rem.ID,
	}))
	if invErr != nil {
		t.Fatalf("slow sync.run: %v", invErr)
	}
	if !slowRes.Accepted {
		t.Fatalf("expected slow sync.run to return Accepted=true JobRef, got %s", slowRes.JSON)
	}
	var ref op.JobRef
	if err := json.Unmarshal(slowRes.JSON, &ref); err != nil || ref.JobID == "" {
		t.Fatalf("invalid JobRef JSON %s: %v", slowRes.JSON, err)
	}
}

func TestSyncOps_DownloadAndConflictResolution(t *testing.T) {
	ctx := context.Background()

	pdfBytes := []byte("%PDF-1.4\nops-download-body\n%%EOF\n")
	sum := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(sum[:])

	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/objects/"+pdfSHA[:2]+"/"+pdfSHA) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(pdfBytes)
			return
		}
		http.NotFound(w, r)
	}))
	defer davSrv.Close()

	h := newSyncTestHarness(t, nil, davSrv.Client())
	owner := localOwnerOnlineCaller()

	rem, err := h.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     davSrv.URL + "/armari",
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Device.ApproveOutbound(ctx, h.LibraryID, device.PurposeSync, davSrv.URL); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().UnixMilli()
	pID := uuid.Must(uuid.NewV7()).String()
	attID := uuid.Must(uuid.NewV7()).String()
	colID := uuid.Must(uuid.NewV7()).String()
	relPath := armsync.PaperRelDir(pID) + "/paper.pdf"

	var conflictID int64
	if err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Local Title', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, pID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'remote', ?)
		`, attID, pID, relPath, pdfSHA, len(pdfBytes), now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, parent_id, name, position) VALUES (?, NULL, 'To Read', 0)`, colID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`, colID, pID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'paper', ?, 'title', '"Local Title"', '"Remote Winning Title"', 'laptop-b', ?)
		`, rem.ID, pID, now)
		if err != nil {
			return err
		}
		conflictID, _ = res.LastInsertId()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. sync.download by collectionId fetches remote PDF via SyncPoolController and verifies SHA-256.
	dlOut, dlErr := invokeOp[ops.SyncDownloadOut](t, h.Reg, owner, "sync.download", ops.SyncDownloadIn{
		RemoteID:     rem.ID,
		CollectionID: colID,
	})
	if dlErr != nil || dlOut.Downloaded != 1 || dlOut.Failed != 0 || len(dlOut.AttachmentIDs) != 1 || dlOut.AttachmentIDs[0] != attID {
		t.Fatalf("sync.download collection = %+v, err=%v", dlOut, dlErr)
	}
	if h.Pool.acquires.Load() != 1 {
		t.Fatalf("expected sync.download to acquire SyncPoolController, acquires=%d", h.Pool.acquires.Load())
	}
	var attState string
	if err := h.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&attState); err != nil || attState != model.StateOK {
		t.Fatalf("attachment state after sync.download = %q (err=%v), want ok", attState, err)
	}

	// 2. sync-conflict.list returns unresolved conflict with paper title.
	cList, cErr := invokeOp[ops.SyncConflictListOut](t, h.Reg, owner, "sync-conflict.list", ops.SyncConflictListIn{})
	if cErr != nil || len(cList.Items) != 1 || cList.Items[0].EntityTitle != "Local Title" || cList.Items[0].DiscardedFrom != "laptop-b" {
		t.Fatalf("sync-conflict.list = %+v, err=%v", cList, cErr)
	}

	// 3. sync-conflict.resolve(choice="discarded") writes discarded title + idempotency receipt atomically (#11.2).
	resOut, rErr := invokeOp[ops.SyncConflictResolveOut](t, h.Reg, owner, "sync-conflict.resolve", ops.SyncConflictResolveIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "req-resolve-conflict-1"},
		ID:             conflictID,
		Choice:         "discarded",
	})
	if rErr != nil || !resOut.Resolved || resOut.Choice != "discarded" {
		t.Fatalf("sync-conflict.resolve = %+v, err=%v", resOut, rErr)
	}
	// Replaying with the same requestId returns the committed receipt instead of 409 already resolved.
	resReplay, rReplayErr := invokeOp[ops.SyncConflictResolveOut](t, h.Reg, owner, "sync-conflict.resolve", ops.SyncConflictResolveIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "req-resolve-conflict-1"},
		ID:             conflictID,
		Choice:         "discarded",
	})
	if rReplayErr != nil || !resReplay.Resolved || resReplay.Choice != "discarded" {
		t.Fatalf("sync-conflict.resolve idempotent replay = %+v, err=%v", resReplay, rReplayErr)
	}

	var gotTitle string
	if err := h.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pID).Scan(&gotTitle); err != nil {
		t.Fatal(err)
	}
	if gotTitle != "Remote Winning Title" {
		t.Fatalf("paper title after sync-conflict.resolve = %q, want 'Remote Winning Title'", gotTitle)
	}

	cListAfter, _ := invokeOp[ops.SyncConflictListOut](t, h.Reg, owner, "sync-conflict.list", ops.SyncConflictListIn{})
	if len(cListAfter.Items) != 0 {
		t.Fatalf("expected 0 unresolved conflicts after resolve, got %+v", cListAfter.Items)
	}
}

// Repro #11.4 & #12: sync.download fails when all collection downloads fail,
// pauses SyncPoolController on 429, and SyncDeps fails closed when Privacy/Approvals/Pool are missing.
func TestSyncOps_DownloadFailurePool429AndFailClosedDeps(t *testing.T) {
	ctx := context.Background()

	// 1. Collection download where all files fail (HTTP 429) must return an error and pause the sync pool.
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "25")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv429.Close()

	h := newSyncTestHarness(t, nil, srv429.Client())
	owner := localOwnerOnlineCaller()
	rem, err := h.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv429.URL + "/dav", Enabled: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Device.ApproveOutbound(ctx, h.LibraryID, device.PurposeSync, srv429.URL); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().UnixMilli()
	pID := uuid.Must(uuid.NewV7()).String()
	attID := uuid.Must(uuid.NewV7()).String()
	colID := uuid.Must(uuid.NewV7()).String()
	if err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Fail Download Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, pID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 100, ?, 'remote', ?)
		`, attID, pID, armsync.PaperRelDir(pID)+"/paper.pdf", strings.Repeat("a", 64), now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, parent_id, name, position) VALUES (?, NULL, 'Fail Col', 0)`, colID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`, colID, pID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Single-attachment 429 pauses pool and returns rateLimited.
	if _, dlErr := invokeOp[ops.SyncDownloadOut](t, h.Reg, owner, "sync.download", ops.SyncDownloadIn{
		RemoteID:     rem.ID,
		AttachmentID: attID,
	}); dlErr == nil || dlErr.Code != errs.CodeRateLimited {
		t.Fatalf("sync.download single 429 = %v, want rateLimited", dlErr)
	}
	if h.Pool.pauses.Load() != 1 {
		t.Fatalf("expected 429 to pause sync pool, pauses=%d", h.Pool.pauses.Load())
	}

	// Unpause pool and verify collection download returns error when Downloaded==0 && Failed>0.
	h.Pool.pool.Pause("sync", 0)
	if _, dlErr := invokeOp[ops.SyncDownloadOut](t, h.Reg, owner, "sync.download", ops.SyncDownloadIn{
		RemoteID:     rem.ID,
		CollectionID: colID,
	}); dlErr == nil {
		t.Fatal("sync.download collection returned nil error when all downloads failed")
	}

	// 2. Fail closed when Privacy, Approvals, or Pool are missing.
	regBare := op.NewRegistry()
	if err := ops.RegisterSync(regBare, ops.SyncDeps{
		CommonDeps:     ops.CommonDeps{DB: h.DB},
		Engine:         h.Engine,
		Jobs:           h.Jobs,
		FeatureEnabled: func() bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := regBare.Invoke(ctx, owner, "sync.run", mustJSONBytes(t, map[string]any{"remoteId": rem.ID})); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("sync.run with nil Privacy = %v, want policyDenied", err)
	}
	if _, err := regBare.Invoke(ctx, owner, "sync.download", mustJSONBytes(t, map[string]any{"remoteId": rem.ID, "attachmentId": attID})); err == nil || errs.FromError(err).Code != errs.CodeUnavailable {
		t.Fatalf("sync.download with nil Pool = %v, want unavailable", err)
	}
}

type failingTokenStatusBackend struct {
	ops.SyncBackend
}

func (f failingTokenStatusBackend) RemoteTokenStatus(_ string) (string, error) {
	return "", errors.New("engine unavailable")
}

// TestSyncOps_FileURLAllowedOfflineAndEmptyTokenStatusUnavailable verifies:
//  1. A validated file:// local Git remote passes sync-remote.check and sync.run
//     even in offline mode without HTTP outbound approvals.
//  2. When RemoteTokenStatus returns ("", err), sync.get and sync-remote.list report
//     tokenStatus == "unavailable" rather than collapsing to "absent".
func TestSyncOps_FileURLAllowedOfflineAndEmptyTokenStatusUnavailable(t *testing.T) {
	ctx := context.Background()
	h := newSyncTestHarness(t, nil, nil)
	h.Privacy.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	owner := localOwnerCaller()
	owner.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline)

	fileURL := "file://" + filepath.ToSlash(filepath.Join(t.TempDir(), "local.git"))
	created, cErr := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		Kind: armsync.KindGit,
		URL:  fileURL,
	})
	if cErr != nil || created.Remote == nil {
		t.Fatalf("sync-remote.create file://: %v", cErr)
	}

	if _, chkErr := invokeOp[ops.SyncRemoteCheckOut](t, h.Reg, owner, "sync-remote.check", ops.SyncRemoteCheckIn{
		ID: created.Remote.ID,
	}); chkErr != nil {
		t.Fatalf("sync-remote.check file:// blocked offline: %v", chkErr)
	}

	if _, runErr := h.Reg.Invoke(ctx, owner, "sync.run", mustJSONBytes(t, map[string]any{
		"remoteId": created.Remote.ID,
	})); runErr != nil {
		t.Fatalf("sync.run file:// blocked offline: %v", runErr)
	}

	// #7: empty tokenStatus on error must map to "unavailable", never "absent".
	regErrTok := op.NewRegistry()
	if err := ops.RegisterSync(regErrTok, ops.SyncDeps{
		CommonDeps: ops.CommonDeps{
			DB:      h.DB,
			Privacy: h.Privacy,
		},
		Engine:         failingTokenStatusBackend{SyncBackend: h.Engine},
		Jobs:           h.Jobs,
		Approvals:      h.Device,
		LibraryID:      h.LibraryID,
		Pool:           h.Pool,
		FeatureEnabled: func() bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	listOut, lErr := invokeOp[ops.SyncRemoteListOut](t, regErrTok, owner, "sync-remote.list", ops.SyncRemoteListIn{})
	if lErr != nil || len(listOut.Items) != 1 {
		t.Fatalf("sync-remote.list: out=%+v err=%v", listOut, lErr)
	}
	if listOut.Items[0].TokenStatus != armsync.TokenStatusUnavailable {
		t.Fatalf("sync-remote.list tokenStatus = %q, want %q", listOut.Items[0].TokenStatus, armsync.TokenStatusUnavailable)
	}
	getOut, gErr := invokeOp[ops.SyncGetOut](t, regErrTok, owner, "sync.get", ops.SyncGetIn{})
	if gErr != nil || len(getOut.Remotes) != 1 {
		t.Fatalf("sync.get: out=%+v err=%v", getOut, gErr)
	}
	if getOut.Remotes[0].TokenStatus != armsync.TokenStatusUnavailable {
		t.Fatalf("sync.get tokenStatus = %q, want %q", getOut.Remotes[0].TokenStatus, armsync.TokenStatusUnavailable)
	}
}

func mustJSONBytes(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestSyncOps_RemoteDeleteWaitsForRemoteLock verifies that sync-remote.delete
// takes the same per-remote lock as Sync and DownloadAttachment, so a delete
// never overlaps an in-flight operation on that remote.
func TestSyncOps_RemoteDeleteWaitsForRemoteLock(t *testing.T) {
	ctx := context.Background()
	h := newSyncTestHarness(t, nil, nil)
	owner := localOwnerOnlineCaller()

	rem, err := h.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: "https://dav.example.com/lib", Enabled: true,
	}, "tok")
	if err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(h.DB.DataDir(), "sync", rem.ID)
	if err := os.MkdirAll(filepath.Join(stateDir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}

	unlock := h.Engine.LockRemote(rem.ID)
	done := make(chan *errs.Error, 1)
	go func() {
		_, dErr := invokeOp[ops.SyncRemoteDeleteOut](t, h.Reg, owner, "sync-remote.delete", ops.SyncRemoteDeleteIn{ID: rem.ID})
		done <- dErr
	}()
	select {
	case dErr := <-done:
		t.Fatalf("sync-remote.delete finished while the remote lock was held (err=%v)", dErr)
	case <-time.After(300 * time.Millisecond):
	}
	if _, gErr := h.Engine.GetRemote(ctx, rem.ID); gErr != nil {
		t.Fatalf("remote deleted while its lock was held: %v", gErr)
	}
	unlock()
	select {
	case dErr := <-done:
		if dErr != nil {
			t.Fatalf("sync-remote.delete after unlock: %v", dErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sync-remote.delete did not finish after the lock was released")
	}
	if _, gErr := h.Engine.GetRemote(ctx, rem.ID); !errors.Is(gErr, armsync.ErrRemoteNotFound) {
		t.Fatalf("remote still present after delete: %v", gErr)
	}
	if _, sErr := os.Stat(stateDir); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("local state of the deleted remote was kept: %v", sErr)
	}
}

func TestSyncOps_DynamicEngineResolver(t *testing.T) {
	h := newSyncTestHarness(t, nil, nil)
	owner := localOwnerOnlineCaller()

	var calls atomic.Int32
	regOK := op.NewRegistry()
	if err := ops.RegisterSync(regOK, ops.SyncDeps{
		CommonDeps: ops.CommonDeps{DB: h.DB, Privacy: h.Privacy, Events: h.Bus},
		GetEngine: func(_ context.Context) (ops.SyncBackend, error) {
			calls.Add(1)
			return h.Engine, nil
		},
		FeatureEnabled: func() bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := invokeOp[ops.SyncRemoteListOut](t, regOK, owner, "sync-remote.list", ops.SyncRemoteListIn{}); err != nil {
		t.Fatalf("sync-remote.list via GetEngine: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("GetEngine calls = %d, want 1", calls.Load())
	}

	regErr := op.NewRegistry()
	if err := ops.RegisterSync(regErr, ops.SyncDeps{
		GetEngine: func(_ context.Context) (ops.SyncBackend, error) {
			return nil, errs.New(errs.CodeUnavailable, "lazy engine unavailable")
		},
		FeatureEnabled: func() bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := invokeOp[ops.SyncRemoteListOut](t, regErr, owner, "sync-remote.list", ops.SyncRemoteListIn{}); err == nil || err.Code != errs.CodeUnavailable {
		t.Fatalf("sync-remote.list with failing GetEngine = %v, want CodeUnavailable", err)
	}
}

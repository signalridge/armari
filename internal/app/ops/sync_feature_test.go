package ops_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

type syncJobsWithList struct {
	*syncFakeJobs
	listed []model.Job
}

func (f *syncJobsWithList) ListJobs(_ context.Context, filter ops.JobListFilter) ([]model.Job, model.JobStats, error) {
	var out []model.Job
	for _, j := range f.listed {
		if len(filter.Kinds) > 0 && j.Kind != filter.Kinds[0] {
			continue
		}
		out = append(out, j)
	}
	return out, model.JobStats{}, nil
}

func TestSyncOps_FeatureFlagOffDeniesAll10OpsNeverProbesGitAndAppCapability(t *testing.T) {
	// 1. Env var defaults to off and flips on when ARMARI_FEATURE_REMOTE_SYNC=1.
	t.Setenv(ops.EnvFeatureRemoteSync, "")
	if ops.RemoteSyncFeatureEnabled() {
		t.Fatal("expected RemoteSyncFeatureEnabled() == false by default")
	}
	regApp := op.NewRegistry()
	if err := ops.RegisterApp(regApp, ops.AppDeps{
		RemoteSyncFn: ops.RemoteSyncFeatureEnabled,
	}); err != nil {
		t.Fatal(err)
	}
	owner := localOwnerOnlineCaller()
	appOff, err := invokeOp[ops.AppGetOut](t, regApp, owner, "app.get", ops.AppGetIn{})
	if err != nil {
		t.Fatalf("app.get(flag off): %v", err)
	}
	if appOff.Capabilities.RemoteSync {
		t.Fatal("expected app.get capabilities.remoteSync == false when flag is off")
	}

	t.Setenv(ops.EnvFeatureRemoteSync, "1")
	if !ops.RemoteSyncFeatureEnabled() {
		t.Fatal("expected RemoteSyncFeatureEnabled() == true when env=1")
	}
	appOn, err := invokeOp[ops.AppGetOut](t, regApp, owner, "app.get", ops.AppGetIn{})
	if err != nil {
		t.Fatalf("app.get(flag on): %v", err)
	}
	if !appOn.Capabilities.RemoteSync {
		t.Fatal("expected app.get capabilities.remoteSync == true when env=1")
	}
	t.Setenv(ops.EnvFeatureRemoteSync, "")

	// 2. When FeatureEnabled() is false, ALL 10 sync ops return policyDenied and NEVER probe git/git-lfs.
	h := newSyncTestHarness(t, nil, nil)
	var flagOn atomic.Bool
	var probeCalls atomic.Int32
	listJobs := &syncJobsWithList{
		syncFakeJobs: h.Jobs,
		listed: []model.Job{{
			ID:     "job-sync-running-1",
			Kind:   pipeline.KindSync,
			Status: model.JobRunning,
			Progress: &model.JobProgress{
				Current: 2,
				Total:   5,
				Message: "pushing changes",
			},
			CreatedAt: time.Now().UTC().UnixMilli(),
		}},
	}
	reg := op.NewRegistry()
	if err := ops.RegisterSync(reg, ops.SyncDeps{
		CommonDeps: ops.CommonDeps{
			DB:      h.DB,
			Privacy: h.Privacy,
			Events:  h.Bus,
		},
		Engine:         h.Engine,
		Jobs:           listJobs,
		Approvals:      h.Device,
		LibraryID:      h.LibraryID,
		Pool:           h.Pool,
		FeatureEnabled: func() bool { return flagOn.Load() },
		ProbeTools: func(_ context.Context) armsync.ToolStatus {
			probeCalls.Add(1)
			return armsync.ToolStatus{
				GitAvailable: true,
				GitVersion:   "git version 2.47.0",
				LFSAvailable: false,
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		input string
	}{
		{"sync.get", `{"probeTools":true}`},
		{"sync.run", `{}`},
		{"sync.download", `{"attachmentId":"att-1"}`},
		{"sync-remote.list", `{}`},
		{"sync-remote.create", `{"kind":"git","url":"https://github.com/alice/lib.git"}`},
		{"sync-remote.update", `{"id":"r1","expectedRevision":1,"enabled":true}`},
		{"sync-remote.delete", `{"id":"r1"}`},
		{"sync-remote.check", `{"url":"https://github.com/alice/lib.git"}`},
		{"sync-conflict.list", `{}`},
		{"sync-conflict.resolve", `{"id":1,"choice":"kept"}`},
	} {
		_, invErr := reg.Invoke(context.Background(), owner, tc.name, []byte(tc.input))
		if invErr == nil || errs.FromError(invErr).Code != errs.CodePolicyDenied {
			t.Fatalf("flag-off %s: got %v, want policyDenied", tc.name, invErr)
		}
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("expected zero git probes while feature flag is off, calls=%d", probeCalls.Load())
	}

	// 3. Once FeatureEnabled() is true, sync.get succeeds, returns ActiveJob, and probes once when probeTools=true.
	flagOn.Store(true)
	outOn, err := invokeOp[ops.SyncGetOut](t, reg, owner, "sync.get", ops.SyncGetIn{ProbeTools: true})
	if err != nil {
		t.Fatalf("sync.get(flag on, probeTools=true): %v", err)
	}
	if probeCalls.Load() != 1 || outOn.Tools == nil || !outOn.Tools.GitAvailable || outOn.Tools.LFSAvailable {
		t.Fatalf("expected 1 git probe with git=true lfs=false, calls=%d tools=%+v", probeCalls.Load(), outOn.Tools)
	}
	if outOn.ActiveJob == nil || outOn.ActiveJob.JobID != "job-sync-running-1" || outOn.ActiveJob.Progress == nil || outOn.ActiveJob.Progress.Current != 2 {
		t.Fatalf("expected active sync job progress in sync.get, got %+v", outOn.ActiveJob)
	}
}

func TestSyncOps_CredentialRedactionAndValidationAndIntervalBounds(t *testing.T) {
	ctx := context.Background()
	h := newSyncTestHarness(t, nil, nil)
	owner := localOwnerOnlineCaller()

	// malformed URLs with embedded credentials MUST NEVER echo the token in errors or JSON.
	secret := "SUPER_SECRET_TOKEN_MF2_999"
	malformedCredURLs := []string{
		"https://alice:" + secret + "@github.com:badport/alice/repo.git",
		"https://alice:" + secret + "%zz@github.com/alice/repo.git",
		"https://alice:" + secret + "@github.com/alice/repo\x7f.git",
		"https://alice:" + secret + "@dav.example.com/dav?token=" + secret,
	}
	for _, badURL := range malformedCredURLs {
		for _, opName := range []string{"sync-remote.create", "sync-remote.check"} {
			payload := map[string]any{"url": badURL}
			if opName == "sync-remote.create" {
				payload["kind"] = "git"
			}
			res, invErr := h.Reg.Invoke(ctx, owner, opName, mustJSONBytes(t, payload))
			if invErr == nil || errs.FromError(invErr).Code != errs.CodeInvalidArgument {
				t.Fatalf("%s(%q): got err=%v, want invalidArgument", opName, badURL, invErr)
			}
			if strings.Contains(invErr.Error(), secret) || strings.Contains(string(res.JSON), secret) {
				t.Fatalf("credential leaked by %s: err=%v json=%s", opName, invErr, res.JSON)
			}
		}
	}

	// per-kind URL validation (no file:// for webdav, no traversal, no query/fragment, HF invalidArgument).
	badCreateCases := []struct {
		name string
		in   ops.SyncRemoteCreateIn
	}{
		{
			name: "webdav_file_scheme",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindWebDAV, URL: "file:///tmp/not-a-webdav"},
		},
		{
			name: "webdav_dotdot_traversal",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/dav/userA/../../admin"},
		},
		{
			name: "webdav_encoded_dotdot_traversal",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/dav/%2e%2e/admin"},
		},
		{
			name: "webdav_query_string",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/dav?tenant=1"},
		},
		{
			name: "webdav_fragment",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/dav#frag"},
		},
		{
			name: "git_ssh_scheme",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindGit, URL: "ssh://git@github.com/alice/lib.git"},
		},
		{
			name: "git_query_string",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindGit, URL: "https://github.com/alice/lib.git?foo=bar"},
		},
		{
			name: "hf_slash_in_user",
			in:   ops.SyncRemoteCreateIn{Kind: ops.KindHuggingFace, HuggingFaceUser: "alice/bob", HuggingFaceRepo: "papers"},
		},
		{
			name: "hf_dotdot_user",
			in:   ops.SyncRemoteCreateIn{Kind: ops.KindHuggingFace, HuggingFaceUser: "..", HuggingFaceRepo: "papers"},
		},
		{
			name: "hf_dotdot_repo",
			in:   ops.SyncRemoteCreateIn{Kind: ops.KindHuggingFace, HuggingFaceUser: "alice", HuggingFaceRepo: ".."},
		},
		{
			name: "hf_root_non_dataset_url",
			in:   ops.SyncRemoteCreateIn{Kind: ops.KindHuggingFace, URL: "https://huggingface.co/"},
		},
		{
			name: "hf_model_not_dataset_url",
			in:   ops.SyncRemoteCreateIn{Kind: ops.KindHuggingFace, URL: "https://huggingface.co/alice/model-repo"},
		},
		{
			name: "nit1_interval_overflow",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/armari", AutoSyncIntervalMinutes: 200000000},
		},
		{
			name: "nit1_interval_above_max",
			in:   ops.SyncRemoteCreateIn{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/armari", AutoSyncIntervalMinutes: armsync.MaxAutoSyncIntervalMinutes + 1},
		},
	}
	for _, tc := range badCreateCases {
		if _, err := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", tc.in); err == nil || err.Code != errs.CodeInvalidArgument {
			t.Fatalf("%s: got %v, want invalidArgument", tc.name, err)
		}
	}

	// max valid interval (43200) succeeds on create; update rejects > 43200.
	created, err := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		Kind:                    armsync.KindWebDAV,
		URL:                     "https://dav.example.com/armari",
		AutoSyncIntervalMinutes: armsync.MaxAutoSyncIntervalMinutes,
	})
	if err != nil || created.Remote == nil {
		t.Fatalf("create max valid interval: %v", err)
	}
	if _, uErr := h.Reg.Invoke(ctx, owner, "sync-remote.update", mustJSONBytes(t, map[string]any{
		"id":                      created.Remote.ID,
		"expectedRevision":        created.Remote.Revision,
		"autoSyncIntervalMinutes": 200000000,
	})); uErr == nil || errs.FromError(uErr).Code != errs.CodeInvalidArgument {
		t.Fatalf("update overflow interval = %v, want invalidArgument", uErr)
	}
}

// TestSyncOps_SchemelessCredentialInputsNeverEchoed covers the regression: scheme-less
// "TOKEN:x-oauth-basic@host/path" and "TOKEN@host/path" parse with the token as
// the URL "scheme" and must never be echoed (any case) by create/update/check.
func TestSyncOps_SchemelessCredentialInputsNeverEchoed(t *testing.T) {
	ctx := context.Background()
	h := newSyncTestHarness(t, nil, nil)
	owner := localOwnerOnlineCaller()
	const secret = "S3CR3T-TOKEN-XYZ"
	inputs := []string{
		strings.ToLower(secret) + ":x-oauth-basic@github.com/alice/r.git",
		secret + ":x-oauth-basic@github.com/alice/r.git",
		secret + "@github.com/alice/r.git",
		strings.ToLower(secret) + "@github.com/alice/r.git",
		"https://dav.example.com/r;token=" + secret,
	}
	created, err := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		Kind: armsync.KindWebDAV,
		URL:  "https://dav.example.com/armari",
	})
	if err != nil || created.Remote == nil {
		t.Fatalf("create baseline remote: %v", err)
	}
	for _, in := range inputs {
		for _, kind := range []string{"git", "webdav"} {
			calls := map[string]map[string]any{
				"sync-remote.create": {"kind": kind, "url": in},
				"sync-remote.update": {"id": created.Remote.ID, "expectedRevision": created.Remote.Revision, "url": in},
				"sync-remote.check":  {"kind": kind, "url": in},
			}
			for opName, payload := range calls {
				res, invErr := h.Reg.Invoke(ctx, owner, opName, mustJSONBytes(t, payload))
				if invErr == nil || errs.FromError(invErr).Code != errs.CodeInvalidArgument {
					t.Fatalf("%s(%q): got err=%v, want invalidArgument", opName, in, invErr)
				}
				all := strings.ToLower(invErr.Error() + string(res.JSON))
				if strings.Contains(all, strings.ToLower(secret)) {
					t.Fatalf("credential leaked by %s(%q): err=%v json=%s", opName, in, invErr, res.JSON)
				}
			}
		}
	}
}

func TestSyncOps_HuggingFaceKindTokenOverrideAndUncheckedVisibility(t *testing.T) {
	ctx := context.Background()
	var seenAuth atomic.Value
	visSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/datasets/researcher/papers-ds" {
			_, _ = w.Write([]byte(`{"id":"researcher/papers-ds","private":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer visSrv.Close()

	vc := &armsync.HTTPVisibilityChecker{
		Client:          visSrv.Client(),
		GitHubAPIBase:   visSrv.URL,
		HuggingFaceBase: visSrv.URL,
	}
	h := newSyncTestHarness(t, vc, visSrv.Client())
	owner := localOwnerOnlineCaller()
	if _, err := h.Device.ApproveOutbound(ctx, h.LibraryID, device.PurposeSync, "https://huggingface.co"); err != nil {
		t.Fatal(err)
	}

	// Non-HF URL rejected when kind="huggingface".
	if _, err := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		Kind: ops.KindHuggingFace,
		URL:  "https://github.com/alice/repo.git",
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("huggingface kind with non-HF URL = %v, want invalidArgument", err)
	}

	// Check visibility with write-only token override before creating remote.
	secretTok := "hf_check_override_secret_999"
	chkRes, invErr := h.Reg.Invoke(ctx, owner, "sync-remote.check", mustJSONBytes(t, map[string]any{
		"huggingFaceUser": "researcher",
		"huggingFaceRepo": "papers-ds",
		"token":           secretTok,
	}))
	if invErr != nil {
		t.Fatalf("sync-remote.check(token override): %v", invErr)
	}
	if strings.Contains(string(chkRes.JSON), secretTok) {
		t.Fatalf("sync-remote.check leaked token in JSON: %s", chkRes.JSON)
	}
	if gotAuth, _ := seenAuth.Load().(string); gotAuth != "Bearer "+secretTok {
		t.Fatalf("visibility checker auth header = %q, want Bearer token", gotAuth)
	}
	var chkOut ops.SyncRemoteCheckOut
	if err := json.Unmarshal(chkRes.JSON, &chkOut); err != nil {
		t.Fatal(err)
	}
	if chkOut.Visibility != "private" || !chkOut.IsHuggingFace {
		t.Fatalf("unexpected HF check output: %+v", chkOut)
	}

	// Create remote with kind="huggingface" normalizes to kind="git", defaults visibility to "unchecked".
	created, cErr := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		Kind:            ops.KindHuggingFace,
		HuggingFaceUser: "researcher",
		HuggingFaceRepo: "papers-ds",
		Token:           secretTok,
	})
	if cErr != nil || created.Remote == nil {
		t.Fatalf("sync-remote.create(huggingface): %v", cErr)
	}
	if created.Remote.Kind != armsync.KindGit || !created.Remote.IsHuggingFace || created.Remote.Visibility != "unchecked" || created.Remote.URL != "https://huggingface.co/datasets/researcher/papers-ds" || created.Remote.IncludePrivate || created.Remote.AutoSyncIntervalMinutes != 0 {
		t.Fatalf("unexpected HF remote: %+v", created.Remote)
	}

	// confirmedNotPublic does not falsely mark a known-API host (HF) as "private",
	// whereas a self-hosted host marks as "private" when confirmedNotPublic=true.
	updRes, uErr := h.Reg.Invoke(ctx, owner, "sync-remote.update", mustJSONBytes(t, map[string]any{
		"id":                 created.Remote.ID,
		"expectedRevision":   created.Remote.Revision,
		"confirmedNotPublic": true,
	}))
	if uErr != nil {
		t.Fatalf("update HF confirmedNotPublic: %v", uErr)
	}
	var updOut ops.SyncRemoteWriteOut
	if err := json.Unmarshal(updRes.JSON, &updOut); err != nil {
		t.Fatal(err)
	}
	if updOut.Remote.Visibility != "unchecked" {
		t.Fatalf("HF visibility with confirmedNotPublic = %q, want unchecked", updOut.Remote.Visibility)
	}

	selfHosted, sErr := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		Kind:               armsync.KindGit,
		URL:                "https://git.internal.example/team/papers.git",
		ConfirmedNotPublic: true,
	})
	if sErr != nil || selfHosted.Remote == nil || selfHosted.Remote.Visibility != "private" {
		t.Fatalf("self-hosted confirmedNotPublic remote = %+v, err=%v", selfHosted.Remote, sErr)
	}

	var leakedRows int
	if err := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM remotes WHERE url LIKE ? OR options LIKE ?`, "%"+secretTok+"%", "%"+secretTok+"%").Scan(&leakedRows); err != nil || leakedRows != 0 {
		t.Fatalf("token leaked into remotes table: count=%d err=%v", leakedRows, err)
	}
}

func TestSyncOps_BoundedConflictsAndCountAndPagination(t *testing.T) {
	ctx := context.Background()
	h := newSyncTestHarness(t, nil, nil)
	owner := localOwnerOnlineCaller()

	rem, err := h.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     "https://dav.example.com/scale",
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	// Seed 2,000 unresolved note conflicts (~2 KB per kept/discarded payload).
	const totalConflicts = 2000
	bigVal := `"` + strings.Repeat("x", 2000) + `"`
	now := time.Now().UTC().UnixMilli()
	if err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'note', ?, 'body_md', ?, ?, 'laptop-b', ?)
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := range totalConflicts {
			if _, err := stmt.ExecContext(ctx, rem.ID, fmt.Sprintf("note-%04d", i), bigVal, bigVal, now+int64(i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Default status-bar sync.get({}) returns exact COUNT(*) with 0 conflict payloads (< 16 KB, NOT 8+ MiB).
	pollRes, pollErr := h.Reg.Invoke(ctx, owner, "sync.get", []byte(`{}`))
	if pollErr != nil {
		t.Fatalf("sync.get({}): %v", pollErr)
	}
	if len(pollRes.JSON) > 16*1024 {
		t.Fatalf("sync.get({}) payload too large for status polling: %d bytes", len(pollRes.JSON))
	}
	var pollOut ops.SyncGetOut
	if err := json.Unmarshal(pollRes.JSON, &pollOut); err != nil {
		t.Fatal(err)
	}
	if pollOut.UnresolvedConflicts != totalConflicts || len(pollOut.Conflicts) != 0 || !pollOut.HasMoreConflicts {
		t.Fatalf("sync.get({}) = unresolved=%d len=%d hasMore=%v", pollOut.UnresolvedConflicts, len(pollOut.Conflicts), pollOut.HasMoreConflicts)
	}

	// 2. sync.get({ includeConflicts: true, conflictLimit: 50 }) returns capped page + cursor.
	pageOut, pageErr := invokeOp[ops.SyncGetOut](t, h.Reg, owner, "sync.get", ops.SyncGetIn{
		IncludeConflicts: true,
		ConflictLimit:    50,
	})
	if pageErr != nil {
		t.Fatalf("sync.get(includeConflicts): %v", pageErr)
	}
	if pageOut.UnresolvedConflicts != totalConflicts || len(pageOut.Conflicts) != 50 || !pageOut.HasMoreConflicts || pageOut.NextConflictCursor == "" {
		t.Fatalf("unexpected sync.get bounded conflicts: unresolved=%d len=%d hasMore=%v cursor=%q", pageOut.UnresolvedConflicts, len(pageOut.Conflicts), pageOut.HasMoreConflicts, pageOut.NextConflictCursor)
	}

	// 3. sync-conflict.list paginates cleanly with cursor + limit (default capped at 200).
	p1, p1Err := invokeOp[ops.SyncConflictListOut](t, h.Reg, owner, "sync-conflict.list", ops.SyncConflictListIn{
		Limit: 500, // exceeds max 200 -> clamped to 200
	})
	if p1Err != nil {
		t.Fatalf("sync-conflict.list p1: %v", p1Err)
	}
	if len(p1.Items) != armsync.MaxConflictPageLimit || p1.Total != totalConflicts || !p1.HasMore || p1.NextCursor == "" {
		t.Fatalf("unexpected p1: len=%d total=%d hasMore=%v cursor=%q", len(p1.Items), p1.Total, p1.HasMore, p1.NextCursor)
	}
	p2, p2Err := invokeOp[ops.SyncConflictListOut](t, h.Reg, owner, "sync-conflict.list", ops.SyncConflictListIn{
		Cursor: p1.NextCursor,
		Limit:  50,
	})
	if p2Err != nil {
		t.Fatalf("sync-conflict.list p2: %v", p2Err)
	}
	if len(p2.Items) != 50 || p2.Items[0].ID <= p1.Items[len(p1.Items)-1].ID {
		t.Fatalf("unexpected p2 keyset progression: first=%d prevLast=%d", p2.Items[0].ID, p1.Items[len(p1.Items)-1].ID)
	}
}

func TestSyncOps_LocalBareGitRepoLifecycleAndPrivateGate(t *testing.T) {
	ctx := context.Background()
	h := newSyncTestHarness(t, nil, nil)
	owner := localOwnerOnlineCaller()

	// Create an isolated bare git repository on disk (no network, no user git config).
	tools := gitremote.ProbeTools(ctx)
	if !tools.GitAvailable {
		t.Skip("git binary not available in test environment")
	}
	emptyCfg := filepath.Join(t.TempDir(), "empty-gitconfig")
	if err := os.WriteFile(emptyCfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bareDir := filepath.Join(t.TempDir(), "bare.git")
	initCmd := exec.CommandContext(ctx, "git", "init", "--bare", bareDir)
	initCmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+emptyCfg)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}

	fileURL := "file://" + filepath.ToSlash(bareDir)
	created, cErr := invokeOp[ops.SyncRemoteWriteOut](t, h.Reg, owner, "sync-remote.create", ops.SyncRemoteCreateIn{
		Kind:        armsync.KindGit,
		URL:         fileURL,
		Branch:      "main",
		OnDemandPDF: true,
	})
	if cErr != nil || created.Remote == nil {
		t.Fatalf("sync-remote.create(bare git): %v", cErr)
	}
	if created.Remote.IncludePrivate {
		t.Fatal("expected includePrivate default false")
	}

	// Seed one public paper and one private paper with remote attachments.
	now := time.Now().UTC().UnixMilli()
	pubPaperID := uuid.Must(uuid.NewV7()).String()
	privPaperID := uuid.Must(uuid.NewV7()).String()
	privAttID := uuid.Must(uuid.NewV7()).String()
	if err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Public Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, pubPaperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 2, 'ok', 'article', 'Private Paper', '', '', '', 0, 0, 1, 'unread', '{}', '{}', ?, ?)
		`, privPaperID, now, now); err != nil {
			return err
		}
		pdfBytes := []byte("%PDF-1.4\nprivate-body\n%%EOF\n")
		sum := sha256.Sum256(pdfBytes)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'remote', ?)
		`, privAttID, privPaperID, armsync.PaperRelDir(privPaperID)+"/secret.pdf", hex.EncodeToString(sum[:]), len(pdfBytes), now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Private paper download MUST be blocked when remote has includePrivate=false.
	if _, dlErr := invokeOp[ops.SyncDownloadOut](t, h.Reg, owner, "sync.download", ops.SyncDownloadIn{
		RemoteID:     created.Remote.ID,
		AttachmentID: privAttID,
	}); dlErr == nil || dlErr.Code != errs.CodePolicyDenied {
		t.Fatalf("sync.download private paper with includePrivate=false = %v, want policyDenied", dlErr)
	}

	// Run a real Engine.Sync against the local bare git repo when git-lfs is available.
	if tools.LFSAvailable {
		if _, err := h.Engine.Sync(ctx, created.Remote.ID); err != nil {
			t.Fatalf("Engine.Sync(bare git): %v", err)
		}
		getOut, gErr := invokeOp[ops.SyncGetOut](t, h.Reg, owner, "sync.get", ops.SyncGetIn{ProbeTools: true})
		if gErr != nil {
			t.Fatalf("sync.get after bare git sync: %v", gErr)
		}
		if getOut.LastSyncAt == nil || *getOut.LastSyncAt <= 0 {
			t.Fatalf("expected LastSyncAt populated after sync, got %+v", getOut.LastSyncAt)
		}
		if getOut.Storage == nil || getOut.Storage.PaperCount != 1 {
			t.Fatalf("expected Storage.PaperCount == 1 (excluding private paper), got %+v", getOut.Storage)
		}
	}

	// Delete the remote cleanly.
	delOut, dErr := invokeOp[ops.SyncRemoteDeleteOut](t, h.Reg, owner, "sync-remote.delete", ops.SyncRemoteDeleteIn{
		ID: created.Remote.ID,
	})
	if dErr != nil || !delOut.Deleted {
		t.Fatalf("sync-remote.delete = %+v, err=%v", delOut, dErr)
	}
}

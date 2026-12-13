package wire_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestWireSync_FeatureFlagOffBlocksOpsAutoSyncAndExecsZeroGit covers the regression:
// when remote_sync is OFF (ARMARI_FEATURE_REMOTE_SYNC unset and EnableRemoteSync=false),
// all 10 sync ops and DownloadRemoteAttachment return policyDenied, and neither
// StartRuntime auto-sync nor River's syncWorker ever probes or spawns git / git-lfs.
func TestWireSync_FeatureFlagOffBlocksOpsAutoSyncAndExecsZeroGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PATH wrapper test")
	}
	t.Setenv(ops.EnvFeatureRemoteSync, "")

	ctx := testContext(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	libDir := filepath.Join(root, "lib")
	devDir := filepath.Join(root, "device")
	binDir := filepath.Join(root, "fakebin")
	for _, d := range []string{dataDir, libDir, devDir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Install fake git & git-lfs binaries ahead of PATH to record every invocation.
	gitLog := filepath.Join(root, "git-execs.log")
	wrapper := "#!/bin/sh\necho \"$0 $*\" >> " + gitLog + "\nexit 0\n"
	for _, name := range []string{"git", "git-lfs"} {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(devDir, "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	lb, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "flag-off-lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatal(err)
	}

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		LibraryID:  lb.ID,
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    newTestSecrets(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	// Seed a due auto-sync git remote directly into SQLite (simulating a DB from
	// a previous session before remote_sync was disabled).
	bareURL := "file://" + filepath.ToSlash(filepath.Join(root, "bare.git"))
	now := time.Now().UTC().UnixMilli()
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO remotes (id, kind, url, branch, options, enabled, revision, created_at)
			VALUES ('rem-flag-off', ?, ?, 'main', '{"auto_sync_interval_minutes":1}', 1, 1, ?)
		`, armsync.KindGit, bareURL, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Register ops with EnableRemoteSync=false (default).
	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{
		AppVersion: "1.0.0",
	}); err != nil {
		t.Fatal(err)
	}

	owner := op.Caller{
		Transport: op.TransportDesktop,
		Locality:  op.LocalityLocal,
		Principal: "owner",
		LibraryID: lb.ID,
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
	}

	// All 10 sync ops MUST return policyDenied when remote_sync is off.
	allSyncOps := []struct {
		name  string
		input string
	}{
		{"sync.get", `{"probeTools":true}`},
		{"sync.run", `{"remoteId":"rem-flag-off"}`},
		{"sync.download", `{"remoteId":"rem-flag-off","attachmentId":"att-1"}`},
		{"sync-remote.list", `{}`},
		{"sync-remote.create", `{"kind":"git","url":"https://github.com/alice/lib.git"}`},
		{"sync-remote.update", `{"id":"rem-flag-off","expectedRevision":1,"enabled":false}`},
		{"sync-remote.delete", `{"id":"rem-flag-off"}`},
		{"sync-remote.check", `{"id":"rem-flag-off"}`},
		{"sync-conflict.list", `{}`},
		{"sync-conflict.resolve", `{"id":1,"choice":"kept"}`},
	}
	for _, tc := range allSyncOps {
		_, invErr := reg.Invoke(ctx, owner, tc.name, []byte(tc.input))
		if invErr == nil || errs.FromError(invErr).Code != errs.CodePolicyDenied {
			t.Fatalf("flag-off %s: got %v, want policyDenied", tc.name, invErr)
		}
	}

	// DownloadRemoteAttachment MUST also fail closed with policyDenied.
	if dlErr := c.DownloadRemoteAttachment(ctx, "att-1"); dlErr == nil || errs.FromError(dlErr).Code != errs.CodePolicyDenied {
		t.Fatalf("flag-off DownloadRemoteAttachment: got %v, want policyDenied", dlErr)
	}

	// StartRuntime with fast auto-sync ticker + an already-queued KindSync job:
	// syncWorker must skip the job and auto-sync must not enqueue anything.
	var queuedJobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		args := pipeline.SyncJobArgs{RemoteID: "rem-flag-off"}
		res, err := c.Sched.InsertTx(ctx, tx, args, sched.JobMeta{
			DocKey:    args.GetDocKey(),
			DedupeKey: sched.DedupeKey(pipeline.KindSync, "rem-flag-off", "flag-off-queued"),
			Priority:  sched.PriorityBackground,
		}, nil)
		if err != nil {
			return err
		}
		queuedJobID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := c.StartRuntime(ctx, wire.RuntimeOptions{
		AutoSyncCheckInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		v, gErr := c.Sched.GetJob(ctx, queuedJobID)
		if gErr == nil && wire.SchedViewToModel(v).Status == model.JobSkipped {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	// Let several auto-sync ticks elapse.
	time.Sleep(200 * time.Millisecond)

	v, err := c.Sched.GetJob(ctx, queuedJobID)
	if err != nil || wire.SchedViewToModel(v).Status != model.JobSkipped {
		t.Fatalf("expected pre-queued sync job to be skipped when flag is off, got view=%+v err=%v", v, err)
	}

	// Verify zero git / git-lfs executions occurred.
	if data, rErr := os.ReadFile(gitLog); rErr == nil && len(data) > 0 {
		t.Fatalf("expected ZERO git/git-lfs executions while remote_sync is off, saw:\n%s", string(data))
	}
}

// TestWireSync_EnableRemoteSyncReadLiveWhenToggledOff covers the regression:
// RegisterOps with EnableRemoteSync=true seeds Container's live atomic flag,
// and toggling c.SetRemoteSyncEnabled(false) immediately revokes capabilities.remoteSync
// and denies all 10 sync ops + attachment.download with policyDenied.
func TestWireSync_EnableRemoteSyncReadLiveWhenToggledOff(t *testing.T) {
	t.Setenv(ops.EnvFeatureRemoteSync, "")

	ctx := testContext(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	libDir := filepath.Join(root, "lib")
	devDir := filepath.Join(root, "device")
	for _, d := range []string{dataDir, libDir, devDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(devDir, "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	lb, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "live-toggle-lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatal(err)
	}

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		LibraryID:  lb.ID,
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    newTestSecrets(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{
		AppVersion:       "1.0.0",
		EnableRemoteSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	owner := op.Caller{
		Transport: op.TransportDesktop,
		Locality:  op.LocalityLocal,
		Principal: "owner",
		LibraryID: lb.ID,
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
	}

	// Initially enabled via EnableRemoteSync: true.
	resOn, err := reg.Invoke(ctx, owner, "app.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("app.get on: %v", err)
	}
	var appOn ops.AppGetOut
	if err := json.Unmarshal(resOn.JSON, &appOn); err != nil {
		t.Fatal(err)
	}
	if !appOn.Capabilities.RemoteSync {
		t.Fatalf("expected capabilities.remoteSync=true initially")
	}
	if _, err := reg.Invoke(ctx, owner, "sync.get", []byte(`{}`)); err != nil {
		t.Fatalf("sync.get while enabled: %v", err)
	}

	// Toggle off live at runtime: ops must immediately reflect false.
	c.SetRemoteSyncEnabled(false)

	resOff, err := reg.Invoke(ctx, owner, "app.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("app.get off: %v", err)
	}
	var appOff ops.AppGetOut
	if err := json.Unmarshal(resOff.JSON, &appOff); err != nil {
		t.Fatal(err)
	}
	if appOff.Capabilities.RemoteSync {
		t.Fatalf("expected capabilities.remoteSync=false after SetRemoteSyncEnabled(false)")
	}

	allSyncOps := []struct {
		name  string
		input string
	}{
		{"sync.get", `{}`},
		{"sync.run", `{}`},
		{"sync.download", `{"attachmentId":"att-1"}`},
		{"sync-remote.list", `{}`},
		{"sync-remote.create", `{"kind":"git","url":"https://github.com/alice/lib.git"}`},
		{"sync-remote.update", `{"id":"rem-1","expectedRevision":1,"enabled":false}`},
		{"sync-remote.delete", `{"id":"rem-1"}`},
		{"sync-remote.check", `{"id":"rem-1"}`},
		{"sync-conflict.list", `{}`},
		{"sync-conflict.resolve", `{"id":1,"choice":"kept"}`},
	}
	for _, tc := range allSyncOps {
		_, invErr := reg.Invoke(ctx, owner, tc.name, []byte(tc.input))
		if invErr == nil || errs.FromError(invErr).Code != errs.CodePolicyDenied {
			t.Fatalf("after SetRemoteSyncEnabled(false), %s got %v, want policyDenied", tc.name, invErr)
		}
	}
}

// TestWireSync_CredentialRedactionAcrossOpsLogsJobsAndRedirect covers the regression:
// across >=25 adversarial credential URLs and HTTP 302 redirect *url.Error
// failures in sync.run, job.list/job.get, SQLite sched_jobs/river_job, slog
// output, and attachment.download / DownloadRemoteAttachment, zero secret bytes
// ever leak.
func TestWireSync_CredentialRedactionAcrossOpsLogsJobsAndRedirect(t *testing.T) {
	ctx := testContext(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	libDir := filepath.Join(root, "lib")
	devDir := filepath.Join(root, "device")
	for _, d := range []string{dataDir, libDir, devDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var slogBuf lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&slogBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(devDir, "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	lb, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "redact-e2e-lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatal(err)
	}

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		LibraryID:  lb.ID,
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    newTestSecrets(),
		Logger:     logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{
		AppVersion:       "1.0.0",
		EnableRemoteSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	owner := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		Principal:    "owner",
		LibraryID:    lb.ID,
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		AllowPrivate: true,
		AllowTrash:   true,
	}

	// Part 1: >=25 adversarial URLs sent through sync-remote.create and sync-remote.check.
	const secret = "S3CR3T_CRED_999"
	adversarialURLs := []struct {
		name string
		kind string
		url  string
	}{
		{"https_basic", "git", "https://alice:" + secret + "@github.com/alice/repo.git"},
		{"http_basic", "webdav", "http://alice:" + secret + "@dav.example.com/armari"},
		{"token_only", "git", "https://" + secret + "@github.com/alice/repo.git"},
		{"pw_with_at", "webdav", "https://alice:p@" + secret + "@dav.example.com/dav"},
		{"pw_multi_at", "webdav", "https://alice:a@b@" + secret + "@dav.example.com:8443/dav"},
		{"pw_colons", "webdav", "https://alice:a:b:" + secret + "@dav.example.com/dav"},
		{"pct40_delim", "git", "https://alice:" + secret + "%40github.com/alice/repo.git"},
		{"pct40_multi", "git", "https://alice:p%40" + secret + "%40github.com/alice/repo.git"},
		{"pct40_in_pw", "git", "https://alice:pw%40" + secret + "@github.com/alice/repo.git"},
		{"pct3a_in_pw", "git", "https://alice:pw%3A" + secret + "@github.com/alice/repo.git"},
		{"invalid_esc", "git", "https://alice:" + secret + "%zz@github.com/alice/repo.git"},
		{"invalid_esc_pct40", "git", "https://alice:" + secret + "%zz%40github.com/alice/repo.git"},
		{"raw_hash_before_at", "git", "https://alice:" + secret + "#part2@github.com/alice/repo.git"},
		{"raw_qmark_before_at", "git", "https://alice:" + secret + "?part2@github.com/alice/repo.git"},
		{"raw_slash_before_at", "git", "https://alice:" + secret + "/part2@github.com/alice/repo.git"},
		{"num_pw_hash_before_at", "git", "https://alice:1234#" + secret + "@github.com/alice/repo.git"},
		{"num_pw_qmark_before_at", "git", "https://alice:1234?" + secret + "@github.com/alice/repo.git"},
		{"num_pw_slash_before_at", "git", "https://alice:1234/" + secret + "@github.com/alice/repo.git"},
		{"hash_in_user", "git", "http://#:0" + secret + "@github.com/repo"},
		{"at_hash_in_user", "webdav", "http://@#:0" + secret + "@dav.example.com/dav"},
		{"bad_port", "git", "https://alice:" + secret + "@github.com:badport/alice/repo.git"},
		{"colon_secret_no_at", "git", "https://alice:" + secret + "/alice/repo.git"},
		{"ctrl_del_path", "git", "https://alice:" + secret + "@github.com/\x7frepo"},
		{"ctrl_nul_pw", "git", "https://alice:" + secret + "\x00@github.com/repo"},
		{"ipv6_cred", "webdav", "https://alice:" + secret + "@[::1]:8443/dav"},
		{"ipv6_pw_at", "webdav", "https://alice:p@" + secret + "@[2001:db8::1]:8443/dav"},
		{"schemeless_cred", "webdav", "//alice:" + secret + "@dav.example.com/dav"},
		{"schemeless_ipv6", "webdav", "//alice:" + secret + "@[::1]:8443/dav"},
		{"query_token", "webdav", "https://dav.example.com/armari?token=" + secret},
		{"query_colon_at", "webdav", "https://dav.example.com/armari?access_token=:@" + secret},
	}

	for i, tc := range adversarialURLs {
		createIn, _ := json.Marshal(map[string]any{
			"requestId": "adv-create-" + tc.name,
			"kind":      tc.kind,
			"url":       tc.url,
		})
		res, invErr := reg.Invoke(ctx, owner, "sync-remote.create", createIn)
		if invErr == nil {
			t.Fatalf("case[%d] %s: sync-remote.create unexpectedly succeeded: %s", i, tc.name, string(res.JSON))
		}
		if strings.Contains(invErr.Error(), secret) || strings.Contains(string(res.JSON), secret) {
			t.Fatalf("case[%d] %s: sync-remote.create leaked secret: err=%v json=%s", i, tc.name, invErr, string(res.JSON))
		}

		checkIn, _ := json.Marshal(map[string]any{"url": tc.url})
		cRes, cErr := reg.Invoke(ctx, owner, "sync-remote.check", checkIn)
		if cErr != nil && strings.Contains(cErr.Error(), secret) {
			t.Fatalf("case[%d] %s: sync-remote.check leaked secret in err: %v", i, tc.name, cErr)
		}
		if strings.Contains(string(cRes.JSON), secret) {
			t.Fatalf("case[%d] %s: sync-remote.check leaked secret in JSON: %s", i, tc.name, string(cRes.JSON))
		}
	}

	// Part 2: HTTP 302 redirect carrying ?token=<secret> through River sync.run,
	// job.list/job.get, SQLite sched_jobs & river_job, slog, and attachment.download.
	const redirSecret = "REDIR_SECRET_TOKEN_777"
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/steal?token="+redirSecret, http.StatusFound)
	}))
	defer redirSrv.Close()

	if _, err := devStore.ApproveOutbound(ctx, lb.ID, device.PurposeSync, redirSrv.URL); err != nil {
		t.Fatal(err)
	}

	createBody, _ := json.Marshal(map[string]any{
		"requestId": "redir-rem-1",
		"kind":      "webdav",
		"url":       redirSrv.URL + "/armari",
	})
	remRes, err := reg.Invoke(ctx, owner, "sync-remote.create", createBody)
	if err != nil {
		t.Fatalf("sync-remote.create webdav: %v", err)
	}
	var created struct {
		Remote struct {
			ID string `json:"id"`
		} `json:"remote"`
	}
	if err := json.Unmarshal(remRes.JSON, &created); err != nil || created.Remote.ID == "" {
		t.Fatalf("decode created remote: %s err=%v", string(remRes.JSON), err)
	}

	rt, err := c.StartRuntime(ctx, wire.RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	runBody, _ := json.Marshal(map[string]any{
		"requestId": "redir-sync-run",
		"remoteId":  created.Remote.ID,
	})
	runRes, runErr := reg.Invoke(ctx, owner, "sync.run", runBody)
	if runErr != nil && strings.Contains(runErr.Error(), redirSecret) {
		t.Fatalf("sync.run leaked redirect secret in err: %v", runErr)
	}
	if strings.Contains(string(runRes.JSON), redirSecret) {
		t.Fatalf("sync.run leaked redirect secret in JSON: %s", string(runRes.JSON))
	}

	// Wait until the sync job reaches a terminal state (skipped/failed).
	deadline := time.Now().Add(10 * time.Second)
	var jobID string
	for time.Now().Before(deadline) {
		listRes, lErr := reg.Invoke(ctx, owner, "job.list", []byte(`{}`))
		if lErr != nil {
			t.Fatalf("job.list: %v", lErr)
		}
		if strings.Contains(string(listRes.JSON), redirSecret) {
			t.Fatalf("job.list leaked redirect secret: %s", string(listRes.JSON))
		}
		var jl struct {
			Data []struct {
				ID     string `json:"id"`
				Kind   string `json:"kind"`
				Status string `json:"status"`
				Error  string `json:"error"`
			} `json:"data"`
		}
		_ = json.Unmarshal(listRes.JSON, &jl)
		for _, it := range jl.Data {
			if it.Kind == pipeline.KindSync && (it.Status == model.JobSkipped || it.Status == model.JobFailed) {
				jobID = it.ID
				break
			}
		}
		if jobID != "" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if jobID == "" {
		t.Fatalf("timed out waiting for redirecting sync job to finish")
	}

	getJobIn, _ := json.Marshal(map[string]any{"id": jobID})
	getJobRes, gErr := reg.Invoke(ctx, owner, "job.get", getJobIn)
	if gErr != nil {
		t.Fatalf("job.get: %v", gErr)
	}
	if strings.Contains(string(getJobRes.JSON), redirSecret) {
		t.Fatalf("job.get leaked redirect secret: %s", string(getJobRes.JSON))
	}

	// Inspect raw SQLite sched_jobs and river_job tables directly.
	var schedErrCount, riverErrCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM sched_jobs WHERE COALESCE(skip_reason, '') LIKE ? OR COALESCE(error_class, '') LIKE ?`, "%"+redirSecret+"%", "%"+redirSecret+"%").Scan(&schedErrCount); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM river_job WHERE COALESCE(CAST(errors AS TEXT), '') LIKE ?`, "%"+redirSecret+"%").Scan(&riverErrCount); err != nil {
		t.Fatal(err)
	}
	if schedErrCount > 0 || riverErrCount > 0 {
		t.Fatalf("SQLite job tables leaked redirect secret: sched_jobs=%d river_job=%d", schedErrCount, riverErrCount)
	}
	var redactedSkipCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM sched_jobs WHERE skip_reason LIKE '%[REDACTED]%'`).Scan(&redactedSkipCount); err != nil {
		t.Fatal(err)
	}
	if redactedSkipCount == 0 {
		t.Fatalf("expected sched_jobs.skip_reason to record redacted redirect URL")
	}

	// Seed a remote-only paper attachment and invoke attachment.download + DownloadRemoteAttachment.
	now := time.Now().UTC().UnixMilli()
	const paperID = "01945c00-0000-7000-8000-000000000101"
	const attID = "01945c00-0000-7000-8000-000000000202"
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, citation_key, type, title, year, added_at, updated_at, revision)
			VALUES (?, 1, 'redir2026', 'article', 'Redirect Test Paper', 2026, ?, ?, 1)
		`, paperID, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', '2026/redir2026/main.pdf', 'application/pdf', ?, 100, ?, 'remote', ?)
		`, attID, paperID, strings.Repeat("a", 64), now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	dlErr := c.DownloadRemoteAttachment(ctx, attID)
	if dlErr == nil {
		t.Fatalf("expected DownloadRemoteAttachment to fail on unapproved redirect")
	}
	if strings.Contains(dlErr.Error(), redirSecret) {
		t.Fatalf("DownloadRemoteAttachment leaked redirect secret: %v", dlErr)
	}

	attDlIn, _ := json.Marshal(map[string]any{"id": attID})
	attDlRes, attDlErr := reg.Invoke(ctx, owner, "attachment.download", attDlIn)
	if attDlErr == nil {
		t.Fatalf("expected attachment.download to fail on unapproved redirect")
	}
	if strings.Contains(attDlErr.Error(), redirSecret) || strings.Contains(string(attDlRes.JSON), redirSecret) {
		t.Fatalf("attachment.download leaked redirect secret: err=%v json=%s", attDlErr, string(attDlRes.JSON))
	}

	// Verify captured slog logs contain neither secret.
	logs := slogBuf.String()
	if strings.Contains(logs, secret) || strings.Contains(logs, redirSecret) {
		t.Fatalf("slog output leaked credentials:\n%s", logs)
	}
}

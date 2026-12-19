package ops_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

type testSchedWorkers struct {
	Extract    func(context.Context, *river.Job[pipeline.ExtractJobArgs]) error
	SubRefresh func(context.Context, *river.Job[pipeline.SubscriptionRefreshJobArgs]) error
}

func newTestSchedBackend(t *testing.T, db *store.DB, start bool, custom ...testSchedWorkers) (*sched.Scheduler, *ops.SchedJobBackend) {
	t.Helper()
	ctx := context.Background()
	s, err := sched.Open(ctx, sched.Config{
		Writer:            db.Writer(),
		Reader:            db.Reader(),
		WithTx:            db.WithTx,
		FetchPollInterval: 5 * time.Millisecond,
		FetchCooldown:     2 * time.Millisecond,
		CoalesceWindow:    5 * time.Millisecond,
		TestOnly:          true,
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })

	var cw testSchedWorkers
	if len(custom) > 0 {
		cw = custom[0]
	}
	extractFn := cw.Extract
	if extractFn == nil {
		extractFn = func(context.Context, *river.Job[pipeline.ExtractJobArgs]) error { return nil }
	}
	subRefreshFn := cw.SubRefresh
	if subRefreshFn == nil {
		subRefreshFn = func(context.Context, *river.Job[pipeline.SubscriptionRefreshJobArgs]) error { return nil }
	}

	mustReg := func(err error) {
		if err != nil {
			t.Fatalf("sched.Register: %v", err)
		}
	}
	mustReg(sched.Register(s, river.WorkFunc(extractFn)))
	mustReg(sched.Register(s, river.WorkFunc(subRefreshFn)))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.IdentifyJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.ScrapeJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.FetchPDFJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.ParseBuiltinJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.ParseGROBIDJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.ParseLayoutJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.EmbedJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.CheckFilesJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.TrashPurgeJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.RebuildIndexJobArgs]) error { return nil })))
	mustReg(sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.RematchRefsJobArgs]) error { return nil })))

	if start {
		if err := s.Start(ctx); err != nil {
			t.Fatalf("s.Start: %v", err)
		}
	}
	return s, &ops.SchedJobBackend{Sched: s}
}

func TestJobAndRebuildOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	bus := event.NewBus(event.Options{})

	_, jb := newTestSchedBackend(t, seeded.DB, false)
	pubJob, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
		Kind:      model.JobExtract,
		PaperID:   seeded.Papers[0].Paper.ID,
		Payload:   json.RawMessage(`{}`),
		DedupeKey: "parse:" + seeded.Papers[0].Paper.ID,
	})
	if err != nil {
		t.Fatalf("enqueue public job: %v", err)
	}
	privJob, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
		Kind:      model.JobExtract,
		PaperID:   seeded.Papers[1].Paper.ID,
		Payload:   json.RawMessage(`{}`),
		DedupeKey: "parse:" + seeded.Papers[1].Paper.ID,
	})
	if err != nil {
		t.Fatalf("enqueue private job: %v", err)
	}

	reg := op.NewRegistry()
	if err := ops.RegisterJobs(reg, ops.JobDeps{
		Jobs:      jb,
		DB:        seeded.DB,
		Bus:       bus,
		ShortWait: 10 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RegisterJobs: %v", err)
	}

	owner := localOwnerCaller()
	remote := remoteReadCaller()

	// 1. Remote caller sees only public job; private job returns notFound.
	resListRemote, err := reg.Invoke(ctx, remote, "job.list", mustMarshal(t, ops.JobListIn{}))
	if err != nil {
		t.Fatalf("job.list remote: %v", err)
	}
	var listRemote ops.JobListOut
	if err := json.Unmarshal(resListRemote.JSON, &listRemote); err != nil {
		t.Fatalf("unmarshal JobListOut: %v", err)
	}
	if len(listRemote.Data) != 1 || listRemote.Data[0].ID != pubJob.ID {
		t.Fatalf("expected only public job for remote caller, got %+v", listRemote.Data)
	}
	if _, err := reg.Invoke(ctx, remote, "job.get", mustMarshal(t, ops.JobGetIn{ID: privJob.ID})); !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected CodeNotFound for remote private job.get, got %v", err)
	}

	// 2. Owner lists both, pauses/resumes queue, cancels, retries, waits.
	resListOwner, err := reg.Invoke(ctx, owner, "job.list", mustMarshal(t, ops.JobListIn{Page: op.Page{Limit: 1}}))
	if err != nil {
		t.Fatalf("job.list owner p1: %v", err)
	}
	var listOwner1 ops.JobListOut
	if err := json.Unmarshal(resListOwner.JSON, &listOwner1); err != nil {
		t.Fatalf("unmarshal owner p1: %v", err)
	}
	if len(listOwner1.Data) != 1 || !(listOwner1.NextCursor != "") {
		t.Fatalf("expected paginated job list p1, got %+v", listOwner1)
	}

	resPause, err := reg.Invoke(ctx, owner, "job.pause", mustMarshal(t, ops.JobPauseIn{}))
	if err != nil {
		t.Fatalf("job.pause: %v", err)
	}
	var pState ops.JobQueueStateOut
	_ = json.Unmarshal(resPause.JSON, &pState)
	if !pState.Paused {
		t.Fatalf("expected Paused=true")
	}
	if _, err := reg.Invoke(ctx, owner, "job.resume", mustMarshal(t, ops.JobResumeIn{})); err != nil {
		t.Fatalf("job.resume: %v", err)
	}

	// Cancel and wait returns completed=true immediately since canceled is terminal.
	resCancel, err := reg.Invoke(ctx, owner, "job.cancel", mustMarshal(t, ops.JobCancelIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "job-cancel-1"},
		ID:             pubJob.ID,
	}))
	if err != nil {
		t.Fatalf("job.cancel: %v", err)
	}
	var actCancel ops.JobActionOut
	_ = json.Unmarshal(resCancel.JSON, &actCancel)
	if actCancel.Job == nil || actCancel.Job.Status != model.JobCanceled {
		t.Fatalf("expected canceled job, got %+v", actCancel)
	}

	resWait, err := reg.Invoke(ctx, owner, "job.wait", mustMarshal(t, ops.JobWaitIn{ID: pubJob.ID, TimeoutMs: 100}))
	if err != nil {
		t.Fatalf("job.wait: %v", err)
	}
	var waitOut ops.JobWaitOut
	_ = json.Unmarshal(resWait.JSON, &waitOut)
	if !waitOut.Completed || waitOut.Job.Status != model.JobCanceled {
		t.Fatalf("expected completed=true for terminal job, got %+v", waitOut)
	}

	// Retry brings canceled job back to queued.
	resRetry, err := reg.Invoke(ctx, owner, "job.retry", mustMarshal(t, ops.JobRetryIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "job-retry-1"},
		ID:             pubJob.ID,
	}))
	if err != nil {
		t.Fatalf("job.retry: %v", err)
	}
	var retryOut ops.JobActionOut
	_ = json.Unmarshal(resRetry.JSON, &retryOut)
	if retryOut.Job == nil || retryOut.Job.Status != model.JobQueued {
		t.Fatalf("expected queued job after retry, got %+v", retryOut)
	}

	// 3. index.rebuild dryRun and async wait.
	resRebuildDry, err := reg.Invoke(ctx, owner, "index.rebuild", mustMarshal(t, ops.IndexRebuildIn{
		IdempotentMeta: ops.IdempotentMeta{DryRun: true},
		AllDerived:     true,
	}))
	if err != nil || !resRebuildDry.DryRun {
		t.Fatalf("index.rebuild dryRun: res=%+v err=%v", resRebuildDry, err)
	}

	resRebuild, err := reg.Invoke(ctx, owner, "index.rebuild", mustMarshal(t, ops.IndexRebuildIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "rebuild-1"},
		AllDerived:     true,
	}))
	if err != nil {
		t.Fatalf("index.rebuild: %v", err)
	}
	if !resRebuild.Accepted {
		t.Fatalf("expected Accepted=true when no runner finishes rebuild job within 10ms")
	}
	time.Sleep(40 * time.Millisecond)
}

type fakeServiceProber struct{}

func (fakeServiceProber) ProbeServices(_ context.Context) ([]model.ServiceStatusInfo, error) {
	return []model.ServiceStatusInfo{
		{Service: "llm", Enabled: true, Available: true, Loopback: true},
	}, nil
}

func TestSettingAndServiceOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	bus := event.NewBus(event.Options{})
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = cfgMgr.Close() }()

	reg := op.NewRegistry()
	if err := ops.RegisterSettings(reg, ops.SettingDeps{
		Config:     cfgMgr,
		DB:         seeded.DB,
		Prober:     fakeServiceProber{},
		Bus:        bus,
		LibraryDir: seeded.LibraryDir,
		DataDir:    filepath.Dir(seeded.LibraryDir),
		MCPConfigGen: func(opts ops.MCPClientGenOptions) []ops.MCPClientSnippetDTO {
			return []ops.MCPClientSnippetDTO{{
				Client:    "Claude Desktop",
				Transport: "stdio",
				Format:    "json",
				Content:   opts.BinaryPath + " mcp --data " + opts.DataDir,
			}}
		},
	}); err != nil {
		t.Fatalf("RegisterSettings: %v", err)
	}

	owner := localOwnerCaller()
	remote := remoteReadCaller()

	// 1. setting.list and setting.get
	resList, err := reg.Invoke(ctx, owner, "setting.list", mustMarshal(t, ops.SettingListIn{Section: "ui"}))
	if err != nil {
		t.Fatalf("setting.list: %v", err)
	}
	var slOut ops.SettingListOut
	_ = json.Unmarshal(resList.JSON, &slOut)
	if len(slOut.Items) == 0 {
		t.Fatalf("expected ui keys in setting.list")
	}

	resGet, err := reg.Invoke(ctx, owner, "setting.get", mustMarshal(t, ops.SettingGetIn{Key: "ui.theme"}))
	if err != nil {
		t.Fatalf("setting.get: %v", err)
	}
	var sgOut ops.SettingGetOut
	_ = json.Unmarshal(resGet.JSON, &sgOut)
	if sgOut.Path == "" {
		t.Fatalf("expected local caller to see config path")
	}

	// 2. Remote caller denied setting.get (HTTP LocalOnly)
	if _, err := reg.Invoke(ctx, remote, "setting.get", mustMarshal(t, ops.SettingGetIn{})); !errors.Is(err, errs.New(errs.CodeForbidden, "")) && !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected local-only rejection for remote setting.get, got %v", err)
	}

	// 3. setting.apply dryRun + commit + reload
	resApplyDry, err := reg.Invoke(ctx, owner, "setting.apply", mustMarshal(t, ops.SettingApplyIn{
		IdempotentMeta:   ops.IdempotentMeta{DryRun: true},
		Changes:          map[string]any{"ui.theme": "dark"},
		ExpectedRevision: sgOut.Revision,
	}))
	if err != nil || !resApplyDry.DryRun {
		t.Fatalf("setting.apply dryRun: %v", err)
	}

	resApply, err := reg.Invoke(ctx, owner, "setting.apply", mustMarshal(t, ops.SettingApplyIn{
		IdempotentMeta:   ops.IdempotentMeta{RequestID: "set-apply-1"},
		Changes:          map[string]any{"ui.theme": "dark"},
		ExpectedRevision: sgOut.Revision,
	}))
	if err != nil {
		t.Fatalf("setting.apply: %v", err)
	}
	var saOut ops.SettingApplyOut
	_ = json.Unmarshal(resApply.JSON, &saOut)
	if !saOut.Results["ui.theme"].Applied || saOut.Revision == sgOut.Revision {
		t.Fatalf("expected ui.theme applied with new revision, got %+v", saOut)
	}

	if _, err := reg.Invoke(ctx, owner, "setting.reload", mustMarshal(t, ops.SettingReloadIn{})); err != nil {
		t.Fatalf("setting.reload: %v", err)
	}

	// 4. library-setting.set / get
	if _, err := reg.Invoke(ctx, owner, "library-setting.set", mustMarshal(t, ops.LibrarySettingSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "lib-set-1"},
		Key:            "citekey_template",
		Value:          "{author}{year}-{title}",
	})); err != nil {
		t.Fatalf("library-setting.set: %v", err)
	}
	resLS, err := reg.Invoke(ctx, owner, "library-setting.get", mustMarshal(t, ops.LibrarySettingGetIn{Key: "citekey_template"}))
	if err != nil {
		t.Fatalf("library-setting.get: %v", err)
	}
	var lsOut ops.LibrarySettingGetOut
	_ = json.Unmarshal(resLS.JSON, &lsOut)
	if lsOut.Items["citekey_template"] != "{author}{year}-{title}" {
		t.Fatalf("expected citekey_template returned, got %+v", lsOut)
	}

	// 4b. library-setting.set / get for indexing.semantic_enabled (boolean)
	if _, err := reg.Invoke(ctx, owner, "library-setting.set", mustMarshal(t, ops.LibrarySettingSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "lib-set-sem-bad"},
		Key:            "indexing.semantic_enabled",
		Value:          "not-a-bool",
	})); err == nil {
		t.Fatalf("expected error for non-boolean indexing.semantic_enabled")
	}
	if _, err := reg.Invoke(ctx, owner, "library-setting.set", mustMarshal(t, ops.LibrarySettingSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "lib-set-sem-off"},
		Key:            "indexing.semantic_enabled",
		Value:          false,
	})); err != nil {
		t.Fatalf("library-setting.set indexing.semantic_enabled=false: %v", err)
	}
	resSem, err := reg.Invoke(ctx, owner, "library-setting.get", mustMarshal(t, ops.LibrarySettingGetIn{Key: "indexing.semantic_enabled"}))
	if err != nil {
		t.Fatalf("library-setting.get indexing.semantic_enabled: %v", err)
	}
	var semOut ops.LibrarySettingGetOut
	_ = json.Unmarshal(resSem.JSON, &semOut)
	if v, ok := semOut.Items["indexing.semantic_enabled"].(bool); !ok || v {
		t.Fatalf("expected indexing.semantic_enabled=false, got %#v", semOut.Items)
	}

	// 5. service.list, service.probe, mcp-client.list
	if _, err := reg.Invoke(ctx, remote, "service.list", mustMarshal(t, ops.ServiceListIn{})); err != nil {
		t.Fatalf("service.list: %v", err)
	}
	onlineRemote := remote
	onlineRemote.Scopes = op.NewScopes(op.ScopeRead, op.ScopeOnline)
	if _, err := reg.Invoke(ctx, onlineRemote, "service.probe", mustMarshal(t, ops.ServiceProbeIn{})); err != nil {
		t.Fatalf("service.probe: %v", err)
	}
	resMCP, err := reg.Invoke(ctx, owner, "mcp-client.list", mustMarshal(t, ops.MCPClientListIn{}))
	if err != nil {
		t.Fatalf("mcp-client.list: %v", err)
	}
	var mcpOut ops.MCPClientListOut
	_ = json.Unmarshal(resMCP.JSON, &mcpOut)
	if len(mcpOut.Items) != 1 || !strings.Contains(mcpOut.Items[0].Content, filepath.Dir(seeded.LibraryDir)) {
		t.Fatalf("expected MCP client snippet carrying data dir %s, got %+v", filepath.Dir(seeded.LibraryDir), mcpOut.Items)
	}
}

func TestSecretOps(t *testing.T) {
	ctx := context.Background()
	memStore := secret.NewStore(secret.NewMemoryBackend())

	reg := op.NewRegistry()
	if err := ops.RegisterSecret(reg, ops.SecretDeps{
		Secrets: memStore.Service(),
	}); err != nil {
		t.Fatalf("RegisterSecret: %v", err)
	}

	owner := localOwnerCaller()
	superSecret := "sk-super-secret-value-99999"

	// Set, get, list, rotate, delete — never echoes plaintext!
	resSet, err := reg.Invoke(ctx, owner, "secret.set", mustMarshal(t, ops.SecretSetIn{
		Slot:  secret.SlotLLMAPIKey,
		Value: superSecret,
	}))
	if err != nil {
		t.Fatalf("secret.set: %v", err)
	}
	if strings.Contains(string(resSet.JSON), superSecret) {
		t.Fatalf("secret.set leaked plaintext secret in response!")
	}

	resList, err := reg.Invoke(ctx, owner, "secret.list", mustMarshal(t, ops.SecretListIn{}))
	if err != nil {
		t.Fatalf("secret.list: %v", err)
	}
	if strings.Contains(string(resList.JSON), superSecret) {
		t.Fatalf("secret.list leaked plaintext secret!")
	}

	resGet, err := reg.Invoke(ctx, owner, "secret.get", mustMarshal(t, ops.SecretGetIn{Slot: secret.SlotLLMAPIKey}))
	if err != nil {
		t.Fatalf("secret.get: %v", err)
	}
	if strings.Contains(string(resGet.JSON), superSecret) {
		t.Fatalf("secret.get leaked plaintext secret in response!")
	}
	var st secret.SlotStatus
	_ = json.Unmarshal(resGet.JSON, &st)
	if st.Status != secret.StatusConfigured {
		t.Fatalf("expected configured status, got %+v", st)
	}

	resRot, err := reg.Invoke(ctx, owner, "secret.rotate", mustMarshal(t, ops.SecretRotateIn{
		Slot:     secret.SlotMCPHTTPToken,
		Generate: true,
	}))
	if err != nil {
		t.Fatalf("secret.rotate generate: %v", err)
	}
	var rotOut ops.SecretSetOut
	_ = json.Unmarshal(resRot.JSON, &rotOut)
	if rotOut.Status != secret.StatusConfigured {
		t.Fatalf("expected configured status after rotate, got %+v", rotOut)
	}

	if _, err := reg.Invoke(ctx, owner, "secret.delete", mustMarshal(t, ops.SecretDeleteIn{Slot: secret.SlotLLMAPIKey})); err != nil {
		t.Fatalf("secret.delete: %v", err)
	}
	resAfterDel, _ := reg.Invoke(ctx, owner, "secret.get", mustMarshal(t, ops.SecretGetIn{Slot: secret.SlotLLMAPIKey}))
	var stDel secret.SlotStatus
	_ = json.Unmarshal(resAfterDel.JSON, &stDel)
	if stDel.Status != secret.StatusAbsent {
		t.Fatalf("expected absent status after delete, got %+v", stDel)
	}
}

type fakeLocaleBackend struct {
	active  string
	lastTag string
}

func (f *fakeLocaleBackend) ActiveLanguage() string {
	if f.active != "" {
		return f.active
	}
	return "zh-Hans"
}
func (f *fakeLocaleBackend) ApplyLanguage(tag string) (string, error) {
	f.lastTag = tag
	f.active = tag
	return tag, nil
}
func (f *fakeLocaleBackend) SupportedLanguages() []ops.LocaleOptionView {
	return []ops.LocaleOptionView{{Tag: "zh-Hans", Label: "简体中文"}, {Tag: "en", Label: "English"}}
}

func TestPrivacyLocaleAndAppOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	bus := event.NewBus(event.Options{})

	tmpDir := t.TempDir()
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(tmpDir, "config.toml"), EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = cfgMgr.Close() }()

	devStore, err := device.Open(ctx, tmpDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer func() { _ = devStore.Close() }()

	lb, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "Default",
		LibraryUUID:   "default",
		DBPath:        filepath.Join(seeded.LibraryDir, "library.sqlite"),
		AttachmentDir: seeded.LibraryDir,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	locBackend := &fakeLocaleBackend{}

	reg := op.NewRegistry()
	if err := ops.RegisterPrivacy(reg, ops.PrivacyDeps{Config: cfgMgr, Device: devStore, Bus: bus}); err != nil {
		t.Fatalf("RegisterPrivacy: %v", err)
	}
	if err := ops.RegisterLocale(reg, ops.LocaleDeps{Config: cfgMgr, Locale: locBackend, Bus: bus}); err != nil {
		t.Fatalf("RegisterLocale: %v", err)
	}
	if err := ops.RegisterApp(reg, ops.AppDeps{
		Version:    "0.5.0-test",
		DataDir:    tmpDir,
		LibraryDir: seeded.LibraryDir,
		Config:     cfgMgr,
		HasQueue:   true,
	}); err != nil {
		t.Fatalf("RegisterApp: %v", err)
	}

	owner := localOwnerCaller()
	owner.LibraryID = lb.ID
	remote := remoteReadCaller()
	remote.LibraryID = lb.ID

	// 1. privacy.set & privacy.get + approvals grant/list/revoke
	resPSet, err := reg.Invoke(ctx, owner, "privacy.set", mustMarshal(t, ops.PrivacySetIn{
		LibraryID:          lb.ID,
		DefaultNetworkMode: op.PatchValue("identifiers_only"),
		LibraryNetworkMode: op.PatchValue("offline"),
	}))
	if err != nil {
		t.Fatalf("privacy.set: %v", err)
	}
	var pSetOut ops.PrivacySetOut
	_ = json.Unmarshal(resPSet.JSON, &pSetOut)
	if pSetOut.State.EffectiveMode != "offline" || pSetOut.State.DefaultNetworkMode != "identifiers_only" {
		t.Fatalf("unexpected privacy.set state: %+v", pSetOut.State)
	}

	resGrant, err := reg.Invoke(ctx, owner, "approval.grant", mustMarshal(t, ops.ApprovalGrantIn{
		LibraryID: lb.ID,
		Purpose:   "llm",
		TargetURL: "https://api.example.org/v1",
	}))
	if err != nil {
		t.Fatalf("approval.grant: %v", err)
	}
	var gOut ops.ApprovalGrantOut
	_ = json.Unmarshal(resGrant.JSON, &gOut)
	if gOut.Approval == nil || gOut.Approval.ID == "" {
		t.Fatalf("expected created approval, got %+v", gOut)
	}

	resAppList, err := reg.Invoke(ctx, owner, "approval.list", mustMarshal(t, ops.ApprovalListIn{LibraryID: lb.ID}))
	if err != nil {
		t.Fatalf("approval.list: %v", err)
	}
	var alOut ops.ApprovalListOut
	_ = json.Unmarshal(resAppList.JSON, &alOut)
	if len(alOut.Items) != 1 {
		t.Fatalf("expected 1 approval, got %+v", alOut.Items)
	}

	if _, err := reg.Invoke(ctx, owner, "approval.revoke", mustMarshal(t, ops.ApprovalRevokeIn{ApprovalID: gOut.Approval.ID})); err != nil {
		t.Fatalf("approval.revoke: %v", err)
	}

	// 1a. privacy.set and approval.* also resolve library names (not just UUID IDs) to canonical binding IDs.
	resNameSet, err := reg.Invoke(ctx, owner, "privacy.set", mustMarshal(t, ops.PrivacySetIn{
		LibraryID:          lb.Name,
		LibraryNetworkMode: op.PatchValue("identifiers_only"),
	}))
	if err != nil {
		t.Fatalf("privacy.set by library name %q: %v", lb.Name, err)
	}
	var nameSetOut ops.PrivacySetOut
	_ = json.Unmarshal(resNameSet.JSON, &nameSetOut)
	if nameSetOut.State.LibraryNetworkMode != string(device.NetworkIdentifiersOnly) {
		t.Fatalf("privacy.set by name state = %+v, want identifiers_only", nameSetOut.State)
	}
	resNameGrant, err := reg.Invoke(ctx, owner, "approval.grant", mustMarshal(t, ops.ApprovalGrantIn{
		LibraryID: lb.Name,
		Purpose:   "graph",
		TargetURL: "https://api.openalex.org",
	}))
	if err != nil {
		t.Fatalf("approval.grant by library name %q: %v", lb.Name, err)
	}
	var nameGrantOut ops.ApprovalGrantOut
	_ = json.Unmarshal(resNameGrant.JSON, &nameGrantOut)
	if nameGrantOut.Approval == nil || nameGrantOut.Approval.LibraryID != lb.ID {
		t.Fatalf("approval.grant by name returned %+v, want canonical LibraryID %q", nameGrantOut.Approval, lb.ID)
	}
	resNameList, err := reg.Invoke(ctx, owner, "approval.list", mustMarshal(t, ops.ApprovalListIn{LibraryID: lb.Name}))
	if err != nil {
		t.Fatalf("approval.list by library name %q: %v", lb.Name, err)
	}
	var nameListOut ops.ApprovalListOut
	_ = json.Unmarshal(resNameList.JSON, &nameListOut)
	if len(nameListOut.Items) != 1 || nameListOut.Items[0].ID != nameGrantOut.Approval.ID {
		t.Fatalf("approval.list by name = %+v, want [%s]", nameListOut.Items, nameGrantOut.Approval.ID)
	}
	resNameRevoke, err := reg.Invoke(ctx, owner, "approval.revoke", mustMarshal(t, ops.ApprovalRevokeIn{
		LibraryID: lb.Name,
		Purpose:   "graph",
		TargetURL: "https://api.openalex.org",
	}))
	if err != nil {
		t.Fatalf("approval.revoke by library name %q: %v", lb.Name, err)
	}
	var nameRevokeOut ops.ApprovalRevokeOut
	_ = json.Unmarshal(resNameRevoke.JSON, &nameRevokeOut)
	if !nameRevokeOut.Revoked {
		t.Fatalf("approval.revoke by name revoked=false, want true")
	}
	// Restore offline mode for subsequent assertion.
	if _, err := reg.Invoke(ctx, owner, "privacy.set", mustMarshal(t, ops.PrivacySetIn{
		LibraryID:          lb.ID,
		LibraryNetworkMode: op.PatchValue("offline"),
	})); err != nil {
		t.Fatalf("restore offline mode: %v", err)
	}

	// 1b. privacy.get directly reads configured privacy mode.
	resPGet, err := reg.Invoke(ctx, owner, "privacy.get", mustMarshal(t, ops.PrivacyGetIn{LibraryID: lb.ID}))
	if err != nil {
		t.Fatalf("privacy.get: %v", err)
	}
	var pGetOut ops.PrivacyGetOut
	_ = json.Unmarshal(resPGet.JSON, &pGetOut)
	if pGetOut.LibraryNetworkMode != string(device.NetworkOffline) || pGetOut.DefaultNetworkMode != "identifiers_only" {
		t.Fatalf("unexpected privacy.get out: %+v", pGetOut)
	}

	// 2. locale.get (following system) & locale.set
	resLocGet, err := reg.Invoke(ctx, owner, "locale.get", mustMarshal(t, ops.LocaleGetIn{}))
	if err != nil {
		t.Fatalf("locale.get: %v", err)
	}
	var locGetOut ops.LocaleStateOut
	_ = json.Unmarshal(resLocGet.JSON, &locGetOut)
	if locGetOut.Configured != "system" || locGetOut.Resolved != "zh-Hans" {
		t.Fatalf("expected system -> zh-Hans resolved on zh-Hans system, got %+v", locGetOut)
	}

	resLoc, err := reg.Invoke(ctx, owner, "locale.set", mustMarshal(t, ops.LocaleSetIn{Tag: "zh"}))
	if err != nil {
		t.Fatalf("locale.set: %v", err)
	}
	var locOut ops.LocaleStateOut
	_ = json.Unmarshal(resLoc.JSON, &locOut)
	if locOut.Configured != "zh-Hans" || locBackend.lastTag != "zh-Hans" {
		t.Fatalf("unexpected locale.set out: %+v backend=%s", locOut, locBackend.lastTag)
	}

	// 3. app.get local vs remote path redaction (M-A-08, M-R-10)
	resAppLocal, err := reg.Invoke(ctx, owner, "app.get", mustMarshal(t, ops.AppGetIn{}))
	if err != nil {
		t.Fatalf("app.get local: %v", err)
	}
	var appLocal ops.AppGetOut
	_ = json.Unmarshal(resAppLocal.JSON, &appLocal)
	if appLocal.DataDir == "" || appLocal.LibraryDir == "" || appLocal.ConfigPath == "" || !appLocal.Capabilities.CanExposePaths {
		t.Fatalf("expected local paths on app.get, got %+v", appLocal)
	}

	resAppRemote, err := reg.Invoke(ctx, remote, "app.get", mustMarshal(t, ops.AppGetIn{}))
	if err != nil {
		t.Fatalf("app.get remote: %v", err)
	}
	var appRemote ops.AppGetOut
	_ = json.Unmarshal(resAppRemote.JSON, &appRemote)
	if appRemote.DataDir != "" || appRemote.LibraryDir != "" || appRemote.ConfigPath != "" || appRemote.Capabilities.CanExposePaths {
		t.Fatalf("remote app.get must redact local paths, got %+v", appRemote)
	}
	if appLocal.License != "AGPL-3.0-or-later" || appRemote.License != "AGPL-3.0-or-later" {
		t.Fatalf("expected AGPL-3.0-or-later license in app.get, got local=%q remote=%q", appLocal.License, appRemote.License)
	}
	if appRemote.SourceURL != config.DefaultSourceURL {
		t.Fatalf("remote app.get sourceUrl = %q, want %q", appRemote.SourceURL, config.DefaultSourceURL)
	}

	// 4. notice.get returns license, sourceUrl, and notices (with fallback if empty).
	resNotice, err := reg.Invoke(ctx, remote, "notice.get", mustMarshal(t, ops.NoticeGetIn{}))
	if err != nil {
		t.Fatalf("notice.get: %v", err)
	}
	var noticeOut ops.NoticeGetOut
	if err := json.Unmarshal(resNotice.JSON, &noticeOut); err != nil {
		t.Fatalf("unmarshal notice.get: %v", err)
	}
	if noticeOut.License != "AGPL-3.0-or-later" || noticeOut.SourceURL != config.DefaultSourceURL || noticeOut.Notices == "" {
		t.Fatalf("unexpected notice.get out: %+v", noticeOut)
	}

	// 5. Updating runtime.source_url updates app.get and notice.get live.
	rev := cfgMgr.Snapshot().Revision
	if _, err := cfgMgr.Apply(ctx, map[string]any{"runtime.source_url": "https://fork.example.org/armari"}, rev); err != nil {
		t.Fatalf("cfgMgr.Apply runtime.source_url: %v", err)
	}
	resAppUpdated, err := reg.Invoke(ctx, remote, "app.get", mustMarshal(t, ops.AppGetIn{}))
	if err != nil {
		t.Fatalf("app.get after source_url update: %v", err)
	}
	var appUpdated ops.AppGetOut
	_ = json.Unmarshal(resAppUpdated.JSON, &appUpdated)
	if appUpdated.SourceURL != "https://fork.example.org/armari" {
		t.Fatalf("updated app.get sourceUrl = %q, want fork URL", appUpdated.SourceURL)
	}
}

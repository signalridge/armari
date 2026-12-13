package ops_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/testkit"
)

type fakeModelBackend struct {
	listOut      []ops.ModelInfoView
	indexOut     ops.EmbeddingIndexStatusView
	dlRes        ops.ModelDownloadResult
	dlErr        error
	lastForce    bool
	startCalls   int
	cancelOut    bool
	verifyRes    ops.ModelVerifyResult
	reindexCalls int
	reindexRes   ops.ModelReindexResult
}

func (f *fakeModelBackend) ListModels(_ context.Context, _ bool) ([]ops.ModelInfoView, ops.EmbeddingIndexStatusView, error) {
	return f.listOut, f.indexOut, nil
}

func (f *fakeModelBackend) StartModelDownload(_ context.Context, modelID string, force bool) (ops.ModelDownloadResult, error) {
	f.startCalls++
	f.lastForce = force
	if f.dlErr != nil {
		return ops.ModelDownloadResult{}, f.dlErr
	}
	res := f.dlRes
	if res.Model == "" {
		res.Model = modelID
	}
	return res, nil
}

func (f *fakeModelBackend) CancelModelDownload(modelID string) (string, bool, error) {
	return modelID, f.cancelOut, nil
}

func (f *fakeModelBackend) VerifyModel(_ context.Context, modelID string, _ bool, _ bool) (ops.ModelVerifyResult, error) {
	res := f.verifyRes
	if res.Model == "" {
		res.Model = modelID
	}
	return res, nil
}

func (f *fakeModelBackend) TriggerEmbeddingReindex(_ context.Context) (ops.ModelReindexResult, error) {
	f.reindexCalls++
	return f.reindexRes, nil
}

type fakeLLMTester struct {
	lastReq ops.LLMTestRequest
	res     ops.LLMTestResult
}

func (f *fakeLLMTester) TestLLMConnection(_ context.Context, req ops.LLMTestRequest) (ops.LLMTestResult, error) {
	f.lastReq = req
	return f.res, nil
}

func TestServiceListRemovesDuplicateAnthropicRowAndReflectsSecrets(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{
		ConfigPath: filepath.Join(t.TempDir(), "config.toml"),
		EventBus:   bus,
	})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = cfgMgr.Close() }()

	secStore := secret.NewStore(secret.NewMemoryBackend())
	if err := secStore.Set(ctx, secret.SlotAnthropicAPIKey, "sk-ant-never-echo-123"); err != nil {
		t.Fatalf("secret.Set: %v", err)
	}
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider":  "anthropic",
		"services.anthropic.url": "https://api.anthropic.com",
		"services.llm.model":     "claude-sonnet-4-5",
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("cfgMgr.Apply: %v", err)
	}

	reg := op.NewRegistry()
	if err := ops.RegisterSettings(reg, ops.SettingDeps{
		Config:  cfgMgr,
		DB:      seeded.DB,
		Secrets: secStore.Service(),
		Bus:     bus,
	}); err != nil {
		t.Fatalf("RegisterSettings: %v", err)
	}

	res, err := reg.Invoke(ctx, localOwnerCaller(), "service.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("service.list: %v", err)
	}
	if strings.Contains(string(res.JSON), "sk-ant-never-echo-123") {
		t.Fatalf("service.list leaked plaintext secret")
	}

	var out ops.ServiceListOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal ServiceListOut: %v", err)
	}

	llmCount := 0
	var llmView ops.ServiceInfoView
	for _, it := range out.Items {
		if it.Name == "anthropic" {
			t.Fatalf("duplicate anthropic service row should be removed, got %+v", out.Items)
		}
		if it.Kind == "llm" {
			llmCount++
			llmView = it
		}
	}
	if llmCount != 1 {
		t.Fatalf("expected exactly 1 llm row, got %d (%+v)", llmCount, out.Items)
	}
	if !llmView.Enabled || llmView.Provider != "anthropic" || !llmView.HasSecret {
		t.Fatalf("expected enabled anthropic llm row with hasSecret=true, got %+v", llmView)
	}
}

func TestModelAndLLMTestOpsContracts(t *testing.T) {
	ctx := context.Background()
	bus := event.NewBus(event.Options{})
	mb := &fakeModelBackend{
		listOut: []ops.ModelInfoView{
			{ID: "minishlab/potion-multilingual-128M", Profile: "fast", Kind: "embedding", Dimension: 256, TotalBytes: 530977962, Installed: true, Verified: true},
		},
		indexOut:   ops.EmbeddingIndexStatusView{ActiveModelID: "builtin:minishlab/potion-multilingual-128M"},
		dlRes:      ops.ModelDownloadResult{State: "checking", TotalBytes: 487352520, Downloading: true},
		cancelOut:  true,
		verifyRes:  ops.ModelVerifyResult{Installed: true, Verified: true, VerifiedFiles: 3, ExpectedFiles: 3},
		reindexRes: ops.ModelReindexResult{Enqueued: true, TargetModelID: "builtin:intfloat/multilingual-e5-small", PendingEmbedJobs: 4},
	}
	lt := &fakeLLMTester{
		res: ops.LLMTestResult{OK: true, Provider: "openai-compatible", Preset: "opencodego", LatencyMs: 42, HasSecret: true},
	}

	reg := op.NewRegistry()
	if err := ops.RegisterModels(reg, ops.ModelDeps{
		CommonDeps: ops.CommonDeps{Events: bus},
		Models:     mb,
		LLMTester:  lt,
	}); err != nil {
		t.Fatalf("RegisterModels: %v", err)
	}

	owner := localOwnerCaller()
	onlineOwner := localOwnerOnlineCaller()
	remote := remoteReadCaller()

	// 1. model.list succeeds for local owner; denied for remote HTTP (LocalOnly).
	if _, err := reg.Invoke(ctx, remote, "model.list", []byte(`{}`)); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for remote model.list, got %v", err)
	}
	resList, err := reg.Invoke(ctx, owner, "model.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("model.list: %v", err)
	}
	var listOut ops.ModelListOut
	_ = json.Unmarshal(resList.JSON, &listOut)
	if len(listOut.Models) != 1 || listOut.Models[0].Profile != "fast" {
		t.Fatalf("unexpected model.list output: %+v", listOut)
	}
	if listOut.LLMCatalog == nil {
		t.Fatalf("expected non-nil llmCatalog in model.list output")
	}
	var foundOcg bool
	for _, p := range listOut.LLMCatalog.Presets {
		if p.ID == "opencodego" {
			foundOcg = true
			if p.DefaultBaseURL != "https://opencode.ai/zen/go/v1" || !slices.Contains(p.KnownModels, "glm-5.3") || slices.Contains(p.KnownModels, "glm-5") {
				t.Fatalf("unexpected opencodego catalog entry: %+v", p)
			}
		}
	}
	if !foundOcg {
		t.Fatalf("expected opencodego preset in llmCatalog")
	}

	// 2. model.download requires explicit consent unless dryRun=true, and honors requestId idempotency.
	if _, err := reg.Invoke(ctx, onlineOwner, "model.download", []byte(`{"model":"quality","consent":false}`)); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied when consent=false, got %v", err)
	}
	resDry, err := reg.Invoke(ctx, onlineOwner, "model.download", []byte(`{"model":"quality","consent":false,"dryRun":true}`))
	if err != nil || !resDry.DryRun {
		t.Fatalf("expected dryRun preview to succeed without consent, res=%+v err=%v", resDry, err)
	}
	resDl, err := reg.Invoke(ctx, onlineOwner, "model.download", []byte(`{"requestId":"dl-req-1","model":"quality","consent":true}`))
	if err != nil {
		t.Fatalf("model.download with consent: %v", err)
	}
	var dlOut ops.ModelDownloadOut
	_ = json.Unmarshal(resDl.JSON, &dlOut)
	if !dlOut.Downloading || dlOut.Model != "intfloat/multilingual-e5-small" {
		t.Fatalf("unexpected model.download output: %+v", dlOut)
	}
	if _, err := reg.Invoke(ctx, onlineOwner, "model.download", []byte(`{"requestId":"dl-req-1","model":"quality","consent":true}`)); err != nil {
		t.Fatalf("replay model.download: %v", err)
	}
	if mb.startCalls != 1 {
		t.Fatalf("expected model.download requestId replay count=1, got %d", mb.startCalls)
	}
	if _, err := reg.Invoke(ctx, onlineOwner, "model.download", []byte(`{"requestId":"dl-req-1","model":"fast","consent":true}`)); !errors.Is(err, errs.New(errs.CodeRequestIDConflict, "")) {
		t.Fatalf("expected CodeRequestIDConflict for mismatched model.download requestId, got %v", err)
	}

	// 3. model.cancel, model.validate, model.reindex, llm.test
	resCancel, err := reg.Invoke(ctx, owner, "model.cancel", []byte(`{"model":"quality"}`))
	if err != nil {
		t.Fatalf("model.cancel: %v", err)
	}
	var cancelOut ops.ModelCancelOut
	_ = json.Unmarshal(resCancel.JSON, &cancelOut)
	if !cancelOut.Canceled || cancelOut.Model != "intfloat/multilingual-e5-small" {
		t.Fatalf("unexpected model.cancel output: %+v", cancelOut)
	}

	resVer, err := reg.Invoke(ctx, owner, "model.validate", []byte(`{"model":"fast","full":true}`))
	if err != nil {
		t.Fatalf("model.validate: %v", err)
	}
	var verOut ops.ModelVerifyOut
	_ = json.Unmarshal(resVer.JSON, &verOut)
	if !verOut.Verified || verOut.VerifiedFiles != 3 {
		t.Fatalf("unexpected model.validate output: %+v", verOut)
	}

	resReidx, err := reg.Invoke(ctx, owner, "model.reindex", []byte(`{"requestId":"reindex-1"}`))
	if err != nil {
		t.Fatalf("model.reindex: %v", err)
	}
	var reidxOut ops.ModelReindexOut
	_ = json.Unmarshal(resReidx.JSON, &reidxOut)
	if !reidxOut.Enqueued || reidxOut.PendingEmbedJobs != 4 {
		t.Fatalf("unexpected model.reindex output: %+v", reidxOut)
	}
	if _, err := reg.Invoke(ctx, owner, "model.reindex", []byte(`{"requestId":"reindex-1"}`)); err != nil {
		t.Fatalf("replay model.reindex: %v", err)
	}
	if mb.reindexCalls != 1 {
		t.Fatalf("expected model.reindex requestId replay count=1, got %d", mb.reindexCalls)
	}

	mcpCaller := owner
	mcpCaller.Transport = op.TransportMCPStdio
	if _, err := reg.Invoke(ctx, mcpCaller, "model.validate", []byte(`{"model":"fast","full":true}`)); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for MCP full=true model.validate, got %v", err)
	}

	resTest, err := reg.Invoke(ctx, onlineOwner, "llm.test", []byte(`{"provider":"openai-compatible","preset":"opencodego","model":"deepseek-v4.1-flash"}`))
	if err != nil {
		t.Fatalf("llm.test: %v", err)
	}
	var testOut ops.LLMTestOut
	_ = json.Unmarshal(resTest.JSON, &testOut)
	if !testOut.OK || testOut.Preset != "opencodego" || lt.lastReq.Model != "deepseek-v4.1-flash" {
		t.Fatalf("unexpected llm.test output: %+v req=%+v", testOut, lt.lastReq)
	}
}

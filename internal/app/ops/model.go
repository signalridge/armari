package ops

import (
	"context"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/modelstore"
)

// ModelDownloadProgressView reports live in-process download/verification state.
type ModelDownloadProgressView struct {
	State       string `json:"state"` // idle, checking, downloading, verifying, committed, canceled, failed
	CurrentFile string `json:"currentFile,omitzero"`
	FilesDone   int    `json:"filesDone,omitzero"`
	FilesTotal  int    `json:"filesTotal,omitzero"`
	BytesDone   int64  `json:"bytesDone,omitzero"`
	BytesTotal  int64  `json:"bytesTotal,omitzero"`
	Error       string `json:"error,omitzero"`
}

// ModelInfoView describes one pinned built-in embedding or reranker model.
type ModelInfoView struct {
	ID          string                     `json:"id"`
	Profile     string                     `json:"profile,omitzero"`
	Kind        string                     `json:"kind"` // embedding, reranker
	Dimension   int                        `json:"dimension,omitzero"`
	License     string                     `json:"license,omitzero"`
	Revision    string                     `json:"revision,omitzero"`
	TotalBytes  int64                      `json:"totalBytes"`
	Installed   bool                       `json:"installed"`
	Verified    bool                       `json:"verified"`
	VerifyError string                     `json:"verifyError,omitzero"`
	Download    *ModelDownloadProgressView `json:"download,omitzero"`
}

// EmbeddingIndexStatusView reports live active vs target embedding index progress.
type EmbeddingIndexStatusView struct {
	ActiveModelID            string `json:"activeModelId,omitzero"`
	TargetModelID            string `json:"targetModelId,omitzero"`
	ConfiguredModelID        string `json:"configuredModelId,omitzero"`
	ConfiguredModelInstalled bool   `json:"configuredModelInstalled"`
	Reindexing               bool   `json:"reindexing"`
	NeedsReindex             bool   `json:"needsReindex"`
	TotalChunks              int    `json:"totalChunks"`
	IndexedTargetChunks      int    `json:"indexedTargetChunks"`
	ProgressPercent          int    `json:"progressPercent"`
	PendingEmbedJobs         int    `json:"pendingEmbedJobs"`
	SkippedEmbedJobs         int    `json:"skippedEmbedJobs"`
}

// LLMProviderMetaView exposes canonical backend metadata for one LLM provider.
type LLMProviderMetaView struct {
	ID             string `json:"id"`
	DefaultBaseURL string `json:"defaultBaseUrl,omitzero"`
	DefaultModel   string `json:"defaultModel,omitzero"`
	RequiresAPIKey bool   `json:"requiresApiKey"`
	SupportsAPI    bool   `json:"supportsApi"`
	DefaultAPI     string `json:"defaultApi,omitzero"`
}

// LLMPresetMetaView exposes aisdk-go-derived preset URLs, aliases, and known models.
type LLMPresetMetaView struct {
	ID             string   `json:"id"`
	DefaultBaseURL string   `json:"defaultBaseUrl,omitzero"`
	DefaultModel   string   `json:"defaultModel,omitzero"`
	KnownModels    []string `json:"knownModels,omitzero"`
	RequiresAPIKey bool     `json:"requiresApiKey"`
	Aliases        []string `json:"aliases,omitzero"`
}

// LLMCatalogView carries the single-source-of-truth LLM provider/preset metadata.
type LLMCatalogView struct {
	Providers     []LLMProviderMetaView `json:"providers"`
	Presets       []LLMPresetMetaView   `json:"presets"`
	PresetAliases map[string]string     `json:"presetAliases,omitzero"`
}

// ModelDownloadResult reports the immediate outcome of starting an async model download.
type ModelDownloadResult struct {
	Model            string
	State            string
	TotalBytes       int64
	Downloading      bool
	AlreadyInstalled bool
}

// ModelVerifyResult reports the verification outcome of one built-in model.
type ModelVerifyResult struct {
	Model         string
	Installed     bool
	Verified      bool
	VerifiedFiles int
	ExpectedFiles int
	FastMemoUsed  bool
	Error         string
}

// ModelReindexResult reports the result of scheduling a graceful embedding re-index.
type ModelReindexResult struct {
	Enqueued         bool
	TargetModelID    string
	PendingEmbedJobs int
}

// ModelBackend manages built-in embedding/reranker models and graceful re-indexing.
type ModelBackend interface {
	ListModels(ctx context.Context, exposePaths bool) ([]ModelInfoView, EmbeddingIndexStatusView, error)
	StartModelDownload(ctx context.Context, modelIDOrProfile string, force bool) (ModelDownloadResult, error)
	CancelModelDownload(modelIDOrProfile string) (string, bool, error)
	VerifyModel(ctx context.Context, modelIDOrProfile string, fullHash, exposePaths bool) (ModelVerifyResult, error)
	TriggerEmbeddingReindex(ctx context.Context) (ModelReindexResult, error)
}

// LLMTestRequest carries optional overrides to test an LLM connection without
// requiring prior save, while still enforcing privacy gates and Secrets store lookup.
type LLMTestRequest struct {
	Provider string `json:"provider,omitzero"`
	Preset   string `json:"preset,omitzero"`
	API      string `json:"api,omitzero"`
	BaseURL  string `json:"baseUrl,omitzero"`
	Model    string `json:"model,omitzero"`
}

// LLMTestResult describes the result of testing an LLM endpoint connection.
type LLMTestResult struct {
	OK               bool   `json:"ok"`
	Provider         string `json:"provider,omitzero"`
	Preset           string `json:"preset,omitzero"`
	Model            string `json:"model,omitzero"`
	BaseURL          string `json:"baseUrl,omitzero"`
	NormalizedOrigin string `json:"normalizedOrigin,omitzero"`
	Loopback         bool   `json:"loopback"`
	Approved         bool   `json:"approved"`
	HasSecret        bool   `json:"hasSecret"`
	StatusCode       int    `json:"statusCode,omitzero"`
	LatencyMs        int64  `json:"latencyMs,omitzero"`
	Error            string `json:"error,omitzero"`
}

// LLMTester probes LLM connectivity under privacy and secret-store constraints.
type LLMTester interface {
	TestLLMConnection(ctx context.Context, req LLMTestRequest) (LLMTestResult, error)
}

// ModelDeps holds dependencies for model.* and llm.test operations.
type ModelDeps struct {
	CommonDeps
	Models      ModelBackend
	LLMTester   LLMTester
	memReceipts *memReceiptStore
}

// ModelListIn is the input for model.list.
type ModelListIn struct{}

// ModelListOut is the output for model.list.
type ModelListOut struct {
	Models         []ModelInfoView          `json:"models"`
	EmbeddingIndex EmbeddingIndexStatusView `json:"embeddingIndex"`
	LLMCatalog     *LLMCatalogView          `json:"llmCatalog,omitzero"`
}

// ModelDownloadIn is the input for model.download.
type ModelDownloadIn struct {
	IdempotentMeta
	Model   string `json:"model" jsonschema:"Built-in profile name (fast, quality, max, reranker) or canonical model ID"`
	Consent bool   `json:"consent" jsonschema:"Explicit user consent for outbound download from huggingface.co"`
	Force   bool   `json:"force,omitzero" jsonschema:"Force redownload even if already verified locally"`
}

// ModelDownloadOut is the output for model.download.
type ModelDownloadOut struct {
	Model            string            `json:"model"`
	State            string            `json:"state"`
	TotalBytes       int64             `json:"totalBytes"`
	Downloading      bool              `json:"downloading"`
	AlreadyInstalled bool              `json:"alreadyInstalled,omitzero"`
	DryRun           bool              `json:"dryRun,omitzero"`
	Changes          []op.DryRunChange `json:"changes,omitzero"`
}

// ModelCancelIn is the input for model.cancel.
type ModelCancelIn struct {
	DryRun bool   `json:"dryRun,omitzero" jsonschema:"Preview cancellation without stopping an active download"`
	Model  string `json:"model" jsonschema:"Built-in profile name or canonical model ID"`
}

// ModelCancelOut is the output for model.cancel.
type ModelCancelOut struct {
	Model    string            `json:"model"`
	Canceled bool              `json:"canceled"`
	DryRun   bool              `json:"dryRun,omitzero"`
	Changes  []op.DryRunChange `json:"changes,omitzero"`
}

// ModelVerifyIn is the input for model.verify.
type ModelVerifyIn struct {
	Model string `json:"model" jsonschema:"Built-in profile name or canonical model ID"`
	Full  bool   `json:"full,omitzero" jsonschema:"Recompute SHA-256 digests instead of relying on ctime/inode memo"`
}

// ModelVerifyOut is the output for model.validate.
type ModelVerifyOut struct {
	Model         string `json:"model"`
	Installed     bool   `json:"installed"`
	Verified      bool   `json:"verified"`
	VerifiedFiles int    `json:"verifiedFiles"`
	ExpectedFiles int    `json:"expectedFiles"`
	FastMemoUsed  bool   `json:"fastMemoUsed,omitzero"`
	Error         string `json:"error,omitzero"`
}

// ModelReindexIn is the input for model.reindex.
type ModelReindexIn struct {
	IdempotentMeta
}

// ModelReindexOut is the output for model.reindex.
type ModelReindexOut struct {
	Enqueued         bool              `json:"enqueued"`
	TargetModelID    string            `json:"targetModelId,omitzero"`
	PendingEmbedJobs int               `json:"pendingEmbedJobs"`
	DryRun           bool              `json:"dryRun,omitzero"`
	Changes          []op.DryRunChange `json:"changes,omitzero"`
}

// LLMTestIn is the input for llm.test.
type LLMTestIn = LLMTestRequest

// LLMTestOut is the output for llm.test.
type LLMTestOut = LLMTestResult

func buildLLMCatalogView() *LLMCatalogView {
	providers, presets, aliases := llm.ConfigCatalog()
	pViews := make([]LLMProviderMetaView, 0, len(providers))
	for _, p := range providers {
		pViews = append(pViews, LLMProviderMetaView{
			ID:             p.ID,
			DefaultBaseURL: p.DefaultBaseURL,
			DefaultModel:   p.DefaultModel,
			RequiresAPIKey: p.RequiresAPIKey,
			SupportsAPI:    p.SupportsAPI,
			DefaultAPI:     p.DefaultAPI,
		})
	}
	prViews := make([]LLMPresetMetaView, 0, len(presets))
	for _, pr := range presets {
		prViews = append(prViews, LLMPresetMetaView{
			ID:             pr.ID,
			DefaultBaseURL: pr.DefaultBaseURL,
			DefaultModel:   pr.DefaultModel,
			KnownModels:    pr.KnownModels,
			RequiresAPIKey: pr.RequiresAPIKey,
			Aliases:        pr.Aliases,
		})
	}
	return &LLMCatalogView{
		Providers:     pViews,
		Presets:       prViews,
		PresetAliases: aliases,
	}
}

// RegisterModels registers model.* and llm.test operations on r.
func RegisterModels(r *op.Registry, deps ModelDeps) error {
	if deps.memReceipts == nil {
		deps.memReceipts = newMemReceiptStore()
	}
	if err := op.Register(r, op.Spec{
		Name:           "model.list",
		Description:    "List built-in embedding/reranker models with install status, sizes, download progress, and re-index status.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.LocalOnly()},
		MCPTool:        "list_models",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, _ ModelListIn) (ModelListOut, error) {
		if deps.Models == nil {
			return ModelListOut{}, errs.New(errs.CodeUnavailable, "model manager is not configured")
		}
		models, idxStatus, err := deps.Models.ListModels(ctx, caller.CanExposePaths())
		if err != nil {
			return ModelListOut{}, err
		}
		if models == nil {
			models = []ModelInfoView{}
		}
		return ModelListOut{Models: models, EmbeddingIndex: idxStatus, LLMCatalog: buildLLMCatalogView()}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "model.download",
		Description:    "Start an on-demand download of a pinned built-in model with explicit outbound consent.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in ModelDownloadIn) (ModelDownloadOut, error) {
		spec, ok := modelstore.LookupSpec(strings.TrimSpace(in.Model))
		if !ok || !spec.Preparable || !spec.Downloadable {
			return ModelDownloadOut{}, errs.New(errs.CodeInvalidArgument, "unknown or non-downloadable built-in model")
		}
		var totalBytes int64
		for _, f := range spec.ExpectedFiles {
			totalBytes += f.Size
		}
		if in.DryRun {
			return ModelDownloadOut{
				Model:      spec.CanonicalID,
				State:      "preview",
				TotalBytes: totalBytes,
				DryRun:     true,
				Changes: []op.DryRunChange{{
					Kind:   "download",
					Target: spec.CanonicalID,
					Detail: "download and SHA-256 verify pinned model from huggingface.co",
				}},
			}, nil
		}
		if !in.Consent {
			return ModelDownloadOut{}, errs.New(errs.CodePolicyDenied, "explicit consent is required before downloading model weights")
		}
		if deps.Models == nil {
			return ModelDownloadOut{}, errs.New(errs.CodeUnavailable, "model manager is not configured")
		}
		inputHash, err := hashOpInput(struct {
			Model   string
			Consent bool
			Force   bool
		}{spec.CanonicalID, in.Consent, in.Force})
		if err != nil {
			return ModelDownloadOut{}, err
		}
		out, replayed, err := runExternalIdempotent(
			ctx,
			deps.DB,
			deps.Receipts,
			deps.memReceipts,
			newIdempotentReceiptKey(caller, "model.download", in.IdempotentMeta),
			inputHash,
			func() (ModelDownloadOut, ModelDownloadOut, error) {
				res, dlErr := deps.Models.StartModelDownload(ctx, spec.CanonicalID, in.Force)
				if dlErr != nil {
					return ModelDownloadOut{}, ModelDownloadOut{}, dlErr
				}
				o := ModelDownloadOut{
					Model:            res.Model,
					State:            res.State,
					TotalBytes:       res.TotalBytes,
					Downloading:      res.Downloading,
					AlreadyInstalled: res.AlreadyInstalled,
				}
				return o, o, nil
			},
		)
		if err != nil {
			return ModelDownloadOut{}, err
		}
		if !replayed {
			emitDomainEvent(deps.Events, event.DomainJob)
		}
		return out, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "model.cancel",
		Description:    "Cancel an active built-in model download.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(_ context.Context, _ op.Caller, in ModelCancelIn) (ModelCancelOut, error) {
		spec, ok := modelstore.LookupSpec(strings.TrimSpace(in.Model))
		if !ok {
			return ModelCancelOut{}, errs.New(errs.CodeInvalidArgument, "unknown built-in model")
		}
		if in.DryRun {
			return ModelCancelOut{
				Model:  spec.CanonicalID,
				DryRun: true,
				Changes: []op.DryRunChange{{
					Kind:   "cancel",
					Target: spec.CanonicalID,
					Detail: "cancel active model download if running",
				}},
			}, nil
		}
		if deps.Models == nil {
			return ModelCancelOut{}, errs.New(errs.CodeUnavailable, "model manager is not configured")
		}
		canonical, canceled, err := deps.Models.CancelModelDownload(spec.CanonicalID)
		if err != nil {
			return ModelCancelOut{}, err
		}
		if canceled {
			emitDomainEvent(deps.Events, event.DomainJob)
		}
		return ModelCancelOut{Model: canonical, Canceled: canceled}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "model.validate",
		Description:    "Verify installed built-in model weights against pinned SHA-256 checksums.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.LocalOnly()},
		MCPTool:        "validate_model",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in ModelVerifyIn) (ModelVerifyOut, error) {
		if strings.TrimSpace(in.Model) == "" {
			return ModelVerifyOut{}, errs.New(errs.CodeInvalidArgument, "model is required")
		}
		if (caller.Transport == op.TransportMCPStdio || caller.Transport == op.TransportMCPHTTP) && in.Full {
			return ModelVerifyOut{}, errs.New(errs.CodePolicyDenied, "full SHA-256 recomputation is not permitted over MCP")
		}
		if deps.Models == nil {
			return ModelVerifyOut{}, errs.New(errs.CodeUnavailable, "model manager is not configured")
		}
		res, err := deps.Models.VerifyModel(ctx, in.Model, in.Full, caller.CanExposePaths())
		if err != nil {
			return ModelVerifyOut{}, err
		}
		return ModelVerifyOut{
			Model:         res.Model,
			Installed:     res.Installed,
			Verified:      res.Verified,
			VerifiedFiles: res.VerifiedFiles,
			ExpectedFiles: res.ExpectedFiles,
			FastMemoUsed:  res.FastMemoUsed,
			Error:         res.Error,
		}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "model.reindex",
		Description:    "Trigger non-blocking background re-indexing for the configured embedding profile via graceful reload.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in ModelReindexIn) (ModelReindexOut, error) {
		if deps.Models == nil {
			return ModelReindexOut{}, errs.New(errs.CodeUnavailable, "model manager is not configured")
		}
		if in.DryRun {
			return ModelReindexOut{
				DryRun: true,
				Changes: []op.DryRunChange{{
					Kind:   "reindex",
					Target: "embeddings",
					Detail: "schedule background embedding jobs for configured profile using graceful reload",
				}},
			}, nil
		}
		inputHash, err := hashOpInput(struct{ Op string }{"model.reindex"})
		if err != nil {
			return ModelReindexOut{}, err
		}
		out, replayed, err := runExternalIdempotent(
			ctx,
			deps.DB,
			deps.Receipts,
			deps.memReceipts,
			newIdempotentReceiptKey(caller, "model.reindex", in.IdempotentMeta),
			inputHash,
			func() (ModelReindexOut, ModelReindexOut, error) {
				res, rErr := deps.Models.TriggerEmbeddingReindex(ctx)
				if rErr != nil {
					return ModelReindexOut{}, ModelReindexOut{}, rErr
				}
				o := ModelReindexOut{
					Enqueued:         res.Enqueued,
					TargetModelID:    res.TargetModelID,
					PendingEmbedJobs: res.PendingEmbedJobs,
				}
				return o, o, nil
			},
		)
		if err != nil {
			return ModelReindexOut{}, err
		}
		if !replayed {
			emitDomainEvent(deps.Events, event.DomainJob)
		}
		return out, nil
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "llm.test",
		Description:    "Test LLM endpoint connectivity and credentials while respecting privacy settings and outbound approvals.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
	}, func(ctx context.Context, _ op.Caller, in LLMTestIn) (LLMTestOut, error) {
		if deps.LLMTester == nil {
			return LLMTestOut{}, errs.New(errs.CodeUnavailable, "LLM tester is not configured")
		}
		return deps.LLMTester.TestLLMConnection(ctx, in)
	})
}

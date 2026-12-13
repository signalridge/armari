package ops

import (
	"context"
	"runtime"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
)

// AppDeps holds dependencies for app.get and notice.get.
type AppDeps struct {
	Version      string
	SourceURL    string
	Notices      string
	DataDir      string
	LibraryDir   string
	LibraryDirFn func(context.Context) string
	Config       ConfigManager
	HasLLM       bool
	HasLLMFn     func() bool
	HasEmbed     bool
	HasEmbedFn   func() bool
	HasQueue     bool
	Headless     bool
	RemoteSync   bool
	RemoteSyncFn func() bool
}

func (d AppDeps) libraryDir(ctx context.Context) string {
	if d.LibraryDirFn != nil {
		if dir := strings.TrimSpace(d.LibraryDirFn(ctx)); dir != "" {
			return dir
		}
	}
	return strings.TrimSpace(d.LibraryDir)
}

func (d AppDeps) resolveSourceURL() string {
	if d.Config != nil {
		if u := d.Config.Snapshot().Config.EffectiveSourceURL(); u != "" {
			return u
		}
	}
	if u := strings.TrimSpace(d.SourceURL); u != "" {
		return u
	}
	return config.DefaultSourceURL
}

// AppGetIn is the input for app.get.
type AppGetIn struct{}

// AppCapabilitiesView describes active runtime features and caller-visible host paths.
type AppCapabilitiesView struct {
	SemanticSearch bool `json:"semanticSearch"`
	LLM            bool `json:"llm"`
	JobQueue       bool `json:"jobQueue"`
	Headless       bool `json:"headless"`
	CanExposePaths bool `json:"canExposePaths"`
	RemoteSync     bool `json:"remoteSync"`
}

// AppGetOut is the output for app.get, omitting local filesystem paths for remote callers (M-A-08, M-R-10).
type AppGetOut struct {
	OS             string              `json:"os"`
	Arch           string              `json:"arch"`
	Version        string              `json:"version,omitzero"`
	License        string              `json:"license,omitzero"`
	SourceURL      string              `json:"sourceUrl,omitzero"`
	DataDir        string              `json:"dataDir,omitzero"`
	LibraryDir     string              `json:"libraryDir,omitzero"`
	ConfigPath     string              `json:"configPath,omitzero"`
	ConfigRevision string              `json:"configRevision,omitzero"`
	LibraryID      string              `json:"libraryId,omitzero"`
	Capabilities   AppCapabilitiesView `json:"capabilities"`
}

// NoticeGetIn is the input for notice.get.
type NoticeGetIn struct{}

// NoticeGetOut is the output for notice.get, providing license, source URL, and third-party notices.
type NoticeGetOut struct {
	License   string `json:"license"`
	SourceURL string `json:"sourceUrl"`
	Notices   string `json:"notices"`
}

// RegisterApp registers app.* and notice.* operations on r.
func RegisterApp(r *op.Registry, deps AppDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "app.get",
		Description:    "Get host platform metadata, runtime capabilities, and (when permitted locally) workspace paths.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_app_info",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, _ AppGetIn) (AppGetOut, error) {
		var cfgRev string
		var cfgPath string
		hasLLM := deps.HasLLM
		if deps.HasLLMFn != nil {
			hasLLM = deps.HasLLMFn()
		}
		hasEmbed := deps.HasEmbed
		if deps.HasEmbedFn != nil {
			hasEmbed = deps.HasEmbedFn()
		}
		if deps.Config != nil {
			snap := deps.Config.Snapshot()
			cfgRev = snap.Revision
			cfgPath = snap.Path
			if deps.HasLLMFn == nil && !hasLLM && config.ResolveLLMTarget(snap.Config.Services).Enabled {
				hasLLM = true
			}
			if deps.HasEmbedFn == nil && !hasEmbed && config.ResolveEmbeddingTarget(snap.Config.Services).Enabled {
				hasEmbed = true
			}
		} else {
			cfgRev = config.EmptyRevision
		}

		hasRemoteSync := deps.RemoteSync
		if deps.RemoteSyncFn != nil {
			hasRemoteSync = deps.RemoteSyncFn()
		}

		out := AppGetOut{
			OS:             runtime.GOOS,
			Arch:           runtime.GOARCH,
			Version:        deps.Version,
			License:        config.DefaultLicense,
			SourceURL:      deps.resolveSourceURL(),
			ConfigRevision: cfgRev,
			LibraryID:      caller.LibraryID,
			Capabilities: AppCapabilitiesView{
				SemanticSearch: hasEmbed,
				LLM:            hasLLM,
				JobQueue:       deps.HasQueue,
				Headless:       deps.Headless,
				CanExposePaths: caller.CanExposePaths(),
				RemoteSync:     hasRemoteSync,
			},
		}
		if caller.CanExposePaths() {
			out.DataDir = deps.DataDir
			out.LibraryDir = deps.libraryDir(ctx)
			out.ConfigPath = cfgPath
		}
		return out, nil
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "notice.get",
		Description:    "Get project license, corresponding source URL, and third-party notices.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(_ context.Context, _ op.Caller, _ NoticeGetIn) (NoticeGetOut, error) {
		sourceURL := deps.resolveSourceURL()
		notices := strings.TrimSpace(deps.Notices)
		if notices == "" {
			notices = "armari is free software under " + config.DefaultLicense + ". Third-party notices are available in THIRD_PARTY_NOTICES.md at " + sourceURL + "."
		}
		return NoticeGetOut{
			License:   config.DefaultLicense,
			SourceURL: sourceURL,
			Notices:   notices,
		}, nil
	})
}

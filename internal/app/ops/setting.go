package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

// ConfigManager abstracts *config.Manager for settings and privacy ops.
type ConfigManager interface {
	Path() string
	Snapshot() config.Snapshot
	Get(key string) (any, bool)
	PreviewApply(ctx context.Context, changes map[string]any, expectedRevision string) (config.ApplyResult, error)
	Apply(ctx context.Context, changes map[string]any, expectedRevision string) (config.ApplyResult, error)
	Reload(ctx context.Context) (config.Snapshot, error)
}

// ServiceProber probes configured external/local services (LLM, embeddings, parsers).
type ServiceProber interface {
	ProbeServices(ctx context.Context) ([]model.ServiceStatusInfo, error)
}

// MCPClientGenOptions configures MCP client configuration snippet generation.
type MCPClientGenOptions struct {
	BinaryPath string
	DataDir    string
	Library    string
	LibraryDir string
	RuntimeDir string
	ConfigPath string
	HTTPURL    string
	Token      string
}

// MCPClientSnippetDTO represents one copy-pasteable MCP client config snippet.
type MCPClientSnippetDTO struct {
	Client    string `json:"client"`
	Transport string `json:"transport"`
	FilePath  string `json:"filePath,omitempty"`
	Format    string `json:"format"`
	Content   string `json:"content"`
}

// GenerateMCPClientSnippets produces official-format MCP client configuration snippets
// for Claude Desktop, Claude Code, OpenAI Codex, and Cursor (spec.md §11.1).
func GenerateMCPClientSnippets(opts MCPClientGenOptions) []MCPClientSnippetDTO {
	bin := strings.TrimSpace(opts.BinaryPath)
	if bin == "" {
		bin = "armari"
	}
	args := []string{"mcp"}
	if v := strings.TrimSpace(opts.DataDir); v != "" {
		args = append(args, "--data", v)
	}
	if v := strings.TrimSpace(opts.Library); v != "" {
		args = append(args, "--library", v)
	}
	if v := strings.TrimSpace(opts.LibraryDir); v != "" {
		args = append(args, "--library-dir", v)
	}
	if v := strings.TrimSpace(opts.RuntimeDir); v != "" {
		args = append(args, "--runtime-dir", v)
	}
	if v := strings.TrimSpace(opts.ConfigPath); v != "" {
		args = append(args, "--config", v)
	}

	httpURL := strings.TrimSpace(opts.HTTPURL)
	if httpURL == "" {
		httpURL = "http://127.0.0.1:43115/mcp"
	}
	// Pin the HTTP transport to the library too: the loopback /mcp endpoint
	// accepts ?library=<name> (M-I-35).
	if lib := strings.TrimSpace(opts.Library); lib != "" && !strings.Contains(httpURL, "library=") {
		sep := "?"
		if strings.Contains(httpURL, "?") {
			sep = "&"
		}
		httpURL += sep + "library=" + url.QueryEscape(lib)
	}

	prettyJSON := func(v any) string {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return "{}"
		}
		return string(b)
	}
	tomlArray := func(items []string) string {
		quoted := make([]string, len(items))
		for i, s := range items {
			quoted[i] = fmt.Sprintf("%q", s)
		}
		return "[" + strings.Join(quoted, ", ") + "]"
	}

	shellQuote := func(s string) string {
		if s == "" {
			return "''"
		}
		if !strings.ContainsAny(s, " \t\n\r'\"\\$`!#&|;()<>?*[]{}~") {
			return s
		}
		return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
	}
	shellParts := make([]string, 0, 1+len(args))
	shellParts = append(shellParts, shellQuote(bin))
	for _, a := range args {
		shellParts = append(shellParts, shellQuote(a))
	}

	return []MCPClientSnippetDTO{
		{
			Client:    "Claude Desktop",
			Transport: "stdio",
			FilePath:  "~/Library/Application Support/Claude/claude_desktop_config.json (macOS) | %APPDATA%\\Claude\\claude_desktop_config.json (Windows)",
			Format:    "json",
			Content:   prettyJSON(map[string]any{"mcpServers": map[string]any{"armari": map[string]any{"command": bin, "args": args}}}),
		},
		{
			Client:    "Claude Code (CLI)",
			Transport: "stdio",
			Format:    "shell",
			Content:   fmt.Sprintf("claude mcp add --transport stdio armari -- %s", strings.Join(shellParts, " ")),
		},
		{
			Client:    "Claude Code (.mcp.json)",
			Transport: "http",
			FilePath:  ".mcp.json",
			Format:    "json",
			Content: prettyJSON(map[string]any{
				"mcpServers": map[string]any{
					"armari": map[string]any{
						"type": "streamable-http",
						"url":  httpURL,
						"headers": map[string]string{
							"Authorization": "Bearer ${ARMARI_MCP_TOKEN}",
						},
					},
				},
			}),
		},
		{
			Client:    "OpenAI Codex",
			Transport: "stdio",
			FilePath:  "~/.codex/config.toml",
			Format:    "toml",
			Content: fmt.Sprintf("[mcp_servers.armari]\ncommand = %q\nargs = %s",
				bin, tomlArray(args)),
		},
		{
			Client:    "OpenAI Codex (HTTP)",
			Transport: "http",
			FilePath:  "~/.codex/config.toml",
			Format:    "toml",
			Content: fmt.Sprintf("[mcp_servers.armari]\nurl = %q\nbearer_token_env_var = \"ARMARI_MCP_TOKEN\"",
				httpURL),
		},
		{
			Client:    "Cursor",
			Transport: "stdio",
			FilePath:  "~/.cursor/mcp.json",
			Format:    "json",
			Content:   prettyJSON(map[string]any{"mcpServers": map[string]any{"armari": map[string]any{"command": bin, "args": args}}}),
		},
		{
			Client:    "Cursor (HTTP)",
			Transport: "http",
			FilePath:  "~/.cursor/mcp.json",
			Format:    "json",
			Content: prettyJSON(map[string]any{
				"mcpServers": map[string]any{
					"armari": map[string]any{
						"url": httpURL,
						"headers": map[string]string{
							"Authorization": "Bearer ${env:ARMARI_MCP_TOKEN}",
						},
					},
				},
			}),
		},
	}
}

// SettingDeps holds dependencies for setting.*, library-setting.*, service.*, and mcp-client.* ops.
type SettingDeps struct {
	Config        ConfigManager
	DB            *store.DB
	Receipts      op.ReceiptStore
	Prober        ServiceProber
	Secrets       SecretBackend
	Bus           *event.Bus
	LibraryDir    string
	LibraryDirFn  func(context.Context) string
	LibraryNameFn func(context.Context, string) string
	DataDir       string
	MCPCLIPath    string
	MCPConfigGen  func(opts MCPClientGenOptions) []MCPClientSnippetDTO
	memReceipts   *memReceiptStore
}

func (d SettingDeps) libraryName(ctx context.Context, libID string) string {
	if d.LibraryNameFn != nil {
		if name := strings.TrimSpace(d.LibraryNameFn(ctx, libID)); name != "" {
			return name
		}
	}
	return strings.TrimSpace(libID)
}

// SettingListIn is the input for setting.list.
type SettingListIn struct {
	Section string `json:"section,omitzero" jsonschema:"Optional section prefix filter (e.g. ui, privacy, services)"`
}

// SettingKeyInfoView describes one configuration key and its sanitized value.
type SettingKeyInfoView struct {
	Key        string `json:"key"`
	Section    string `json:"section"`
	Reload     string `json:"reload"`
	Sensitive  bool   `json:"sensitive,omitzero"`
	Value      any    `json:"value,omitzero"`
	Configured bool   `json:"configured,omitzero"`
}

// SettingListOut is the output for setting.list.
type SettingListOut struct {
	Revision   string               `json:"revision"`
	Generation uint64               `json:"generation"`
	Items      []SettingKeyInfoView `json:"items"`
}

// SettingGetIn is the input for setting.get.
type SettingGetIn struct {
	Key string `json:"key,omitzero" jsonschema:"Optional dotted key path (omit to read full sanitized snapshot)"`
}

// SettingGetOut is the output for setting.get.
type SettingGetOut struct {
	Key           string            `json:"key,omitzero"`
	Value         any               `json:"value,omitzero"`
	Revision      string            `json:"revision"`
	DiskRevision  string            `json:"diskRevision,omitzero"`
	Generation    uint64            `json:"generation"`
	Path          string            `json:"path,omitzero"`
	FileExists    bool              `json:"fileExists"`
	HigherVersion bool              `json:"higherVersion,omitzero"`
	Warnings      []config.Warning  `json:"warnings,omitzero"`
	SectionErrors map[string]string `json:"sectionErrors,omitzero"`
	// Notices lists what the user should be told about config.toml (newer version,
	// invalid file or section, migration); empty for a healthy file.
	Notices []config.Notice `json:"notices,omitzero"`
	Items   map[string]any  `json:"items,omitzero"`
}

// SettingApplyIn is the input for setting.apply.
type SettingApplyIn struct {
	IdempotentMeta
	Changes          map[string]any `json:"changes" jsonschema:"Map of dotted config keys to new values"`
	ExpectedRevision string         `json:"expectedRevision,omitzero" jsonschema:"Optional expected config revision hash for optimistic locking"`
}

// SettingApplyOut is the output for setting.apply.
type SettingApplyOut struct {
	Revision         string                           `json:"revision"`
	PreviousRevision string                           `json:"previousRevision"`
	Generation       uint64                           `json:"generation"`
	Results          map[string]config.KeyApplyResult `json:"results"`
	Warnings         []config.Warning                 `json:"warnings,omitzero"`
	RestartRequired  bool                             `json:"restartRequired"`
	DryRun           bool                             `json:"dryRun,omitzero"`
	Changes          []op.DryRunChange                `json:"changes,omitzero"`
}

// SettingReloadIn is the input for setting.reload.
type SettingReloadIn struct {
	IdempotentMeta
}

// SettingReloadOut is the output for setting.reload.
type SettingReloadOut struct {
	Revision   string           `json:"revision"`
	Generation uint64           `json:"generation"`
	FileExists bool             `json:"fileExists"`
	Warnings   []config.Warning `json:"warnings,omitzero"`
}

// LibrarySettingGetIn is the input for library-setting.get.
type LibrarySettingGetIn struct {
	Key string `json:"key,omitzero" jsonschema:"Optional per-library setting key (omit to return all)"`
}

// LibrarySettingGetOut is the output for library-setting.get.
type LibrarySettingGetOut struct {
	Items map[string]any `json:"items"`
}

// LibrarySettingSetIn is the input for library-setting.set.
type LibrarySettingSetIn struct {
	IdempotentMeta
	Key   string `json:"key" jsonschema:"Library setting key"`
	Value any    `json:"value" jsonschema:"JSON-serializable value"`
}

// LibrarySettingSetOut is the output for library-setting.set.
type LibrarySettingSetOut struct {
	Key    string `json:"key"`
	Value  any    `json:"value"`
	DryRun bool   `json:"dryRun,omitzero"`
}

// ServiceListIn is the input for service.list.
type ServiceListIn struct{}

// ServiceInfoView describes one configured backend service without exposing credentials.
type ServiceInfoView struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"` // llm, embedding, rerank, parser
	Enabled   bool   `json:"enabled"`
	Provider  string `json:"provider,omitzero"`
	Preset    string `json:"preset,omitzero"`
	API       string `json:"api,omitzero"`
	Profile   string `json:"profile,omitzero"`
	Model     string `json:"model,omitzero"`
	Dim       int    `json:"dim,omitzero"`
	BaseURL   string `json:"baseUrl,omitzero"`
	Loopback  bool   `json:"loopback"`
	HasSecret bool   `json:"hasSecret,omitzero"`
	// Mode is "cloud" for a parser whose PDFs go to a cloud service (MinerU, PaddleOCR), else empty.
	Mode string `json:"mode,omitzero"`
}

// ServiceListOut is the output for service.list.
type ServiceListOut struct {
	Items []ServiceInfoView `json:"items"`
}

// ServiceProbeIn is the input for service.probe.
type ServiceProbeIn struct{}

// ServiceProbeOut is the output for service.probe.
type ServiceProbeOut struct {
	Items []model.ServiceStatusInfo `json:"items"`
}

// MCPClientListIn is the input for mcp-client.list.
type MCPClientListIn struct{}

// MCPClientListOut is the output for mcp-client.list.
type MCPClientListOut struct {
	Items []MCPClientSnippetDTO `json:"items"`
}

// RegisterSettings registers setting.*, library-setting.*, service.*, and mcp-client.* ops on r.
func RegisterSettings(r *op.Registry, deps SettingDeps) error {
	if deps.memReceipts == nil {
		deps.memReceipts = newMemReceiptStore()
	}
	if err := op.Register(r, op.Spec{
		Name:           "setting.list",
		Description:    "List configuration keys, reload requirements, and sanitized values.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(_ context.Context, _ op.Caller, in SettingListIn) (SettingListOut, error) {
		return handleSettingList(deps, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "setting.get",
		Description:    "Get one configuration key or the full sanitized configuration snapshot.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(_ context.Context, caller op.Caller, in SettingGetIn) (SettingGetOut, error) {
		return handleSettingGet(deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "setting.apply",
		Description:    "Atomically apply configuration changes to config.toml with per-key outcomes.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in SettingApplyIn) (SettingApplyOut, error) {
		return handleSettingApply(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "setting.reload",
		Description:    "Reload configuration from config.toml on disk.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in SettingReloadIn) (SettingReloadOut, error) {
		return handleSettingReload(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "library-setting.get",
		Description:    "Get per-library SQLite settings with filesystem path redaction when required.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in LibrarySettingGetIn) (LibrarySettingGetOut, error) {
		return handleLibrarySettingGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "library-setting.set",
		Description:    "Persist a per-library SQLite setting cleanly.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in LibrarySettingSetIn) (LibrarySettingSetOut, error) {
		return handleLibrarySettingSet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "service.list",
		Description:    "List configured AI and document-parsing services without exposing credentials.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_services",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, _ ServiceListIn) (ServiceListOut, error) {
		return handleServiceList(ctx, deps)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "service.probe",
		Description:    "Probe live reachability of configured LLM, embedding, and parser endpoints.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "probe_services",
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
	}, func(ctx context.Context, _ op.Caller, _ ServiceProbeIn) (ServiceProbeOut, error) {
		if deps.Prober == nil {
			return ServiceProbeOut{}, errs.New(errs.CodeUnavailable, "service prober is not configured")
		}
		items, err := deps.Prober.ProbeServices(ctx)
		if err != nil {
			return ServiceProbeOut{}, errs.Wrap(errs.CodeUnavailable, "probe services failed", err)
		}
		if items == nil {
			items = []model.ServiceStatusInfo{}
		}
		return ServiceProbeOut{Items: items}, nil
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "mcp-client.list",
		Description:    "Return copyable MCP client configuration snippets for desktop tools.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, _ MCPClientListIn) (MCPClientListOut, error) {
		return handleMCPClientList(ctx, deps, caller)
	})
}

func sanitizeConfigValue(spec config.KeySpec, val any) (safeVal any, configured bool) {
	if !spec.Sensitive {
		return val, val != nil && val != ""
	}
	if sr, ok := val.(config.SecretRef); ok {
		if !sr.IsZero() {
			return "<configured>", true
		}
		return nil, false
	}
	if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
		return "<configured>", true
	}
	return nil, false
}

func handleSettingList(deps SettingDeps, in SettingListIn) (SettingListOut, error) {
	if deps.Config == nil {
		return SettingListOut{}, errs.New(errs.CodeUnavailable, "config manager is not configured")
	}
	snap := deps.Config.Snapshot()
	sectionFilter := strings.TrimSpace(in.Section)
	keys := config.SchemaKeys()
	items := make([]SettingKeyInfoView, 0, len(keys))
	for _, ks := range keys {
		if sectionFilter != "" && !strings.EqualFold(ks.Section, sectionFilter) {
			continue
		}
		rawVal, _ := deps.Config.Get(ks.Path)
		safeVal, configured := sanitizeConfigValue(ks, rawVal)
		items = append(items, SettingKeyInfoView{
			Key:        ks.Path,
			Section:    ks.Section,
			Reload:     string(ks.Reload),
			Sensitive:  ks.Sensitive,
			Value:      safeVal,
			Configured: configured,
		})
	}
	return SettingListOut{
		Revision:   snap.Revision,
		Generation: snap.Generation,
		Items:      items,
	}, nil
}

type diskRevisionProvider interface {
	CurrentDiskRevision() string
}

func resolveSettingDiskRevision(cfg ConfigManager, snap config.Snapshot) string {
	if dp, ok := cfg.(diskRevisionProvider); ok {
		if r := dp.CurrentDiskRevision(); r != "" {
			return r
		}
	}
	if snap.DiskRevision != "" {
		return snap.DiskRevision
	}
	return snap.Revision
}

func handleSettingGet(deps SettingDeps, caller op.Caller, in SettingGetIn) (SettingGetOut, error) {
	if deps.Config == nil {
		return SettingGetOut{}, errs.New(errs.CodeUnavailable, "config manager is not configured")
	}
	snap := deps.Config.Snapshot()
	diskRev := resolveSettingDiskRevision(deps.Config, snap)
	path := ""
	if caller.CanExposePaths() {
		path = snap.Path
	}

	key := strings.TrimSpace(in.Key)
	if key != "" {
		val, ok := deps.Config.Get(key)
		if !ok {
			return SettingGetOut{}, errs.New(errs.CodeNotFound, fmt.Sprintf("unknown setting key %q", key))
		}
		if ks, found := config.LookupKey(key); found {
			val, _ = sanitizeConfigValue(ks, val)
		}
		return SettingGetOut{
			Key:           key,
			Value:         val,
			Revision:      snap.Revision,
			DiskRevision:  diskRev,
			Generation:    snap.Generation,
			Path:          path,
			FileExists:    snap.FileExists,
			HigherVersion: snap.HigherVersion,
			Notices:       snap.Notices(),
			Warnings:      snap.Warnings,
			SectionErrors: snap.SectionErrors,
		}, nil
	}

	items := make(map[string]any)
	for _, ks := range config.SchemaKeys() {
		rawVal, ok := deps.Config.Get(ks.Path)
		if !ok {
			continue
		}
		safeVal, configured := sanitizeConfigValue(ks, rawVal)
		if ks.Sensitive && !configured {
			continue
		}
		if !caller.CanExposePaths() && (ks.Path == "library.dir" || strings.HasSuffix(ks.Path, "_dir") || strings.HasSuffix(ks.Path, "path")) {
			continue
		}
		items[ks.Path] = safeVal
	}
	return SettingGetOut{
		Revision:      snap.Revision,
		DiskRevision:  diskRev,
		Generation:    snap.Generation,
		Path:          path,
		FileExists:    snap.FileExists,
		HigherVersion: snap.HigherVersion,
		Notices:       snap.Notices(),
		Warnings:      snap.Warnings,
		SectionErrors: snap.SectionErrors,
		Items:         items,
	}, nil
}

func handleSettingApply(ctx context.Context, deps SettingDeps, caller op.Caller, in SettingApplyIn) (SettingApplyOut, error) {
	if deps.Config == nil {
		return SettingApplyOut{}, errs.New(errs.CodeUnavailable, "config manager is not configured")
	}
	if len(in.Changes) == 0 {
		return SettingApplyOut{}, errs.New(errs.CodeInvalidArgument, "changes cannot be empty")
	}
	if in.DryRun {
		res, err := deps.Config.PreviewApply(ctx, in.Changes, in.ExpectedRevision)
		if err != nil {
			return SettingApplyOut{}, err
		}
		changes := make([]op.DryRunChange, 0, len(res.Results))
		for k, kr := range res.Results {
			changes = append(changes, op.DryRunChange{
				Kind:   "update",
				Target: k,
				Detail: fmt.Sprintf("apply setting change (reload=%s)", kr.Reload),
			})
		}
		return SettingApplyOut{
			Revision:         res.Revision,
			PreviousRevision: res.PreviousRevision,
			Generation:       res.Generation,
			Results:          res.Results,
			Warnings:         res.Warnings,
			RestartRequired:  res.RestartRequired,
			DryRun:           true,
			Changes:          changes,
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		Changes          map[string]any
		ExpectedRevision string
	}{in.Changes, in.ExpectedRevision})
	if err != nil {
		return SettingApplyOut{}, err
	}
	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "setting.apply", in.IdempotentMeta),
		inputHash,
		func() (SettingApplyOut, SettingApplyOut, error) {
			res, err := deps.Config.Apply(ctx, in.Changes, in.ExpectedRevision)
			if err != nil {
				return SettingApplyOut{}, SettingApplyOut{}, err
			}
			out := SettingApplyOut{
				Revision:         res.Revision,
				PreviousRevision: res.PreviousRevision,
				Generation:       res.Generation,
				Results:          res.Results,
				Warnings:         res.Warnings,
				RestartRequired:  res.RestartRequired,
			}
			return out, out, nil
		},
	)
	if err != nil {
		return SettingApplyOut{}, err
	}
	emitDomainEvent(deps.Bus, event.DomainConfig)
	return out, nil
}

func handleSettingReload(ctx context.Context, deps SettingDeps, caller op.Caller, in SettingReloadIn) (SettingReloadOut, error) {
	if deps.Config == nil {
		return SettingReloadOut{}, errs.New(errs.CodeUnavailable, "config manager is not configured")
	}
	inputHash, err := hashOpInput("setting.reload")
	if err != nil {
		return SettingReloadOut{}, err
	}
	out, replayed, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "setting.reload", in.IdempotentMeta),
		inputHash,
		func() (SettingReloadOut, SettingReloadOut, error) {
			snap, err := deps.Config.Reload(ctx)
			if err != nil {
				return SettingReloadOut{}, SettingReloadOut{}, err
			}
			out := SettingReloadOut{
				Revision:   snap.Revision,
				Generation: snap.Generation,
				FileExists: snap.FileExists,
				Warnings:   snap.Warnings,
			}
			return out, out, nil
		},
	)
	if err != nil {
		return SettingReloadOut{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Bus, event.DomainConfig)
	}
	return out, nil
}

var allowedLibrarySettingKeys = map[string]func(any) error{
	"citekey_template": func(v any) error {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return errs.New(errs.CodeInvalidArgument, "citekey_template must be a non-empty string")
		}
		if err := cite.ValidateKeyTemplate(s); err != nil {
			return errs.New(errs.CodeInvalidArgument, err.Error())
		}
		return nil
	},
	"filename_template": func(v any) error {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return errs.New(errs.CodeInvalidArgument, "filename_template must be a non-empty string")
		}
		return nil
	},
	"default_citation_style": func(v any) error {
		if _, ok := v.(string); !ok {
			return errs.New(errs.CodeInvalidArgument, "default_citation_style must be a string")
		}
		return nil
	},
	"attachment_link_mode": func(v any) error {
		s, ok := v.(string)
		if !ok || (s != "managed" && s != "linked") {
			return errs.New(errs.CodeInvalidArgument, "attachment_link_mode must be 'managed' or 'linked'")
		}
		return nil
	},
	"default_extract_schema_id": func(v any) error {
		if _, ok := v.(string); !ok {
			return errs.New(errs.CodeInvalidArgument, "default_extract_schema_id must be a string")
		}
		return nil
	},
	"library_name": func(v any) error {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return errs.New(errs.CodeInvalidArgument, "library_name must be a non-empty string")
		}
		return nil
	},
	"indexing.semantic_enabled": func(v any) error {
		if _, ok := v.(bool); !ok {
			return errs.New(errs.CodeInvalidArgument, "indexing.semantic_enabled must be a boolean")
		}
		return nil
	},
}

func handleLibrarySettingGet(ctx context.Context, deps SettingDeps, _ op.Caller, in LibrarySettingGetIn) (LibrarySettingGetOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return LibrarySettingGetOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	key := strings.TrimSpace(in.Key)
	if key != "" {
		if _, ok := allowedLibrarySettingKeys[key]; !ok {
			return LibrarySettingGetOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unknown or restricted library setting key %q", key))
		}
	}
	items, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (map[string]any, error) {
		q := `SELECT key, value FROM settings`
		var args []any
		if key != "" {
			q += ` WHERE key = ?`
			args = append(args, key)
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("query library settings: %w", err)
		}
		defer rows.Close()
		out := make(map[string]any)
		for rows.Next() {
			var k, raw string
			if err := rows.Scan(&k, &raw); err != nil {
				return nil, fmt.Errorf("scan library setting: %w", err)
			}
			if _, ok := allowedLibrarySettingKeys[k]; !ok {
				continue
			}
			var decoded any
			if json.Unmarshal([]byte(raw), &decoded) == nil {
				out[k] = decoded
			} else {
				out[k] = raw
			}
		}
		return out, rows.Err()
	})
	if err != nil {
		return LibrarySettingGetOut{}, err
	}
	if key != "" && len(items) == 0 {
		return LibrarySettingGetOut{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library setting %q not found", key))
	}
	return LibrarySettingGetOut{Items: items}, nil
}

func handleLibrarySettingSet(ctx context.Context, deps SettingDeps, caller op.Caller, in LibrarySettingSetIn) (LibrarySettingSetOut, error) {
	if err := requireTxDB(deps.DB); err != nil {
		return LibrarySettingSetOut{}, err
	}
	key := strings.TrimSpace(in.Key)
	if key == "" {
		return LibrarySettingSetOut{}, errs.New(errs.CodeInvalidArgument, "key is required")
	}
	validate, ok := allowedLibrarySettingKeys[key]
	if !ok {
		return LibrarySettingSetOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unknown or restricted library setting key %q", key))
	}
	if err := validate(in.Value); err != nil {
		return LibrarySettingSetOut{}, err
	}
	rawBytes, err := json.Marshal(in.Value)
	if err != nil {
		return LibrarySettingSetOut{}, errs.Wrap(errs.CodeInvalidArgument, "encode setting value", err)
	}
	if in.DryRun {
		return LibrarySettingSetOut{Key: key, Value: in.Value, DryRun: true}, nil
	}
	inputHash, err := hashOpInput(struct {
		Key   string
		Value string
	}{key, string(rawBytes)})
	if err != nil {
		return LibrarySettingSetOut{}, err
	}

	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newIdempotentReceiptKey(caller, "library-setting.set", in.IdempotentMeta),
		inputHash,
		func(tx *sql.Tx) (LibrarySettingSetOut, error) {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO settings (key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value
			`, key, string(rawBytes)); err != nil {
				return LibrarySettingSetOut{}, fmt.Errorf("upsert library setting: %w", err)
			}
			return LibrarySettingSetOut{Key: key, Value: in.Value}, nil
		},
		func(_ context.Context, out LibrarySettingSetOut, replayed bool) (LibrarySettingSetOut, error) {
			if !replayed {
				emitDomainEvent(deps.Bus, event.DomainConfig)
			}
			return out, nil
		},
	)
}

func hasServiceSecret(ctx context.Context, deps SettingDeps, sr config.SecretRef, defaultSlot, fallbackSlot string) bool {
	if !sr.IsZero() {
		return true
	}
	if deps.Secrets == nil {
		return false
	}
	for _, slot := range []string{defaultSlot, fallbackSlot} {
		if strings.TrimSpace(slot) == "" {
			continue
		}
		if st, err := deps.Secrets.Status(ctx, slot); err == nil && st.Status == "configured" {
			return true
		}
	}
	return false
}

func handleServiceList(ctx context.Context, deps SettingDeps) (ServiceListOut, error) {
	if deps.Config == nil {
		return ServiceListOut{}, errs.New(errs.CodeUnavailable, "config manager is not configured")
	}
	cfg := deps.Config.Snapshot().Config
	isLB := func(raw string) bool {
		if strings.TrimSpace(raw) == "" {
			return false
		}
		_, err := llm.ValidateEndpoint(raw, false)
		return err == nil
	}

	llmTarget := config.ResolveLLMTarget(cfg.Services)
	embTarget := config.ResolveEmbeddingTarget(cfg.Services)
	rerankTarget := config.ResolveRerankTarget(cfg.Services)

	items := []ServiceInfoView{
		{
			Name:      "llm",
			Kind:      "llm",
			Enabled:   llmTarget.Enabled,
			Provider:  llmTarget.Provider,
			Preset:    llmTarget.Preset,
			API:       llmTarget.API,
			Model:     llmTarget.Model,
			BaseURL:   llmTarget.URL,
			Loopback:  isLB(llmTarget.URL),
			HasSecret: hasServiceSecret(ctx, deps, llmTarget.APIKey, llmTarget.DefaultSlot, llmTarget.FallbackSlot),
		},
		{
			Name:      "embedding",
			Kind:      "embedding",
			Enabled:   embTarget.Enabled,
			Provider:  embTarget.Provider,
			Preset:    embTarget.Preset,
			Profile:   embTarget.Profile,
			Model:     effectiveEmbeddingModelDisplay(cfg.Services.Embedding),
			Dim:       effectiveEmbeddingDimDisplay(cfg.Services.Embedding),
			BaseURL:   embTarget.URL,
			Loopback:  embTarget.Provider == "builtin" || isLB(embTarget.URL),
			HasSecret: hasServiceSecret(ctx, deps, embTarget.APIKey, embTarget.DefaultSlot, embTarget.FallbackSlot),
		},
		{
			Name:      "rerank",
			Kind:      "rerank",
			Enabled:   rerankTarget.Enabled,
			Provider:  rerankTarget.Provider,
			Model:     rerankTarget.Model,
			BaseURL:   rerankTarget.URL,
			Loopback:  rerankTarget.Provider == "builtin" || isLB(rerankTarget.URL),
			HasSecret: hasServiceSecret(ctx, deps, rerankTarget.APIKey, rerankTarget.DefaultSlot, ""),
		},
		{
			Name:     "grobid",
			Kind:     "parser",
			Enabled:  cfg.Services.GROBID.Enabled,
			Provider: "grobid",
			BaseURL:  cfg.Services.GROBID.URL,
			Loopback: isLB(cfg.Services.GROBID.URL),
		},
		{
			Name:     "docling",
			Kind:     "parser",
			Enabled:  cfg.Services.Docling.Enabled,
			Provider: "docling",
			BaseURL:  cfg.Services.Docling.URL,
			Loopback: isLB(cfg.Services.Docling.URL),
		},
		mineruServiceInfo(ctx, deps, cfg.Services.MinerU, isLB),
		paddleocrServiceInfo(ctx, deps, cfg.Services.PaddleOCR, isLB),
	}
	return ServiceListOut{Items: items}, nil
}

// mineruServiceInfo describes the MinerU parser: a local service, or the
// MinerU cloud with its model version and whether a token is stored.
func mineruServiceInfo(ctx context.Context, deps SettingDeps, m config.MinerUServiceSettings, isLB func(string) bool) ServiceInfoView {
	if m.IsCloud() {
		model := strings.TrimSpace(m.CloudModel)
		if model == "" {
			model = config.MinerUCloudModelDefault
		}
		return ServiceInfoView{
			Name:      "mineru",
			Kind:      "parser",
			Enabled:   m.Enabled,
			Provider:  "mineru",
			Model:     model,
			BaseURL:   parse.DefaultMinerUCloudURL,
			Mode:      "cloud",
			HasSecret: hasServiceSecret(ctx, deps, config.SecretRef{}, secret.SlotMinerUAPIToken, ""),
		}
	}
	return ServiceInfoView{
		Name:     "mineru",
		Kind:     "parser",
		Enabled:  m.Enabled,
		Provider: "mineru",
		BaseURL:  m.URL,
		Loopback: isLB(m.URL),
	}
}

// paddleocrServiceInfo describes the PaddleOCR parser: a PaddleX serving
// instance, or AI Studio with its model and whether a token is stored.
func paddleocrServiceInfo(ctx context.Context, deps SettingDeps, p config.PaddleOCRServiceSettings, isLB func(string) bool) ServiceInfoView {
	if p.IsCloud() {
		model := strings.TrimSpace(p.CloudModel)
		if model == "" {
			model = config.PaddleOCRCloudModelDefault
		}
		return ServiceInfoView{
			Name:      "paddleocr",
			Kind:      "parser",
			Enabled:   p.Enabled,
			Provider:  "paddleocr",
			Model:     model,
			BaseURL:   parse.DefaultPaddleOCRCloudURL,
			Mode:      "cloud",
			HasSecret: hasServiceSecret(ctx, deps, config.SecretRef{}, secret.SlotPaddleOCRAPIToken, ""),
		}
	}
	return ServiceInfoView{
		Name:     "paddleocr",
		Kind:     "parser",
		Enabled:  p.Enabled,
		Provider: "paddleocr",
		BaseURL:  p.URL,
		Loopback: isLB(p.URL),
	}
}

func handleMCPClientList(ctx context.Context, deps SettingDeps, caller op.Caller) (MCPClientListOut, error) {
	if deps.Config == nil {
		return MCPClientListOut{}, errs.New(errs.CodeUnavailable, "config manager is not configured")
	}
	cfg := deps.Config.Snapshot().Config
	host := strings.TrimSpace(cfg.MCP.HTTPHost)
	if host == "" {
		host = "127.0.0.1"
	}
	port := cfg.MCP.HTTPPort
	if port <= 0 {
		port = config.DefaultMCPHTTPPort
	}
	opts := MCPClientGenOptions{
		BinaryPath: "armari",
		Library:    deps.libraryName(ctx, caller.LibraryID),
		HTTPURL:    fmt.Sprintf("http://%s:%d/mcp", host, port),
		Token:      "<YOUR_ARMARI_MCP_TOKEN>",
	}
	if caller.CanExposePaths() {
		if strings.TrimSpace(deps.MCPCLIPath) != "" {
			opts.BinaryPath = deps.MCPCLIPath
		}
		opts.DataDir = strings.TrimSpace(deps.DataDir)
		// No LibraryDir: the attachment directory belongs to the library's device
		// binding, and a running daemon rejects a --library-dir it cannot apply.
	}
	if deps.MCPConfigGen == nil {
		return MCPClientListOut{}, errs.New(errs.CodeUnavailable, "MCP client config generator is not configured")
	}
	items := deps.MCPConfigGen(opts)
	if items == nil {
		items = []MCPClientSnippetDTO{}
	}
	return MCPClientListOut{Items: items}, nil
}

func effectiveEmbeddingModelDisplay(emb config.EmbeddingServiceSettings) string {
	if strings.EqualFold(strings.TrimSpace(emb.Provider), "builtin") {
		if _, spec, err := embed.ResolveBuiltinSpec(emb.Profile, emb.Model, emb.Dim, ""); err == nil {
			return spec.Name
		}
	}
	return emb.Model
}

func effectiveEmbeddingDimDisplay(emb config.EmbeddingServiceSettings) int {
	if strings.EqualFold(strings.TrimSpace(emb.Provider), "builtin") {
		if _, spec, err := embed.ResolveBuiltinSpec(emb.Profile, emb.Model, emb.Dim, ""); err == nil {
			return spec.Dim
		}
	}
	return emb.Dim
}

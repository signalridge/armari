package config

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/secret"
)

const (
	// CurrentConfigVersion is the supported config_version in config.toml.
	CurrentConfigVersion = 1

	// DefaultMCPHTTPPort is the default local MCP HTTP port (disabled by default, M-C-30).
	DefaultMCPHTTPPort = 43115

	// DefaultLicense is the project's SPDX license identifier (F-11).
	DefaultLicense = "AGPL-3.0-or-later"
)

// DefaultSourceURL is the default Corresponding Source URL offered under AGPL §13.
// Forks may override it at build time via -ldflags="-X github.com/signalridge/armari/internal/platform/config.DefaultSourceURL=..."
// or at runtime via runtime.source_url in config.toml.
var DefaultSourceURL = "https://github.com/signalridge/armari"

// ReloadClass specifies how a configuration change takes effect (M-C-16).
type ReloadClass string

const (
	// ReloadLive takes effect immediately in the running daemon/app.
	ReloadLive ReloadClass = "live"
	// ReloadRestart requires restarting the daemon/service to take effect.
	ReloadRestart ReloadClass = "restart"
)

// NetworkMode controls which external network requests armari may send (M-R-13, M-C-30).
type NetworkMode string

const (
	NetworkOffline             NetworkMode = "offline"
	NetworkNoUpstream          NetworkMode = "no_upstream"
	NetworkIdentifiersOnly     NetworkMode = "identifiers_only"
	NetworkIdentifiersAndTitle NetworkMode = "identifiers_and_title"
)

// Valid reports whether m is a recognized NetworkMode.
func (m NetworkMode) Valid() bool {
	switch m {
	case NetworkOffline, NetworkNoUpstream, NetworkIdentifiersOnly, NetworkIdentifiersAndTitle:
		return true
	default:
		return false
	}
}

// SecretSourceKind identifies how a SecretRef resolves its credential (M-C-23).
type SecretSourceKind string

const (
	SecretSourceNone  SecretSourceKind = ""
	SecretSourceEnv   SecretSourceKind = "env"
	SecretSourceFile  SecretSourceKind = "file"
	SecretSourceStore SecretSourceKind = "store"
)

// SecretRef references an external secret using {env="..."}, {file="..."}, or {store="..."}.
// Command references are parsed only to return an explicit unsupported error in v1 (M-C-23).
type SecretRef struct {
	Env     string   `toml:"env,omitempty" sensitive:"false" reload:"restart"`
	File    string   `toml:"file,omitempty" sensitive:"false" reload:"restart"`
	Store   string   `toml:"store,omitempty" sensitive:"false" reload:"restart"`
	Command []string `toml:"command,omitempty" sensitive:"false" reload:"restart"`
}

// IsZero reports whether no secret source is configured.
func (r SecretRef) IsZero() bool {
	return strings.TrimSpace(r.Env) == "" &&
		strings.TrimSpace(r.File) == "" &&
		strings.TrimSpace(r.Store) == "" &&
		len(r.Command) == 0
}

// Kind returns the configured secret source kind, or SecretSourceNone if empty.
func (r SecretRef) Kind() SecretSourceKind {
	switch {
	case strings.TrimSpace(r.Env) != "":
		return SecretSourceEnv
	case strings.TrimSpace(r.File) != "":
		return SecretSourceFile
	case strings.TrimSpace(r.Store) != "":
		return SecretSourceStore
	default:
		return SecretSourceNone
	}
}

// ToSecretRef converts a config SecretRef to internal/platform/secret.Ref.
func (r SecretRef) ToSecretRef() secret.Ref {
	return secret.Ref{
		Env:     r.Env,
		File:    r.File,
		Store:   r.Store,
		Command: slices.Clone(r.Command),
	}
}

// Validate verifies that at most one of env, file, or store is set, and rejects command in v1.
func (r SecretRef) Validate() error {
	if len(r.Command) > 0 {
		return errs.Wrap(errs.CodeUnsupported, "secret reference \"command\" is not supported in v1", fmt.Errorf("%w: secret reference \"command\" is not supported in v1; use env, file, or store", ErrInvalidValue))
	}
	count := 0
	if strings.TrimSpace(r.Env) != "" {
		count++
	}
	if strings.TrimSpace(r.File) != "" {
		count++
	}
	if strings.TrimSpace(r.Store) != "" {
		count++
	}
	if count > 1 {
		return errs.Wrap(errs.CodeInvalidArgument, "secret reference must set at most one source", fmt.Errorf("%w: secret reference must set at most one of env, file, or store", ErrInvalidValue))
	}
	if strings.ContainsAny(r.Env, "\r\n\x00=") {
		return errs.Wrap(errs.CodeInvalidArgument, "invalid env variable name", fmt.Errorf("%w: invalid env variable name %q", ErrInvalidValue, r.Env))
	}
	if strings.ContainsAny(r.File, "\r\n\x00") {
		return errs.Wrap(errs.CodeInvalidArgument, "invalid secret file path", fmt.Errorf("%w: invalid secret file path %q", ErrInvalidValue, r.File))
	}
	if strings.ContainsAny(r.Store, "\r\n\x00") {
		return errs.Wrap(errs.CodeInvalidArgument, "invalid secret store key", fmt.Errorf("%w: invalid secret store key %q", ErrInvalidValue, r.Store))
	}
	return nil
}

// SecretResolver resolves validated SecretRef references.
type SecretResolver interface {
	Resolve(ctx context.Context, ref SecretRef) (string, error)
}

// NewSecretStoreResolver adapts an internal/platform/secret.Store into a SecretResolver.
func NewSecretStoreResolver(store *secret.Store) SecretResolver {
	return storeSecretResolver{store: store}
}

type storeSecretResolver struct {
	store *secret.Store
}

func (s storeSecretResolver) Resolve(ctx context.Context, ref SecretRef) (string, error) {
	if s.store == nil {
		return "", errs.New(errs.CodeUnavailable, "secret store is not initialized")
	}
	return s.store.ResolveRef(ctx, ref.ToSecretRef())
}

// ResolveSecret validates ref and resolves it through resolver.
// An empty SecretRef returns ("", nil).
func ResolveSecret(ctx context.Context, resolver SecretResolver, ref SecretRef) (string, error) {
	if err := ref.Validate(); err != nil {
		return "", err
	}
	if ref.IsZero() {
		return "", nil
	}
	if resolver == nil {
		return "", errs.New(errs.CodeUnavailable, "config: secret resolver is nil")
	}
	return resolver.Resolve(ctx, ref)
}

// Config is the single authoritative schema for device-wide ~/.config/armari/config.toml.
// Per-library state and authorizations (effective network mode, allowed import dirs,
// remote publication grants) live in device.db (R1c/R2), not in config.toml.
// Every leaf field carries `toml`, `sensitive`, and `reload` tags.
type Config struct {
	ConfigVersion int              `toml:"config_version" sensitive:"false" reload:"restart"`
	UI            UISettings       `toml:"ui"`
	Logging       LoggingSettings  `toml:"logging"`
	Privacy       PrivacySettings  `toml:"privacy"`
	Services      ServicesSettings `toml:"services"`
	Discover      DiscoverSettings `toml:"discover"`
	MCP           MCPSettings      `toml:"mcp"`
	Remote        RemoteSettings   `toml:"remote"`
	Runtime       RuntimeSettings  `toml:"runtime"`
	Secrets       SecretsSettings  `toml:"secrets"`
}

// UISettings controls user interface language, appearance, and shortcut overrides.
type UISettings struct {
	Language string            `toml:"language" sensitive:"false" reload:"live"`
	Theme    string            `toml:"theme" sensitive:"false" reload:"live"`
	Keymap   map[string]string `toml:"keymap,omitempty" sensitive:"false" reload:"live"`
}

// LoggingSettings controls log verbosity and content privacy (M-A-25).
type LoggingSettings struct {
	Level          string `toml:"level" sensitive:"false" reload:"live"`
	Format         string `toml:"format" sensitive:"false" reload:"restart"`
	IncludeContent bool   `toml:"include_content" sensitive:"false" reload:"live"`
	MaxSizeMB      int    `toml:"max_size_mb" sensitive:"false" reload:"restart"`
	MaxFiles       int    `toml:"max_files" sensitive:"false" reload:"restart"`
}

// PrivacySettings controls device-wide default outbound preferences.
// Per-library effective network modes are stored in device.db (R1c).
type PrivacySettings struct {
	DefaultNetworkMode NetworkMode `toml:"default_network_mode" sensitive:"false" reload:"live"`
	ScrapeIdentifier   bool        `toml:"scrape_identifier" sensitive:"false" reload:"live"`
	ScrapeTitle        bool        `toml:"scrape_title" sensitive:"false" reload:"live"`
	DownloadPDF        bool        `toml:"download_pdf" sensitive:"false" reload:"live"`
	LayoutParse        bool        `toml:"layout_parse" sensitive:"false" reload:"live"`
	Embedding          bool        `toml:"embedding" sensitive:"false" reload:"live"`
	Extract            bool        `toml:"extract" sensitive:"false" reload:"live"`
	UpdateCheck        bool        `toml:"update_check" sensitive:"false" reload:"live"`
	CrossrefMailto     string      `toml:"crossref_mailto" sensitive:"false" reload:"live"`
}

// ServicesSettings configures external parser, embedding, reranking, and LLM services.
type ServicesSettings struct {
	GROBID    ParserServiceSettings    `toml:"grobid"`
	Docling   ParserServiceSettings    `toml:"docling"`
	MinerU    MinerUServiceSettings    `toml:"mineru"`
	PaddleOCR PaddleOCRServiceSettings `toml:"paddleocr"`
	Embedding EmbeddingServiceSettings `toml:"embedding"`
	Rerank    RerankServiceSettings    `toml:"rerank"`
	LLM       LLMServiceSettings       `toml:"llm"`
	Anthropic AnthropicServiceSettings `toml:"anthropic"`
}

// ParserServiceSettings configures an external PDF parser service.
type ParserServiceSettings struct {
	Enabled bool   `toml:"enabled" sensitive:"false" reload:"live"`
	URL     string `toml:"url" sensitive:"false" reload:"live"`
}

// MinerU service modes. In cloud mode the PDF goes to mineru.net and url is
// not used; the API token lives in the secret slot mineru_api_token (spec.md §8.5, §20.5).
const (
	MinerUModeLocal = "local"
	MinerUModeCloud = "cloud"
	// MinerUCloudModelDefault is the cloud model_version used when none is set.
	MinerUCloudModelDefault = "vlm"
)

// MinerUServiceSettings configures the MinerU parser: a service the user runs
// (mode "local", url) or the MinerU cloud (mode "cloud", cloud_model).
type MinerUServiceSettings struct {
	Enabled bool   `toml:"enabled" sensitive:"false" reload:"live"`
	URL     string `toml:"url" sensitive:"false" reload:"live"`
	// Mode is "local" (default) or "cloud".
	Mode string `toml:"mode" sensitive:"false" reload:"live"`
	// CloudModel is the mineru.net model_version: "vlm" (default) or "pipeline".
	CloudModel string `toml:"cloud_model" sensitive:"false" reload:"live"`
}

// IsCloud reports whether the cloud backend is selected.
func (s MinerUServiceSettings) IsCloud() bool {
	return strings.EqualFold(strings.TrimSpace(s.Mode), MinerUModeCloud)
}

// PaddleOCR service modes. In cloud mode the PDF goes to Baidu AI Studio and url
// is not used; the access token lives in the secret slot paddleocr_api_token.
const (
	PaddleOCRModeLocal = "local"
	PaddleOCRModeCloud = "cloud"
	// PaddleOCRCloudModelDefault is the AI Studio model used when none is set.
	PaddleOCRCloudModelDefault = "PaddleOCR-VL-1.5"
)

// PaddleOCRServiceSettings configures the PaddleOCR-VL / PP-StructureV3 parser:
// a PaddleX serving instance the user runs (mode "local", url) or AI Studio
// (mode "cloud", cloud_model). The request options below apply to both modes.
type PaddleOCRServiceSettings struct {
	Enabled bool   `toml:"enabled" sensitive:"false" reload:"live"`
	URL     string `toml:"url" sensitive:"false" reload:"live"`
	// Mode is "local" (default) or "cloud".
	Mode string `toml:"mode" sensitive:"false" reload:"live"`
	// CloudModel is the AI Studio model, e.g. "PaddleOCR-VL-1.5" or "PP-StructureV3".
	CloudModel string `toml:"cloud_model" sensitive:"false" reload:"live"`
	// ChartRecognition reads charts into data (useChartRecognition).
	ChartRecognition bool `toml:"chart_recognition" sensitive:"false" reload:"live"`
	// RestructurePages merges tables that continue across pages (PaddleOCR-VL).
	RestructurePages bool `toml:"restructure_pages" sensitive:"false" reload:"live"`
	// MarkdownIgnoreLabels overrides the block labels left out of the result;
	// empty keeps the default page furniture list.
	MarkdownIgnoreLabels []string `toml:"markdown_ignore_labels" sensitive:"false" reload:"live"`
}

// IsCloud reports whether the cloud backend is selected.
func (s PaddleOCRServiceSettings) IsCloud() bool {
	return strings.EqualFold(strings.TrimSpace(s.Mode), PaddleOCRModeCloud)
}

// EmbeddingServiceSettings configures the embedding provider, built-in profile, and opt-in reranker.
type EmbeddingServiceSettings struct {
	Provider      string    `toml:"provider" sensitive:"false" reload:"live"`
	Preset        string    `toml:"preset" sensitive:"false" reload:"live"`
	Profile       string    `toml:"profile" sensitive:"false" reload:"live"`
	URL           string    `toml:"url" sensitive:"false" reload:"live"`
	Model         string    `toml:"model" sensitive:"false" reload:"live"`
	Dim           int       `toml:"dim" sensitive:"false" reload:"live"`
	APIKey        SecretRef `toml:"api_key,omitempty" sensitive:"true" reload:"live"`
	RerankEnabled bool      `toml:"rerank_enabled" sensitive:"false" reload:"live"`
	RerankModel   string    `toml:"rerank_model" sensitive:"false" reload:"live"`
	RerankTopK    int       `toml:"rerank_top_k" sensitive:"false" reload:"live"`
}

// EffectiveRerankTopK clamps RerankTopK into [1, 30], defaulting to 10 when unset.
func (e EmbeddingServiceSettings) EffectiveRerankTopK() int {
	if e.RerankTopK <= 0 {
		return 10
	}
	if e.RerankTopK > 30 {
		return 30
	}
	return e.RerankTopK
}

// RerankServiceSettings configures an optional cross-encoder reranking provider.
type RerankServiceSettings struct {
	Provider string    `toml:"provider" sensitive:"false" reload:"live"`
	URL      string    `toml:"url" sensitive:"false" reload:"live"`
	Model    string    `toml:"model" sensitive:"false" reload:"live"`
	TopN     int       `toml:"top_n" sensitive:"false" reload:"live"`
	APIKey   SecretRef `toml:"api_key,omitempty" sensitive:"true" reload:"live"`
}

// LLMServiceSettings configures the LLM extraction provider and endpoint.
type LLMServiceSettings struct {
	Provider string    `toml:"provider" sensitive:"false" reload:"live"`
	Preset   string    `toml:"preset" sensitive:"false" reload:"live"`
	API      string    `toml:"api" sensitive:"false" reload:"live"`
	URL      string    `toml:"url" sensitive:"false" reload:"live"`
	Model    string    `toml:"model" sensitive:"false" reload:"live"`
	APIKey   SecretRef `toml:"api_key,omitempty" sensitive:"true" reload:"live"`
}

// AnthropicServiceSettings configures Anthropic API access when llm.provider = "anthropic".
type AnthropicServiceSettings struct {
	URL    string    `toml:"url" sensitive:"false" reload:"live"`
	Model  string    `toml:"model" sensitive:"false" reload:"live"`
	APIKey SecretRef `toml:"api_key,omitempty" sensitive:"true" reload:"live"`
}

// DiscoverSettings configures per-source checkbox overrides for online discovery (M-P-24).
type DiscoverSettings struct {
	Sources map[string]bool `toml:"sources,omitempty" sensitive:"false" reload:"live"`
}

// MCPSettings configures local loopback MCP HTTP transport and device-wide per-tool preferences.
// Per-library import directory grants and write authorizations live in device.db (R1c/R2).
type MCPSettings struct {
	HTTPEnabled    bool            `toml:"http_enabled" sensitive:"false" reload:"restart"`
	HTTPHost       string          `toml:"http_host" sensitive:"false" reload:"restart"`
	HTTPPort       int             `toml:"http_port" sensitive:"false" reload:"restart"`
	HTTPToken      SecretRef       `toml:"http_token,omitempty" sensitive:"true" reload:"live"`
	AllowedOrigins []string        `toml:"allowed_origins,omitempty" sensitive:"false" reload:"live"`
	Tools          map[string]bool `toml:"tools,omitempty" sensitive:"false" reload:"live"`
}

// MaxParseConcurrency is the largest value of runtime.parse_concurrency and
// runtime.parse_remote_concurrency.
const MaxParseConcurrency = 16

// RuntimeSettings configures device-wide daemon runtime behavior.
type RuntimeSettings struct {
	PauseOnBattery bool `toml:"pause_on_battery" sensitive:"false" reload:"live"`
	// ParseConcurrency is how many PDFs the local CPU-bound parsers (builtin,
	// and external parsers on this machine) handle at once. The lane size is
	// fixed when the app starts, so a change applies after a restart.
	ParseConcurrency int `toml:"parse_concurrency" sensitive:"false" reload:"restart"`
	// ParseRemoteConcurrency is the same for parsers that run elsewhere (cloud
	// parsers, a parser service on another machine).
	ParseRemoteConcurrency int    `toml:"parse_remote_concurrency" sensitive:"false" reload:"restart"`
	SourceURL              string `toml:"source_url" sensitive:"false" reload:"live"`
}

// EffectiveSourceURL returns the configured runtime.source_url if non-empty,
// falling back to DefaultSourceURL.
func (c Config) EffectiveSourceURL() string {
	if u := strings.TrimSpace(c.Runtime.SourceURL); u != "" {
		return u
	}
	return strings.TrimSpace(DefaultSourceURL)
}

// SecretsSettings configures the credential backend selection (M-C-21, M-C-22).
type SecretsSettings struct {
	Backend  string `toml:"backend" sensitive:"false" reload:"restart"`
	FilePath string `toml:"file_path" sensitive:"false" reload:"restart"`
}

// DefaultConfig returns the built-in default configuration (C-0, M-C-04, M-C-30, M-A-25).
// Without Options.MCPToolDefaults, MCP.Tools starts empty and only explicit file values apply.
func DefaultConfig() Config {
	return DefaultConfigWithTools(nil)
}

// DefaultConfigWithTools returns DefaultConfig with MCP.Tools seeded from toolDefaults
// when provided (R2 supplies the op registry defaults).
func DefaultConfigWithTools(toolDefaults map[string]bool) Config {
	var tools map[string]bool
	if toolDefaults != nil {
		tools = maps.Clone(toolDefaults)
	}
	return Config{
		ConfigVersion: CurrentConfigVersion,
		UI: UISettings{
			Language: "system",
			Theme:    "system",
		},
		Logging: LoggingSettings{
			Level:          "info",
			Format:         "text",
			IncludeContent: false,
			MaxSizeMB:      20,
			MaxFiles:       5,
		},
		Privacy: PrivacySettings{
			DefaultNetworkMode: NetworkOffline,
			ScrapeIdentifier:   true,
			ScrapeTitle:        true,
			DownloadPDF:        true,
			LayoutParse:        true,
			Embedding:          true,
			Extract:            true,
			UpdateCheck:        true,
		},
		Services: ServicesSettings{
			GROBID: ParserServiceSettings{
				Enabled: false,
				URL:     "http://127.0.0.1:8070",
			},
			Docling: ParserServiceSettings{
				Enabled: false,
				URL:     "http://127.0.0.1:5001",
			},
			MinerU: MinerUServiceSettings{
				Enabled:    false,
				URL:        "http://127.0.0.1:8000",
				Mode:       MinerUModeLocal,
				CloudModel: MinerUCloudModelDefault,
			},
			PaddleOCR: PaddleOCRServiceSettings{
				Enabled:    false,
				URL:        "http://127.0.0.1:8080",
				Mode:       PaddleOCRModeLocal,
				CloudModel: PaddleOCRCloudModelDefault,
			},
			Embedding: EmbeddingServiceSettings{
				Provider:    "builtin",
				Profile:     "fast",
				URL:         "http://127.0.0.1:11434",
				RerankModel: "BAAI/bge-reranker-base",
				RerankTopK:  10,
			},
			Rerank: RerankServiceSettings{
				Provider: "none",
			},
			LLM: LLMServiceSettings{
				Provider: "none",
				URL:      "http://127.0.0.1:11434",
			},
			Anthropic: AnthropicServiceSettings{
				URL: "https://api.anthropic.com",
			},
		},
		MCP: MCPSettings{
			HTTPEnabled: false,
			HTTPHost:    "127.0.0.1",
			HTTPPort:    DefaultMCPHTTPPort,
			Tools:       tools,
		},
		Runtime: RuntimeSettings{
			PauseOnBattery:         false,
			ParseConcurrency:       2,
			ParseRemoteConcurrency: 4,
			SourceURL:              strings.TrimSpace(DefaultSourceURL),
		},
		Secrets: SecretsSettings{
			Backend: "",
		},
	}
}

// KeySpec describes one leaf configuration key derived from Config struct tags.
type KeySpec struct {
	Path       string
	Segments   []string
	Section    string
	Sensitive  bool
	Reload     ReloadClass
	Type       reflect.Type
	indexChain []int
}

var (
	secretRefType = reflect.TypeOf(SecretRef{})
	stringMapType = reflect.TypeOf(map[string]string{})
	boolMapType   = reflect.TypeOf(map[string]bool{})
	schemaIndex   = buildSchemaIndex()
	schemaByPath  = indexSchemaByPath(schemaIndex)
)

// SchemaKeys returns all leaf configuration keys in deterministic schema order.
func SchemaKeys() []KeySpec {
	out := make([]KeySpec, len(schemaIndex))
	for i, k := range schemaIndex {
		k.Segments = slices.Clone(k.Segments)
		k.indexChain = slices.Clone(k.indexChain)
		out[i] = k
	}
	return out
}

// LookupKey finds the KeySpec for a dotted key path (e.g. "ui.theme").
func LookupKey(key string) (KeySpec, bool) {
	k, ok := schemaByPath[key]
	if !ok {
		return KeySpec{}, false
	}
	k.Segments = slices.Clone(k.Segments)
	k.indexChain = slices.Clone(k.indexChain)
	return k, true
}

// ResolveKey resolves a key path (including dynamic map entries "ui.keymap.<actionId>"
// and "mcp.tools.<toolName>") to its KeySpec, segmented TOML path, and entry type.
func ResolveKey(key string) (spec KeySpec, segs []string, entryType reflect.Type, isMapEntry bool, ok bool) {
	if s, found := LookupKey(key); found {
		return s, s.Segments, s.Type, false, true
	}
	if strings.HasPrefix(key, "ui.keymap.") {
		actionID := strings.TrimPrefix(key, "ui.keymap.")
		if actionID == "" {
			return KeySpec{}, nil, nil, false, false
		}
		s, _ := LookupKey("ui.keymap")
		return s, []string{"ui", "keymap", actionID}, reflect.TypeOf(""), true, true
	}
	if strings.HasPrefix(key, "mcp.tools.") {
		toolName := strings.TrimPrefix(key, "mcp.tools.")
		if toolName == "" {
			return KeySpec{}, nil, nil, false, false
		}
		s, _ := LookupKey("mcp.tools")
		return s, []string{"mcp", "tools", toolName}, reflect.TypeOf(false), true, true
	}
	if strings.HasPrefix(key, "discover.sources.") {
		sourceName := strings.TrimPrefix(key, "discover.sources.")
		if sourceName == "" {
			return KeySpec{}, nil, nil, false, false
		}
		s, _ := LookupKey("discover.sources")
		return s, []string{"discover", "sources", sourceName}, reflect.TypeOf(false), true, true
	}
	return KeySpec{}, nil, nil, false, false
}

// schemaChildKeys returns the exact-case TOML field names under prefix derived from schemaIndex.
func schemaChildKeys(prefix ...string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, spec := range schemaIndex {
		if len(spec.Segments) <= len(prefix) {
			continue
		}
		match := true
		for i, p := range prefix {
			if spec.Segments[i] != p {
				match = false
				break
			}
		}
		if match {
			child := spec.Segments[len(prefix)]
			if !seen[child] {
				seen[child] = true
				out = append(out, child)
			}
		}
	}
	return out
}

func indexSchemaByPath(specs []KeySpec) map[string]KeySpec {
	m := make(map[string]KeySpec, len(specs))
	for _, s := range specs {
		m[s.Path] = s
	}
	return m
}

func buildSchemaIndex() []KeySpec {
	var specs []KeySpec
	collectSchemaKeys(reflect.TypeOf(Config{}), nil, nil, &specs)
	return specs
}

func collectSchemaKeys(t reflect.Type, prefix []string, idxPrefix []int, out *[]KeySpec) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := parseTOMLTagName(f.Tag.Get("toml"))
		if name == "" || name == "-" {
			continue
		}
		segs := append(slices.Clone(prefix), name)
		chain := append(slices.Clone(idxPrefix), i)
		ft := f.Type
		if ft.Kind() == reflect.Struct && ft != secretRefType {
			collectSchemaKeys(ft, segs, chain, out)
			continue
		}
		sens := f.Tag.Get("sensitive") == "true"
		rel := ReloadClass(f.Tag.Get("reload"))
		*out = append(*out, KeySpec{
			Path:       strings.Join(segs, "."),
			Segments:   segs,
			Section:    segs[0],
			Sensitive:  sens,
			Reload:     rel,
			Type:       ft,
			indexChain: chain,
		})
	}
}

func parseTOMLTagName(tag string) string {
	if tag == "" {
		return ""
	}
	name, _, _ := strings.Cut(tag, ",")
	return strings.TrimSpace(name)
}

func isWriteOrNetworkTool(name string, toolDefaults map[string]bool) bool {
	if toolDefaults == nil {
		return false
	}
	def, known := toolDefaults[name]
	if !known {
		return true
	}
	return !def
}

// securityCapabilityForPath classifies a key path into its security capability
// ("privacy", "mcp.write", "mcp.http", "secrets"), or "" for non-security keys.
func securityCapabilityForPath(path string, toolDefaults map[string]bool) string {
	switch {
	case path == "privacy" || strings.HasPrefix(path, "privacy."):
		return "privacy"
	case path == "secrets" || strings.HasPrefix(path, "secrets."):
		return "secrets"
	case strings.HasPrefix(path, "mcp.tools."):
		toolName := strings.TrimPrefix(path, "mcp.tools.")
		if isWriteOrNetworkTool(toolName, toolDefaults) {
			return "mcp.write"
		}
		return ""
	case path == "mcp.tools":
		return "mcp.write"
	case path == "mcp" || strings.HasPrefix(path, "mcp."):
		return "mcp.http"
	case path == "remote" || strings.HasPrefix(path, "remote."):
		return "remote"
	default:
		return ""
	}
}

func nearestKey(target string) string {
	out := make([]string, len(schemaIndex))
	for i, s := range schemaIndex {
		out[i] = s.Path
	}
	return nearestInList(target, out)
}

func nearestToolName(target string, toolDefaults map[string]bool) string {
	if len(toolDefaults) == 0 {
		return ""
	}
	candidates := make([]string, 0, len(toolDefaults))
	for k := range toolDefaults {
		candidates = append(candidates, k)
	}
	return nearestInList(target, candidates)
}

func nearestInList(target string, candidates []string) string {
	best := ""
	bestDist := 1<<30 - 1
	targetLower := strings.ToLower(target)
	for _, cand := range candidates {
		d := levenshtein(targetLower, strings.ToLower(cand))
		if d < bestDist || (d == bestDist && cand < best) {
			bestDist = d
			best = cand
		}
	}
	limit := max(3, len(target)/3+1)
	if bestDist <= limit {
		return best
	}
	return ""
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(
				curr[j-1]+1,
				prev[j]+1,
				prev[j-1]+cost,
			)
		}
		copy(prev, curr)
	}
	return prev[len(rb)]
}

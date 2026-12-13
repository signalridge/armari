package config

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/signalridge/armari/internal/platform/netutil"
	"github.com/signalridge/armari/internal/platform/secret"
	"golang.org/x/text/language"
)

const (
	// WarningUnknownKey indicates an unrecognized TOML key was encountered.
	WarningUnknownKey = "unknownKey"
	// WarningSecuritySectionDisabled indicates an error in a security section disabled that capability.
	WarningSecuritySectionDisabled = "securitySectionDisabled"
	// WarningNewerVersion indicates config.toml was written by a newer armari; unknown
	// settings are ignored and the file is never written back (M-C-19).
	WarningNewerVersion = "newerVersion"
)

var (
	// ErrInvalidValue indicates a setting value failed validation.
	ErrInvalidValue = errors.New("config: invalid setting value")
	// ErrUnknownKey indicates an unrecognized key was passed to Apply.
	ErrUnknownKey = errors.New("config: unknown setting key")
	// ErrUnsupportedVersion indicates config_version is newer than supported.
	ErrUnsupportedVersion = errors.New("config: unsupported config_version")
	// ErrRevisionConflict indicates Apply expected a different file content revision.
	ErrRevisionConflict = errors.New("config: revision conflict")
)

// Capabilities reports which security-sensitive capabilities are currently permitted.
type Capabilities struct {
	PrivacyAllowed  bool `json:"privacyAllowed"`
	MCPWriteAllowed bool `json:"mcpWriteAllowed"`
	MCPHTTPAllowed  bool `json:"mcpHttpAllowed"`
	RemoteAllowed   bool `json:"remoteAllowed"`
	SecretsAllowed  bool `json:"secretsAllowed"`
}

func defaultCapabilities() Capabilities {
	return Capabilities{
		PrivacyAllowed:  true,
		MCPWriteAllowed: true,
		MCPHTTPAllowed:  true,
		RemoteAllowed:   true,
		SecretsAllowed:  true,
	}
}

// Warning describes a non-fatal diagnostic produced while loading config.toml.
type Warning struct {
	Code       string `json:"code"`
	Key        string `json:"key,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
	Message    string `json:"message"`
}

// LoadResult holds the decoded config, content revision, capabilities, and diagnostics.
type LoadResult struct {
	Config        Config
	Revision      string
	HigherVersion bool
	// FileVersion is the config_version found in the file (0 when absent or unreadable).
	FileVersion   int
	Capabilities  Capabilities
	Warnings      []Warning
	SectionErrors map[string]string
}

// Validate validates the entire Config strictly (used before writing in Apply).
func (c Config) Validate() error {
	if err := validateVersion(c.ConfigVersion); err != nil {
		return err
	}
	if err := c.UI.Validate(); err != nil {
		return err
	}
	if err := c.Logging.Validate(); err != nil {
		return err
	}
	if err := c.Privacy.Validate(); err != nil {
		return err
	}
	if err := c.Services.Validate(); err != nil {
		return err
	}
	if err := c.Discover.Validate(); err != nil {
		return err
	}
	if err := c.MCP.Validate(); err != nil {
		return err
	}
	if err := c.Remote.Validate(); err != nil {
		return err
	}
	if err := c.Runtime.Validate(); err != nil {
		return err
	}
	if err := c.Secrets.Validate(); err != nil {
		return err
	}
	return nil
}

func validateVersion(v int) error {
	if v == 0 {
		return nil
	}
	if v < 0 {
		return fmt.Errorf("%w: config_version must be >= 1, got %d", ErrInvalidValue, v)
	}
	if v > activeConfigVersion {
		return fmt.Errorf("%w: got %d, max supported is %d", ErrUnsupportedVersion, v, activeConfigVersion)
	}
	return nil
}

// Validate validates UI settings including duplicate shortcut bindings.
func (u UISettings) Validate() error {
	lang := strings.TrimSpace(u.Language)
	if lang != "" && lang != "system" {
		if strings.ContainsAny(lang, " \t\r\n\x00") {
			return fmt.Errorf("%w: ui.language %q", ErrInvalidValue, u.Language)
		}
		if _, err := language.Parse(lang); err != nil {
			return fmt.Errorf("%w: ui.language %q: %v", ErrInvalidValue, u.Language, err)
		}
	}
	switch u.Theme {
	case "", "system", "light", "dark":
	default:
		return fmt.Errorf("%w: ui.theme %q (want system, light, or dark)", ErrInvalidValue, u.Theme)
	}
	if len(u.Keymap) > 0 {
		actions := make([]string, 0, len(u.Keymap))
		for actionID := range u.Keymap {
			actions = append(actions, actionID)
		}
		sort.Strings(actions)
		seenShortcuts := make(map[string]string, len(actions))
		for _, actionID := range actions {
			if strings.TrimSpace(actionID) == "" || containsControlChars(actionID) {
				return fmt.Errorf("%w: invalid ui.keymap action id %q", ErrInvalidValue, actionID)
			}
			shortcut := u.Keymap[actionID]
			if containsControlChars(shortcut) {
				return fmt.Errorf("%w: ui.keymap.%s contains control characters", ErrInvalidValue, actionID)
			}
			norm := strings.ToLower(strings.TrimSpace(shortcut))
			if norm == "" {
				continue
			}
			if prevAction, dup := seenShortcuts[norm]; dup {
				return fmt.Errorf("%w: duplicate ui.keymap shortcut %q bound to both %q and %q", ErrInvalidValue, shortcut, prevAction, actionID)
			}
			seenShortcuts[norm] = actionID
		}
	}
	return nil
}

// Validate validates logging settings.
func (l LoggingSettings) Validate() error {
	switch l.Level {
	case "", "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("%w: logging.level %q (want debug, info, warn, or error)", ErrInvalidValue, l.Level)
	}
	switch l.Format {
	case "", "text", "json":
	default:
		return fmt.Errorf("%w: logging.format %q (want text or json)", ErrInvalidValue, l.Format)
	}
	if l.MaxSizeMB < 1 || l.MaxSizeMB > 10240 {
		return fmt.Errorf("%w: logging.max_size_mb %d out of range [1, 10240]", ErrInvalidValue, l.MaxSizeMB)
	}
	if l.MaxFiles < 1 || l.MaxFiles > 100 {
		return fmt.Errorf("%w: logging.max_files %d out of range [1, 100]", ErrInvalidValue, l.MaxFiles)
	}
	return nil
}

// Validate validates privacy defaults.
func (p PrivacySettings) Validate() error {
	if !p.DefaultNetworkMode.Valid() {
		return fmt.Errorf("%w: privacy.default_network_mode %q", ErrInvalidValue, p.DefaultNetworkMode)
	}
	mailto := strings.TrimSpace(p.CrossrefMailto)
	if mailto != "" {
		if containsControlChars(mailto) {
			return fmt.Errorf("%w: privacy.crossref_mailto contains control characters", ErrInvalidValue)
		}
		addr, err := mail.ParseAddress(mailto)
		if err != nil || addr.Address != mailto {
			return fmt.Errorf("%w: privacy.crossref_mailto %q is not a valid email address", ErrInvalidValue, p.CrossrefMailto)
		}
	}
	return nil
}

// Validate validates external service settings (E-06: prevents invalid endpoints from persisting).
func (s ServicesSettings) Validate() error {
	if err := validateParserService("services.grobid", s.GROBID); err != nil {
		return err
	}
	if err := validateParserService("services.docling", s.Docling); err != nil {
		return err
	}
	if err := s.MinerU.Validate(); err != nil {
		return err
	}
	if err := s.PaddleOCR.Validate(); err != nil {
		return err
	}
	if err := s.Embedding.Validate(); err != nil {
		return err
	}
	if err := s.Rerank.Validate(); err != nil {
		return err
	}
	if err := s.LLM.Validate(); err != nil {
		return err
	}
	if err := s.Anthropic.Validate(); err != nil {
		return err
	}
	return nil
}

// Validate validates the MinerU settings. The url is only used (and so only
// required) in local mode; the cloud has a fixed address.
func (m MinerUServiceSettings) Validate() error {
	switch strings.ToLower(strings.TrimSpace(m.Mode)) {
	case "", MinerUModeLocal, MinerUModeCloud:
	default:
		return fmt.Errorf("%w: services.mineru.mode %q (want local or cloud)", ErrInvalidValue, m.Mode)
	}
	switch strings.TrimSpace(m.CloudModel) {
	case "", "vlm", "pipeline":
	default:
		return fmt.Errorf("%w: services.mineru.cloud_model %q (want vlm or pipeline)", ErrInvalidValue, m.CloudModel)
	}
	local := m
	if m.IsCloud() {
		local.Enabled = false // a stale local url must not block the cloud
	}
	return validateParserService("services.mineru", ParserServiceSettings{Enabled: local.Enabled, URL: local.URL})
}

// Validate validates the PaddleOCR settings. The url is only required in local mode.
func (m PaddleOCRServiceSettings) Validate() error {
	switch strings.ToLower(strings.TrimSpace(m.Mode)) {
	case "", PaddleOCRModeLocal, PaddleOCRModeCloud:
	default:
		return fmt.Errorf("%w: services.paddleocr.mode %q (want local or cloud)", ErrInvalidValue, m.Mode)
	}
	if model := strings.TrimSpace(m.CloudModel); model != "" && (len(model) > 64 || containsControlChars(model) || strings.ContainsAny(model, " /\\")) {
		return fmt.Errorf("%w: services.paddleocr.cloud_model %q is not a model name", ErrInvalidValue, m.CloudModel)
	}
	for _, l := range m.MarkdownIgnoreLabels {
		if t := strings.TrimSpace(l); t == "" || len(t) > 64 || containsControlChars(t) {
			return fmt.Errorf("%w: services.paddleocr.markdown_ignore_labels has an invalid label %q", ErrInvalidValue, l)
		}
	}
	local := m
	if m.IsCloud() {
		local.Enabled = false // a stale local url must not block the cloud
	}
	return validateParserService("services.paddleocr", ParserServiceSettings{Enabled: local.Enabled, URL: local.URL})
}

func validateParserService(prefix string, p ParserServiceSettings) error {
	u := strings.TrimSpace(p.URL)
	if p.Enabled && u == "" {
		return fmt.Errorf("%w: %s.url is required when %s.enabled = true", ErrInvalidValue, prefix, prefix)
	}
	if u != "" {
		if err := validateHTTPServiceURL(prefix+".url", u); err != nil {
			return err
		}
	}
	return nil
}

// Validate validates embedding service configuration.
func (e EmbeddingServiceSettings) Validate() error {
	if !IsValidEmbeddingProvider(e.Provider) {
		return fmt.Errorf("%w: services.embedding.provider %q", ErrInvalidValue, e.Provider)
	}
	switch strings.ToLower(strings.TrimSpace(e.Profile)) {
	case "", "fast", "quality", "max":
	default:
		return fmt.Errorf("%w: services.embedding.profile %q (want fast, quality, or max)", ErrInvalidValue, e.Profile)
	}
	preset, _, presetOK := CanonicalOpenAICompatPreset(e.Preset)
	if !presetOK {
		return fmt.Errorf("%w: services.embedding.preset %q", ErrInvalidValue, e.Preset)
	}
	prov := strings.ToLower(strings.TrimSpace(e.Provider))
	if preset != "" && prov != "" && prov != "none" && prov != "openai-compatible" {
		return fmt.Errorf("%w: services.embedding.preset %q is only valid when services.embedding.provider = \"openai-compatible\"", ErrInvalidValue, e.Preset)
	}
	u := strings.TrimSpace(e.URL)
	if (prov == "ollama" || (prov == "openai-compatible" && preset == "")) && u == "" {
		return fmt.Errorf("%w: services.embedding.url is required for provider %q", ErrInvalidValue, e.Provider)
	}
	if u != "" {
		if err := validateHTTPServiceURL("services.embedding.url", u); err != nil {
			return err
		}
	}
	if e.Dim < 0 || e.Dim > 65536 {
		return fmt.Errorf("%w: services.embedding.dim %d out of range [0, 65536]", ErrInvalidValue, e.Dim)
	}
	if containsControlChars(e.Model) {
		return fmt.Errorf("%w: services.embedding.model contains control characters", ErrInvalidValue)
	}
	if e.RerankTopK < 0 || e.RerankTopK > 30 {
		return fmt.Errorf("%w: services.embedding.rerank_top_k %d out of range [0, 30]", ErrInvalidValue, e.RerankTopK)
	}
	if containsControlChars(e.RerankModel) {
		return fmt.Errorf("%w: services.embedding.rerank_model contains control characters", ErrInvalidValue)
	}
	if err := e.APIKey.Validate(); err != nil {
		return fmt.Errorf("services.embedding.api_key: %w", err)
	}
	return nil
}

// Validate validates rerank service configuration.
func (r RerankServiceSettings) Validate() error {
	if !IsValidRerankProvider(r.Provider) {
		return fmt.Errorf("%w: services.rerank.provider %q", ErrInvalidValue, r.Provider)
	}
	prov := strings.ToLower(strings.TrimSpace(r.Provider))
	u := strings.TrimSpace(r.URL)
	if prov == "rerank-compatible" && u == "" {
		return fmt.Errorf("%w: services.rerank.url is required for provider %q", ErrInvalidValue, r.Provider)
	}
	if u != "" {
		if err := validateHTTPServiceURL("services.rerank.url", u); err != nil {
			return err
		}
	}
	if r.TopN < 0 || r.TopN > 30 {
		return fmt.Errorf("%w: services.rerank.top_n %d out of range [0, 30]", ErrInvalidValue, r.TopN)
	}
	if containsControlChars(r.Model) {
		return fmt.Errorf("%w: services.rerank.model contains control characters", ErrInvalidValue)
	}
	if err := r.APIKey.Validate(); err != nil {
		return fmt.Errorf("services.rerank.api_key: %w", err)
	}
	return nil
}

// Validate validates LLM service configuration.
func (l LLMServiceSettings) Validate() error {
	if !IsValidLLMProvider(l.Provider) {
		return fmt.Errorf("%w: services.llm.provider %q", ErrInvalidValue, l.Provider)
	}
	preset, _, presetOK := CanonicalOpenAICompatPreset(l.Preset)
	if !presetOK {
		return fmt.Errorf("%w: services.llm.preset %q", ErrInvalidValue, l.Preset)
	}
	if !IsValidLLMAPI(l.API) {
		return fmt.Errorf("%w: services.llm.api %q", ErrInvalidValue, l.API)
	}
	prov := strings.ToLower(strings.TrimSpace(l.Provider))
	if preset != "" && prov != "" && prov != "none" && prov != "openai-compatible" {
		return fmt.Errorf("%w: services.llm.preset %q is only valid when services.llm.provider = \"openai-compatible\"", ErrInvalidValue, l.Preset)
	}
	if strings.EqualFold(strings.TrimSpace(l.API), "responses") && prov != "" && prov != "none" && prov != "openai" {
		return fmt.Errorf("%w: services.llm.api %q is only valid when services.llm.provider = \"openai\"", ErrInvalidValue, l.API)
	}
	if prov != "" && prov != "none" && prov != "disabled" && prov != "anthropic" && strings.TrimSpace(l.Model) == "" {
		return fmt.Errorf("%w: services.llm.model is required when services.llm.provider = %q", ErrInvalidValue, l.Provider)
	}
	u := strings.TrimSpace(l.URL)
	if (prov == "ollama" || (prov == "openai-compatible" && preset == "")) && u == "" {
		return fmt.Errorf("%w: services.llm.url is required for provider %q", ErrInvalidValue, l.Provider)
	}
	if u != "" {
		if err := validateHTTPServiceURL("services.llm.url", u); err != nil {
			return err
		}
	}
	if containsControlChars(l.Model) {
		return fmt.Errorf("%w: services.llm.model contains control characters", ErrInvalidValue)
	}
	if err := l.APIKey.Validate(); err != nil {
		return fmt.Errorf("services.llm.api_key: %w", err)
	}
	return nil
}

// Validate validates Anthropic service configuration.
func (a AnthropicServiceSettings) Validate() error {
	if u := strings.TrimSpace(a.URL); u != "" {
		if err := validateHTTPServiceURL("services.anthropic.url", u); err != nil {
			return err
		}
	}
	if containsControlChars(a.Model) {
		return fmt.Errorf("%w: services.anthropic.model contains control characters", ErrInvalidValue)
	}
	if err := a.APIKey.Validate(); err != nil {
		return fmt.Errorf("services.anthropic.api_key: %w", err)
	}
	return nil
}

// Validate validates local MCP HTTP transport and tool switches.
func (m MCPSettings) Validate() error {
	if err := m.validateHTTP(); err != nil {
		return err
	}
	return m.validateTools()
}

func (m MCPSettings) validateHTTP() error {
	if m.HTTPPort < 0 || m.HTTPPort > 65535 {
		return fmt.Errorf("%w: mcp.http_port %d out of range [0, 65535]", ErrInvalidValue, m.HTTPPort)
	}
	if m.HTTPHost != "" {
		if !netutil.IsLoopbackHost(m.HTTPHost) {
			return fmt.Errorf("%w: mcp.http_host %q must be a loopback IP or \"localhost\"", ErrInvalidValue, m.HTTPHost)
		}
	} else if m.HTTPEnabled {
		return fmt.Errorf("%w: mcp.http_host is required when mcp.http_enabled = true", ErrInvalidValue)
	}
	if err := m.HTTPToken.Validate(); err != nil {
		return fmt.Errorf("mcp.http_token: %w", err)
	}
	for _, origin := range m.AllowedOrigins {
		if err := validateHTTPServiceURL("mcp.allowed_origins", origin); err != nil {
			return err
		}
	}
	return nil
}

func (m MCPSettings) validateTools() error {
	for toolName := range m.Tools {
		if strings.TrimSpace(toolName) == "" || containsControlChars(toolName) {
			return fmt.Errorf("%w: invalid mcp.tools name %q", ErrInvalidValue, toolName)
		}
	}
	return nil
}

// canonicalDiscoverSourceName must list the same names as discover.CanonicalSources
// (platform cannot import domain; a discover test guards the two against drift).
func canonicalDiscoverSourceName(raw string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "arxiv", "crossref", "dblp", "openalex", "semanticscholar", "europepmc", "pubmed", "openreview", "lacuna", "alphaxiv":
		return norm, true
	default:
		return "", false
	}
}

// Validate validates discover settings.
func (d DiscoverSettings) Validate() error {
	for srcName := range d.Sources {
		if _, ok := canonicalDiscoverSourceName(srcName); !ok {
			return fmt.Errorf("%w: unknown discover.sources entry %q", ErrInvalidValue, srcName)
		}
	}
	return nil
}

// Validate validates runtime settings.
func (r RuntimeSettings) Validate() error {
	// 0 is accepted for a file written before these keys existed: it means the default.
	if r.ParseConcurrency < 0 || r.ParseConcurrency > MaxParseConcurrency {
		return fmt.Errorf("%w: runtime.parse_concurrency %d (want 1-%d)", ErrInvalidValue, r.ParseConcurrency, MaxParseConcurrency)
	}
	if r.ParseRemoteConcurrency < 0 || r.ParseRemoteConcurrency > MaxParseConcurrency {
		return fmt.Errorf("%w: runtime.parse_remote_concurrency %d (want 1-%d)", ErrInvalidValue, r.ParseRemoteConcurrency, MaxParseConcurrency)
	}
	if strings.TrimSpace(r.SourceURL) != "" {
		if err := validateHTTPServiceURL("runtime.source_url", r.SourceURL); err != nil {
			return err
		}
	}
	return nil
}

// Validate validates secret backend settings against the exact stored path
// using the running OS's absolute-path rules (no trimming).
func (s SecretsSettings) Validate() error {
	return s.validateForOS(runtime.GOOS)
}

func (s SecretsSettings) validateForOS(goos string) error {
	switch secret.BackendKind(s.Backend) {
	case secret.BackendAuto, secret.BackendKeychain, secret.BackendHeadlessReadOnly, secret.BackendPlaintextFile, secret.BackendMemory:
	default:
		return fmt.Errorf("%w: secrets.backend %q", ErrInvalidValue, s.Backend)
	}
	if containsControlChars(s.FilePath) {
		return fmt.Errorf("%w: secrets.file_path contains control characters", ErrInvalidValue)
	}
	if secret.BackendKind(s.Backend) == secret.BackendPlaintextFile && s.FilePath == "" {
		return fmt.Errorf("%w: secrets.file_path is required when secrets.backend = %q", ErrInvalidValue, secret.BackendPlaintextFile)
	}
	if s.FilePath != "" && !isAbsPathForOS(goos, s.FilePath) {
		return fmt.Errorf("%w: secrets.file_path %q must be an absolute path on %s", ErrInvalidValue, s.FilePath, goos)
	}
	return nil
}

func isAbsPathForOS(goos, p string) bool {
	if goos == runtime.GOOS {
		return filepath.IsAbs(p)
	}
	return isRooted(goos, p)
}

func validateHTTPServiceURL(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if containsControlChars(trimmed) {
		return fmt.Errorf("%w: %s contains control characters", ErrInvalidValue, field)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %s is not a valid URL", ErrInvalidValue, field)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: %s unsupported scheme %q (want http or https)", ErrInvalidValue, field, u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: %s missing host", ErrInvalidValue, field)
	}
	if err := rejectURLCredentials(field, u); err != nil {
		return err
	}
	return validatePortString(u.Port(), field)
}

func rejectURLCredentials(field string, u *url.URL) error {
	if u.User != nil {
		return fmt.Errorf("%w: %s must not embed userinfo credentials; use a secret reference", ErrInvalidValue, field)
	}
	if param := findCredentialParam(u.RawQuery); param != "" {
		return fmt.Errorf("%w: %s must not embed credential query parameter %q; use a secret reference", ErrInvalidValue, field, param)
	}
	if param := findCredentialParam(u.Fragment); param != "" {
		return fmt.Errorf("%w: %s must not embed credential fragment parameter %q; use a secret reference", ErrInvalidValue, field, param)
	}
	return nil
}

func findCredentialParam(raw string) string {
	if raw == "" {
		return ""
	}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '&' || r == ';' }) {
		k, _, hasEq := strings.Cut(part, "=")
		if !hasEq {
			continue
		}
		if decoded, err := url.QueryUnescape(k); err == nil {
			k = decoded
		}
		if isCredentialParamName(k) {
			return k
		}
	}
	return ""
}

func isCredentialParamName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, needle := range []string{"token", "key", "secret", "signature", "credential", "auth", "password"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func validatePortString(portStr, field string) error {
	if portStr == "" {
		return nil
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("%w: %s invalid port %q", ErrInvalidValue, field, portStr)
	}
	return nil
}

func containsControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func failClosedPrivacy() PrivacySettings {
	return PrivacySettings{
		DefaultNetworkMode: NetworkOffline,
	}
}

func disableMCPWriteTools(tools map[string]bool, toolDefaults map[string]bool) {
	for name := range tools {
		if isWriteOrNetworkTool(name, toolDefaults) {
			tools[name] = false
		}
	}
	for name, def := range toolDefaults {
		if !def {
			if tools == nil {
				tools = make(map[string]bool)
			}
			tools[name] = false
		}
	}
}

func disableMCPHTTP(m *MCPSettings) {
	m.HTTPEnabled = false
	m.AllowedOrigins = nil
}

// ReadEffectiveSourceURL resolves the active source_url from an existing
// config.toml without creating directories or writing files, falling back to
// DefaultSourceURL if the file does not exist or has an invalid runtime section.
func ReadEffectiveSourceURL(flagConfigPath string) string {
	cfgPath, _, err := ResolveConfigPath(flagConfigPath)
	if err != nil || strings.TrimSpace(cfgPath) == "" {
		return strings.TrimSpace(DefaultSourceURL)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return strings.TrimSpace(DefaultSourceURL)
	}
	res, err := loadFromBytes(data)
	if err != nil {
		// Still honor a valid runtime.source_url if an unrelated section failed.
		if u := strings.TrimSpace(res.Config.Runtime.SourceURL); u != "" {
			if res.Config.Runtime.Validate() == nil {
				return u
			}
		}
		return strings.TrimSpace(DefaultSourceURL)
	}
	return res.Config.EffectiveSourceURL()
}

// ReadLoggingSettings resolves the [logging] section from an existing config.toml
// without creating directories or writing files, falling back to DefaultConfig().Logging
// if the file is missing or its [logging] section is invalid.
func ReadLoggingSettings(flagConfigPath string) LoggingSettings {
	def := DefaultConfig().Logging
	cfgPath, _, err := ResolveConfigPath(flagConfigPath)
	if err != nil || strings.TrimSpace(cfgPath) == "" {
		return def
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return def
	}
	res, err := loadFromBytes(data)
	if err != nil {
		// Honor a valid [logging] section even when an unrelated section failed.
		if _, hasLogErr := res.SectionErrors["logging"]; !hasLogErr {
			if res.Config.Logging.Validate() == nil {
				return res.Config.Logging
			}
		}
		return def
	}
	return res.Config.Logging
}

// wholeFileInvalid returns the pristine built-in defaults for a file whose
// config_version is not a positive integer (M-C-19: the whole file runs on defaults).
// The returned error is non-nil; Revision is kept so callers can tell the file was read.
func wholeFileInvalid(res LoadResult, err error) (LoadResult, error) {
	// Revision stays empty, like a syntax error: Reload then keeps the last good config.
	return LoadResult{}, err
}

// failClosedDefaults is what runs when the whole file cannot be used (TOML syntax error,
// bad config_version) or a startup validator rejects it beyond repair. Built-in defaults
// apply, but the security capabilities fail closed (no privacy opt-ins, no MCP write
// tools, no remote access) because the user's opt-outs cannot be read; the diagnostics
// say so (M-C-19: security sections are an explicit exception to "defaults for the whole file").
func failClosedDefaults(data []byte, toolDefaults map[string]bool, reason error) LoadResult {
	res := LoadResult{
		Config:        DefaultConfigWithTools(toolDefaults),
		Revision:      contentRevision(data),
		Capabilities:  defaultCapabilities(),
		SectionErrors: make(map[string]string),
	}
	msg := "config.toml could not be used as a whole, so this capability is disabled until it is fixed"
	if reason != nil {
		msg += ": " + reason.Error()
	}
	for _, capName := range []string{"privacy", "mcp.write", "mcp.http", "remote"} {
		recordSecurityFailure(&res, capName, msg)
	}
	res.Config.Privacy = failClosedPrivacy()
	if res.Config.MCP.Tools == nil && toolDefaults != nil {
		res.Config.MCP.Tools = map[string]bool{}
	}
	disableMCPWriteTools(res.Config.MCP.Tools, toolDefaults)
	return res
}

// loadFromBytes parses TOML bytes using no default tool list (only explicit file values apply).
func loadFromBytes(data []byte) (LoadResult, error) {
	return loadFromBytesWithRegistry(data, nil)
}

// loadFromBytesWithRegistry parses TOML bytes with exact-case key decoding derived
// from Config struct tags, independent per-tool and per-capability decoding,
// unknown-key diagnostics, and security-section shutdowns applied even when an
// ordinary section has errors.
func loadFromBytesWithRegistry(data []byte, toolDefaults map[string]bool) (LoadResult, error) {
	res := LoadResult{
		Config:        DefaultConfigWithTools(toolDefaults),
		Revision:      contentRevision(data),
		Capabilities:  defaultCapabilities(),
		SectionErrors: make(map[string]string),
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return res, nil
	}

	var rawMap map[string]any
	if err := toml.Unmarshal(data, &rawMap); err != nil {
		return LoadResult{}, fmt.Errorf("config: parse TOML: %w", err)
	}

	var nonSecErrs []string

	if rawVer, ok := rawMap["config_version"]; ok {
		var verStruct struct {
			ConfigVersion int `toml:"config_version"`
		}
		if err := decodeRawSubset(map[string]any{"config_version": rawVer}, &verStruct); err != nil {
			return wholeFileInvalid(res, fmt.Errorf("%w: config_version: %v", ErrInvalidValue, err))
		} else if verStruct.ConfigVersion == 0 {
			return wholeFileInvalid(res, fmt.Errorf("%w: config_version must be a positive integer", ErrInvalidValue))
		} else if err := validateVersion(verStruct.ConfigVersion); err != nil {
			if errors.Is(err, ErrUnsupportedVersion) {
				// Newer file: keep loading the fields this build knows (M-C-19). The
				// writers refuse to touch such a file (Manager.Apply).
				res.HigherVersion = true
				res.FileVersion = verStruct.ConfigVersion
				res.Warnings = append(res.Warnings, Warning{
					Code: WarningNewerVersion,
					Key:  "config_version",
					Message: fmt.Sprintf("config.toml has config_version %d but this armari supports up to %d; unknown settings are ignored and the file will not be rewritten",
						verStruct.ConfigVersion, activeConfigVersion),
				})
			} else {
				return wholeFileInvalid(res, err)
			}
		} else if verStruct.ConfigVersion != 0 {
			res.Config.ConfigVersion = verStruct.ConfigVersion
			res.FileVersion = verStruct.ConfigVersion
		}
	}

	unknownPaths := collectUnknownKeys(rawMap, nil)
	for _, unk := range unknownPaths {
		sugg := nearestKey(unk)
		msg := fmt.Sprintf("unknown configuration key %q", unk)
		if sugg != "" {
			msg = fmt.Sprintf("unknown configuration key %q (did you mean %q?)", unk, sugg)
		}
		res.Warnings = append(res.Warnings, Warning{
			Code:       WarningUnknownKey,
			Key:        unk,
			Suggestion: sugg,
			Message:    msg,
		})
		if secCap := securityCapabilityForPath(unk, toolDefaults); secCap != "" {
			recordSecurityFailure(&res, secCap, msg)
		}
	}

	// Decode security sections first so valid revocations and security shutdowns are
	// always reflected in res even if an ordinary section fails validation.
	if rawPriv, ok := rawMap["privacy"]; ok {
		loadPrivacySection(&res, rawPriv)
	}
	if rawSecrets, ok := rawMap["secrets"]; ok {
		loadSecretsSection(&res, rawSecrets)
	}
	if rawMCP, ok := rawMap["mcp"]; ok {
		loadMCPSection(&res, rawMCP, toolDefaults)
	}
	if rawRemote, ok := rawMap["remote"]; ok {
		loadRemoteSection(&res, rawRemote)
	}

	if rawUI, ok := rawMap["ui"]; ok {
		if uiCfg, err := decodeUISection(res.Config.UI, rawUI); err != nil {
			nonSecErrs = append(nonSecErrs, err.Error())
		} else {
			res.Config.UI = uiCfg
		}
	}
	if rawLog, ok := rawMap["logging"]; ok {
		if logCfg, err := decodeLoggingSection(res.Config.Logging, rawLog); err != nil {
			nonSecErrs = append(nonSecErrs, err.Error())
		} else {
			res.Config.Logging = logCfg
		}
	}
	if rawSvc, ok := rawMap["services"]; ok {
		if svcCfg, err := decodeServicesSection(res.Config.Services, rawSvc); err != nil {
			nonSecErrs = append(nonSecErrs, err.Error())
		} else {
			res.Config.Services = svcCfg
		}
	}
	if rawDiscover, ok := rawMap["discover"]; ok {
		if discCfg, err := decodeDiscoverSection(res.Config.Discover, rawDiscover); err != nil {
			nonSecErrs = append(nonSecErrs, err.Error())
		} else {
			res.Config.Discover = discCfg
		}
	}
	if rawRuntime, ok := rawMap["runtime"]; ok {
		if rtCfg, err := decodeRuntimeSection(res.Config.Runtime, rawRuntime); err != nil {
			nonSecErrs = append(nonSecErrs, err.Error())
		} else {
			res.Config.Runtime = rtCfg
		}
	}

	if len(res.SectionErrors) == 0 {
		res.SectionErrors = nil
	}
	if len(nonSecErrs) > 0 {
		return res, fmt.Errorf("%w: %s", ErrInvalidValue, strings.Join(nonSecErrs, "; "))
	}
	return res, nil
}

func filterSectionBySchema(m map[string]any, excludeKey string, prefix ...string) map[string]any {
	allowed := schemaChildKeys(prefix...)
	out := make(map[string]any, len(allowed))
	for _, k := range allowed {
		if k == excludeKey {
			continue
		}
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

func decodeUISection(def UISettings, raw any) (UISettings, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return def, fmt.Errorf("ui: expected table, got %T", raw)
	}
	filtered := filterSectionBySchema(m, "keymap", "ui")
	var wrap struct {
		UI UISettings `toml:"ui"`
	}
	wrap.UI = def
	if len(filtered) > 0 {
		if err := decodeRawSubset(map[string]any{"ui": filtered}, &wrap); err != nil {
			return def, fmt.Errorf("ui: %v", err)
		}
	}
	if rawKeymap, hasKM := m["keymap"]; hasKM {
		kmMap, ok := rawKeymap.(map[string]any)
		if !ok {
			return def, fmt.Errorf("ui.keymap: expected table, got %T", rawKeymap)
		}
		km := make(map[string]string, len(kmMap))
		for actionID, val := range kmMap {
			s, ok := val.(string)
			if !ok {
				return def, fmt.Errorf("ui.keymap.%s: expected string, got %T", actionID, val)
			}
			km[actionID] = s
		}
		wrap.UI.Keymap = km
	}
	if err := wrap.UI.Validate(); err != nil {
		return def, err
	}
	return wrap.UI, nil
}

func decodeLoggingSection(def LoggingSettings, raw any) (LoggingSettings, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return def, fmt.Errorf("logging: expected table, got %T", raw)
	}
	filtered := filterSectionBySchema(m, "", "logging")
	var wrap struct {
		Logging LoggingSettings `toml:"logging"`
	}
	wrap.Logging = def
	if len(filtered) > 0 {
		if err := decodeRawSubset(map[string]any{"logging": filtered}, &wrap); err != nil {
			return def, fmt.Errorf("logging: %v", err)
		}
	}
	if err := wrap.Logging.Validate(); err != nil {
		return def, err
	}
	return wrap.Logging, nil
}

func decodeServicesSection(def ServicesSettings, raw any) (ServicesSettings, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return def, fmt.Errorf("services: expected table, got %T", raw)
	}
	filtered := make(map[string]any)
	for _, svcName := range schemaChildKeys("services") {
		rawSub, exists := m[svcName]
		if !exists {
			continue
		}
		sub, ok := rawSub.(map[string]any)
		if !ok {
			return def, fmt.Errorf("services.%s: expected table, got %T", svcName, rawSub)
		}
		if rawKey, hasKey := sub["api_key"]; hasKey {
			if err := validateSecretRefRaw("services."+svcName+".api_key", rawKey); err != nil {
				return def, err
			}
		}
		filtered[svcName] = filterSectionBySchema(sub, "", "services", svcName)
	}

	var wrap struct {
		Services ServicesSettings `toml:"services"`
	}
	wrap.Services = def
	if len(filtered) > 0 {
		if err := decodeRawSubset(map[string]any{"services": filtered}, &wrap); err != nil {
			return def, fmt.Errorf("services: %v", err)
		}
	}
	if err := wrap.Services.Validate(); err != nil {
		return def, err
	}
	return wrap.Services, nil
}

func decodeDiscoverSection(def DiscoverSettings, raw any) (DiscoverSettings, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return def, fmt.Errorf("discover: expected table, got %T", raw)
	}
	var out DiscoverSettings
	if rawSources, hasSources := m["sources"]; hasSources {
		srcMap, ok := rawSources.(map[string]any)
		if !ok {
			return def, fmt.Errorf("discover.sources: expected table, got %T", rawSources)
		}
		srcs := make(map[string]bool, len(srcMap))
		for name, rawVal := range srcMap {
			b, ok := rawVal.(bool)
			if !ok {
				return def, fmt.Errorf("discover.sources.%s: expected bool, got %T", name, rawVal)
			}
			if norm, valid := canonicalDiscoverSourceName(name); valid {
				srcs[norm] = b
			}
		}
		out.Sources = srcs
	}
	if err := out.Validate(); err != nil {
		return def, err
	}
	return out, nil
}

func decodeRuntimeSection(def RuntimeSettings, raw any) (RuntimeSettings, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return def, fmt.Errorf("runtime: expected table, got %T", raw)
	}
	filtered := filterSectionBySchema(m, "", "runtime")
	var wrap struct {
		Runtime RuntimeSettings `toml:"runtime"`
	}
	wrap.Runtime = def
	if len(filtered) > 0 {
		if err := decodeRawSubset(map[string]any{"runtime": filtered}, &wrap); err != nil {
			return def, fmt.Errorf("runtime: %v", err)
		}
	}
	if err := wrap.Runtime.Validate(); err != nil {
		return def, err
	}
	return wrap.Runtime, nil
}

func loadPrivacySection(res *LoadResult, rawPriv any) {
	m, ok := rawPriv.(map[string]any)
	if !ok {
		recordSecurityFailure(res, "privacy", fmt.Sprintf("privacy: expected table, got %T", rawPriv))
		res.Config.Privacy = failClosedPrivacy()
		return
	}
	filtered := filterSectionBySchema(m, "", "privacy")
	var wrap struct {
		Privacy PrivacySettings `toml:"privacy"`
	}
	wrap.Privacy = res.Config.Privacy
	if len(filtered) > 0 {
		if err := decodeRawSubset(map[string]any{"privacy": filtered}, &wrap); err != nil {
			recordSecurityFailure(res, "privacy", err.Error())
		} else if err := wrap.Privacy.Validate(); err != nil {
			recordSecurityFailure(res, "privacy", err.Error())
		} else if res.Capabilities.PrivacyAllowed {
			res.Config.Privacy = wrap.Privacy
		}
	}
	if !res.Capabilities.PrivacyAllowed {
		res.Config.Privacy = failClosedPrivacy()
	}
}

func loadSecretsSection(res *LoadResult, rawSecrets any) {
	m, ok := rawSecrets.(map[string]any)
	if !ok {
		recordSecurityFailure(res, "secrets", fmt.Sprintf("secrets: expected table, got %T", rawSecrets))
		res.Config.Secrets = SecretsSettings{}
		return
	}
	filtered := filterSectionBySchema(m, "", "secrets")
	var wrap struct {
		Secrets SecretsSettings `toml:"secrets"`
	}
	wrap.Secrets = res.Config.Secrets
	if len(filtered) > 0 {
		if err := decodeRawSubset(map[string]any{"secrets": filtered}, &wrap); err != nil {
			recordSecurityFailure(res, "secrets", err.Error())
		} else if err := wrap.Secrets.Validate(); err != nil {
			recordSecurityFailure(res, "secrets", err.Error())
		} else if res.Capabilities.SecretsAllowed {
			res.Config.Secrets = wrap.Secrets
		}
	}
	if !res.Capabilities.SecretsAllowed {
		res.Config.Secrets = SecretsSettings{}
	}
}

func loadMCPSection(res *LoadResult, rawMCP any, toolDefaults map[string]bool) {
	mcpMap, ok := rawMCP.(map[string]any)
	if !ok {
		recordSecurityFailure(res, "mcp.http", fmt.Sprintf("mcp: expected table, got %T", rawMCP))
		recordSecurityFailure(res, "mcp.write", fmt.Sprintf("mcp: expected table, got %T", rawMCP))
		disableMCPHTTP(&res.Config.MCP)
		disableMCPWriteTools(res.Config.MCP.Tools, toolDefaults)
		return
	}

	if rawTok, hasTok := mcpMap["http_token"]; hasTok {
		if err := validateSecretRefRaw("mcp.http_token", rawTok); err != nil {
			recordSecurityFailure(res, "mcp.http", err.Error())
		}
	}

	httpSubset := filterSectionBySchema(mcpMap, "tools", "mcp")
	if len(httpSubset) > 0 {
		var wrap struct {
			MCP MCPSettings `toml:"mcp"`
		}
		wrap.MCP = res.Config.MCP
		wrap.MCP.Tools = nil
		if err := decodeRawSubset(map[string]any{"mcp": httpSubset}, &wrap); err != nil {
			recordSecurityFailure(res, "mcp.http", err.Error())
		} else if err := wrap.MCP.validateHTTP(); err != nil {
			recordSecurityFailure(res, "mcp.http", err.Error())
		} else if res.Capabilities.MCPHTTPAllowed {
			res.Config.MCP.HTTPEnabled = wrap.MCP.HTTPEnabled
			res.Config.MCP.HTTPHost = wrap.MCP.HTTPHost
			res.Config.MCP.HTTPPort = wrap.MCP.HTTPPort
			res.Config.MCP.HTTPToken = wrap.MCP.HTTPToken
			res.Config.MCP.AllowedOrigins = wrap.MCP.AllowedOrigins
		}
	}
	if !res.Capabilities.MCPHTTPAllowed {
		disableMCPHTTP(&res.Config.MCP)
	}

	if rawTools, hasTools := mcpMap["tools"]; hasTools {
		toolsMap, ok := rawTools.(map[string]any)
		if !ok {
			recordSecurityFailure(res, "mcp.write", fmt.Sprintf("mcp.tools: expected table, got %T", rawTools))
			disableMCPWriteTools(res.Config.MCP.Tools, toolDefaults)
			return
		}
		toolNames := make([]string, 0, len(toolsMap))
		for k := range toolsMap {
			toolNames = append(toolNames, k)
		}
		sort.Strings(toolNames)

		for _, name := range toolNames {
			rawVal := toolsMap[name]
			b, ok := rawVal.(bool)
			if !ok {
				recordSecurityFailure(res, "mcp.write", fmt.Sprintf("mcp.tools.%s: expected bool, got %T", name, rawVal))
				continue
			}
			if toolDefaults != nil {
				if _, known := toolDefaults[name]; !known {
					sugg := nearestToolName(name, toolDefaults)
					msg := fmt.Sprintf("unknown MCP tool toggle %q", name)
					if sugg != "" {
						msg = fmt.Sprintf("unknown MCP tool toggle %q (did you mean %q?)", name, sugg)
					}
					res.Warnings = append(res.Warnings, Warning{
						Code:       WarningUnknownKey,
						Key:        "mcp.tools." + name,
						Suggestion: sugg,
						Message:    msg,
					})
					continue
				}
			}
			if res.Config.MCP.Tools == nil {
				res.Config.MCP.Tools = make(map[string]bool)
			}
			res.Config.MCP.Tools[name] = b
		}
	}

	if !res.Capabilities.MCPWriteAllowed {
		disableMCPWriteTools(res.Config.MCP.Tools, toolDefaults)
	}
}

func validateSecretRefRaw(field string, raw any) error {
	m, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%w: %s must be a secret reference table ({env=...}, {file=...}, or {store=...})", ErrInvalidValue, field)
	}
	if _, hasCmd := m["command"]; hasCmd {
		return fmt.Errorf("%w: %s: secret reference \"command\" is not supported in v1; use env, file, or store", ErrInvalidValue, field)
	}
	var ref SecretRef
	nonEmptyCount := 0
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("%w: %s.%s must be a string, got %T", ErrInvalidValue, field, k, v)
		}
		switch k {
		case "env":
			ref.Env = s
			if strings.TrimSpace(s) != "" {
				nonEmptyCount++
			}
		case "file":
			ref.File = s
			if strings.TrimSpace(s) != "" {
				nonEmptyCount++
			}
		case "store":
			ref.Store = s
			if strings.TrimSpace(s) != "" {
				nonEmptyCount++
			}
		default:
			return fmt.Errorf("%w: %s: unknown secret reference field %q (allowed: env, file, store)", ErrInvalidValue, field, k)
		}
	}
	if nonEmptyCount != 1 {
		return fmt.Errorf("%w: %s: present secret reference must set exactly one nonempty source (env, file, or store)", ErrInvalidValue, field)
	}
	if err := ref.Validate(); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

func recordSecurityFailure(res *LoadResult, capName, reason string) {
	switch capName {
	case "privacy":
		res.Capabilities.PrivacyAllowed = false
	case "mcp.write":
		res.Capabilities.MCPWriteAllowed = false
	case "mcp.http":
		res.Capabilities.MCPHTTPAllowed = false
	case "remote":
		res.Capabilities.RemoteAllowed = false
	case "secrets":
		res.Capabilities.SecretsAllowed = false
	}
	if prev, exists := res.SectionErrors[capName]; exists {
		res.SectionErrors[capName] = prev + "; " + reason
	} else {
		res.SectionErrors[capName] = reason
		res.Warnings = append(res.Warnings, Warning{
			Code:    WarningSecuritySectionDisabled,
			Key:     capName,
			Message: fmt.Sprintf("capability %q disabled due to configuration error: %s", capName, reason),
		})
	}
}

func decodeRawSubset(subset map[string]any, dst any) error {
	b, err := toml.Marshal(subset)
	if err != nil {
		return err
	}
	return toml.Unmarshal(b, dst)
}

func collectUnknownKeys(m map[string]any, prefix []string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var unknown []string
	for _, k := range keys {
		segs := append(slices.Clone(prefix), k)
		full := strings.Join(segs, ".")
		val := m[k]

		if spec, isLeaf := LookupKey(full); isLeaf {
			if full == "discover.sources" {
				if sub, ok := val.(map[string]any); ok {
					subKeys := make([]string, 0, len(sub))
					for sk := range sub {
						subKeys = append(subKeys, sk)
					}
					sort.Strings(subKeys)
					for _, sk := range subKeys {
						if _, valid := canonicalDiscoverSourceName(sk); !valid {
							unknown = append(unknown, full+"."+sk)
						}
					}
				}
				continue
			}
			if spec.Type == stringMapType || spec.Type == boolMapType || spec.Type == secretRefType {
				continue
			}
			continue
		}

		if isSchemaPrefix(full) {
			if sub, ok := val.(map[string]any); ok {
				unknown = append(unknown, collectUnknownKeys(sub, segs)...)
			}
			continue
		}

		unknown = append(unknown, full)
	}
	return unknown
}

func isSchemaPrefix(prefix string) bool {
	dotPrefix := prefix + "."
	for _, spec := range schemaIndex {
		if strings.HasPrefix(spec.Path, dotPrefix) {
			return true
		}
	}
	return false
}

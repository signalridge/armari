package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/aisdk-go"
	"github.com/signalridge/aisdk-go/provider/anthropic"
	"github.com/signalridge/aisdk-go/provider/gemini"
	"github.com/signalridge/aisdk-go/provider/ollama"
	"github.com/signalridge/aisdk-go/provider/openai"
	"github.com/signalridge/aisdk-go/provider/openaicompat"
	"github.com/signalridge/aisdk-go/spec"

	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/netutil"
)

// ClientConfig configures a unified aisdk-go-backed LLM adapter supporting all
// spec.md §10.1 providers: ollama, openai (Chat & Responses), anthropic, gemini,
// and openai-compatible (including all built-in presets such as OpenCode Go).
type ClientConfig struct {
	// Provider is one of: "ollama", "openai", "anthropic", "gemini", "openai-compatible".
	Provider string
	// Preset selects a built-in OpenAI-compatible preset when Provider == "openai-compatible"
	// (e.g. "deepseek", "dashscope", "moonshot", "zhipu", "siliconflow", "openrouter",
	// "opencodego", "vllm", "lmstudio", "llamacpp", or "" / "custom").
	Preset string
	// API selects "chat" (default) or "responses" when Provider == "openai".
	API string
	// BaseURL overrides the provider/preset default base URL. Required for custom openai-compatible.
	BaseURL string
	// Model is the provider model identifier (required, except anthropic defaults to DefaultAnthropicModel).
	Model string
	// AppVersion is embedded in the outbound User-Agent header ("armari/<version>").
	AppVersion string
	// SessionID optionally fixes the session header value (e.g. x-opencode-session).
	// When empty, aisdk-go generates a fresh UUIDv7 per Generate call.
	SessionID string
	// SecretRef is the slot identifier passed to Secrets.
	SecretRef string
	// Secrets retrieves API keys on demand without reading environment variables.
	Secrets SecretProvider
	// AllowNonLoopback must be true to permit non-loopback endpoints (spec.md §13.3).
	AllowNonLoopback bool
	// Privacy optionally enforces armari's outbound privacy gate inside the RoundTripper.
	Privacy privacy.Checker
	// RateLimiter optionally enforces per-provider concurrency and 429 cooldowns inside the RoundTripper.
	RateLimiter RateLimiter
	// Logger optionally writes redacted outbound HTTP request logs inside the RoundTripper.
	Logger *slog.Logger
	// Transport optionally overrides the underlying http.RoundTripper (e.g. for tests or custom proxy).
	Transport http.RoundTripper
	// Timeout is the per-attempt HTTP timeout (defaults to DefaultTimeout).
	Timeout time.Duration
	// Retry controls transient retry behavior.
	Retry RetryConfig
}

// Client implements armari's domain LLM interface on top of github.com/signalridge/aisdk-go.
type Client struct {
	providerLabel string
	modelID       string
	baseURL       string
	endpointURL   *url.URL
	privacy       privacy.Checker
	model         spec.LanguageModel
	outputMode    aisdk.OutputMode
	retry         aisdk.RetryPolicy
}

// NewClient creates and validates an aisdk-go-backed LLM Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if !config.IsValidLLMProvider(provider) || provider == "" || provider == "none" {
		return nil, &Error{
			Class:    ClassNeedsUser,
			Provider: provider,
			Err:      ErrInvalidRequest,
			Message:  fmt.Sprintf("unsupported LLM provider %q", cfg.Provider),
		}
	}

	preset, presetInfo, presetOK := config.CanonicalOpenAICompatPreset(cfg.Preset)
	if !presetOK {
		return nil, &Error{
			Class:    ClassNeedsUser,
			Provider: provider,
			Err:      ErrInvalidRequest,
			Message:  fmt.Sprintf("unsupported openai-compatible preset %q", cfg.Preset),
		}
	}

	providerLabel := provider
	if provider == "openai-compatible" && preset != "" {
		providerLabel = preset
	}

	apiMode := strings.ToLower(strings.TrimSpace(cfg.API))
	if !config.IsValidLLMAPI(apiMode) {
		return nil, &Error{
			Class:    ClassNeedsUser,
			Provider: providerLabel,
			Err:      ErrInvalidRequest,
			Message:  fmt.Sprintf("unsupported LLM API mode %q", cfg.API),
		}
	}

	modelName := strings.TrimSpace(cfg.Model)
	if modelName == "" && provider == "anthropic" {
		modelName = DefaultAnthropicModel
	}
	if modelName == "" {
		return nil, &Error{
			Class:    ClassNeedsUser,
			Provider: providerLabel,
			Err:      ErrInvalidRequest,
			Message:  "model is required",
		}
	}

	var ocgSpec *openaicompat.OpenCodeGoModelSpec
	if provider == "openai-compatible" && preset == "opencodego" {
		if specInfo, ok := openaicompat.LookupOpenCodeGoModel(modelName); ok {
			if !isOpenCodeGoChatModel(specInfo) {
				return nil, &Error{
					Class:    ClassNeedsUser,
					Provider: providerLabel,
					Err:      ErrInvalidRequest,
					Message:  fmt.Sprintf("OpenCode Go model %q (type %q) is not a chat model", modelName, specInfo.Type),
				}
			}
			if isSupportedOpenCodeGoNativeProtocol(specInfo.Protocol) {
				ocgSpec = &specInfo
			}
		}
	}

	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		rawURL = config.DefaultLLMBaseURL(provider, preset)
	}
	u, err := ValidateEndpoint(rawURL, cfg.AllowNonLoopback)
	if err != nil {
		return nil, &Error{Class: ClassNeedsUser, Provider: providerLabel, Err: err, Message: err.Error()}
	}
	if provider == "openai-compatible" && preset == "opencodego" {
		u, err = resolveOpenCodeGoEndpoint(u, cfg.AllowNonLoopback, ocgSpec)
		if err != nil {
			return nil, &Error{Class: ClassNeedsUser, Provider: providerLabel, Err: err, Message: err.Error()}
		}
	}
	var proto openaicompat.OpenCodeGoProtocol
	if ocgSpec != nil {
		proto = ocgSpec.Protocol
	}
	normalizedBase := normalizeProviderBaseURLWithProtocol(provider, proto, u)

	secretRef := strings.TrimSpace(cfg.SecretRef)
	requireKey := providerRequiresAPIKey(provider, preset, presetInfo)
	if requireKey && cfg.Secrets == nil {
		return nil, &Error{
			Class:    ClassNeedsUser,
			Provider: providerLabel,
			Err:      ErrMissingAPIKey,
			Message:  fmt.Sprintf("secret provider is required for %s", providerLabel),
		}
	}
	if secretRef != "" && cfg.Secrets == nil {
		return nil, &Error{
			Class:    ClassNeedsUser,
			Provider: providerLabel,
			Err:      ErrMissingAPIKey,
			Message:  "secret provider is required when secret_ref is configured",
		}
	}

	tokenSource := buildTokenSource(providerLabel, secretRef, cfg.Secrets, requireKey)
	ua := UserAgent(cfg.AppVersion)

	httpClient := NewOutboundHTTPClient(OutboundClientConfig{
		Provider:         providerLabel,
		PrivacyKind:      privacy.KindLLM,
		Privacy:          cfg.Privacy,
		AllowNonLoopback: cfg.AllowNonLoopback,
		RateLimiter:      cfg.RateLimiter,
		Logger:           cfg.Logger,
		BaseTransport:    cfg.Transport,
		Timeout:          cfg.Timeout,
	})

	requestHook := func(_ context.Context, req *http.Request) error {
		if req == nil || req.URL == nil {
			return fmt.Errorf("%w: missing request URL", ErrInvalidEndpoint)
		}
		_, vErr := ValidateEndpoint(req.URL.String(), cfg.AllowNonLoopback)
		return vErr
	}

	langModel, err := buildLanguageModel(provider, preset, apiMode, ocgSpec, normalizedBase, modelName, ua, strings.TrimSpace(cfg.SessionID), httpClient, tokenSource, requestHook)
	if err != nil {
		return nil, &Error{Class: ClassNeedsUser, Provider: providerLabel, Err: err, Message: err.Error()}
	}

	var outputMode aisdk.OutputMode
	if ocgSpec != nil && !ocgSpec.StructuredOutput {
		if ocgSpec.ForcedToolChoice {
			outputMode = aisdk.OutputModeToolCall
		} else {
			outputMode = aisdk.OutputModePromptJSON
		}
	}

	endpointURL, _ := url.Parse(normalizedBase)
	return &Client{
		providerLabel: providerLabel,
		modelID:       config.EffectiveLLMModelID(provider, preset, modelName),
		baseURL:       normalizedBase,
		endpointURL:   endpointURL,
		privacy:       cfg.Privacy,
		model:         langModel,
		outputMode:    outputMode,
		retry:         toAISDKRetryPolicy(cfg.Retry),
	}, nil
}

// ModelID returns the canonical armari model identifier (e.g. "ollama:qwen3:8b",
// "openai:gpt-4o", "anthropic:claude-sonnet-4-5", "opencodego:glm-5.3").
func (c *Client) ModelID() string {
	return c.modelID
}

// IsLoopback reports whether this client's configured endpoint is a loopback host.
func (c *Client) IsLoopback() bool {
	u, err := ValidateEndpoint(c.baseURL, true)
	if err != nil {
		return false
	}
	return netutil.IsLoopbackHost(u.Hostname())
}

// Generate runs structured JSON generation via aisdk-go GenerateObject and
// returns validated JSON bytes alongside provider usage counts.
func (c *Client) Generate(ctx context.Context, req Request) (json.RawMessage, Usage, error) {
	sys, msgs, schemaName, err := validateRequest(c.providerLabel, req)
	if err != nil {
		return nil, Usage{}, err
	}

	// Pre-flight privacy check BEFORE aisdk-go invokes tokenSource, so blocked
	// requests (offline / private paper / unconfirmed non-loopback) never touch
	// OS keychains or secret stores (spec.md §13.3).
	if err := c.checkPrivacy(ctx); err != nil {
		return nil, Usage{}, mapAISDKError(c.providerLabel, err)
	}

	specMsgs := make([]spec.Message, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case "assistant":
			specMsgs = append(specMsgs, spec.AssistantMessage(m.Content))
		case "system":
			specMsgs = append(specMsgs, spec.SystemMessage(m.Content))
		default:
			specMsgs = append(specMsgs, spec.UserMessage(m.Content))
		}
	}

	opts := []aisdk.ObjectOption{
		aisdk.WithObjectMessages(specMsgs...),
		aisdk.WithSchemaName(schemaName),
		aisdk.WithObjectToolName(schemaName),
		aisdk.WithRepairJSON(true),
		aisdk.WithObjectRetryPolicy(c.retry),
	}
	if sys != "" {
		opts = append(opts, aisdk.WithObjectSystem(sys))
	}
	if len(req.Schema) > 0 {
		opts = append(opts, aisdk.WithSchema(bytes.TrimSpace(req.Schema)))
	} else {
		opts = append(opts,
			aisdk.WithSchema(json.RawMessage(`{"type":"object"}`)),
			aisdk.WithStrictSchema(false),
		)
	}
	if req.Temperature != nil {
		opts = append(opts, aisdk.WithObjectTemperature(*req.Temperature))
	}
	if req.MaxTokens > 0 {
		opts = append(opts, aisdk.WithObjectMaxOutputTokens(req.MaxTokens))
	}
	if sid := strings.TrimSpace(req.SessionID); sid != "" {
		opts = append(opts, aisdk.WithObjectSessionID(sid))
	}
	if c.outputMode != "" {
		opts = append(opts, aisdk.WithOutputMode(c.outputMode))
	}

	res, err := aisdk.GenerateObject[json.RawMessage](ctx, c.model, opts...)
	if err != nil {
		mapped := mapAISDKError(c.providerLabel, err)
		var llmErr *Error
		if len(req.Schema) > 0 && errors.As(mapped, &llmErr) && llmErr.RawText != "" && json.Valid([]byte(llmErr.RawText)) {
			llmErr.RawText = string(stripOptionalNulls(req.Schema, []byte(llmErr.RawText)))
		}
		return nil, Usage{}, mapped
	}

	raw := bytes.TrimSpace(res.Object)
	if len(raw) == 0 || !json.Valid(raw) {
		return nil, Usage{}, &Error{
			Class:    ClassTransient,
			Provider: c.providerLabel,
			Err:      ErrInvalidResponse,
			Message:  "model output is not valid JSON",
		}
	}
	if len(req.Schema) > 0 {
		raw = stripOptionalNulls(req.Schema, raw)
	}

	total := res.Usage.TotalTokens
	if total == 0 {
		total = res.Usage.InputTokens + res.Usage.OutputTokens
	}
	usage := Usage{
		InputTokens:  res.Usage.InputTokens,
		OutputTokens: res.Usage.OutputTokens,
		TotalTokens:  total,
	}
	return raw, usage, nil
}

func (c *Client) checkPrivacy(ctx context.Context) error {
	if c.privacy == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	meta, ok := privacy.RequestMetaFromContext(ctx)
	if !ok {
		meta = privacy.RequestMeta{
			Kind:   privacy.KindLLM,
			Source: c.providerLabel,
		}
	} else {
		if meta.Kind == "" {
			meta.Kind = privacy.KindLLM
		}
		if meta.Source == "" {
			meta.Source = c.providerLabel
		}
	}
	if cc, ok := c.privacy.(privacy.ContextChecker); ok {
		return cc.CheckContext(ctx, meta, c.endpointURL)
	}
	return c.privacy.Check(meta, c.endpointURL)
}

func providerRequiresAPIKey(provider, preset string, presetInfo config.OpenAICompatPresetInfo) bool {
	switch provider {
	case "openai", "anthropic", "gemini":
		return true
	case "openai-compatible":
		return preset != "" && !presetInfo.LocalDefault
	default:
		return false
	}
}

func buildTokenSource(
	providerLabel string,
	secretRef string,
	secrets SecretProvider,
	required bool,
) func(context.Context) (string, error) {
	if secrets == nil {
		return nil
	}
	ref := secretRef
	if ref == "" && !required {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		key, err := secrets.GetSecret(ctx, ref)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return "", err
			}
			return "", &Error{
				Class:    ClassNeedsUser,
				Provider: providerLabel,
				Err:      fmt.Errorf("%w: %v", ErrMissingAPIKey, err),
				Message:  fmt.Sprintf("load API key %q: %v", ref, err),
			}
		}
		key = strings.TrimSpace(key)
		if key == "" {
			if required {
				return "", &Error{
					Class:    ClassNeedsUser,
					Provider: providerLabel,
					Err:      ErrMissingAPIKey,
					Message:  fmt.Sprintf("empty API key for %q", ref),
				}
			}
			return "", nil
		}
		return key, nil
	}
}

func isOpenCodeGoOrigin(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Hostname(), "opencode.ai") {
		return false
	}
	port := u.Port()
	return port == "" || port == "443"
}

func isOpenCodeGoManagedPath(path string) bool {
	p := strings.TrimRight(path, "/")
	return p == "" || p == "/zen/go/v1" || p == "/inference/go" || strings.HasPrefix(p, "/inference/go/")
}

func resolveOpenCodeGoEndpoint(u *url.URL, allowNonLoopback bool, ocgSpec *openaicompat.OpenCodeGoModelSpec) (*url.URL, error) {
	if u == nil {
		return nil, fmt.Errorf("%w: missing endpoint URL", ErrInvalidEndpoint)
	}
	if netutil.IsLoopbackHost(u.Hostname()) {
		return u, nil
	}
	if !isOpenCodeGoOrigin(u) {
		return nil, fmt.Errorf("%w: opencodego preset requires an opencode.ai or loopback endpoint, got %q", ErrInvalidEndpoint, u.Hostname())
	}
	if !isOpenCodeGoManagedPath(u.Path) {
		return u, nil
	}
	target := openaicompat.OpenCodeGoLegacyBaseURL
	if ocgSpec != nil && isSupportedOpenCodeGoNativeProtocol(ocgSpec.Protocol) && ocgSpec.BaseURL != "" {
		target = ocgSpec.BaseURL
	}
	return ValidateEndpoint(target, allowNonLoopback)
}

// normalizeProviderBaseURL appends the default API version prefix when a caller
// supplies a bare host URL (such as "http://127.0.0.1:8080" or "https://api.anthropic.com")
// while preserving explicit paths, query parameters, and fragments.
func normalizeProviderBaseURL(provider, _ string, u *url.URL) string {
	return normalizeProviderBaseURLWithProtocol(provider, "", u)
}

func normalizeProviderBaseURLWithProtocol(provider string, proto openaicompat.OpenCodeGoProtocol, u *url.URL) string {
	uCopy := *u
	path := strings.TrimRight(uCopy.Path, "/")
	switch provider {
	case "openai", "anthropic":
		if path == "" {
			path = "/v1"
		}
	case "gemini":
		if path == "" {
			path = "/v1beta"
		}
	case "openai-compatible":
		if proto == openaicompat.OpenCodeGoProtocolGenerateContent {
			if path == "" || (netutil.IsLoopbackHost(uCopy.Hostname()) && path == "/v1") {
				path = "/v1beta"
			}
		} else if path == "" {
			path = "/v1"
		}
	}
	uCopy.Path = path
	uCopy.RawPath = ""
	return uCopy.String()
}

func buildLanguageModel(
	provider, preset, apiMode string,
	ocgSpec *openaicompat.OpenCodeGoModelSpec,
	baseURL, modelName, userAgent, sessionID string,
	httpClient *http.Client,
	tokenSource func(context.Context) (string, error),
	requestHook func(context.Context, *http.Request) error,
) (spec.LanguageModel, error) {
	switch provider {
	case "ollama":
		opts := []ollama.Option{
			ollama.WithBaseURL(baseURL),
			ollama.WithHTTPClient(httpClient),
			ollama.WithUserAgent(userAgent),
			ollama.WithRequestHook(requestHook),
			ollama.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, ollama.WithTokenSource(tokenSource))
		}
		return ollama.New(opts...).Chat(modelName), nil

	case "openai":
		return buildOpenAIModel(baseURL, modelName, apiMode == "responses", userAgent, "", sessionID, httpClient, tokenSource, requestHook), nil

	case "anthropic":
		return buildAnthropicModel(baseURL, modelName, userAgent, "", sessionID, false, httpClient, tokenSource, requestHook), nil

	case "gemini":
		return buildGeminiModel(baseURL, modelName, userAgent, "", sessionID, httpClient, tokenSource, requestHook), nil

	case "openai-compatible":
		if preset == "opencodego" && ocgSpec != nil {
			if m, handled := buildOpenCodeGoNativeModel(ocgSpec, baseURL, modelName, userAgent, sessionID, httpClient, tokenSource, requestHook); handled {
				return m, nil
			}
		}
		opts := []openaicompat.Option{
			openaicompat.WithBaseURL(baseURL),
			openaicompat.WithHTTPClient(httpClient),
			openaicompat.WithUserAgent(userAgent),
			openaicompat.WithRequestHook(requestHook),
			openaicompat.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, openaicompat.WithTokenSource(tokenSource))
		}
		if sessionID != "" {
			opts = append(opts, openaicompat.WithSessionID(sessionID))
		}
		p := newOpenAICompatProvider(preset, opts...)
		return p.Chat(modelName), nil

	default:
		return nil, fmt.Errorf("%w: unsupported provider %q", ErrInvalidRequest, provider)
	}
}

func buildOpenAIModel(
	baseURL, modelName string,
	useResponses bool,
	userAgent, sessionHeader, sessionID string,
	httpClient *http.Client,
	tokenSource func(context.Context) (string, error),
	requestHook func(context.Context, *http.Request) error,
) spec.LanguageModel {
	opts := []openai.Option{
		openai.WithBaseURL(baseURL),
		openai.WithHTTPClient(httpClient),
		openai.WithUserAgent(userAgent),
		openai.WithRequestHook(requestHook),
		openai.WithAllowCrossOriginRedirects(true),
	}
	if sessionHeader != "" {
		opts = append(opts, openai.WithSessionHeader(sessionHeader))
		if sessionID != "" {
			opts = append(opts, openai.WithSessionID(sessionID))
		}
	}
	if tokenSource != nil {
		opts = append(opts, openai.WithTokenSource(tokenSource))
	}
	p := openai.New(opts...)
	if useResponses {
		return p.Responses(modelName)
	}
	return p.Chat(modelName)
}

func buildAnthropicModel(
	baseURL, modelName, userAgent, sessionHeader, sessionID string,
	disableNativeJSON bool,
	httpClient *http.Client,
	tokenSource func(context.Context) (string, error),
	requestHook func(context.Context, *http.Request) error,
) spec.LanguageModel {
	opts := []anthropic.Option{
		anthropic.WithBaseURL(baseURL),
		anthropic.WithHTTPClient(httpClient),
		anthropic.WithUserAgent(userAgent),
		anthropic.WithRequestHook(requestHook),
		anthropic.WithAllowCrossOriginRedirects(true),
	}
	if sessionHeader != "" {
		opts = append(opts, anthropic.WithSessionHeader(sessionHeader))
		if sessionID != "" {
			opts = append(opts, anthropic.WithSessionID(sessionID))
		}
	}
	if disableNativeJSON {
		opts = append(opts, anthropic.WithDisableNativeJSONSchema(true))
	}
	if tokenSource != nil {
		opts = append(opts, anthropic.WithTokenSource(tokenSource))
	}
	return anthropic.New(opts...).Chat(modelName)
}

func buildGeminiModel(
	baseURL, modelName, userAgent, sessionHeader, sessionID string,
	httpClient *http.Client,
	tokenSource func(context.Context) (string, error),
	requestHook func(context.Context, *http.Request) error,
) spec.LanguageModel {
	opts := []gemini.Option{
		gemini.WithBaseURL(baseURL),
		gemini.WithHTTPClient(httpClient),
		gemini.WithUserAgent(userAgent),
		gemini.WithRequestHook(requestHook),
		gemini.WithAllowCrossOriginRedirects(true),
	}
	if sessionHeader != "" {
		opts = append(opts, gemini.WithSessionHeader(sessionHeader))
		if sessionID != "" {
			opts = append(opts, gemini.WithSessionID(sessionID))
		}
	}
	if tokenSource != nil {
		opts = append(opts, gemini.WithTokenSource(tokenSource))
	}
	return gemini.New(opts...).Chat(modelName)
}

func buildOpenCodeGoNativeModel(
	ocgSpec *openaicompat.OpenCodeGoModelSpec,
	baseURL, modelName, userAgent, sessionID string,
	httpClient *http.Client,
	tokenSource func(context.Context) (string, error),
	requestHook func(context.Context, *http.Request) error,
) (spec.LanguageModel, bool) {
	switch ocgSpec.Protocol {
	case openaicompat.OpenCodeGoProtocolMessages:
		return buildAnthropicModel(
			baseURL, modelName, userAgent,
			openaicompat.OpenCodeGoSessionHeader, sessionID,
			!ocgSpec.StructuredOutput,
			httpClient, tokenSource, requestHook,
		), true

	case openaicompat.OpenCodeGoProtocolResponses:
		return buildOpenAIModel(
			baseURL, modelName, true, userAgent,
			openaicompat.OpenCodeGoSessionHeader, sessionID,
			httpClient, tokenSource, requestHook,
		), true

	case openaicompat.OpenCodeGoProtocolGenerateContent:
		return buildGeminiModel(
			baseURL, modelName, userAgent,
			openaicompat.OpenCodeGoSessionHeader, sessionID,
			httpClient, tokenSource, requestHook,
		), true

	case openaicompat.OpenCodeGoProtocolChatCompletions:
		opts := []openaicompat.Option{
			openaicompat.WithBaseURL(baseURL),
			openaicompat.WithHTTPClient(httpClient),
			openaicompat.WithUserAgent(userAgent),
			openaicompat.WithRequestHook(requestHook),
			openaicompat.WithAllowCrossOriginRedirects(true),
		}
		if caps, ok := openaicompat.OpenCodeGoChatCapabilities(modelName); ok {
			opts = append(opts, openaicompat.WithCapabilities(caps))
		}
		if tokenSource != nil {
			opts = append(opts, openaicompat.WithTokenSource(tokenSource))
		}
		if sessionID != "" {
			opts = append(opts, openaicompat.WithSessionID(sessionID))
		}
		return openaicompat.OpenCodeGoInference(opts...).Chat(modelName), true

	default:
		return nil, false
	}
}

func newOpenAICompatProvider(preset string, opts ...openaicompat.Option) *openaicompat.Provider {
	switch preset {
	case "deepseek":
		return openaicompat.DeepSeek(opts...)
	case "dashscope":
		return openaicompat.DashScope(opts...)
	case "dashscope-intl":
		return openaicompat.DashScopeIntl(opts...)
	case "moonshot":
		return openaicompat.Moonshot(opts...)
	case "moonshot-global":
		return openaicompat.MoonshotGlobal(opts...)
	case "zhipu":
		return openaicompat.Zhipu(opts...)
	case "siliconflow":
		return openaicompat.SiliconFlow(opts...)
	case "siliconflow-global":
		return openaicompat.SiliconFlowGlobal(opts...)
	case "openrouter":
		return openaicompat.OpenRouter(opts...)
	case "opencodego":
		return openaicompat.OpenCodeGo(opts...)
	case "vllm":
		return openaicompat.VLLM(opts...)
	case "lmstudio":
		return openaicompat.LMStudio(opts...)
	case "llamacpp":
		return openaicompat.LlamaCpp(opts...)
	default:
		base := []openaicompat.Option{openaicompat.WithName("openai-compatible")}
		return openaicompat.New(append(base, opts...)...)
	}
}

func toAISDKRetryPolicy(cfg RetryConfig) aisdk.RetryPolicy {
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	maxRetries := maxAttempts - 1
	if maxRetries < 0 {
		maxRetries = 0
	}
	initDelay := cfg.InitialBackoff
	if initDelay <= 0 {
		initDelay = DefaultInitialBackoff
	}
	maxDelay := cfg.MaxBackoff
	if maxDelay <= 0 {
		maxDelay = DefaultMaxBackoff
	}
	return aisdk.RetryPolicy{
		MaxRetries:      maxRetries,
		InitialDelay:    initDelay,
		MaxDelay:        maxDelay,
		Multiplier:      2.0,
		Jitter:          true,
		HonorRetryAfter: true,
		MaxRetryAfter:   maxDelay,
	}
}

func mapAISDKError(provider string, err error) error {
	if err == nil {
		return nil
	}
	var existing *Error
	if errors.As(err, &existing) {
		return existing
	}
	if errors.Is(err, privacy.ErrDenied) {
		return &Error{Class: ClassNeedsUser, Provider: provider, Err: err, Message: err.Error()}
	}
	if errors.Is(err, ErrNonLoopbackEndpoint) || errors.Is(err, ErrInvalidEndpoint) || errors.Is(err, ErrMissingAPIKey) {
		return &Error{Class: ClassNeedsUser, Provider: provider, Err: err, Message: err.Error()}
	}
	if errors.Is(err, context.Canceled) {
		return &Error{Class: ClassPermanent, Provider: provider, Err: err, Message: err.Error()}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Class: ClassTransient, Provider: provider, Err: err, Message: err.Error()}
	}

	var rlErr *spec.RateLimitError
	if errors.As(err, &rlErr) {
		return &Error{
			Class:      ClassTransient,
			Provider:   provider,
			StatusCode: rlErr.StatusCode,
			RetryAfter: rlErr.RetryAfter,
			Err:        ErrRateLimited,
			Message:    rlErr.Message,
		}
	}

	var authErr *spec.AuthError
	if errors.As(err, &authErr) {
		return &Error{
			Class:      ClassNeedsUser,
			Provider:   provider,
			StatusCode: authErr.StatusCode,
			Err:        ErrUnauthorized,
			Message:    authErr.Message,
		}
	}

	var apiErr *spec.APIError
	if errors.As(err, &apiErr) {
		switch {
		case errors.Is(err, spec.ErrModelNotFound) || apiErr.StatusCode == http.StatusNotFound:
			return &Error{
				Class:      ClassNeedsUser,
				Provider:   provider,
				StatusCode: apiErr.StatusCode,
				Err:        ErrModelNotFound,
				Message:    apiErr.Message,
			}
		case errors.Is(err, spec.ErrAuth) || apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden:
			return &Error{
				Class:      ClassNeedsUser,
				Provider:   provider,
				StatusCode: apiErr.StatusCode,
				Err:        ErrUnauthorized,
				Message:    apiErr.Message,
			}
		case errors.Is(err, spec.ErrRateLimit) || apiErr.StatusCode == http.StatusTooManyRequests:
			return &Error{
				Class:      ClassTransient,
				Provider:   provider,
				StatusCode: apiErr.StatusCode,
				Err:        ErrRateLimited,
				Message:    apiErr.Message,
			}
		case apiErr.Retryable || apiErr.StatusCode == http.StatusRequestTimeout || apiErr.StatusCode >= 500:
			return &Error{
				Class:      ClassTransient,
				Provider:   provider,
				StatusCode: apiErr.StatusCode,
				Err:        ErrServerError,
				Message:    apiErr.Message,
			}
		default:
			return &Error{
				Class:      ClassPermanent,
				Provider:   provider,
				StatusCode: apiErr.StatusCode,
				Err:        ErrInvalidRequest,
				Message:    apiErr.Message,
			}
		}
	}

	var noObj *spec.NoObjectGeneratedError
	if errors.As(err, &noObj) {
		var schemaErr *spec.SchemaValidationError
		if errors.As(err, &schemaErr) {
			rawText := noObj.RawText
			if trimmed := strings.TrimSpace(schemaErr.RawJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
				rawText = trimmed
			}
			return &Error{
				Class:    ClassPermanent,
				Provider: provider,
				Err:      ErrSchema,
				Message:  schemaErr.Error(),
				RawText:  rawText,
			}
		}
		return &Error{
			Class:    ClassTransient,
			Provider: provider,
			Err:      ErrInvalidResponse,
			Message:  noObj.Error(),
			RawText:  noObj.RawText,
		}
	}

	var schemaErr *spec.SchemaValidationError
	if errors.As(err, &schemaErr) {
		return &Error{
			Class:    ClassPermanent,
			Provider: provider,
			Err:      ErrSchema,
			Message:  schemaErr.Error(),
		}
	}

	if errors.Is(err, spec.ErrInvalidRequest) || errors.Is(err, spec.ErrContentFilter) || errors.Is(err, spec.ErrContextLength) {
		return &Error{
			Class:    ClassPermanent,
			Provider: provider,
			Err:      ErrInvalidRequest,
			Message:  err.Error(),
		}
	}

	return &Error{
		Class:    ClassTransient,
		Provider: provider,
		Err:      err,
		Message:  err.Error(),
	}
}

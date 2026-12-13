package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/aisdk-go"
	"github.com/signalridge/aisdk-go/provider/gemini"
	"github.com/signalridge/aisdk-go/provider/jina"
	"github.com/signalridge/aisdk-go/provider/ollama"
	"github.com/signalridge/aisdk-go/provider/openai"
	"github.com/signalridge/aisdk-go/provider/openaicompat"
	"github.com/signalridge/aisdk-go/provider/voyage"
	"github.com/signalridge/aisdk-go/spec"

	"github.com/signalridge/armari/internal/domain/aihttp"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
)

// RemoteConfig configures a remote Embedder backed by github.com/signalridge/aisdk-go
// supporting ollama, openai, gemini, jina, voyage, and openai-compatible presets.
type RemoteConfig struct {
	// Provider is one of: "ollama", "openai", "gemini", "jina", "voyage", "openai-compatible".
	Provider string
	// Preset selects a built-in OpenAI-compatible preset when Provider == "openai-compatible".
	Preset string
	// BaseURL overrides the provider/preset default base URL.
	BaseURL string
	// AppVersion is embedded in the outbound User-Agent header ("armari/<version>").
	AppVersion string
	// APIKeyProvider resolves API credentials lazily from armari's secret slots.
	// Environment variables are never read implicitly.
	APIKeyProvider func(ctx context.Context) (string, error)
	// AllowNonLoopback must be true to permit non-loopback endpoints (spec.md §13.3).
	AllowNonLoopback bool
	// Privacy optionally enforces armari's outbound privacy gate inside the RoundTripper.
	Privacy privacy.Checker
	// RateLimiter optionally enforces per-provider concurrency and 429 cooldowns.
	RateLimiter RateLimiter
	// Logger optionally writes redacted outbound request logs.
	Logger *slog.Logger
	// Transport optionally overrides the underlying http.RoundTripper.
	Transport http.RoundTripper
	// BatchSize sets the max inputs per embedding request (defaults to DefaultBatchSize).
	BatchSize int
	// Truncate controls Ollama/Voyage/Jina input truncation (defaults to true for Ollama).
	Truncate *bool
	// Model configures the embedding model. For Ollama, Name defaults to DefaultModelName.
	Model ModelConfig
}

// RemoteEmbedder implements Embedder using an aisdk-go spec.EmbeddingModel.
type RemoteEmbedder struct {
	provider         string
	providerLabel    string
	baseURL          string
	rawEndpointURL   *url.URL
	endpointURL      *url.URL
	privacy          privacy.Checker
	allowNonLoopback bool
	client           *http.Client
	embModel         spec.EmbeddingModel
	batchSize        int
	truncate         *bool

	versionMu sync.Mutex
	mu        sync.RWMutex
	spec      ModelSpec
}

// NewRemote creates and validates a remote Embedder backed by aisdk-go.
func NewRemote(cfg RemoteConfig) (*RemoteEmbedder, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if !config.IsValidEmbeddingProvider(provider) || provider == "" || provider == "none" {
		return nil, fmt.Errorf("%w: unsupported embedding provider %q", ErrInvalidModelConfig, cfg.Provider)
	}
	preset, presetInfo, presetOK := config.CanonicalOpenAICompatPreset(cfg.Preset)
	if !presetOK {
		return nil, fmt.Errorf("%w: unsupported embedding preset %q", ErrInvalidModelConfig, cfg.Preset)
	}
	providerLabel := provider
	if provider == "openai-compatible" && preset != "" {
		providerLabel = preset
	}

	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		rawURL = config.DefaultEmbeddingBaseURL(provider, preset)
	}
	u, err := ValidateEndpoint(rawURL, cfg.AllowNonLoopback)
	if err != nil {
		return nil, err
	}

	requireKey := embedProviderRequiresAPIKey(provider, preset, presetInfo)
	if requireKey && cfg.APIKeyProvider == nil {
		return nil, &Error{
			Class:    model.ErrNeedsUser,
			Provider: providerLabel,
			Err:      ErrMissingAPIKey,
			Message:  fmt.Sprintf("API key provider is required for %s", providerLabel),
		}
	}

	modelCfg := cfg.Model
	if strings.TrimSpace(modelCfg.Provider) == "" {
		modelCfg.Provider = provider
	}
	if provider == "ollama" && strings.TrimSpace(modelCfg.Name) == "" {
		modelCfg.Name = DefaultModelName
	}
	resolvedSpec, err := ResolveModel(modelCfg)
	if err != nil {
		return nil, err
	}

	httpClient := aihttp.NewClient(aihttp.ClientConfig{
		Provider:               providerLabel,
		PrivacyKind:            privacy.KindEmbed,
		Privacy:                cfg.Privacy,
		AllowNonLoopback:       cfg.AllowNonLoopback,
		RateLimiter:            cfg.RateLimiter,
		Logger:                 cfg.Logger,
		LogPrefix:              "embed",
		BaseTransport:          cfg.Transport,
		Timeout:                defaultHTTPTimeout,
		InvalidEndpointErr:     ErrInvalidEndpoint,
		NonLoopbackEndpointErr: ErrNonLoopbackEndpoint,
	})

	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}

	var truncate *bool
	if cfg.Truncate != nil {
		v := *cfg.Truncate
		truncate = &v
	} else if provider == "ollama" {
		v := true
		truncate = &v
	}

	normalizedBase := normalizeEmbedBaseURL(provider, u)
	endpointURL, _ := url.Parse(normalizedBase)
	rawEndpointCopy := *u
	ua := formatUserAgent(cfg.AppVersion)
	tokenSource := buildEmbedTokenSource(providerLabel, cfg.APIKeyProvider, requireKey)
	requestHook := func(_ context.Context, req *http.Request) error {
		if req == nil || req.URL == nil {
			return fmt.Errorf("%w: missing request URL", ErrInvalidEndpoint)
		}
		_, vErr := ValidateEndpoint(req.URL.String(), cfg.AllowNonLoopback)
		return vErr
	}

	embModel, err := buildEmbeddingModel(provider, preset, normalizedBase, resolvedSpec.Name, ua, httpClient, tokenSource, requestHook)
	if err != nil {
		return nil, err
	}

	return &RemoteEmbedder{
		provider:         provider,
		providerLabel:    providerLabel,
		baseURL:          normalizedBase,
		rawEndpointURL:   &rawEndpointCopy,
		endpointURL:      endpointURL,
		privacy:          cfg.Privacy,
		allowNonLoopback: cfg.AllowNonLoopback,
		client:           httpClient,
		embModel:         embModel,
		batchSize:        batchSize,
		truncate:         truncate,
		spec:             resolvedSpec,
	}, nil
}

// ModelID returns the canonical model identifier.
func (e *RemoteEmbedder) ModelID() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.spec.ID
}

// Dim returns the output embedding dimension after truncation.
func (e *RemoteEmbedder) Dim() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.spec.Dim
}

// Spec returns the resolved ModelSpec.
func (e *RemoteEmbedder) Spec() ModelSpec {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.spec
}

// ResolveVersion queries Ollama's /api/tags (and /api/show as fallback) to resolve
// the current model manifest digest and updates Spec().Version and ModelID().
// For non-Ollama providers it returns Spec() without issuing network calls.
func (e *RemoteEmbedder) ResolveVersion(ctx context.Context) (ModelSpec, error) {
	if e.provider != "ollama" {
		return e.Spec(), nil
	}
	if err := e.checkPrivacy(ctx); err != nil {
		return ModelSpec{}, mapEmbedError(e.providerLabel, err)
	}
	e.versionMu.Lock()
	defer e.versionMu.Unlock()

	e.mu.RLock()
	modelName := e.spec.Name
	e.mu.RUnlock()

	digest, err := e.fetchOllamaModelDigest(ctx, modelName)
	if err != nil {
		return ModelSpec{}, err
	}

	e.mu.Lock()
	e.spec.Version = digest
	e.spec.ID = FormatModelID(e.spec)
	specCopy := e.spec
	e.mu.Unlock()
	return specCopy, nil
}

func (e *RemoteEmbedder) ensureVersion(ctx context.Context) (ModelSpec, error) {
	e.mu.RLock()
	specCopy := e.spec
	e.mu.RUnlock()
	if e.provider != "ollama" || specCopy.Version != "" {
		return specCopy, nil
	}
	return e.ResolveVersion(ctx)
}

func (e *RemoteEmbedder) checkPrivacy(ctx context.Context) error {
	if e.privacy == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	meta, ok := privacy.RequestMetaFromContext(ctx)
	if !ok {
		meta = privacy.RequestMeta{
			Kind:   privacy.KindEmbed,
			Source: e.providerLabel,
		}
	} else {
		if meta.Kind == "" {
			meta.Kind = privacy.KindEmbed
		}
		if meta.Source == "" {
			meta.Source = e.providerLabel
		}
	}
	if cc, ok := e.privacy.(privacy.ContextChecker); ok {
		return cc.CheckContext(ctx, meta, e.endpointURL)
	}
	return e.privacy.Check(meta, e.endpointURL)
}

// EmbedDocuments embeds document chunk texts (without query instructions).
func (e *RemoteEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if err := e.checkPrivacy(ctx); err != nil {
		return nil, mapEmbedError(e.providerLabel, err)
	}
	specCopy, err := e.ensureVersion(ctx)
	if err != nil {
		return nil, err
	}
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += e.batchSize {
		end := min(start+e.batchSize, len(texts))
		batch := make([]string, end-start)
		for i, text := range texts[start:end] {
			batch[i] = specCopy.FormatDocument(text)
		}
		vecs, err := e.embedBatch(ctx, specCopy, batch)
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

// EmbedQuery embeds a search query, applying the model's query instruction or prefix.
func (e *RemoteEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if err := e.checkPrivacy(ctx); err != nil {
		return nil, mapEmbedError(e.providerLabel, err)
	}
	specCopy, err := e.ensureVersion(ctx)
	if err != nil {
		return nil, err
	}
	vecs, err := e.embedBatch(ctx, specCopy, []string{specCopy.FormatQuery(text)})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

func (e *RemoteEmbedder) embedBatch(ctx context.Context, specCopy ModelSpec, inputs []string) ([][]float32, error) {
	opts := []aisdk.EmbedOption{
		aisdk.WithMaxParallelCalls(1),
		aisdk.WithEmbedRetryPolicy(aisdk.RetryPolicy{MaxRetries: 0}),
	}
	if specCopy.SupportsTruncation && specCopy.Dim < specCopy.NativeDim {
		opts = append(opts, aisdk.WithEmbedDimensions(specCopy.Dim))
	}
	if e.truncate != nil {
		opts = append(opts, aisdk.WithEmbedTruncate(*e.truncate))
	}

	res, err := aisdk.EmbedMany(ctx, e.embModel, inputs, opts...)
	if err != nil {
		return nil, mapEmbedError(e.providerLabel, err)
	}
	if len(res.Embeddings) != len(inputs) {
		return nil, fmt.Errorf("embed/%s: got %d embeddings for %d inputs", e.providerLabel, len(res.Embeddings), len(inputs))
	}

	out := make([][]float32, len(res.Embeddings))
	for i, raw64 := range res.Embeddings {
		raw32 := make([]float32, len(raw64))
		for j, v := range raw64 {
			raw32[j] = float32(v)
		}
		vec, err := ProcessVector(raw32, specCopy.Dim, specCopy.SupportsTruncation)
		if err != nil {
			return nil, fmt.Errorf("embed/%s: input %d: %w", e.providerLabel, i, err)
		}
		out[i] = vec
	}
	return out, nil
}

func formatUserAgent(appVersion string) string {
	v := strings.TrimSpace(appVersion)
	if v == "" {
		v = "0.1.0"
	}
	return "armari/" + v
}

func embedProviderRequiresAPIKey(provider, preset string, presetInfo config.OpenAICompatPresetInfo) bool {
	switch provider {
	case "openai", "gemini", "jina", "voyage":
		return true
	case "openai-compatible":
		return preset != "" && !presetInfo.LocalDefault
	default:
		return false
	}
}

func normalizeEmbedBaseURL(provider string, u *url.URL) string {
	uCopy := *u
	path := strings.TrimRight(uCopy.Path, "/")
	switch provider {
	case "openai", "jina", "voyage", "openai-compatible":
		if path == "" {
			path = "/v1"
		}
	case "gemini":
		if path == "" {
			path = "/v1beta"
		}
	}
	uCopy.Path = path
	uCopy.RawPath = ""
	return uCopy.String()
}

func joinEndpointPath(u *url.URL, suffix string) string {
	uCopy := *u
	uCopy.Path = strings.TrimRight(uCopy.Path, "/") + suffix
	uCopy.RawPath = ""
	return uCopy.String()
}

func buildEmbedTokenSource(providerLabel string, providerFn func(context.Context) (string, error), required bool) func(context.Context) (string, error) {
	if providerFn == nil {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		key, err := providerFn(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return "", err
			}
			wrapped := err
			if required && !errors.Is(err, ErrMissingAPIKey) {
				wrapped = fmt.Errorf("%w: %v", ErrMissingAPIKey, err)
			}
			return "", &Error{
				Class:    model.ErrNeedsUser,
				Provider: providerLabel,
				Err:      wrapped,
				Message:  fmt.Sprintf("resolve API key: %v", err),
			}
		}
		key = strings.TrimSpace(key)
		if key == "" && required {
			return "", &Error{
				Class:    model.ErrNeedsUser,
				Provider: providerLabel,
				Err:      ErrMissingAPIKey,
				Message:  fmt.Sprintf("missing API key for %s", providerLabel),
			}
		}
		return key, nil
	}
}

func buildEmbeddingModel(
	provider, preset, baseURL, modelName, userAgent string,
	httpClient *http.Client,
	tokenSource func(context.Context) (string, error),
	requestHook func(context.Context, *http.Request) error,
) (spec.EmbeddingModel, error) {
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
		return ollama.New(opts...).Embedding(modelName), nil

	case "openai":
		opts := []openai.Option{
			openai.WithBaseURL(baseURL),
			openai.WithHTTPClient(httpClient),
			openai.WithUserAgent(userAgent),
			openai.WithRequestHook(requestHook),
			openai.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, openai.WithTokenSource(tokenSource))
		}
		return openai.New(opts...).Embedding(modelName), nil

	case "gemini":
		opts := []gemini.Option{
			gemini.WithBaseURL(baseURL),
			gemini.WithHTTPClient(httpClient),
			gemini.WithUserAgent(userAgent),
			gemini.WithRequestHook(requestHook),
			gemini.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, gemini.WithTokenSource(tokenSource))
		}
		return gemini.New(opts...).Embedding(modelName), nil

	case "jina":
		opts := []jina.Option{
			jina.WithBaseURL(baseURL),
			jina.WithHTTPClient(httpClient),
			jina.WithUserAgent(userAgent),
			jina.WithRequestHook(requestHook),
			jina.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, jina.WithTokenSource(tokenSource))
		}
		return jina.New(opts...).Embedding(modelName), nil

	case "voyage":
		opts := []voyage.Option{
			voyage.WithBaseURL(baseURL),
			voyage.WithHTTPClient(httpClient),
			voyage.WithUserAgent(userAgent),
			voyage.WithRequestHook(requestHook),
			voyage.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, voyage.WithTokenSource(tokenSource))
		}
		return voyage.New(opts...).Embedding(modelName), nil

	case "openai-compatible":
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
		return newOpenAICompatEmbedProvider(preset, opts...).Embedding(modelName), nil

	default:
		return nil, fmt.Errorf("%w: unsupported embedding provider %q", ErrInvalidModelConfig, provider)
	}
}

func newOpenAICompatEmbedProvider(preset string, opts ...openaicompat.Option) *openaicompat.Provider {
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

func mapEmbedError(provider string, err error) error {
	if err == nil {
		return nil
	}
	var existing *Error
	if errors.As(err, &existing) {
		return existing
	}
	if errors.Is(err, privacy.ErrDenied) || errors.Is(err, ErrNonLoopbackEndpoint) || errors.Is(err, ErrInvalidEndpoint) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	var rlErr *spec.RateLimitError
	if errors.As(err, &rlErr) {
		return &Error{
			Class:      model.ErrTransient,
			Provider:   provider,
			StatusCode: rlErr.StatusCode,
			RetryAfter: rlErr.RetryAfter,
			Err:        err,
			Message:    rlErr.Message,
		}
	}

	var authErr *spec.AuthError
	if errors.As(err, &authErr) {
		return &Error{
			Class:      model.ErrNeedsUser,
			Provider:   provider,
			StatusCode: authErr.StatusCode,
			Err:        err,
			Message:    authErr.Message,
		}
	}

	var apiErr *spec.APIError
	if errors.As(err, &apiErr) {
		e := classifyHTTPStatus(provider, apiErr.StatusCode, apiErr.Message)
		e.Err = err
		if apiErr.StatusCode == 0 && apiErr.Retryable {
			e.Class = model.ErrTransient
		}
		return e
	}

	return fmt.Errorf("embed/%s: %w", provider, err)
}

type ollamaTagsResponse struct {
	Models []struct {
		Name   string `json:"name"`
		Model  string `json:"model"`
		Digest string `json:"digest"`
	} `json:"models"`
	Error string `json:"error,omitempty"`
}

type ollamaShowRequest struct {
	Model string `json:"model"`
}

type ollamaShowResponse struct {
	Digest string `json:"digest"`
	Error  string `json:"error,omitempty"`
}

func matchOllamaModelName(want, got string) bool {
	want = strings.TrimSpace(want)
	got = strings.TrimSpace(got)
	if want == "" || got == "" {
		return false
	}
	if strings.EqualFold(want, got) {
		return true
	}
	if !strings.Contains(want, ":") && strings.EqualFold(want+":latest", got) {
		return true
	}
	if !strings.Contains(got, ":") && strings.EqualFold(want, got+":latest") {
		return true
	}
	return false
}

func (e *RemoteEmbedder) fetchOllamaModelDigest(ctx context.Context, modelName string) (string, error) {
	tagsURL := joinEndpointPath(e.rawEndpointURL, "/api/tags")
	if _, err := ValidateEndpoint(tagsURL, e.allowNonLoopback); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tagsURL, nil)
	if err != nil {
		return "", fmt.Errorf("embed/ollama: build tags request: %w", err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("embed/ollama: tags request failed: %w", err)
	}
	tagsBody, tagsStatus, tagsRetryAfter := readOllamaTags(resp)
	_ = resp.Body.Close()

	if tagsStatus >= 200 && tagsStatus < 300 {
		for _, m := range tagsBody.Models {
			if (matchOllamaModelName(modelName, m.Name) || matchOllamaModelName(modelName, m.Model)) && strings.TrimSpace(m.Digest) != "" {
				return strings.TrimSpace(m.Digest), nil
			}
		}
	} else if tagsStatus == http.StatusTooManyRequests {
		errObj := classifyHTTPStatus("ollama", tagsStatus, tagsBody.Error)
		errObj.RetryAfter = tagsRetryAfter
		return "", errObj
	}

	showURL := joinEndpointPath(e.rawEndpointURL, "/api/show")
	if _, err := ValidateEndpoint(showURL, e.allowNonLoopback); err != nil {
		return "", err
	}
	payload, err := json.Marshal(ollamaShowRequest{Model: modelName})
	if err != nil {
		return "", fmt.Errorf("embed/ollama: marshal show request: %w", err)
	}
	showReq, err := http.NewRequestWithContext(ctx, http.MethodPost, showURL, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("embed/ollama: build show request: %w", err)
	}
	showReq.Header.Set("Content-Type", "application/json")
	showResp, err := e.client.Do(showReq)
	if err != nil {
		return "", fmt.Errorf("embed/ollama: show request failed: %w", err)
	}
	defer func() { _ = showResp.Body.Close() }()

	if showResp.StatusCode < 200 || showResp.StatusCode >= 300 {
		errBytes, _ := io.ReadAll(io.LimitReader(showResp.Body, maxErrorBodyBytes))
		showRetryAfter := ParseRetryAfter(showResp.Header.Get("Retry-After"))
		var errResp ollamaShowResponse
		if json.Unmarshal(errBytes, &errResp) == nil && errResp.Error != "" {
			errObj := classifyHTTPStatus("ollama", showResp.StatusCode, errResp.Error)
			errObj.RetryAfter = showRetryAfter
			return "", errObj
		}
		if (tagsStatus < 200 || tagsStatus >= 300) && tagsBody.Error != "" {
			errObj := classifyHTTPStatus("ollama", tagsStatus, tagsBody.Error)
			errObj.RetryAfter = tagsRetryAfter
			return "", errObj
		}
		errObj := classifyHTTPStatus("ollama", showResp.StatusCode, strings.TrimSpace(string(errBytes)))
		errObj.RetryAfter = showRetryAfter
		return "", errObj
	}

	var showDecoded ollamaShowResponse
	if err := json.NewDecoder(showResp.Body).Decode(&showDecoded); err != nil {
		return "", fmt.Errorf("embed/ollama: decode show response: %w", err)
	}
	if digest := strings.TrimSpace(showDecoded.Digest); digest != "" {
		return digest, nil
	}
	return "", &Error{
		Class:    model.ErrNeedsUser,
		Provider: "ollama",
		Message:  fmt.Sprintf("model %q digest unavailable in /api/tags and /api/show", modelName),
	}
}

func readOllamaTags(resp *http.Response) (ollamaTagsResponse, int, time.Duration) {
	retryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		var errResp ollamaTagsResponse
		_ = json.Unmarshal(errBytes, &errResp)
		return errResp, resp.StatusCode, retryAfter
	}
	var decoded ollamaTagsResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return ollamaTagsResponse{}, http.StatusBadGateway, retryAfter
	}
	return decoded, resp.StatusCode, retryAfter
}

package rerank

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/aisdk-go"
	"github.com/signalridge/aisdk-go/provider/cohere"
	"github.com/signalridge/aisdk-go/provider/jina"
	"github.com/signalridge/aisdk-go/provider/rerankcompat"
	"github.com/signalridge/aisdk-go/provider/voyage"
	"github.com/signalridge/aisdk-go/spec"

	"github.com/signalridge/armari/internal/domain/aihttp"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/netutil"
)

const defaultHTTPTimeout = 30 * time.Second

var (
	// ErrNonLoopbackEndpoint is returned when a non-loopback URL is used without AllowNonLoopback.
	ErrNonLoopbackEndpoint = errors.New("rerank: non-loopback endpoint requires explicit permission")
	// ErrInvalidEndpoint is returned when the configured endpoint URL is malformed.
	ErrInvalidEndpoint = errors.New("rerank: invalid endpoint URL")
	// ErrMissingAPIKey is returned when a remote reranker requires credentials and none are supplied.
	ErrMissingAPIKey = errors.New("rerank: missing API key")
	// ErrInvalidConfig is returned when reranker configuration is incomplete or invalid.
	ErrInvalidConfig = errors.New("rerank: invalid configuration")
)

// Result is one reranked document index and relevance score.
type Result struct {
	Index          int
	RelevanceScore float64
}

// Reranker scores and reorders candidate document texts against a query.
type Reranker interface {
	ModelID() string
	IsLoopback() bool
	Rerank(ctx context.Context, query string, docs []string, topN int) ([]Result, error)
}

// RateLimiter enforces per-provider concurrency limits and 429 cooldown pauses.
type RateLimiter = aihttp.RateLimiter

// Config configures a reranking Client backed by github.com/signalridge/aisdk-go.
type Config struct {
	// Provider is one of: "cohere", "jina", "voyage", "siliconflow", "siliconflow-global", "rerank-compatible".
	Provider string
	// BaseURL overrides the provider default base URL (required for "rerank-compatible").
	BaseURL string
	// Model is the reranker model identifier (required).
	Model string
	// TopN optionally caps the default number of returned results when caller passes topN <= 0.
	TopN int
	// AppVersion is embedded in User-Agent ("armari/<version>").
	AppVersion string
	// APIKeyProvider lazily resolves credentials from armari's secret slots.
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
	// Timeout overrides the default HTTP timeout (30s).
	Timeout time.Duration
}

// Client implements Reranker using an aisdk-go spec.RerankingModel.
type Client struct {
	provider    string
	modelID     string
	baseURL     string
	endpointURL *url.URL
	privacy     privacy.Checker
	topN        int
	model       spec.RerankingModel
}

// NewClient constructs and validates a Reranker client backed by aisdk-go.
func NewClient(cfg Config) (*Client, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if !config.IsValidRerankProvider(provider) || provider == "" || provider == "none" {
		return nil, fmt.Errorf("%w: unsupported rerank provider %q", ErrInvalidConfig, cfg.Provider)
	}
	modelName := strings.TrimSpace(cfg.Model)
	if modelName == "" {
		return nil, fmt.Errorf("%w: model is required", ErrInvalidConfig)
	}

	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		rawURL = config.DefaultRerankBaseURL(provider)
	}
	u, err := ValidateEndpoint(rawURL, cfg.AllowNonLoopback)
	if err != nil {
		return nil, err
	}
	normalizedBase := normalizeBaseURL(provider, u)

	requireKey := provider != "rerank-compatible"
	if requireKey && cfg.APIKeyProvider == nil {
		return nil, fmt.Errorf("%w: API key provider is required for %s", ErrMissingAPIKey, provider)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	httpClient := aihttp.NewClient(aihttp.ClientConfig{
		Provider:               provider,
		PrivacyKind:            privacy.KindRerank,
		Privacy:                cfg.Privacy,
		AllowNonLoopback:       cfg.AllowNonLoopback,
		RateLimiter:            cfg.RateLimiter,
		Logger:                 cfg.Logger,
		LogPrefix:              "rerank",
		BaseTransport:          cfg.Transport,
		Timeout:                timeout,
		InvalidEndpointErr:     ErrInvalidEndpoint,
		NonLoopbackEndpointErr: ErrNonLoopbackEndpoint,
	})
	ua := "armari/0.1.0"
	if v := strings.TrimSpace(cfg.AppVersion); v != "" {
		ua = "armari/" + v
	}

	var tokenSource func(context.Context) (string, error)
	if cfg.APIKeyProvider != nil {
		tokenSource = func(ctx context.Context) (string, error) {
			key, err := cfg.APIKeyProvider(ctx)
			if err != nil {
				return "", err
			}
			key = strings.TrimSpace(key)
			if key == "" && requireKey {
				return "", fmt.Errorf("%w: empty API key for %s", ErrMissingAPIKey, provider)
			}
			return key, nil
		}
	}

	requestHook := func(_ context.Context, req *http.Request) error {
		if req == nil || req.URL == nil {
			return fmt.Errorf("%w: missing request URL", ErrInvalidEndpoint)
		}
		_, vErr := ValidateEndpoint(req.URL.String(), cfg.AllowNonLoopback)
		return vErr
	}

	rm, err := buildRerankingModel(provider, normalizedBase, modelName, ua, httpClient, tokenSource, requestHook)
	if err != nil {
		return nil, err
	}

	endpointURL, _ := url.Parse(normalizedBase)
	return &Client{
		provider:    provider,
		modelID:     provider + ":" + modelName,
		baseURL:     normalizedBase,
		endpointURL: endpointURL,
		privacy:     cfg.Privacy,
		topN:        cfg.TopN,
		model:       rm,
	}, nil
}

// ModelID returns the canonical "<provider>:<model>" identifier.
func (c *Client) ModelID() string { return c.modelID }

// IsLoopback reports whether the configured reranker endpoint is a loopback host.
func (c *Client) IsLoopback() bool {
	u, err := ValidateEndpoint(c.baseURL, true)
	if err != nil {
		return false
	}
	return netutil.IsLoopbackHost(u.Hostname())
}

// Rerank scores and reorders docs for query, returning results sorted descending by score.
func (c *Client) Rerank(ctx context.Context, query string, docs []string, topN int) ([]Result, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	// Pre-flight privacy check BEFORE aisdk-go invokes tokenSource, so blocked
	// requests (offline / private paper / unconfirmed non-loopback) never touch
	// secret stores or OS keychains (spec.md §13.3).
	if err := c.checkPrivacy(ctx); err != nil {
		return nil, fmt.Errorf("rerank/%s: %w", c.provider, err)
	}
	opts := []aisdk.RerankOption{
		aisdk.WithReturnDocuments(false),
		aisdk.WithRerankRetryPolicy(aisdk.RetryPolicy{MaxRetries: 0}),
	}
	limit := topN
	if limit <= 0 {
		limit = c.topN
	}
	if limit > 0 && limit < len(docs) {
		opts = append(opts, aisdk.WithTopN(limit))
	}

	res, err := aisdk.RerankStrings(ctx, c.model, query, docs, opts...)
	if err != nil {
		return nil, fmt.Errorf("rerank/%s: %w", c.provider, err)
	}
	out := make([]Result, len(res.Ranking))
	for i, r := range res.Ranking {
		out[i] = Result{
			Index:          r.Index,
			RelevanceScore: r.RelevanceScore,
		}
	}
	return out, nil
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
			Kind:   privacy.KindRerank,
			Source: c.provider,
		}
	} else {
		if meta.Kind == "" {
			meta.Kind = privacy.KindRerank
		}
		if meta.Source == "" {
			meta.Source = c.provider
		}
	}
	if cc, ok := c.privacy.(privacy.ContextChecker); ok {
		return cc.CheckContext(ctx, meta, c.endpointURL)
	}
	return c.privacy.Check(meta, c.endpointURL)
}

// ValidateEndpoint parses rawURL and enforces loopback-only policy and HTTPS on non-loopback hosts.
func ValidateEndpoint(rawURL string, allowNonLoopback bool) (*url.URL, error) {
	return aihttp.ValidateEndpointWithErrors(rawURL, allowNonLoopback, ErrInvalidEndpoint, ErrNonLoopbackEndpoint)
}

func normalizeBaseURL(provider string, u *url.URL) string {
	uCopy := *u
	path := strings.TrimRight(uCopy.Path, "/")
	switch provider {
	case "jina", "voyage", "siliconflow", "siliconflow-global", "rerank-compatible":
		if path == "" {
			path = "/v1"
		}
	}
	uCopy.Path = path
	uCopy.RawPath = ""
	return uCopy.String()
}

func buildRerankingModel(
	provider, baseURL, modelName, userAgent string,
	httpClient *http.Client,
	tokenSource func(context.Context) (string, error),
	requestHook func(context.Context, *http.Request) error,
) (spec.RerankingModel, error) {
	switch provider {
	case "cohere":
		opts := []cohere.Option{
			cohere.WithBaseURL(baseURL),
			cohere.WithHTTPClient(httpClient),
			cohere.WithUserAgent(userAgent),
			cohere.WithRequestHook(requestHook),
			cohere.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, cohere.WithTokenSource(tokenSource))
		}
		return cohere.New(opts...).Reranking(modelName), nil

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
		return jina.New(opts...).Reranking(modelName), nil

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
		return voyage.New(opts...).Reranking(modelName), nil

	case "siliconflow":
		opts := []rerankcompat.Option{
			rerankcompat.WithBaseURL(baseURL),
			rerankcompat.WithHTTPClient(httpClient),
			rerankcompat.WithUserAgent(userAgent),
			rerankcompat.WithRequestHook(requestHook),
			rerankcompat.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, rerankcompat.WithTokenSource(tokenSource))
		}
		return rerankcompat.SiliconFlow(opts...).Reranking(modelName), nil

	case "siliconflow-global":
		opts := []rerankcompat.Option{
			rerankcompat.WithBaseURL(baseURL),
			rerankcompat.WithHTTPClient(httpClient),
			rerankcompat.WithUserAgent(userAgent),
			rerankcompat.WithRequestHook(requestHook),
			rerankcompat.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, rerankcompat.WithTokenSource(tokenSource))
		}
		return rerankcompat.SiliconFlowGlobal(opts...).Reranking(modelName), nil

	case "rerank-compatible":
		opts := []rerankcompat.Option{
			rerankcompat.WithName("rerank-compatible"),
			rerankcompat.WithBaseURL(baseURL),
			rerankcompat.WithHTTPClient(httpClient),
			rerankcompat.WithUserAgent(userAgent),
			rerankcompat.WithRequestHook(requestHook),
			rerankcompat.WithAllowCrossOriginRedirects(true),
		}
		if tokenSource != nil {
			opts = append(opts, rerankcompat.WithTokenSource(tokenSource))
		}
		return rerankcompat.New(opts...).Reranking(modelName), nil

	default:
		return nil, fmt.Errorf("%w: unsupported rerank provider %q", ErrInvalidConfig, provider)
	}
}

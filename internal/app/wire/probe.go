package wire

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/modelstore"
)

type probeTarget struct {
	service      string
	kind         privacy.RequestKind
	purpose      string
	provider     string
	rawURL       string
	modelName    string
	apiKeyRef    config.SecretRef
	defaultSlot  string
	fallbackSlot string
}

func resolveLLMProbeTarget(svc config.ServicesSettings) probeTarget {
	resolved := config.ResolveLLMTarget(svc)
	return probeTarget{
		service:      "llm",
		kind:         privacy.KindLLM,
		purpose:      device.PurposeLLM,
		provider:     resolved.Provider,
		rawURL:       resolved.URL,
		apiKeyRef:    resolved.APIKey,
		defaultSlot:  resolved.DefaultSlot,
		fallbackSlot: resolved.FallbackSlot,
	}
}

// ProbeAllServices probes external parser services alongside configured LLM,
// Anthropic, embedding, and rerank endpoints under current privacy and approval rules.
func (c *Container) ProbeAllServices(ctx context.Context) []model.ServiceStatusInfo {
	if c == nil || c.ServiceMgr == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.ServiceMgr.ProbeAll(ctx)
	out := c.ServiceStatuses()
	if c.Config == nil {
		return out
	}

	svc := c.Config.Snapshot().Config.Services
	llmTarget := resolveLLMProbeTarget(svc)
	llmStatus := c.probeServiceTarget(ctx, llmTarget)
	out = append(out, llmStatus)

	embResolved := config.ResolveEmbeddingTarget(svc)
	embModel := embResolved.Model
	if embResolved.Provider == "builtin" {
		_, _, embModel, _ = resolveEffectiveEmbeddingConfig(svc.Embedding)
	}
	embTarget := probeTarget{
		service:      "embedding",
		kind:         privacy.KindEmbed,
		purpose:      device.PurposeEmbed,
		provider:     embResolved.Provider,
		rawURL:       embResolved.URL,
		modelName:    embModel,
		apiKeyRef:    embResolved.APIKey,
		defaultSlot:  embResolved.DefaultSlot,
		fallbackSlot: embResolved.FallbackSlot,
	}
	out = append(out, c.probeServiceTarget(ctx, embTarget))

	rerankResolved := config.ResolveRerankTarget(svc)
	rerankTarget := probeTarget{
		service:     "rerank",
		kind:        privacy.KindRerank,
		purpose:     device.PurposeRerank,
		provider:    rerankResolved.Provider,
		rawURL:      rerankResolved.URL,
		modelName:   rerankResolved.Model,
		apiKeyRef:   rerankResolved.APIKey,
		defaultSlot: rerankResolved.DefaultSlot,
	}
	out = append(out, c.probeServiceTarget(ctx, rerankTarget))
	return out
}

func (c *Container) probeServiceTarget(ctx context.Context, t probeTarget) model.ServiceStatusInfo {
	nowMs := time.Now().UnixMilli()
	enabled := t.provider != "" && t.provider != "none" && t.provider != "disabled"

	confirmed := c.isOutboundApproved(ctx, t.purpose, t.rawURL)
	status := model.ServiceStatusInfo{
		Service:   t.service,
		URL:       t.rawURL,
		Loopback:  isEndpointLoopback(t.rawURL),
		Confirmed: confirmed,
		Enabled:   enabled,
		Available: false,
		CheckedAt: nowMs,
	}
	if !enabled {
		return status
	}
	if t.provider == "builtin" {
		return c.probeBuiltinEmbedder(nowMs, t)
	}
	if t.rawURL == "" {
		status.Error = "endpoint URL is not configured"
		return status
	}

	u, err := url.Parse(t.rawURL)
	if err != nil || u.Hostname() == "" {
		status.Error = fmt.Sprintf("invalid endpoint URL %q", t.rawURL)
		return status
	}
	if !status.Loopback && !strings.EqualFold(u.Scheme, "https") {
		status.Error = "non-loopback endpoint requires https"
		return status
	}

	probeURL := buildHealthProbeURL(t.rawURL, t.provider, t.service)
	probeParsed, err := url.Parse(probeURL)
	if err != nil {
		status.Error = err.Error()
		return status
	}

	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pctx = privacy.WithRequestMeta(pctx, privacy.RequestMeta{
		Kind:   t.kind,
		Source: "service.probe:" + t.service,
	})

	req, err := http.NewRequestWithContext(pctx, http.MethodGet, probeParsed.String(), nil)
	if err != nil {
		status.Error = err.Error()
		return status
	}
	appVer := strings.TrimSpace(c.appVersion)
	if appVer == "" {
		appVer = llm.DefaultAppVersion
	}
	req.Header.Set("User-Agent", "armari/"+appVer)

	// Verify privacy & approval policy before resolving or attaching any credential,
	// so blocked/offline probes never attach or transmit secrets.
	privClient := privacy.WrapClient(&http.Client{
		Timeout:   5 * time.Second,
		Transport: c.httpTransport,
	}, c.Privacy)

	if err := c.Privacy.CheckContext(pctx, privacy.RequestMeta{
		Kind:   t.kind,
		Source: "service.probe:" + t.service,
	}, probeParsed); err != nil {
		status.Error = err.Error()
		return status
	}

	if apiKey, _ := c.resolveServiceSecretWithFallback(pctx, t.apiKeyRef, t.defaultSlot, t.fallbackSlot); strings.TrimSpace(apiKey) != "" {
		switch t.provider {
		case "anthropic":
			req.Header.Set("x-api-key", apiKey)
			req.Header.Set("anthropic-version", "2023-06-01")
		case "gemini":
			req.Header.Set("x-goog-api-key", apiKey)
		default:
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}

	resp, err := privClient.Do(req)
	if err != nil {
		status.Error = err.Error()
		return status
	}
	defer func() { _ = resp.Body.Close() }()

	// Jina and Voyage do not serve a free GET /models endpoint; probing their
	// POST-only /embeddings or /rerank path returns HTTP 405 when reachable
	// without billing tokens (401/403/5xx still fail as unavailable).
	reachablePostOnly := (t.provider == "jina" || t.provider == "voyage") && resp.StatusCode == http.StatusMethodNotAllowed
	if (resp.StatusCode < 200 || resp.StatusCode >= 300) && !reachablePostOnly {
		status.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return status
	}

	status.Available = true
	return status
}

func buildHealthProbeURL(baseURL, provider, service string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/v1/models"
	}
	uCopy := *u
	path := strings.TrimRight(uCopy.Path, "/")
	switch provider {
	case "ollama":
		uCopy.Path = path + "/api/tags"
	case "gemini":
		if strings.HasSuffix(path, "/v1beta") || strings.HasSuffix(path, "/v1") {
			uCopy.Path = path + "/models"
		} else {
			uCopy.Path = path + "/v1beta/models"
		}
	case "cohere":
		if strings.HasSuffix(path, "/v2") || strings.HasSuffix(path, "/v1") {
			uCopy.Path = path + "/models"
		} else {
			uCopy.Path = path + "/v1/models"
		}
	case "jina", "voyage":
		prefix := path
		if !strings.HasSuffix(prefix, "/v1") {
			prefix += "/v1"
		}
		if service == "rerank" {
			uCopy.Path = prefix + "/rerank"
		} else {
			uCopy.Path = prefix + "/embeddings"
		}
	default:
		if strings.HasSuffix(path, "/v1") || strings.HasSuffix(path, "/v4") {
			uCopy.Path = path + "/models"
		} else {
			uCopy.Path = path + "/v1/models"
		}
	}
	uCopy.RawPath = ""
	return uCopy.String()
}

func isEndpointLoopback(rawURL string) bool {
	if strings.TrimSpace(rawURL) == "" {
		return false
	}
	_, err := llm.ValidateEndpoint(rawURL, false)
	return err == nil
}

func (c *Container) probeBuiltinEmbedder(nowMs int64, t probeTarget) model.ServiceStatusInfo {
	status := model.ServiceStatusInfo{
		Service:   t.service,
		URL:       "builtin://" + t.modelName,
		Loopback:  true,
		Confirmed: true,
		Enabled:   true,
		CheckedAt: nowMs,
	}
	paths, err := modelstore.CheckPreparedLocal(c.resolveModelsVaultRoot(), t.modelName, false)
	if err != nil {
		status.Available = false
		status.Error = err.Error()
		return status
	}
	status.Available = true
	status.Version = paths.Record.ModelRevision
	return status
}

package wire

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/rerank"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// containerRateLimiter bridges Container's sched.ProviderPool to the RateLimiter
// interfaces enforced inside llm/embed/rerank outbound HTTP RoundTrippers.
type containerRateLimiter struct {
	c *Container
}

func (c *Container) aiRateLimiter() containerRateLimiter {
	return containerRateLimiter{c: c}
}

func (l containerRateLimiter) Acquire(ctx context.Context, provider string) (func(), error) {
	if l.c == nil || l.c.Sched == nil || strings.TrimSpace(provider) == "" {
		return func() {}, nil
	}
	prio := sched.PriorityFromContext(ctx, sched.PriorityBackground)
	// AI providers keep one slot for interactive requests (idempotent).
	l.c.Sched.Pool().SetInteractiveReserve(provider, 1)
	return l.c.Sched.Pool().Acquire(ctx, provider, prio)
}

func (l containerRateLimiter) Pause(provider string, retryAfter time.Duration) {
	if l.c == nil || l.c.Sched == nil || strings.TrimSpace(provider) == "" {
		return
	}
	if retryAfter <= 0 {
		retryAfter = sched.DefaultProviderPause
	}
	l.c.Sched.Pool().Pause(provider, retryAfter)
}

func (c *Container) configureLLM(ctx context.Context) error {
	if c.Config == nil {
		return nil
	}
	target := config.ResolveLLMTarget(c.Config.Snapshot().Config.Services)
	if !target.Enabled || target.URL == "" || target.Model == "" {
		c.mu.Lock()
		c.llmClient = nil
		c.llmURL = ""
		c.mu.Unlock()
		return nil
	}

	u, err := url.Parse(target.URL)
	if err != nil || u.Hostname() == "" {
		c.mu.Lock()
		c.llmClient = nil
		c.llmURL = ""
		c.mu.Unlock()
		return fmt.Errorf("wire: invalid llm URL %q", target.URL)
	}

	allowNonLoopback := c.isOutboundApproved(ctx, device.PurposeLLM, target.URL) || privacy.IsLoopbackHost(u.Hostname())

	var (
		secretRef      string
		secretProvider llm.SecretProvider
	)
	if target.Provider != "ollama" {
		requireKey := false
		switch target.Provider {
		case "openai", "anthropic", "gemini":
			requireKey = true
		default:
			_, presetInfo, _ := config.CanonicalOpenAICompatPreset(target.Preset)
			requireKey = target.Preset != "" && !presetInfo.LocalDefault
		}
		// Always attach a lazy SecretProvider (never probe OS Keychain eagerly at startup)
		// so secret.set and secret.delete take effect immediately without restart.
		secretRef = target.DefaultSlot
		secretProvider = c.llmSecretProvider(target.APIKey, target.DefaultSlot, target.FallbackSlot, requireKey)
	}

	client, err := llm.NewClient(llm.ClientConfig{
		Provider:         target.Provider,
		Preset:           target.Preset,
		API:              target.API,
		BaseURL:          target.URL,
		Model:            target.Model,
		AppVersion:       c.appVersion,
		SecretRef:        secretRef,
		Secrets:          secretProvider,
		AllowNonLoopback: allowNonLoopback,
		Privacy:          c.Privacy,
		RateLimiter:      c.aiRateLimiter(),
		Logger:           c.logger(),
		Transport:        c.httpTransport,
	})
	if err != nil {
		c.mu.Lock()
		c.llmClient = nil
		c.llmURL = ""
		c.mu.Unlock()
		if errors.Is(err, llm.ErrNonLoopbackEndpoint) {
			c.logger().Debug("wire: remote LLM endpoint inactive until approved", "provider", target.Provider, "error", err)
			return nil
		}
		return err
	}

	c.mu.Lock()
	c.llmClient = client
	c.llmURL = target.URL
	c.mu.Unlock()
	return nil
}

func (c *Container) onSecretChanged(ctx context.Context, _ string) {
	if c == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_ = c.ReconfigureServices(ctx)
}

func (c *Container) configureReranker(ctx context.Context) error {
	c.reconfigMu.Lock()
	old, err := c.configureRerankerLocked(ctx)
	c.mu.RLock()
	keepRR := c.reranker
	c.mu.RUnlock()
	c.reconfigMu.Unlock()
	embedlife.CloseRetired(keepRR, nil, old)
	return err
}

func (c *Container) configureRerankerLocked(ctx context.Context) (any, error) {
	if c.isClosed() || c.Config == nil {
		return nil, nil
	}
	svc := c.Config.Snapshot().Config.Services
	target := config.ResolveRerankTarget(svc)
	if !target.Enabled || target.Model == "" || (target.Provider != "builtin" && target.URL == "") {
		c.mu.Lock()
		old := c.reranker
		c.reranker = nil
		c.rerankTopK = svc.Embedding.EffectiveRerankTopK()
		c.rerankURL = ""
		c.rerankConfigSig = ""
		c.rerankSigRR = nil
		c.mu.Unlock()
		return old, nil
	}

	allowRerankApproved := target.Provider == "builtin" || c.isOutboundApproved(ctx, device.PurposeRerank, target.URL)
	rerankSig := fmt.Sprintf("%s|%s|%s|%t|%s|%s", target.Provider, target.URL, target.Model, allowRerankApproved, target.APIKey.Store+":"+target.APIKey.Env+":"+target.APIKey.File, target.DefaultSlot)
	c.mu.RLock()
	curRR := c.reranker
	curSigRR := c.rerankSigRR
	curSig := c.rerankConfigSig
	c.mu.RUnlock()
	if curRR != nil && curRR == curSigRR && curSig == rerankSig {
		c.mu.Lock()
		c.rerankTopK = target.TopN
		c.mu.Unlock()
		return nil, nil
	}

	if target.Provider == "builtin" {
		rrModel := strings.TrimSpace(target.Model)
		if rrModel == "" {
			rrModel = modelstore.DefaultRerankerModel
		}
		// Keep interactive reranking strictly offline (DownloadHTTPClient == nil) so
		// SearchPapers/SearchPassages never blocks synchronously on a ~1.11 GB weight download.
		rr, err := embed.NewHugotReranker(embed.RerankerConfig{
			VaultRoot: c.resolveModelsVaultRoot(),
			Model:     rrModel,
		})
		if err != nil {
			return nil, err
		}
		wrapped := c.wrapManagedReranker(rr)
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return wrapped, nil
		}
		old := c.reranker
		c.reranker = wrapped
		c.rerankTopK = target.TopN
		c.rerankURL = ""
		c.rerankConfigSig = rerankSig
		c.rerankSigRR = wrapped
		c.mu.Unlock()
		return old, nil
	}

	u, err := url.Parse(target.URL)
	if err != nil || u.Hostname() == "" {
		c.mu.Lock()
		old := c.reranker
		c.reranker = nil
		c.rerankTopK = svc.Embedding.EffectiveRerankTopK()
		c.rerankURL = ""
		c.rerankConfigSig = ""
		c.rerankSigRR = nil
		c.mu.Unlock()
		return old, fmt.Errorf("wire: invalid rerank URL %q", target.URL)
	}

	allowNonLoopback := c.isOutboundApproved(ctx, device.PurposeRerank, target.URL) || privacy.IsLoopbackHost(u.Hostname())
	// Always attach a lazy APIKeyProvider (never probe OS Keychain eagerly at startup)
	// so secret.set and secret.delete take effect immediately without restart.
	apiKeyProvider := func(reqCtx context.Context) (string, error) {
		val, sErr := c.resolveServiceSecret(reqCtx, target.APIKey, target.DefaultSlot)
		if errors.Is(sErr, secret.ErrNotFound) {
			if target.Provider == "rerank-compatible" {
				return "", nil
			}
			return "", fmt.Errorf("%w: %s", rerank.ErrMissingAPIKey, target.DefaultSlot)
		}
		return val, sErr
	}

	client, err := rerank.NewClient(rerank.Config{
		Provider:         target.Provider,
		BaseURL:          target.URL,
		Model:            target.Model,
		TopN:             target.TopN,
		AppVersion:       c.appVersion,
		APIKeyProvider:   apiKeyProvider,
		AllowNonLoopback: allowNonLoopback,
		Privacy:          c.Privacy,
		RateLimiter:      c.aiRateLimiter(),
		Logger:           c.logger(),
		Transport:        c.httpTransport,
	})
	if err != nil {
		c.mu.Lock()
		old := c.reranker
		c.reranker = nil
		c.rerankTopK = svc.Embedding.EffectiveRerankTopK()
		c.rerankURL = ""
		c.rerankConfigSig = ""
		c.mu.Unlock()
		if errors.Is(err, rerank.ErrNonLoopbackEndpoint) {
			c.logger().Debug("wire: remote rerank endpoint inactive until approved", "provider", target.Provider, "error", err)
			return old, nil
		}
		return old, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, nil
	}
	old := c.reranker
	c.reranker = rerankSearchAdapter{inner: client}
	c.rerankTopK = target.TopN
	c.rerankURL = target.URL
	c.rerankConfigSig = rerankSig
	c.rerankSigRR = c.reranker
	c.mu.Unlock()
	return old, nil
}

type rerankSearchAdapter struct {
	inner rerank.Reranker
}

func (a rerankSearchAdapter) IsLoopback() bool {
	return a.inner != nil && a.inner.IsLoopback()
}

func (a rerankSearchAdapter) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	if a.inner == nil || len(docs) == 0 {
		return nil, nil
	}
	reqCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:   privacy.KindRerank,
		Source: a.inner.ModelID(),
	})
	reqCtx = sched.WithPriority(reqCtx, sched.PriorityInteractive)
	res, err := a.inner.Rerank(reqCtx, query, docs, len(docs))
	if err != nil {
		return nil, err
	}
	scores := make([]float64, len(docs))
	for i := range scores {
		scores[i] = math.Inf(-1)
	}
	for _, r := range res {
		if r.Index >= 0 && r.Index < len(scores) {
			scores[r.Index] = r.RelevanceScore
		}
	}
	return scores, nil
}

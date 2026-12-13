package embedlife

import (
	"context"
	"net/url"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/sched"
)

// PrivacyEmbedder gates a remote embedder behind the privacy manager and tags
// every call with request metadata.
type PrivacyEmbedder struct {
	inner       embed.Embedder
	provider    string
	privacy     privacy.ContextChecker
	endpointURL *url.URL
}

// NewPrivacyEmbedder wraps inner; checker may be nil to skip the privacy check.
func NewPrivacyEmbedder(inner embed.Embedder, provider string, checker privacy.ContextChecker, endpoint *url.URL) *PrivacyEmbedder {
	return &PrivacyEmbedder{inner: inner, provider: provider, privacy: checker, endpointURL: endpoint}
}

func (e *PrivacyEmbedder) withMeta(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := privacy.RequestMetaFromContext(ctx); ok {
		return ctx
	}
	return privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:   privacy.KindEmbed,
		Source: e.provider,
	})
}

func (e *PrivacyEmbedder) checkPrivacy(ctx context.Context) error {
	if e.privacy == nil {
		return nil
	}
	meta, ok := privacy.RequestMetaFromContext(ctx)
	if !ok {
		meta = privacy.RequestMeta{
			Kind:   privacy.KindEmbed,
			Source: e.provider,
		}
	}
	return e.privacy.CheckContext(ctx, meta, e.endpointURL)
}

// ModelID returns the wrapped embedder's model id.
func (e *PrivacyEmbedder) ModelID() string { return e.inner.ModelID() }

// Dim returns the wrapped embedder's dimension.
func (e *PrivacyEmbedder) Dim() int { return e.inner.Dim() }

// EmbedDocuments embeds after the privacy check.
func (e *PrivacyEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	ctx = e.withMeta(ctx)
	if err := e.checkPrivacy(ctx); err != nil {
		return nil, err
	}
	return e.inner.EmbedDocuments(ctx, texts)
}

// EmbedQuery embeds a query at interactive priority after the privacy check.
func (e *PrivacyEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	ctx = e.withMeta(ctx)
	if err := e.checkPrivacy(ctx); err != nil {
		return nil, err
	}
	ctx = sched.WithPriority(ctx, sched.PriorityInteractive)
	return e.inner.EmbedQuery(ctx, text)
}

// ResolveVersion resolves the remote model version after the privacy check.
func (e *PrivacyEmbedder) ResolveVersion(ctx context.Context) (embed.ModelSpec, error) {
	ctx = e.withMeta(ctx)
	if err := e.checkPrivacy(ctx); err != nil {
		return embed.ModelSpec{}, err
	}
	vr, ok := e.inner.(interface {
		ResolveVersion(context.Context) (embed.ModelSpec, error)
	})
	if !ok {
		return e.Spec(), nil
	}
	return vr.ResolveVersion(ctx)
}

// Spec returns the wrapped embedder's spec.
func (e *PrivacyEmbedder) Spec() embed.ModelSpec {
	if sp, ok := e.inner.(interface{ Spec() embed.ModelSpec }); ok {
		return sp.Spec()
	}
	return embed.ModelSpec{ID: e.inner.ModelID(), Provider: e.provider, Dim: e.inner.Dim()}
}

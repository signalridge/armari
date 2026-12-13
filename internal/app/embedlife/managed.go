package embedlife

import (
	"context"
	"errors"
	"io"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/search"
)

// Lookup resolves the resource currently serving a model, so a lease that lost
// a race with a reload can retry on the replacement. A nil Lookup disables retry.
type Lookup interface {
	// ServingEmbedderForModel returns the serving embedder for modelID (any when
	// empty), or nil when none is installed or the owner is closed.
	ServingEmbedderForModel(modelID string) embed.Embedder
	// RerankerForModel returns the active reranker for modelID, or nil.
	RerankerForModel(modelID string) search.Reranker
}

// ManagedEmbedder leases an embedder to callers and retries on its replacement
// when retired mid-flight.
type ManagedEmbedder struct {
	lookup Lookup
	inner  embed.Embedder
	closer *Closer
}

// Inner returns the wrapped embedder.
func (m *ManagedEmbedder) Inner() embed.Embedder { return m.inner }

// Closer exposes the lease counter.
func (m *ManagedEmbedder) Closer() *Closer { return m.closer }

// WrapEmbedder wraps emb in a leased ManagedEmbedder tracked by reg.
func WrapEmbedder(lookup Lookup, reg *Registry, emb embed.Embedder) embed.Embedder {
	if emb == nil {
		return nil
	}
	var cl io.Closer
	if cCloser, ok := emb.(io.Closer); ok {
		cl = cCloser
	}
	mc := newCloser(cl, reg.track, reg.untrack)
	base := &ManagedEmbedder{lookup: lookup, inner: emb, closer: mc}
	if vr, ok := emb.(interface {
		ResolveVersion(context.Context) (embed.ModelSpec, error)
	}); ok {
		return &managedVersionedEmbedder{ManagedEmbedder: base, resolver: vr}
	}
	return base
}

// UnwrapEmbedder returns the ManagedEmbedder behind emb, if any.
func UnwrapEmbedder(emb embed.Embedder) (*ManagedEmbedder, bool) {
	switch e := emb.(type) {
	case *ManagedEmbedder:
		return e, true
	case *managedVersionedEmbedder:
		return e.ManagedEmbedder, e.ManagedEmbedder != nil
	default:
		return nil, false
	}
}

// ModelID returns the wrapped embedder's model id.
func (m *ManagedEmbedder) ModelID() string { return m.inner.ModelID() }

// Dim returns the wrapped embedder's dimension.
func (m *ManagedEmbedder) Dim() int { return m.inner.Dim() }

// Spec returns the wrapped embedder's spec.
func (m *ManagedEmbedder) Spec() embed.ModelSpec {
	if sp, ok := m.inner.(interface{ Spec() embed.ModelSpec }); ok {
		return sp.Spec()
	}
	return embed.ModelSpec{ID: m.inner.ModelID(), Dim: m.inner.Dim()}
}

// EmbedDocuments embeds under a lease; it fails with ErrRetired once retired.
func (m *ManagedEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	if !m.closer.Acquire() {
		return nil, ErrRetired
	}
	defer m.closer.Release()
	return m.inner.EmbedDocuments(ctx, texts)
}

func (m *ManagedEmbedder) embedQueryOnce(ctx context.Context, text string) ([]float32, error) {
	if !m.closer.Acquire() {
		return nil, ErrRetired
	}
	defer m.closer.Release()
	return m.inner.EmbedQuery(ctx, text)
}

// EmbedQuery embeds a query, following the serving embedder across reloads.
func (m *ManagedEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	cur := m
	modelID := m.ModelID()
	for attempt := 0; attempt < 3; attempt++ {
		vec, err := cur.embedQueryOnce(ctx, text)
		if err == nil || !IsRetiredErr(err) {
			return vec, err
		}
		if m.lookup == nil {
			return nil, err
		}
		nextEmb := m.lookup.ServingEmbedderForModel(modelID)
		if nextEmb == nil {
			return nil, err
		}
		nextManaged, ok := UnwrapEmbedder(nextEmb)
		if !ok {
			return nextEmb.EmbedQuery(ctx, text)
		}
		if nextManaged == cur {
			return nil, err
		}
		cur = nextManaged
	}
	return nil, ErrRetired
}

func (m *ManagedEmbedder) retire() {
	m.closer.retire()
}

// IsRetiredErr reports whether err means the embedder was retired or closed
// under the caller (retryable on the replacement).
func IsRetiredErr(err error) bool {
	return errors.Is(err, ErrRetired) || errors.Is(err, embed.ErrEmbedderClosed)
}

type managedVersionedEmbedder struct {
	*ManagedEmbedder
	resolver interface {
		ResolveVersion(context.Context) (embed.ModelSpec, error)
	}
}

func (m *managedVersionedEmbedder) ResolveVersion(ctx context.Context) (embed.ModelSpec, error) {
	if !m.closer.Acquire() {
		return embed.ModelSpec{}, ErrRetired
	}
	defer m.closer.Release()
	return m.resolver.ResolveVersion(ctx)
}

// ManagedReranker leases a reranker like ManagedEmbedder.
type ManagedReranker struct {
	lookup Lookup
	inner  *embed.HugotReranker
	closer *Closer
}

// WrapReranker wraps rr in a leased ManagedReranker tracked by reg.
func WrapReranker(lookup Lookup, reg *Registry, rr *embed.HugotReranker) search.Reranker {
	if rr == nil {
		return nil
	}
	mc := newCloser(rr, reg.track, reg.untrack)
	return &ManagedReranker{lookup: lookup, inner: rr, closer: mc}
}

// ModelID returns the wrapped reranker's model id.
func (m *ManagedReranker) ModelID() string { return m.inner.ModelID() }

func (m *ManagedReranker) rerankOnce(ctx context.Context, query string, documents []string) ([]float64, error) {
	if !m.closer.Acquire() {
		return nil, ErrRetired
	}
	defer m.closer.Release()
	return m.inner.Rerank(ctx, query, documents)
}

// Rerank scores documents, following the active reranker across reloads.
func (m *ManagedReranker) Rerank(ctx context.Context, query string, documents []string) ([]float64, error) {
	cur := m
	modelID := m.ModelID()
	for attempt := 0; attempt < 3; attempt++ {
		scores, err := cur.rerankOnce(ctx, query, documents)
		if err == nil || !IsRetiredErr(err) {
			return scores, err
		}
		if m.lookup == nil {
			return nil, err
		}
		nextRR := m.lookup.RerankerForModel(modelID)
		if nextRR == nil {
			return nil, err
		}
		nextManaged, ok := nextRR.(*ManagedReranker)
		if !ok {
			return nextRR.Rerank(ctx, query, documents)
		}
		if nextManaged == cur {
			return nil, err
		}
		cur = nextManaged
	}
	return nil, ErrRetired
}

func (m *ManagedReranker) retire() {
	m.closer.retire()
}

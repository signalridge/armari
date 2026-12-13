package wire

import (
	"sync"

	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
)

// embedState is the embedding/search/LLM state of a [Container], embedded
// anonymously so existing code keeps using c.mu, c.embedder, c.searcher, ...
//
// Locking: every field below is guarded by mu (writers hold Lock, readers
// RLock). Reconfiguration paths additionally hold Container.reconfigMu, and the
// lock order is always reconfigMu, then mu. Never perform I/O, send on a
// channel or call back into the Container while holding mu. Methods on this
// type state the lock they need; the ones named *Locked require the caller to
// hold mu for writing, all others take mu themselves.
//
// Invariants:
//   - embedder is the configured embedder for the target model; servingEmbedder
//     is the one actually answering queries while a model switch is in flight
//     (targetModelID != ""). When servingEmbedder is nil and no switch is in
//     flight, embedder serves.
//   - embedSigEmb/embedConfigSig (and rerankSigRR/rerankConfigSig) record the
//     config signature the instance was built for, so an unchanged config
//     reuses the instance instead of rebuilding it.
//   - After closed is set, no instance is handed out and all instances are nil.
type embedState struct {
	mu sync.RWMutex

	embedder        embed.Embedder
	embedSpec       *embed.ModelSpec
	embedURL        string
	embedConfigSig  string
	embedSigEmb     embed.Embedder
	servingEmbedder embed.Embedder
	servingSpec     *embed.ModelSpec
	targetModelID   string
	// builtinModelMissingName caches the built-in embedding model name that
	// configureEmbedderLocked found not installed ("" = none known missing). The
	// enqueue gate only trusts it while the live config still names that model, so
	// a config change that has not been reconfigured yet can never suppress jobs.
	builtinModelMissingName string
	reranker                search.Reranker
	rerankTopK              int
	rerankURL               string
	rerankConfigSig         string
	rerankSigRR             search.Reranker
	llmClient               llm.LLM
	llmURL                  string
	searcher                *search.Searcher
	vecIndex                *vindex.Flat
	// retired owns the lease bookkeeping of replaced embedders; it has its own
	// lock and is safe to use without mu.
	retired embedlife.Registry
	closed  bool
}

// servingEmbedderForModel returns the embedder answering queries for modelID
// ("" = any), or nil. Takes mu for reading.
func (s *embedState) servingEmbedderForModel(modelID string) embed.Embedder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil
	}
	emb := s.servingEmbedder
	if emb == nil && s.targetModelID == "" {
		emb = s.embedder
	}
	if emb == nil {
		return nil
	}
	if modelID != "" && emb.ModelID() != modelID {
		return nil
	}
	return emb
}

// rerankerForModel returns the current reranker when it serves modelID
// ("" = any), or nil. Takes mu for reading.
func (s *embedState) rerankerForModel(modelID string) search.Reranker {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.reranker == nil {
		return nil
	}
	if modelID != "" {
		if mr, ok := s.reranker.(interface{ ModelID() string }); ok && mr.ModelID() != modelID {
			return nil
		}
	}
	return s.reranker
}

// builtinModelMissing reports whether the cached "built-in model not
// installed" marker names modelName. Takes mu for reading.
func (s *embedState) builtinModelMissing(modelName string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.builtinModelMissingName == modelName
}

// isClosed reports whether the embedding resources were released. Takes mu
// for reading.
func (s *embedState) isClosed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

// searcherInstance returns the current searcher. Takes mu for reading.
func (s *embedState) searcherInstance() *search.Searcher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.searcher
}

// closeAndDetachLocked marks the state closed, clears every instance and
// signature, and returns the embedder, serving embedder and reranker for the
// caller to close after releasing the locks. Requires mu held for writing.
func (s *embedState) closeAndDetachLocked() (emb, serv embed.Embedder, rr search.Reranker) {
	s.closed = true
	emb, serv, rr = s.embedder, s.servingEmbedder, s.reranker
	s.embedder = nil
	s.servingEmbedder = nil
	s.reranker = nil
	s.searcher = nil
	s.embedConfigSig = ""
	s.embedSigEmb = nil
	s.rerankConfigSig = ""
	s.rerankSigRR = nil
	return emb, serv, rr
}

// resetEmbedder drops the embedder, serving embedder, their specs, URL,
// signature and any in-flight model switch, returning the replaced instances
// for the caller to close after releasing the locks. clearMissing also clears
// the "built-in model not installed" marker in the same critical section.
// closed reports whether the state was already closed. Takes mu for writing.
func (s *embedState) resetEmbedder(clearMissing bool) (oldEmb, oldServ embed.Embedder, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clearMissing {
		s.builtinModelMissingName = ""
	}
	oldEmb, oldServ = s.embedder, s.servingEmbedder
	s.embedder = nil
	s.embedSpec = nil
	s.embedURL = ""
	s.embedConfigSig = ""
	s.embedSigEmb = nil
	s.servingEmbedder = nil
	s.servingSpec = nil
	s.targetModelID = ""
	return oldEmb, oldServ, s.closed
}

// publishEmbedder installs emb (built for spec/rawURL/sig) as the configured
// embedder together with the embedder and spec currently serving queries and
// the in-flight target model ID ("" = no switch). It returns the replaced
// instances. ok is false when the state is already closed, in which case
// nothing is changed and the caller owns (must close) the new instances.
// Takes mu for writing.
func (s *embedState) publishEmbedder(emb embed.Embedder, spec embed.ModelSpec, rawURL, sig string, serving embed.Embedder, servingSpec *embed.ModelSpec, targetID string) (oldEmb, oldServ embed.Embedder, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, false
	}
	oldEmb, oldServ = s.embedder, s.servingEmbedder
	s.embedder = emb
	s.embedSpec = &spec
	s.embedURL = rawURL
	s.embedConfigSig = sig
	s.embedSigEmb = emb
	s.servingEmbedder = serving
	s.servingSpec = servingSpec
	s.targetModelID = targetID
	return oldEmb, oldServ, true
}

// promoteServing makes emb the serving embedder for spec and ends the model
// switch. It returns the replaced serving embedder; ok is false when the state
// is already closed. Takes mu for writing.
func (s *embedState) promoteServing(emb embed.Embedder, spec embed.ModelSpec) (oldServ embed.Embedder, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	oldServ = s.servingEmbedder
	s.servingEmbedder = emb
	s.servingSpec = &spec
	s.targetModelID = ""
	return oldServ, true
}

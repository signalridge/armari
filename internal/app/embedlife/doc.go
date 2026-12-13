// Package embedlife owns the lifecycle of serving embedder and reranker
// resources: reference-counted leases so a replaced embedder is only closed
// after in-flight batches release it, transparent retry onto the replacement
// when a lease races a reload, drain tracking for shutdown, and the
// privacy-gated remote embedder wrapper.
//
// It is a leaf of app/wire: the Container supplies a small Lookup (the
// currently serving embedder/reranker) and a Registry (retired-but-not-yet-
// closed resources); this package never imports wire.
package embedlife

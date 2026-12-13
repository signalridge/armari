// Package modelstore manages verified, pinned local downloads and offline imports
// of embedding and reranking models under the armari data directory.
//
// It ports slipwiki's model-management architecture: pinned Hugging Face
// revisions and per-file SHA-256 manifests, crash-safe two-role installation
// journaling, process/in-process locking, resumable HTTPS streaming with strict
// host/IP allowlisting, and offline digest memoization.
package modelstore

import "errors"

var (
	// ErrUnsupportedModel indicates the requested model ID or profile is not in the catalog.
	ErrUnsupportedModel = errors.New("modelstore: unsupported model")
	// ErrVerification indicates a checksum, size, path-confinement, or journal integrity failure.
	ErrVerification = errors.New("modelstore: verification failed")
	// ErrDownloadUnavailable indicates a model cannot be downloaded (unpinned, unapproved license, or missing HTTP client).
	ErrDownloadUnavailable = errors.New("modelstore: download unavailable")
	// ErrProviderUnavailable indicates a transient or HTTP failure talking to the model host.
	ErrProviderUnavailable = errors.New("modelstore: provider unavailable")
	// ErrInterrupted indicates the operation was canceled or exceeded its deadline.
	ErrInterrupted = errors.New("modelstore: operation interrupted")
	// ErrNotInstalled indicates the requested model is not present in the local model store.
	ErrNotInstalled = errors.New("modelstore: model not installed")
)

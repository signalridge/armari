// Package webdav is the WebDAV transport of the sync engine: a content-addressed
// object store with an ETag-guarded manifest, restic-style locks, and a
// separate garbage-collection prune. It plugs into sync.Engine as a sync.Backend.
package webdav

import (
	"context"
	"fmt"

	armsync "github.com/signalridge/armari/internal/domain/sync"
)

// backend implements armsync.Backend for KindWebDAV remotes.
type backend struct{}

// New returns the WebDAV Backend; register it under armsync.KindWebDAV.
func New() armsync.Backend { return backend{} }

// runner gives the transport code the engine services of a Host under the
// receiver name it used when these functions were Engine methods.
type runner struct{ *armsync.Host }

// Sync implements armsync.Backend.
func (backend) Sync(ctx context.Context, h *armsync.Host, remote armsync.Remote, creds armsync.Credentials) (*armsync.SyncResult, error) {
	return (&runner{h}).runWebDAVSync(ctx, remote, creds)
}

// FetchAttachment implements armsync.Backend by downloading the
// content-addressed object for expectedSHA (or the manifest entry for relPath).
func (backend) FetchAttachment(ctx context.Context, h *armsync.Host, remote armsync.Remote, creds armsync.Credentials, relPath, expectedSHA, dst string) error {
	if err := (&runner{h}).downloadWebDAVAttachmentToPath(ctx, remote, creds, relPath, expectedSHA, dst); err != nil {
		return fmt.Errorf("download WebDAV attachment %s: %w", relPath, err)
	}
	return nil
}

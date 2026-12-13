// Package gitremote is the git + git-lfs transport of the sync engine: it
// drives the git and git-lfs command-line tools against an internal state-dir
// repository (spec.md §19) and plugs into sync.Engine as a sync.Backend.
package gitremote

import (
	"context"
	"fmt"
	"path/filepath"

	armsync "github.com/signalridge/armari/internal/domain/sync"
)

// backend implements armsync.Backend for KindGit remotes.
type backend struct{}

// New returns the git + git-lfs Backend; register it under armsync.KindGit.
func New() armsync.Backend { return backend{} }

// runner gives the transport code the engine services of a Host under the
// receiver name it used when these functions were Engine methods.
type runner struct{ *armsync.Host }

// Sync implements armsync.Backend.
func (backend) Sync(ctx context.Context, h *armsync.Host, remote armsync.Remote, creds armsync.Credentials) (*armsync.SyncResult, error) {
	return (&runner{h}).syncGit(ctx, remote, creds)
}

// FetchAttachment implements armsync.Backend by smudging the LFS blob from the
// internal state-dir git repository at the last imported revision.
func (backend) FetchAttachment(ctx context.Context, h *armsync.Host, remote armsync.Remote, creds armsync.Credentials, relPath, _ string, dst string) error {
	e := &runner{h}
	// Read from the internal state-dir git repository without running pruneLFSCache
	// (R4: LFS prune runs only under Engine.syncMu, never concurrently in DownloadAttachment).
	rev, _ := readGitImportedRev(ctx, e.DB().Reader(), remote.ID)
	if rev == "" {
		rev = "HEAD"
	}
	if err := smudgeGitBlobToFile(ctx, e.gitRepoDir(remote.ID), rev, relPath, dst, creds); err != nil {
		return fmt.Errorf("pull LFS attachment %s: %w", relPath, err)
	}
	return nil
}

// gitRepoDir returns the internal state-dir git repository for remoteID.
func (e *runner) gitRepoDir(remoteID string) string {
	return filepath.Join(e.StateDir(remoteID), "git-repo")
}

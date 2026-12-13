package modelstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

var (
	inProcessLocksMu sync.Mutex
	inProcessLocks   = make(map[string]chan struct{})
)

func acquireInProcessSem(ctx context.Context, key string) (func(), error) {
	inProcessLocksMu.Lock()
	sem, ok := inProcessLocks[key]
	if !ok {
		sem = make(chan struct{}, 1)
		inProcessLocks[key] = sem
	}
	inProcessLocksMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrInterrupted, ctx.Err())
	}
}

func tryAcquireFlock(ctx context.Context, lockPath string) (*flock.Flock, error) {
	fl := flock.New(lockPath)
	for {
		locked, err := fl.TryLock()
		if err != nil {
			return nil, fmt.Errorf("acquire process lock %s: %w", lockPath, err)
		}
		if locked {
			return fl, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInterrupted, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ErrInterrupted, ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
}

// withModelInstallLock serializes both goroutines and separate armari processes
// (via cross-platform github.com/gofrs/flock) mutating canonicalID under vaultRoot.
func withModelInstallLock(vaultRoot, canonicalID string, fn func() error) error {
	return withModelInstallLockCtx(context.Background(), vaultRoot, canonicalID, fn)
}

func withModelInstallLockCtx(ctx context.Context, vaultRoot, canonicalID string, fn func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrInterrupted, err)
	}

	lockPath := modelProcessLockPath(vaultRoot, canonicalID)
	absKey, err := filepath.Abs(lockPath)
	if err != nil {
		absKey = lockPath
	}

	releaseSem, err := acquireInProcessSem(ctx, "install:"+absKey)
	if err != nil {
		return err
	}
	defer releaseSem()

	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("create lock dir: %w", err)
	}

	fl, err := tryAcquireFlock(ctx, lockPath)
	if err != nil {
		return err
	}
	defer func() { _ = fl.Unlock() }()

	return fn()
}

// withModelDownloadLockCtx serializes concurrent remote downloads of the same
// model without blocking read-only inspection or commit-lock waiters across slow I/O.
func withModelDownloadLockCtx(ctx context.Context, vaultRoot, canonicalID string, fn func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	lockPath := modelProcessLockPath(vaultRoot, canonicalID) + ".download"
	absKey, err := filepath.Abs(lockPath)
	if err != nil {
		absKey = lockPath
	}

	releaseSem, err := acquireInProcessSem(ctx, "download:"+absKey)
	if err != nil {
		return err
	}
	defer releaseSem()

	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("create download lock dir: %w", err)
	}
	fl, err := tryAcquireFlock(ctx, lockPath)
	if err != nil {
		return err
	}
	defer func() { _ = fl.Unlock() }()

	return fn()
}

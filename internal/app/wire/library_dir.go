package wire

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// LibraryDir resolves the currently configured attachment library directory,
// from per-container overrides and the device.db pairing (M-C-13). The
// ARMARI_LIBRARY_DIR environment variable only seeds the pairing of the default
// library at registration; it is the fallback here when no pairing exists and
// never redirects a library that has one.
func (c *Container) LibraryDir(ctx context.Context) (string, error) {
	if c != nil {
		c.mu.RLock()
		override := c.libraryDirOverride
		c.mu.RUnlock()
		if override != "" {
			return override, nil
		}
		if c.Device != nil && c.LibraryID != "" {
			b, err := c.Device.GetLibrary(ctx, c.LibraryID)
			if err == nil && strings.TrimSpace(b.AttachmentDir) != "" {
				return b.AttachmentDir, nil
			}
			if err != nil && !errors.Is(err, device.ErrNotFound) {
				return "", fmt.Errorf("wire: read device library binding: %w", err)
			}
		}
	}
	return config.DefaultLibraryDir()
}

// IsRestoreRebuildPending reports whether the restored database still has an
// unconsumed rebuild flag.
func (c *Container) IsRestoreRebuildPending(ctx context.Context) (bool, error) {
	if c == nil || c.DB == nil {
		return false, nil
	}
	return c.DB.NeedsRebuild(ctx)
}

// ChangeLibraryDir validates or migrates managed attachments to newDir,
// persists the new attachment directory in device.db, clears any container-level
// override, and refreshes Searcher and SyncEngine so all components use the new root.
func (c *Container) ChangeLibraryDir(ctx context.Context, newDir string, moveFiles bool) error {
	if c == nil || c.DB == nil {
		return errors.New("wire: container is not initialized")
	}
	if envDir, overridden := config.EnvLibraryDirOverride(); overridden {
		return fmt.Errorf("wire: library_dir changes are disabled while %s is set (%s); the library keeps its own attachment directory", config.EnvLibraryDir, envDir)
	}
	trimmed := strings.TrimSpace(newDir)
	if trimmed == "" {
		return fmt.Errorf("%w: library_dir cannot be empty", config.ErrInvalidValue)
	}
	absNew, err := filepath.Abs(trimmed)
	if err != nil {
		return fmt.Errorf("wire: resolve libraryDir %q: %w", trimmed, err)
	}
	oldDir, err := c.LibraryDir(ctx)
	if err != nil {
		return err
	}
	absOld, err := filepath.Abs(oldDir)
	if err != nil {
		return fmt.Errorf("wire: resolve current libraryDir %q: %w", oldDir, err)
	}

	var dbCommitted bool
	hooks := files.LibraryMigrationHooks{
		Commit: func() error {
			if cErr := c.commitLibraryDirChange(ctx, absOld, absNew); cErr != nil {
				return cErr
			}
			dbCommitted = true
			return nil
		},
		VerifyEffectiveRoot: func() (string, error) {
			return c.LibraryDir(ctx)
		},
		AfterCommit: func() error {
			return c.RefreshLibraryRuntime(ctx)
		},
	}

	sameDir, known, sameErr := store.SameDirectoryStatus(absOld, absNew)
	if sameErr != nil {
		return sameErr
	}
	if known && sameDir {
		if err := hooks.Commit(); err != nil {
			return err
		}
		return hooks.AfterCommit()
	}

	transferErr := c.executeLibraryDirTransfer(ctx, absOld, absNew, moveFiles, hooks)
	if dbCommitted && c.callbacks.OnPapersChanged != nil {
		c.callbacks.OnPapersChanged(nil)
	}
	if transferErr != nil {
		if dbCommitted {
			return errs.Wrap(errs.CodeInternal, transferErr.Error(), transferErr).WithCommitState(errs.CommitCommitted)
		}
		if errors.Is(transferErr, config.ErrInvalidValue) {
			return errs.Wrap(errs.CodeInvalidArgument, transferErr.Error(), transferErr).WithCommitState(errs.CommitNotCommitted)
		}
		return errs.Wrap(errs.CodeConflict, transferErr.Error(), transferErr).WithCommitState(errs.CommitNotCommitted)
	}
	return nil
}

// RefreshLibraryRuntime rebuilds in-memory search and runtime indexes for the
// active library directory. It is safe to retry if a post-commit refresh fails.
func (c *Container) RefreshLibraryRuntime(ctx context.Context) error {
	if c == nil {
		return errors.New("wire: container is not initialized")
	}
	c.reconfigMu.Lock()
	defer c.reconfigMu.Unlock()
	if c.isClosed() {
		return nil
	}
	if c.testBeforeSearcherRebuild != nil {
		if err := c.testBeforeSearcherRebuild(ctx); err != nil {
			return err
		}
	}
	return c.rebuildSearcher(ctx)
}

func (c *Container) executeLibraryDirTransfer(ctx context.Context, absOld, absNew string, moveFiles bool, hooks files.LibraryMigrationHooks) error {
	if moveFiles {
		return files.MigrateManagedLibraryFilesWithHooks(ctx, c.DB, absOld, absNew, hooks)
	}
	return files.SwitchManagedLibraryFiles(ctx, c.DB, absOld, absNew, hooks)
}

func (c *Container) commitLibraryDirChange(ctx context.Context, absOld, absNew string) error {
	if envDir, overridden := config.EnvLibraryDirOverride(); overridden {
		return fmt.Errorf("wire: library_dir changes are disabled while %s is set (%s); the library keeps its own attachment directory", config.EnvLibraryDir, envDir)
	}
	if c.Device != nil && c.LibraryID != "" {
		if err := c.Device.UpdateLibraryAttachmentDir(ctx, c.LibraryID, absNew); err != nil {
			return fmt.Errorf("wire: update device library attachment dir: %w", err)
		}
		c.mu.Lock()
		prevOverride := c.libraryDirOverride
		c.libraryDirOverride = ""
		c.mu.Unlock()
		effectiveRoot, err := c.LibraryDir(ctx)
		same := false
		if err == nil {
			same, err = store.SameDirectory(effectiveRoot, absNew)
		}
		if err != nil || !same {
			_ = c.Device.UpdateLibraryAttachmentDir(ctx, c.LibraryID, absOld)
			c.mu.Lock()
			c.libraryDirOverride = prevOverride
			c.mu.Unlock()
			if err != nil {
				return fmt.Errorf("wire: verify effective libraryDir: %w", err)
			}
			return fmt.Errorf("wire: effective libraryDir %q does not match target %q", effectiveRoot, absNew)
		}
	} else {
		c.mu.Lock()
		c.libraryDirOverride = absNew
		c.mu.Unlock()
	}
	c.resetSyncEngine()
	return nil
}

package resident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// backupBusyWait bounds how long a backup waits for the maintenance lock.
const backupBusyWait = 5 * time.Second

// beginBackup takes the backup lock. A trash purge (which also runs when the
// resident starts) or an attachment move holds it exclusively for a moment, so
// a busy lock is waited out for up to backupBusyWait.
func beginBackup(ctx context.Context, c *wire.Container) error {
	deadline := time.Now().Add(backupBusyWait)
	for {
		err := c.TryBeginBackup()
		if err == nil || !errors.Is(err, store.ErrLockBusy) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// HandleResidentBackup executes a verified backup against Container while
// holding Container's backup lock so trash purge pauses cleanly. Files that
// are absent on disk are recorded in the manifest and the backup still
// succeeds; a failed backup removes the folder this run created.
func HandleResidentBackup(ctx context.Context, c *wire.Container, defaultLibDir string, rawInput []byte) ([]byte, error) {
	if c == nil || c.DB == nil {
		return nil, errs.New(errs.CodeUnavailable, "library runtime is not ready")
	}
	var in daemon.ResidentBackupRequest
	if err := json.Unmarshal(rawInput, &in); err != nil {
		return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid backup input", err)
	}
	if strings.TrimSpace(in.DestDir) == "" {
		return nil, errs.New(errs.CodeInvalidArgument, "backup destination directory is required")
	}
	libDir := strings.TrimSpace(in.LibraryDir)
	if libDir == "" {
		if d, err := c.LibraryDir(ctx); err == nil && strings.TrimSpace(d) != "" {
			libDir = d
		} else {
			libDir = strings.TrimSpace(defaultLibDir)
		}
	}
	if err := beginBackup(ctx, c); err != nil {
		return nil, errs.Wrap(errs.CodeConflict, "library files are being moved or purged; try the backup again", err)
	}
	defer c.EndBackup()

	manifest, err := c.DB.Backup(ctx, store.BackupOptions{
		DestDir:       in.DestDir,
		LibraryDir:    libDir,
		IncludeLinked: in.IncludeLinked,
		AppVersion:    in.AppVersion,
	})
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "backup", err)
	}
	if !manifest.Verification.OK {
		// Real corruption (mismatch, copy error, integrity): the folder is not
		// a usable backup, so remove what this run wrote. Missing files are
		// warnings and do not get here.
		store.CleanupFailedBackup(manifest)
		return nil, errs.New(errs.CodeInternal, fmt.Sprintf(
			"backup failed verification (errors=%d: %s); the partial backup was removed",
			manifest.Verification.Errors, backupFailureDetail(manifest),
		))
	}
	return json.Marshal(manifest)
}

// HandleResidentRestore restores backupDir into an empty newDataDir while
// rejecting the active library's data/library directories and every
// directory in rejectDirs (the other libraries bound on this device).
func HandleResidentRestore(ctx context.Context, activeDataDir, activeLibDir string, rejectDirs []string, rawInput []byte) ([]byte, error) {
	var in daemon.ResidentRestoreRequest
	if err := json.Unmarshal(rawInput, &in); err != nil {
		return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid restore input", err)
	}
	if strings.TrimSpace(in.BackupDir) == "" || strings.TrimSpace(in.NewDataDir) == "" {
		return nil, errs.New(errs.CodeInvalidArgument, "backupDir and newDataDir are required")
	}
	targetLibDir := strings.TrimSpace(in.LibraryDir)
	if targetLibDir == "" {
		targetLibDir = filepath.Join(in.NewDataDir, "library")
	}
	if err := store.Restore(ctx, in.BackupDir, in.NewDataDir, store.RestoreOptions{
		LibraryDir:        targetLibDir,
		ActiveDataDir:     activeDataDir,
		ActiveLibraryDir:  activeLibDir,
		RejectLibraryDirs: rejectDirs,
	}); err != nil {
		if errors.Is(err, store.ErrSchemaMismatch) {
			return nil, errs.Wrap(errs.CodeSchemaMismatch, "restore", err)
		}
		return nil, errs.Wrap(errs.CodeInvalidArgument, "restore", err)
	}
	return json.Marshal(map[string]any{
		"ok":         true,
		"newDataDir": in.NewDataDir,
		"libraryDir": targetLibDir,
	})
}

// HandleResidentBackup resolves librarySel and runs a verified backup on its container.
func (h *Host) HandleResidentBackup(ctx context.Context, librarySel string, rawInput []byte) ([]byte, error) {
	lib, err := h.Resolve(ctx, librarySel)
	if err != nil {
		return nil, err
	}
	return HandleResidentBackup(ctx, lib.Container, h.libraryDirFor(ctx, lib), rawInput)
}

// HandleResidentRestore resolves librarySel and restores a backup outside its active directories.
func (h *Host) HandleResidentRestore(ctx context.Context, librarySel string, rawInput []byte) ([]byte, error) {
	lib, err := h.Resolve(ctx, librarySel)
	if err != nil {
		return nil, err
	}
	libDir := h.libraryDirFor(ctx, lib)
	// A restored copy must not share files with any library bound on this
	// device, not only the selected one: emptying the copy's trash would
	// delete the other library's attachments.
	bindings, err := h.Bindings(ctx)
	if err != nil {
		return nil, err
	}
	var reject []string
	for _, b := range bindings {
		reject = append(reject, b.AttachmentDir, filepath.Dir(b.DBPath))
	}
	out, err := HandleResidentRestore(ctx, lib.DataDir, libDir, reject, rawInput)
	if err != nil && (errors.Is(err, store.ErrSameLibraryDir) || errors.Is(err, store.ErrSameDataDir)) {
		return nil, nameDirConflictOwner(err, bindings, rawInput)
	}
	return out, err
}

// nameDirConflictOwner rewrites a restore directory-conflict error so it names
// the library that uses the requested directory and says what to do. The
// original error stays wrapped so callers can still match the sentinel.
func nameDirConflictOwner(err error, bindings []device.LibraryBinding, rawInput []byte) error {
	var in daemon.ResidentRestoreRequest
	if json.Unmarshal(rawInput, &in) != nil {
		return err
	}
	targets := []string{in.NewDataDir, in.LibraryDir}
	for _, b := range bindings {
		for _, owned := range []string{b.AttachmentDir, filepath.Dir(b.DBPath)} {
			for _, t := range targets {
				if strings.TrimSpace(t) == "" {
					continue
				}
				if same, sErr := store.SameDirectory(t, owned); sErr == nil && same {
					return errs.Wrap(errs.CodeInvalidArgument,
						fmt.Sprintf("restore: directory %q is in use by library %q; choose a new directory", t, b.Name), err)
				}
			}
		}
	}
	return err
}

// backupFailureDetail lists the failed entries and diagnostics of a manifest.
func backupFailureDetail(m *store.Manifest) string {
	var parts []string
	parts = append(parts, m.Verification.Diagnostics...)
	for _, f := range m.Files {
		if f.Status == "error" || f.Status == "mismatch" {
			parts = append(parts, f.AttachmentID+": "+f.Error)
		}
	}
	if len(parts) > 3 {
		parts = append(parts[:3], "...")
	}
	return strings.Join(parts, "; ")
}

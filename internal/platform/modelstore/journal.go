package modelstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	toml "github.com/pelletier/go-toml/v2"
)

const (
	journalOpInstall = "install_files"
	journalOpRemove  = "remove_model"

	journalStagePrepared      = "prepared"
	journalStageSwappedBackup = "swapped_backup"
	journalStageCommitted     = "committed"
	journalStageRemoving      = "removing"
)

// installJournal records an in-flight model install or removal so crash
// recovery leaves the vault consistent before any read or subsequent write.
type installJournal struct {
	Version          int       `toml:"version"`
	Operation        string    `toml:"operation"`
	ModelID          string    `toml:"model_id"`
	Kind             ModelKind `toml:"kind"`
	Provider         string    `toml:"provider"`
	TargetRevision   string    `toml:"target_revision,omitempty"`
	Stage            string    `toml:"stage"`
	StagingCacheDir  string    `toml:"staging_cache_dir,omitempty"`
	StagedRecordPath string    `toml:"staged_record_path,omitempty"`
	BackupCacheDir   string    `toml:"backup_cache_dir,omitempty"`
	BackupRecordPath string    `toml:"backup_record_path,omitempty"`
	TargetCacheDir   string    `toml:"target_cache_dir"`
	TargetRecordPath string    `toml:"target_record_path"`
}

func saveInstallJournal(path string, j installJournal) error {
	raw, err := toml.Marshal(j)
	if err != nil {
		return fmt.Errorf("marshal model install journal: %w", err)
	}
	return writeAtomicRegularFile(path, raw, 0o644)
}

func loadInstallJournal(path string) (*installJournal, error) {
	data, _, err := readBoundedRegularFile(path, MaxModelInstallJournalBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var j installJournal
	if err := toml.Unmarshal(data, &j); err != nil {
		return nil, formatVerificationErr("corrupt model install journal %s: %v", path, err)
	}
	if j.Version != 1 {
		return nil, formatVerificationErr("unsupported model install journal version %d", j.Version)
	}
	return &j, nil
}

// recoverPendingJournalLocked must be called while holding withModelInstallLock for canonicalID.
func recoverPendingJournalLocked(vaultRoot, canonicalID string) error {
	journalPath := modelInstallJournalPath(vaultRoot, canonicalID)
	j, err := loadInstallJournal(journalPath)
	if err != nil || j == nil {
		return err
	}

	switch j.Operation {
	case journalOpRemove:
		if j.TargetRecordPath != "" {
			_ = os.Remove(j.TargetRecordPath)
		}
		if j.TargetCacheDir != "" {
			_ = os.RemoveAll(j.TargetCacheDir)
		}
		_ = os.Remove(journalPath)
		return nil

	case journalOpInstall:
		switch j.Stage {
		case journalStagePrepared:
			// Target was untouched; discard incomplete staging artifacts.
			cleanupStagingPaths(j)
			_ = os.Remove(journalPath)
			return nil

		case journalStageSwappedBackup:
			// Either roll forward cleanly if staging is complete, or restore backup.
			if dirExistsRegular(j.StagingCacheDir) && fileExistsRegular(j.StagedRecordPath) {
				if j.TargetCacheDir != "" && dirExistsAny(j.TargetCacheDir) {
					_ = os.RemoveAll(j.TargetCacheDir)
				}
				if j.TargetRecordPath != "" && fileExistsAny(j.TargetRecordPath) {
					_ = os.Remove(j.TargetRecordPath)
				}
				if err := promoteStagingToTarget(*j); err == nil {
					j.Stage = journalStageCommitted
					_ = saveInstallJournal(journalPath, *j)
					cleanupBackupPaths(j)
					_ = os.Remove(journalPath)
					return nil
				}
			}
			// Restore backup if available.
			restoreBackupToTarget(*j)
			cleanupStagingPaths(j)
			_ = os.Remove(journalPath)
			return nil

		case journalStageCommitted:
			cleanupBackupPaths(j)
			cleanupStagingPaths(j)
			_ = os.Remove(journalPath)
			return nil

		default:
			return formatVerificationErr("unknown install journal stage %q", j.Stage)
		}

	default:
		return formatVerificationErr("unknown install journal operation %q", j.Operation)
	}
}

// commitPreparedInstallLocked atomically swaps verified stagingCacheDir + stagedRecord
// into the live cache & model.toml slots using a two-role journal.
func commitPreparedInstallLocked(vaultRoot string, spec ModelSpec, stagingCacheDir string, record PreparedModelRecord) error {
	journalPath := modelInstallJournalPath(vaultRoot, spec.CanonicalID)
	targetCacheDir := OfflineModelCacheDir(vaultRoot, spec.CanonicalID)
	targetRecordPath := PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID)

	pid := os.Getpid()
	stagedRecordPath := filepath.Join(filepath.Dir(journalPath), fmt.Sprintf("%s.record.staged.%d.toml", SafeModelDir(spec.CanonicalID), pid))
	backupCacheDir := filepath.Join(vaultRoot, "backup", fmt.Sprintf("%s.cache.%d", SafeModelDir(spec.CanonicalID), pid))
	backupRecordPath := filepath.Join(filepath.Dir(journalPath), fmt.Sprintf("%s.record.backup.%d.toml", SafeModelDir(spec.CanonicalID), pid))

	rawRecord, err := toml.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal prepared model record: %w", err)
	}
	if err := writeAtomicRegularFile(stagedRecordPath, rawRecord, 0o644); err != nil {
		return fmt.Errorf("write staged model record: %w", err)
	}

	j := installJournal{
		Version:          1,
		Operation:        journalOpInstall,
		ModelID:          spec.CanonicalID,
		Kind:             spec.Kind,
		Provider:         spec.Provider,
		TargetRevision:   spec.ModelRevision,
		Stage:            journalStagePrepared,
		StagingCacheDir:  stagingCacheDir,
		StagedRecordPath: stagedRecordPath,
		BackupCacheDir:   backupCacheDir,
		BackupRecordPath: backupRecordPath,
		TargetCacheDir:   targetCacheDir,
		TargetRecordPath: targetRecordPath,
	}
	if err := saveInstallJournal(journalPath, j); err != nil {
		_ = os.Remove(stagedRecordPath)
		return err
	}

	// Ensure target parent directories exist.
	if err := os.MkdirAll(filepath.Dir(targetCacheDir), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(targetRecordPath), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(backupCacheDir), 0o755); err != nil {
		return err
	}

	// Move any existing live installation into backup.
	_ = os.RemoveAll(backupCacheDir)
	_ = os.Remove(backupRecordPath)
	if dirExistsAny(targetCacheDir) {
		if err := os.Rename(targetCacheDir, backupCacheDir); err != nil {
			_ = os.Remove(stagedRecordPath)
			_ = os.Remove(journalPath)
			return fmt.Errorf("backup existing model cache: %w", err)
		}
	}
	if fileExistsAny(targetRecordPath) {
		if err := os.Rename(targetRecordPath, backupRecordPath); err != nil {
			// Restore cache dir on failure.
			if dirExistsAny(backupCacheDir) {
				_ = os.Rename(backupCacheDir, targetCacheDir)
			}
			_ = os.Remove(stagedRecordPath)
			_ = os.Remove(journalPath)
			return fmt.Errorf("backup existing model record: %w", err)
		}
	}

	j.Stage = journalStageSwappedBackup
	if err := saveInstallJournal(journalPath, j); err != nil {
		restoreBackupToTarget(j)
		_ = os.Remove(stagedRecordPath)
		_ = os.Remove(journalPath)
		return err
	}

	if err := promoteStagingToTarget(j); err != nil {
		restoreBackupToTarget(j)
		_ = os.Remove(stagedRecordPath)
		_ = os.Remove(journalPath)
		return fmt.Errorf("promote staged model: %w", err)
	}

	j.Stage = journalStageCommitted
	_ = saveInstallJournal(journalPath, j)
	_ = syncDir(filepath.Dir(targetCacheDir))
	_ = syncDir(filepath.Dir(targetRecordPath))

	cleanupBackupPaths(&j)
	cleanupStagingPaths(&j)
	_ = os.Remove(journalPath)
	return nil
}

func promoteStagingToTarget(j installJournal) error {
	if err := os.MkdirAll(filepath.Dir(j.TargetCacheDir), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(j.TargetRecordPath), 0o755); err != nil {
		return err
	}
	if err := os.Rename(j.StagingCacheDir, j.TargetCacheDir); err != nil {
		return err
	}
	if err := os.Rename(j.StagedRecordPath, j.TargetRecordPath); err != nil {
		// Roll back cache dir move so caller can restore backup.
		_ = os.Rename(j.TargetCacheDir, j.StagingCacheDir)
		return err
	}
	return nil
}

func restoreBackupToTarget(j installJournal) {
	if dirExistsAny(j.BackupCacheDir) && !dirExistsAny(j.TargetCacheDir) {
		_ = os.Rename(j.BackupCacheDir, j.TargetCacheDir)
	}
	if fileExistsAny(j.BackupRecordPath) && !fileExistsAny(j.TargetRecordPath) {
		_ = os.Rename(j.BackupRecordPath, j.TargetRecordPath)
	}
}

func cleanupStagingPaths(j *installJournal) {
	if j.StagingCacheDir != "" {
		_ = os.RemoveAll(j.StagingCacheDir)
	}
	if j.StagedRecordPath != "" {
		_ = os.Remove(j.StagedRecordPath)
	}
}

func cleanupBackupPaths(j *installJournal) {
	if j.BackupCacheDir != "" {
		_ = os.RemoveAll(j.BackupCacheDir)
	}
	if j.BackupRecordPath != "" {
		_ = os.Remove(j.BackupRecordPath)
	}
}

func dirExistsRegular(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func fileExistsRegular(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func dirExistsAny(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}

func fileExistsAny(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}

package modelstore

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ImportLocalModel verifies files from localSourceDir against spec's pinned SHA-256
// manifest, copies them safely (no symlinks/hardlinks/oversized files) into staging,
// and commits them atomically into the vault via the install journal.
func ImportLocalModel(vaultRoot, modelIDOrProfile, localSourceDir string) (PreparedModelRecord, error) {
	spec, ok := LookupSpec(modelIDOrProfile)
	if !ok {
		return PreparedModelRecord{}, fmt.Errorf("%w: %q", ErrUnsupportedModel, modelIDOrProfile)
	}
	if !spec.Preparable {
		return PreparedModelRecord{}, fmt.Errorf("%w: %s is not a locally installable model", ErrUnsupportedModel, spec.CanonicalID)
	}
	srcRoot := strings.TrimSpace(localSourceDir)
	if srcRoot == "" {
		return PreparedModelRecord{}, formatVerificationErr("empty source directory for %s", spec.CanonicalID)
	}
	srcInfo, err := os.Lstat(srcRoot)
	if err != nil {
		return PreparedModelRecord{}, fmt.Errorf("stat source dir %s: %w", srcRoot, err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return PreparedModelRecord{}, formatVerificationErr("source path must be a regular directory: %s", srcRoot)
	}

	var committed PreparedModelRecord
	err = withModelInstallLock(vaultRoot, spec.CanonicalID, func() error {
		if recErr := recoverPendingJournalLocked(vaultRoot, spec.CanonicalID); recErr != nil {
			return recErr
		}

		var totalExpected int64
		for _, ef := range spec.ExpectedFiles {
			if ef.Size <= 0 || ef.Size > MaxModelDownloadFileBytes {
				return formatVerificationErr("invalid expected file size %d for %s", ef.Size, ef.Path)
			}
			totalExpected += ef.Size
		}
		if totalExpected > MaxModelDownloadTotalBytes {
			return formatVerificationErr("aggregate size %d exceeds limit %d", totalExpected, MaxModelDownloadTotalBytes)
		}

		stagingDir := filepath.Join(vaultRoot, "staging", fmt.Sprintf("%s.import.%d", SafeModelDir(spec.CanonicalID), os.Getpid()))
		_ = os.RemoveAll(stagingDir)
		if err := os.MkdirAll(stagingDir, 0o755); err != nil {
			return err
		}
		cleanupStaging := true
		defer func() {
			if cleanupStaging {
				_ = os.RemoveAll(stagingDir)
			}
		}()

		for _, ef := range spec.ExpectedFiles {
			if !IsSafeCacheRelativePath(ef.Path) {
				return formatVerificationErr("unsafe relative path %q", ef.Path)
			}
			if err := verifyPathNoSymlinks(srcRoot, ef.Path); err != nil {
				return err
			}
			srcPath, err := resolveCacheFilePath(srcRoot, ef.Path)
			if err != nil {
				return err
			}
			dstPath, err := resolveCacheFilePath(stagingDir, ef.Path)
			if err != nil {
				return err
			}
			if dirRel := filepath.Dir(ef.Path); dirRel != "." && dirRel != "" {
				if _, err := ensureRealDirChain(stagingDir, strings.ReplaceAll(dirRel, "\\", "/")); err != nil {
					return err
				}
			}
			n, gotHash, err := hashAndCopyFileNoFollow(srcPath, dstPath, ef.Size)
			if err != nil {
				return err
			}
			if n != ef.Size {
				return formatVerificationErr("source file %s size %d != expected %d", ef.Path, n, ef.Size)
			}
			if !strings.EqualFold(gotHash, ef.SHA256) {
				return formatVerificationErr("source file %s sha256 mismatch: got %s want %s", ef.Path, gotHash, ef.SHA256)
			}
		}

		// Verify the full staging tree before promotion so digest memo is warm too.
		if _, err := VerifyModelFiles(stagingDir, spec, true); err != nil {
			return err
		}

		record := buildPreparedModelRecord(spec, srcRoot, time.Now().UnixMilli())
		if err := commitPreparedInstallLocked(vaultRoot, spec, stagingDir, record); err != nil {
			return err
		}
		cleanupStaging = false
		committed = record
		return nil
	})
	return committed, err
}

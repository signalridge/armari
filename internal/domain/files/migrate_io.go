package files

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/pathutil"
	"github.com/signalridge/armari/internal/platform/store"
)

func sameParentDirInRoots(a, b *os.Root, dirSlash string) bool {
	nativeDir := "."
	if dirSlash != "" && dirSlash != "." {
		nativeDir = filepath.FromSlash(dirSlash)
	}
	ia, err := a.Stat(nativeDir)
	if err != nil {
		return false
	}
	ib, err := b.Stat(nativeDir)
	if err != nil {
		return false
	}
	return os.SameFile(ia, ib)
}

func sameFileOnDisk(a, b string) bool {
	ia, err := os.Stat(a)
	if err != nil {
		return false
	}
	ib, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ia, ib)
}

func hasOtherManagedRef(ctx context.Context, r *sql.DB, relPath, excludeID string) (bool, error) {
	var dummy int
	err := r.QueryRowContext(ctx,
		`SELECT 1 FROM attachments WHERE link_mode = ? AND path = ? AND id != ? LIMIT 1`,
		model.LinkManaged, relPath, excludeID,
	).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func copyOrHardlinkFile(srcPath, dstPath string) error {
	err := os.Link(srcPath, dstPath)
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrExist) {
		return err
	}
	if !pathutil.IsHardlinkUnsupportedError(err) {
		return err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	// Publish atomically without overwriting an existing destination file.
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	return nil
}

func hashFileInRoot(root *os.Root, cleanRel string) (string, int64, error) {
	nativeRel := filepath.FromSlash(cleanRel)
	fi, err := root.Lstat(nativeRel)
	if err != nil {
		return "", 0, err
	}
	if !fi.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%q is not a regular file", cleanRel)
	}
	f, err := root.Open(nativeRel)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func checkExistingRegularInRoot(root *os.Root, cleanRel, expectedSHA string, expectedSize int64) (bool, error) {
	nativeRel := filepath.FromSlash(cleanRel)
	fi, err := root.Lstat(nativeRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("destination %q exists and is not a regular file: %w", cleanRel, store.ErrAttachmentConflict)
	}
	gotSHA, gotSize, err := hashFileInRoot(root, cleanRel)
	if err != nil {
		return false, fmt.Errorf("verify existing destination %q: %w", cleanRel, err)
	}
	if expectedSHA != "" && strings.EqualFold(gotSHA, expectedSHA) && (expectedSize < 0 || gotSize == expectedSize) {
		return true, nil
	}
	return false, fmt.Errorf(
		"destination %q already exists with different content (sha256=%s size=%d, want sha256=%s size=%d): %w",
		cleanRel, gotSHA, gotSize, expectedSHA, expectedSize, store.ErrAttachmentConflict,
	)
}

func copyVerifiedBetweenRootsWithClaim(srcRoot, dstRoot *os.Root, cleanRel, expectedSHA string, expectedSize int64, claimFn func(fileID *store.PublishFileIdentity) error) (bool, error) {
	if reused, err := checkExistingRegularInRoot(dstRoot, cleanRel, expectedSHA, expectedSize); err != nil {
		return false, err
	} else if reused {
		return false, nil
	}

	nativeRel := filepath.FromSlash(cleanRel)
	fi, err := srcRoot.Lstat(nativeRel)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("%q is not a regular file", cleanRel)
	}
	in, err := srcRoot.Open(nativeRel)
	if err != nil {
		return false, err
	}
	defer in.Close()

	dirSlash := path.Dir(cleanRel)
	if dirSlash != "." && dirSlash != "" {
		if err := dstRoot.MkdirAll(filepath.FromSlash(dirSlash), 0o755); err != nil {
			return false, err
		}
	}
	tmp, tmpNative, err := createMigrateTempInRoot(dstRoot, dirSlash)
	if err != nil {
		return false, err
	}

	tmpClosed := false
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			if !tmpClosed {
				_ = tmp.Close()
			}
			_ = dstRoot.Remove(tmpNative)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err != nil {
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		return false, err
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return false, err
	}
	tmpClosed = true

	gotSHA := hex.EncodeToString(h.Sum(nil))
	if expectedSize >= 0 && n != expectedSize {
		return false, fmt.Errorf("migrated size mismatch: got %d, want %d", n, expectedSize)
	}
	if expectedSHA != "" && !strings.EqualFold(gotSHA, expectedSHA) {
		return false, fmt.Errorf("migrated sha256 mismatch: got %s, want %s", gotSHA, expectedSHA)
	}

	// Publish without overwriting any pre-existing destination file.
	linkFn := (*os.Root).Link
	if testFilesPublishLinkFn != nil {
		linkFn = testFilesPublishLinkFn
	}
	if err := linkFn(dstRoot, tmpNative, nativeRel); err != nil {
		if errors.Is(err, os.ErrExist) {
			if reused, checkErr := checkExistingRegularInRoot(dstRoot, cleanRel, expectedSHA, expectedSize); checkErr != nil {
				return false, checkErr
			} else if reused {
				return false, nil
			}
			return false, fmt.Errorf("destination %q already exists: %w", cleanRel, store.ErrAttachmentConflict)
		}
		if !pathutil.IsHardlinkUnsupportedError(err) {
			return false, fmt.Errorf("publish %q: %w", cleanRel, err)
		}
		dstFile, openErr := dstRoot.OpenFile(nativeRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if openErr != nil {
			if errors.Is(openErr, os.ErrExist) {
				if reused, checkErr := checkExistingRegularInRoot(dstRoot, cleanRel, expectedSHA, expectedSize); checkErr != nil {
					return false, checkErr
				} else if reused {
					return false, nil
				}
				return false, fmt.Errorf("destination %q already exists: %w", cleanRel, store.ErrAttachmentConflict)
			}
			return false, fmt.Errorf("publish %q without overwrite: %w", cleanRel, openErr)
		}
		claimID, idErr := store.CapturePublishFileIdentity(dstFile)
		if idErr != nil {
			_ = dstFile.Close()
			_ = dstRoot.Remove(nativeRel)
			return false, fmt.Errorf("capture publish file identity for %q: %w", cleanRel, idErr)
		}
		if claimFn != nil {
			if cErr := claimFn(&claimID); cErr != nil {
				_ = dstFile.Close()
				_ = dstRoot.Remove(nativeRel)
				return false, fmt.Errorf("record migrate publish claim for %q: %w", cleanRel, cErr)
			}
		}
		if testFilesAfterPublishClaimFn != nil {
			if crashErr := testFilesAfterPublishClaimFn(); crashErr != nil {
				_ = dstFile.Close()
				return false, crashErr
			}
		}
		cleanupClaimedFile := func() {
			rmErr := dstRoot.Remove(nativeRel)
			if claimFn != nil && (rmErr == nil || errors.Is(rmErr, os.ErrNotExist)) {
				_ = claimFn(nil)
			}
		}
		srcTmp, srcErr := dstRoot.Open(tmpNative)
		if srcErr != nil {
			_ = dstFile.Close()
			cleanupClaimedFile()
			return false, srcErr
		}
		_, copyErr := io.Copy(dstFile, srcTmp)
		_ = srcTmp.Close()
		if copyErr != nil {
			_ = dstFile.Close()
			cleanupClaimedFile()
			return false, copyErr
		}
		if syncErr := dstFile.Sync(); syncErr != nil {
			_ = dstFile.Close()
			cleanupClaimedFile()
			return false, syncErr
		}
		if closeErr := dstFile.Close(); closeErr != nil {
			cleanupClaimedFile()
			return false, closeErr
		}
		if claimFn != nil {
			if cErr := claimFn(nil); cErr != nil {
				return true, fmt.Errorf("clear migrate publish claim for %q: %w", cleanRel, cErr)
			}
		}
		cleanupTmp = false
		_ = dstRoot.Remove(tmpNative)
		return true, nil
	}

	cleanupTmp = false
	_ = dstRoot.Remove(tmpNative)
	return true, nil
}

func createMigrateTempInRoot(root *os.Root, dirSlash string) (*os.File, string, error) {
	var rnd [8]byte
	for i := 0; i < 64; i++ {
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, "", err
		}
		name := ".armari-migrate-" + hex.EncodeToString(rnd[:])
		rel := name
		if dirSlash != "." && dirSlash != "" {
			rel = path.Join(dirSlash, name)
		}
		native := filepath.FromSlash(rel)
		f, err := root.OpenFile(native, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, native, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", errors.New("files: could not allocate temporary migration file")
}

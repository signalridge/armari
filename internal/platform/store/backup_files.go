package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/platform/pathutil"
)

func allocateManagedPathInRoot(libRoot *os.Root, paperID, baseName string) (string, error) {
	return allocateManagedPathInRootWithReserved(libRoot, paperID, baseName, nil)
}

func allocateManagedPathInRootWithReserved(libRoot *os.Root, paperID, baseName string, reservedLower map[string]struct{}) (string, error) {
	if err := validatePathComponent(paperID); err != nil {
		return "", fmt.Errorf("invalid paper_id %q: %w", paperID, err)
	}
	shard := paperShard(paperID)
	dirRel := path.Join("papers", shard, paperID)
	if err := libRoot.MkdirAll(filepath.FromSlash(dirRel), 0o755); err != nil {
		return "", err
	}

	cleanBase := sanitizeFileName(baseName)
	ext := path.Ext(cleanBase)
	stem := strings.TrimSuffix(cleanBase, ext)
	if stem == "" {
		stem = "attachment"
	}

	for i := 1; ; i++ {
		candidateName := cleanBase
		if i > 1 {
			candidateName = pathutil.BuildBoundedFilename(stem, fmt.Sprintf("-%d", i), ext, pathutil.MaxFilenameBytes)
		}
		candidateRel := path.Join(dirRel, candidateName)
		lowerKey := strings.ToLower(candidateRel)
		if reservedLower != nil {
			if _, taken := reservedLower[lowerKey]; taken {
				continue
			}
		}
		_, err := libRoot.Lstat(filepath.FromSlash(candidateRel))
		if errors.Is(err, os.ErrNotExist) {
			if reservedLower != nil {
				reservedLower[lowerKey] = struct{}{}
			}
			return candidateRel, nil
		}
		if err != nil {
			return "", err
		}
	}
}

func paperShard(paperID string) string {
	return pathutil.PaperShard(paperID)
}

func sanitizeFileName(name string) string {
	return pathutil.SanitizeFilename(name, pathutil.MaxFilenameBytes)
}

func validatePathComponent(id string) error {
	if id == "" || id == "." || id == ".." {
		return errors.New("empty or dot path component")
	}
	if len(id) > 128 {
		return errors.New("path component exceeds 128 bytes")
	}
	if strings.Trim(id, ". ") != id {
		return errors.New("leading or trailing dot/space not allowed")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c < 0x20 {
			return errors.New("control character in path component")
		}
		switch c {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return fmt.Errorf("illegal character %q in path component", c)
		}
	}
	return nil
}

func safeRelPath(rel string) (string, error) {
	if rel == "" {
		return "", errors.New("empty path")
	}
	slash := filepath.ToSlash(rel)
	if strings.HasPrefix(slash, "/") || (len(slash) >= 2 && slash[1] == ':') {
		return "", errors.New("absolute path not allowed")
	}
	cleaned := path.Clean(slash)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("path escapes root")
	}
	return cleaned, nil
}

func fileSHA256AndSizeInRoot(root *os.Root, rel string) (string, int64, error) {
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return hashReader(f)
}

func fileSHA256AndSize(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return hashReader(f)
}

func hashReader(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func checkExistingRegularFileInRoot(root *os.Root, rel, expectedSHA string, expectedSize int64) (string, int64, bool, error) {
	info, err := root.Lstat(filepath.FromSlash(rel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, false, nil
		}
		return "", 0, false, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, false, fmt.Errorf("destination %s exists and is not a regular file: %w", rel, ErrAttachmentConflict)
	}
	sha, size, err := fileSHA256AndSizeInRoot(root, rel)
	if err != nil {
		return "", 0, false, fmt.Errorf("verify existing destination %s: %w", rel, err)
	}
	if strings.EqualFold(sha, expectedSHA) && (expectedSize < 0 || size == expectedSize) {
		return sha, size, true, nil
	}
	return "", 0, false, fmt.Errorf(
		"destination %s already exists with different content (sha256=%s size=%d, want sha256=%s size=%d): %w",
		rel, sha, size, expectedSHA, expectedSize, ErrAttachmentConflict,
	)
}

type publishClaimFunc func(fileID *PublishFileIdentity) error

func copyBetweenRootsVerified(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel, expectedSHA string, expectedSize int64) (string, int64, error) {
	return copyBetweenRootsVerifiedWithClaim(srcRoot, srcRel, dstRoot, dstRel, expectedSHA, expectedSize, nil)
}

func copyBetweenRootsVerifiedWithClaim(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel, expectedSHA string, expectedSize int64, claimFn publishClaimFunc) (string, int64, error) {
	if sha, size, reused, err := checkExistingRegularFileInRoot(dstRoot, dstRel, expectedSHA, expectedSize); err != nil {
		return "", 0, err
	} else if reused {
		return sha, size, nil
	}

	info, err := srcRoot.Lstat(filepath.FromSlash(srcRel))
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("source %s is not a regular file", srcRel)
	}

	in, err := srcRoot.Open(filepath.FromSlash(srcRel))
	if err != nil {
		return "", 0, err
	}
	defer in.Close()

	return copyReaderToRootVerifiedWithClaim(in, dstRoot, dstRel, expectedSHA, expectedSize, claimFn)
}

func copyFileVerified(src, dst, expectedSHA string, expectedSize int64) (string, int64, error) {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	dstRoot, err := os.OpenRoot(dir)
	if err != nil {
		return "", 0, err
	}
	defer dstRoot.Close()

	if sha, size, reused, err := checkExistingRegularFileInRoot(dstRoot, base, expectedSHA, expectedSize); err != nil {
		return "", 0, err
	} else if reused {
		return sha, size, nil
	}

	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()

	return copyReaderToRootVerifiedWithClaim(in, dstRoot, base, expectedSHA, expectedSize, nil)
}

func copyReaderToRootVerifiedWithClaim(in io.Reader, dstRoot *os.Root, dstRel, expectedSHA string, expectedSize int64, claimFn publishClaimFunc) (string, int64, error) {
	if sha, size, reused, err := checkExistingRegularFileInRoot(dstRoot, dstRel, expectedSHA, expectedSize); err != nil {
		return "", 0, err
	} else if reused {
		return sha, size, nil
	}

	dstSlash := path.Clean(filepath.ToSlash(dstRel))
	dirRel := path.Dir(dstSlash)
	tmp, tmpRel, err := createTempInRoot(dstRoot, dirRel, ".armari-tmp-")
	if err != nil {
		return "", 0, err
	}
	tmpNative := filepath.FromSlash(tmpRel)
	dstNative := filepath.FromSlash(dstSlash)
	tmpClosed := false
	cleanup := true
	defer func() {
		if cleanup {
			if !tmpClosed {
				_ = tmp.Close()
			}
			_ = dstRoot.Remove(tmpNative)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err != nil {
		return "", 0, err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sha, expectedSHA) || (expectedSize >= 0 && n != expectedSize) {
		return "", 0, fmt.Errorf("checksum mismatch: got sha256=%s size=%d, want sha256=%s size=%d", sha, n, expectedSHA, expectedSize)
	}
	if err := tmp.Sync(); err != nil {
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return "", 0, err
	}
	tmpClosed = true

	// Publish without overwriting an existing destination file.
	linkFn := (*os.Root).Link
	if testBackupPublishLinkFn != nil {
		linkFn = testBackupPublishLinkFn
	}
	if err := linkFn(dstRoot, tmpNative, dstNative); err != nil {
		if errors.Is(err, os.ErrExist) {
			if existingSHA, existingSize, reused, checkErr := checkExistingRegularFileInRoot(dstRoot, dstRel, expectedSHA, expectedSize); checkErr == nil && reused {
				return existingSHA, existingSize, nil
			} else if checkErr != nil {
				return "", 0, checkErr
			}
			return "", 0, fmt.Errorf("destination %s already exists: %w", dstRel, ErrAttachmentConflict)
		}
		if !pathutil.IsHardlinkUnsupportedError(err) {
			return "", 0, fmt.Errorf("publish %s: %w", dstRel, err)
		}
		dstFile, openErr := dstRoot.OpenFile(dstNative, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if openErr != nil {
			if errors.Is(openErr, os.ErrExist) {
				if existingSHA, existingSize, reused, checkErr := checkExistingRegularFileInRoot(dstRoot, dstRel, expectedSHA, expectedSize); checkErr == nil && reused {
					return existingSHA, existingSize, nil
				} else if checkErr != nil {
					return "", 0, checkErr
				}
				return "", 0, fmt.Errorf("destination %s already exists: %w", dstRel, ErrAttachmentConflict)
			}
			return "", 0, fmt.Errorf("publish %s without overwrite: %w", dstRel, openErr)
		}
		// Record the created file's platform identity (Dev/Ino + creation mtime)
		// before copying bytes so resume can prove ownership before cleanup.
		claimID, idErr := CapturePublishFileIdentity(dstFile)
		if idErr != nil {
			_ = dstFile.Close()
			_ = dstRoot.Remove(dstNative)
			return "", 0, fmt.Errorf("capture publish file identity for %s: %w", dstRel, idErr)
		}
		if claimFn != nil {
			if cErr := claimFn(&claimID); cErr != nil {
				_ = dstFile.Close()
				_ = dstRoot.Remove(dstNative)
				return "", 0, fmt.Errorf("record publish claim for %s: %w", dstRel, cErr)
			}
		}
		if testBackupAfterPublishClaimFn != nil {
			if crashErr := testBackupAfterPublishClaimFn(dstRel); crashErr != nil {
				_ = dstFile.Close()
				return "", 0, crashErr
			}
		}
		cleanupClaimedFile := func() {
			rmErr := dstRoot.Remove(dstNative)
			if claimFn != nil && (rmErr == nil || errors.Is(rmErr, os.ErrNotExist)) {
				_ = claimFn(nil)
			}
		}
		srcTmp, srcErr := dstRoot.Open(tmpNative)
		if srcErr != nil {
			_ = dstFile.Close()
			cleanupClaimedFile()
			return "", 0, srcErr
		}
		_, copyErr := io.Copy(dstFile, srcTmp)
		_ = srcTmp.Close()
		if copyErr != nil {
			_ = dstFile.Close()
			cleanupClaimedFile()
			return "", 0, copyErr
		}
		if syncErr := dstFile.Sync(); syncErr != nil {
			_ = dstFile.Close()
			cleanupClaimedFile()
			return "", 0, syncErr
		}
		if closeErr := dstFile.Close(); closeErr != nil {
			cleanupClaimedFile()
			return "", 0, closeErr
		}
		if rmErr := dstRoot.Remove(tmpNative); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return "", 0, rmErr
		}
		cleanup = false
		return sha, n, nil
	}

	cleanup = false
	if err := dstRoot.Remove(tmpNative); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", 0, err
	}
	return sha, n, nil
}

func copyReaderToRootWithSHA256(in io.Reader, dstRoot *os.Root, dstRel string) (string, int64, error) {
	dstSlash := path.Clean(filepath.ToSlash(dstRel))
	dirRel := path.Dir(dstSlash)
	tmp, tmpRel, err := createTempInRoot(dstRoot, dirRel, ".armari-tmp-")
	if err != nil {
		return "", 0, err
	}
	tmpNative := filepath.FromSlash(tmpRel)
	dstNative := filepath.FromSlash(dstSlash)
	tmpClosed := false
	cleanup := true
	defer func() {
		if cleanup {
			if !tmpClosed {
				_ = tmp.Close()
			}
			_ = dstRoot.Remove(tmpNative)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err != nil {
		return "", 0, err
	}
	if err := tmp.Sync(); err != nil {
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return "", 0, err
	}
	tmpClosed = true

	if err := dstRoot.Rename(tmpNative, dstNative); err != nil {
		return "", 0, err
	}
	cleanup = false
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func writeFileAtomicallyInRoot(dstRoot *os.Root, dstRel string, data []byte, perm os.FileMode) error {
	dstSlash := path.Clean(filepath.ToSlash(dstRel))
	dirRel := path.Dir(dstSlash)
	tmp, tmpRel, err := createTempInRoot(dstRoot, dirRel, ".armari-tmp-")
	if err != nil {
		return err
	}
	tmpNative := filepath.FromSlash(tmpRel)
	dstNative := filepath.FromSlash(dstSlash)
	tmpClosed := false
	cleanup := true
	defer func() {
		if cleanup {
			if !tmpClosed {
				_ = tmp.Close()
			}
			_ = dstRoot.Remove(tmpNative)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return err
	}
	tmpClosed = true

	if err := dstRoot.Rename(tmpNative, dstNative); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func createTempInRoot(root *os.Root, dirRel, prefix string) (*os.File, string, error) {
	dirRel = path.Clean(filepath.ToSlash(dirRel))
	if dirRel != "." && dirRel != "" {
		if err := root.MkdirAll(filepath.FromSlash(dirRel), 0o755); err != nil {
			return nil, "", err
		}
	}
	var rnd [8]byte
	for i := 0; i < 64; i++ {
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, "", err
		}
		name := prefix + hex.EncodeToString(rnd[:])
		rel := name
		if dirRel != "." && dirRel != "" {
			rel = path.Join(dirRel, name)
		}
		f, err := root.OpenFile(filepath.FromSlash(rel), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, rel, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", errors.New("store: could not allocate temporary file in root")
}

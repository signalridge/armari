package modelstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func ensureRealDirChain(root, rel string) (string, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", formatVerificationErr("cache root is not a regular directory: %s", root)
	}
	cur := root
	if rel == "" || rel == "." {
		return cur, nil
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", formatVerificationErr("unsafe relative directory component %q", part)
		}
		next := filepath.Join(cur, part)
		info, err := os.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.Mkdir(next, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return "", mkErr
			}
			info, err = os.Lstat(next)
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", formatVerificationErr("non-directory or symlink in model path: %s", next)
		}
		cur = next
	}
	return cur, nil
}

func resolveCacheFilePath(cacheDir, rel string) (string, error) {
	if !IsSafeCacheRelativePath(rel) {
		return "", formatVerificationErr("invalid relative cache path %q", rel)
	}
	parts := strings.Split(rel, "/")
	cur := cacheDir
	for _, p := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, p)
	}
	return filepath.Join(cur, parts[len(parts)-1]), nil
}

// verifyPathNoSymlinks checks every component from root down to rel (which may not exist yet for its leaf).
func verifyPathNoSymlinks(root, rel string) error {
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return formatVerificationErr("root is not a regular directory: %s", root)
	}
	parts := strings.Split(rel, "/")
	cur := root
	for i, p := range parts {
		cur = filepath.Join(cur, p)
		info, lErr := os.Lstat(cur)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				return nil
			}
			return lErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return formatVerificationErr("symlink encountered in model path: %s", cur)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return formatVerificationErr("expected directory at %s", cur)
		}
	}
	return nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	f, info, err := openReadNoFollowNonblock(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxBytes {
		return nil, nil, formatVerificationErr("file %s exceeds max allowed size (%d > %d)", path, info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, formatVerificationErr("file %s exceeds max allowed size (%d)", path, maxBytes)
	}
	return data, info, nil
}

func writeAtomicRegularFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return formatVerificationErr("parent is not a regular directory: %s", dir)
	}
	if existing, err := os.Lstat(path); err == nil {
		if existing.Mode()&os.ModeSymlink != 0 || !existing.Mode().IsRegular() {
			return formatVerificationErr("existing target is not a regular file: %s", path)
		}
	}

	tmpPath := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	_ = os.Remove(tmpPath)
	f, err := openWriteCreateNewNoFollow(tmpPath, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	_ = syncDir(dir)
	return nil
}

func hashAndCopyFileNoFollow(srcPath, dstPath string, maxBytes int64) (int64, string, error) {
	src, info, err := openReadNoFollowNonblock(srcPath)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = src.Close() }()
	if info.Size() > maxBytes {
		return 0, "", formatVerificationErr("source file %s exceeds max size (%d > %d)", srcPath, info.Size(), maxBytes)
	}

	dstDir := filepath.Dir(dstPath)
	if _, err := ensureRealDirChain(filepath.Dir(dstDir), filepath.Base(dstDir)); err != nil {
		// Fall back to direct ensure if needed.
		if mkErr := os.MkdirAll(dstDir, 0o755); mkErr != nil {
			return 0, "", mkErr
		}
	}

	_ = os.Remove(dstPath)
	dst, err := openWriteCreateNewNoFollow(dstPath, 0o644)
	if err != nil {
		return 0, "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(dstPath)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, maxBytes+1))
	if err != nil {
		_ = dst.Close()
		return 0, "", err
	}
	if n > maxBytes {
		_ = dst.Close()
		return 0, "", formatVerificationErr("copied file exceeds max size (%d > %d)", n, maxBytes)
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return 0, "", err
	}
	if err := dst.Close(); err != nil {
		return 0, "", err
	}
	cleanup = false
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func hashRegularFileNoFollow(path string, maxBytes int64) (int64, string, os.FileInfo, error) {
	f, info, err := openReadNoFollowNonblock(path)
	if err != nil {
		return 0, "", nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxBytes {
		return 0, "", nil, formatVerificationErr("file %s exceeds max size (%d > %d)", path, info.Size(), maxBytes)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil {
		return 0, "", nil, err
	}
	if n > maxBytes {
		return 0, "", nil, formatVerificationErr("file %s exceeds max size (%d > %d)", path, n, maxBytes)
	}
	if n != info.Size() {
		return 0, "", nil, formatVerificationErr("file %s changed size while hashing (%d vs %d)", path, n, info.Size())
	}
	// Verify file identity did not swap while hashing.
	endInfo, err := f.Stat()
	if err != nil {
		return 0, "", nil, err
	}
	if !sameFileIdentity(info, endInfo) {
		return 0, "", nil, formatVerificationErr("file identity changed during verification: %s", path)
	}
	return n, hex.EncodeToString(h.Sum(nil)), endInfo, nil
}

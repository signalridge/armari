package sync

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

func syncDirInRoot(root *os.Root, dirSlash string) {
	native := "."
	if dirSlash != "" && dirSlash != "." {
		native = filepath.FromSlash(dirSlash)
	}
	d, err := root.Open(native)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func fileIsLFSPointerInRoot(root *os.Root, cleanRel string) (bool, error) {
	nativeRel := filepath.FromSlash(cleanRel)
	fi, err := root.Lstat(nativeRel)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("sync: %q is not a regular file", cleanRel)
	}
	f, err := root.Open(nativeRel)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if fi.Size() > 1024 {
		return false, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return false, err
	}
	return IsLFSPointer(data), nil
}

func fileSHA256AndSizeInRoot(root *os.Root, cleanRel string) (string, int64, error) {
	nativeRel := filepath.FromSlash(cleanRel)
	fi, err := root.Lstat(nativeRel)
	if err != nil {
		return "", 0, err
	}
	if !fi.Mode().IsRegular() {
		return "", 0, fmt.Errorf("sync: %q is not a regular file", cleanRel)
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

func createTempInRoot(root *os.Root, dirSlash, prefix string) (*os.File, string, error) {
	var rnd [8]byte
	for i := 0; i < 64; i++ {
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, "", err
		}
		name := prefix + hex.EncodeToString(rnd[:])
		rel := name
		if dirSlash != "" && dirSlash != "." {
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
	return nil, "", errors.New("sync: could not allocate temporary file in root")
}

func copyFileAtomicFsyncBetweenRoots(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel string) error {
	srcNative := filepath.FromSlash(srcRel)
	srcFi, err := srcRoot.Lstat(srcNative)
	if err != nil {
		return err
	}
	if !srcFi.Mode().IsRegular() {
		return fmt.Errorf("sync: source %q is not a regular file", srcRel)
	}
	in, err := srcRoot.Open(srcNative)
	if err != nil {
		return err
	}
	defer in.Close()

	parentDir := path.Dir(dstRel)
	if parentDir != "" && parentDir != "." {
		if err := dstRoot.MkdirAll(filepath.FromSlash(parentDir), 0o755); err != nil {
			return err
		}
	}

	tmp, tmpNative, err := createTempInRoot(dstRoot, parentDir, ".armari-mat-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = dstRoot.Remove(tmpNative)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	dstNative := filepath.FromSlash(dstRel)
	if err := dstRoot.Rename(tmpNative, dstNative); err != nil {
		return err
	}
	cleanup = false
	syncDirInRoot(dstRoot, parentDir)
	return nil
}

// copyFileExclusiveInRoot publishes a copy of srcRel to dstRel inside root
// without ever overwriting an existing destination file. It stages and fsyncs
// a temporary file first, then publishes via root.Link (atomic, fails with
// os.ErrExist when dstRel exists) or falls back to O_CREATE|O_EXCL when
// hardlinks are unsupported.
func copyFileExclusiveInRoot(root *os.Root, srcRel, dstRel string) error {
	srcNative := filepath.FromSlash(srcRel)
	srcFi, err := root.Lstat(srcNative)
	if err != nil {
		return err
	}
	if !srcFi.Mode().IsRegular() {
		return fmt.Errorf("sync: source %q is not a regular file", srcRel)
	}
	in, err := root.Open(srcNative)
	if err != nil {
		return err
	}
	defer in.Close()

	parentDir := path.Dir(dstRel)
	if parentDir != "" && parentDir != "." {
		if err := root.MkdirAll(filepath.FromSlash(parentDir), 0o755); err != nil {
			return err
		}
	}

	tmp, tmpNative, err := createTempInRoot(root, parentDir, ".armari-conflict-")
	if err != nil {
		return err
	}
	defer func() {
		_ = root.Remove(tmpNative)
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	dstNative := filepath.FromSlash(dstRel)
	if err := root.Link(tmpNative, dstNative); err == nil {
		syncDirInRoot(root, parentDir)
		return nil
	} else if errors.Is(err, os.ErrExist) || !pathutil.IsHardlinkUnsupportedError(err) {
		return err
	}

	// Hardlink unsupported fallback: publish directly with O_CREATE|O_EXCL.
	tmpRead, err := root.Open(tmpNative)
	if err != nil {
		return err
	}
	defer tmpRead.Close()

	out, err := root.OpenFile(dstNative, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	cleanupDst := true
	defer func() {
		if cleanupDst {
			_ = root.Remove(dstNative)
		}
	}()
	if _, err := io.Copy(out, tmpRead); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	cleanupDst = false
	syncDirInRoot(root, parentDir)
	return nil
}

func cleanupEmptyPaperDirInRoot(root *os.Root, relDir string) error {
	cur := filepath.ToSlash(strings.TrimSpace(relDir))
	cur = strings.TrimSuffix(cur, "/")
	for i := 0; i < 3; i++ {
		if cur == "" || cur == "." || cur == "papers" || !strings.HasPrefix(cur, "papers/") {
			return nil
		}
		nativeCur := filepath.FromSlash(cur)
		fi, err := root.Lstat(nativeCur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			if i == 0 {
				return err
			}
			return nil
		}
		if !fi.IsDir() {
			if i == 0 && fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("sync: paper directory %q is a symlink", cur)
			}
			return nil
		}
		d, err := root.Open(nativeCur)
		if err != nil {
			if i == 0 {
				return err
			}
			return nil
		}
		entries, rErr := d.ReadDir(1)
		_ = d.Close()
		if (rErr != nil && !errors.Is(rErr, io.EOF)) || len(entries) > 0 {
			return nil
		}
		if err := root.Remove(nativeCur); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil
		}
		cur = path.Dir(cur)
	}
	return nil
}

//go:build unix

package modelstore

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

const trustworthyFileIdentity = true

type stableFileMeta struct {
	Size        int64
	ModifiedNs  int64
	Device      uint64
	Inode       uint64
	ChangedSec  int64
	ChangedNsec int64
	Nlink       uint64
}

type dirIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func statStableMeta(info os.FileInfo) (stableFileMeta, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return stableFileMeta{}, false
	}
	ctSec, ctNsec := statCtime(st)
	return stableFileMeta{
		Size:        info.Size(),
		ModifiedNs:  info.ModTime().UTC().UnixNano(),
		Device:      uint64(st.Dev),
		Inode:       uint64(st.Ino),
		ChangedSec:  ctSec,
		ChangedNsec: ctNsec,
		Nlink:       uint64(st.Nlink),
	}, true
}

func isSingleLink(info os.FileInfo) bool {
	m, ok := statStableMeta(info)
	if !ok {
		return false
	}
	return m.Nlink == 1
}

func getDirIdentity(path string) (dirIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return dirIdentity{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return dirIdentity{}, formatVerificationErr("path is not a regular directory: %s", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return dirIdentity{}, formatVerificationErr("cannot prove directory identity for %s", path)
	}
	return dirIdentity{Device: uint64(st.Dev), Inode: uint64(st.Ino)}, nil
}

// openReadNoFollowNonblock opens a regular file without following symlinks and
// with O_NONBLOCK so FIFOs cannot block before the regular-file check.
func openReadNoFollowNonblock(path string) (*os.File, os.FileInfo, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
			return nil, nil, formatVerificationErr("symlink encountered at %s: %v", path, err)
		}
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, formatVerificationErr("not a regular file: %s", path)
	}
	if !isSingleLink(info) {
		_ = f.Close()
		return nil, nil, formatVerificationErr("file has multiple hard links: %s", path)
	}
	return f, info, nil
}

func openWriteAppendNoFollow(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
			return nil, formatVerificationErr("symlink encountered at %s: %v", path, err)
		}
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, formatVerificationErr("partial download is not a regular file: %s", path)
	}
	if !isSingleLink(info) {
		_ = f.Close()
		return nil, formatVerificationErr("partial download has multiple hard links: %s", path)
	}
	return f, nil
}

func openWriteCreateNewNoFollow(path string, perm os.FileMode) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, uint32(perm))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	_ = d.Sync()
	return nil
}

func sameFileIdentity(a, b os.FileInfo) bool {
	ma, okA := statStableMeta(a)
	mb, okB := statStableMeta(b)
	if !okA || !okB {
		return false
	}
	return ma.Device == mb.Device &&
		ma.Inode == mb.Inode &&
		ma.Size == mb.Size &&
		ma.ModifiedNs == mb.ModifiedNs &&
		ma.ChangedSec == mb.ChangedSec &&
		ma.ChangedNsec == mb.ChangedNsec &&
		ma.Nlink == mb.Nlink
}

func formatModifiedNs(t time.Time) string {
	return fmt.Sprintf("%d", t.UTC().UnixNano())
}

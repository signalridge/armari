//go:build !unix

package modelstore

import (
	"fmt"
	"os"
	"time"
)

const trustworthyFileIdentity = false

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
	return stableFileMeta{
		Size:       info.Size(),
		ModifiedNs: info.ModTime().UTC().UnixNano(),
		Nlink:      1,
	}, true
}

func isSingleLink(_ os.FileInfo) bool {
	return true
}

func getDirIdentity(path string) (dirIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return dirIdentity{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return dirIdentity{}, formatVerificationErr("path is not a regular directory: %s", path)
	}
	return dirIdentity{Device: 1, Inode: 1}, nil
}

func openReadNoFollowNonblock(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, formatVerificationErr("not a regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fInfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, formatVerificationErr("not a regular file: %s", path)
	}
	return f, fInfo, nil
}

func openWriteCreateNewNoFollow(path string, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
}

func openWriteAppendNoFollow(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, formatVerificationErr("partial download is not a regular file: %s", path)
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
}

func syncDir(_ string) error {
	return nil
}

func sameFileIdentity(a, b os.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func formatModifiedNs(t time.Time) string {
	return fmt.Sprintf("%d", t.UTC().UnixNano())
}

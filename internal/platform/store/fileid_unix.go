//go:build unix

package store

import (
	"errors"
	"os"
	"syscall"
)

// CapturePublishFileIdentity captures the platform file identity and
// modification timestamp of an open regular file handle.
func CapturePublishFileIdentity(f *os.File) (PublishFileIdentity, error) {
	if f == nil {
		return PublishFileIdentity{}, errors.New("store: nil file for publish identity")
	}
	fi, err := f.Stat()
	if err != nil {
		return PublishFileIdentity{}, err
	}
	if !fi.Mode().IsRegular() {
		return PublishFileIdentity{}, errors.New("store: non-regular file for publish identity")
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return PublishFileIdentity{}, errors.New("store: unavailable unix file identity")
	}
	return PublishFileIdentity{
		VolumeID:  uint64(st.Dev),
		FileID:    uint64(st.Ino),
		MtimeUnix: fi.ModTime().UnixNano(),
	}, nil
}

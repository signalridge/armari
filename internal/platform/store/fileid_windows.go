//go:build windows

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
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &info); err != nil {
		return PublishFileIdentity{}, err
	}
	return PublishFileIdentity{
		VolumeID:  uint64(info.VolumeSerialNumber),
		FileID:    (uint64(info.FileIndexHigh) << 32) | uint64(info.FileIndexLow),
		MtimeUnix: fi.ModTime().UnixNano(),
	}, nil
}

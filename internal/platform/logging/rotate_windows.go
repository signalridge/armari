//go:build windows

package logging

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func openShareDeleteAppend(path string, _ os.FileMode) (*os.File, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// FILE_APPEND_DATA | SYNCHRONIZE opens for atomic append while FILE_SHARE_DELETE
	// allows cooperating writers/rotators to rename or prune the log file on Windows.
	h, err := windows.CreateFile(
		ptr,
		windows.FILE_APPEND_DATA|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

func isSharingViolation(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

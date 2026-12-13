//go:build !windows

package logging

import "os"

func openShareDeleteAppend(path string, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
}

func isSharingViolation(error) bool {
	return false
}

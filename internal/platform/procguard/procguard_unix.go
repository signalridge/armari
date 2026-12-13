//go:build !windows

package procguard

import (
	"errors"
	"syscall"
)

func processGone(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err != nil && !errors.Is(err, syscall.EPERM)
}

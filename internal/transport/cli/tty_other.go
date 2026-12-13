//go:build !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !linux && !windows

package cli

import "os"

func isTerminalFile(_ *os.File) bool {
	return false
}

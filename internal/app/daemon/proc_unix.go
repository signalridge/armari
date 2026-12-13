//go:build !windows

package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const maxUnixSocketPathLen = 96

func defaultSocketPath(runtimeDir string) string {
	candidate := filepath.Join(runtimeDir, SocketFileName)
	if len(candidate) <= maxUnixSocketPathLen {
		return candidate
	}
	return filepath.Join(os.TempDir(), "armari-"+shortDirHash(runtimeDir)+".sock")
}

func detachCmd(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

func reexecBinary(exe string, args, env []string) error {
	return syscall.Exec(exe, append([]string{exe}, args...), env)
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func isAddrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}

func isPlatformDialGone(error) bool {
	return false
}

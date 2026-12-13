//go:build unix

package main

import (
	"errors"
	"os/exec"
	"syscall"
)

// configureGroup starts cmd in its own process group and makes cancellation
// terminate the whole group (SIGTERM first; killGroup follows with SIGKILL).
func configureGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
}

// killGroup SIGKILLs the whole process group led by cmd, ignoring "already gone".
func killGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

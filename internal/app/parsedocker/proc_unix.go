//go:build unix

package parsedocker

import (
	"errors"
	"os/exec"
	"syscall"
)

// configureGroup starts cmd in its own process group and makes cancellation kill the whole
// group, so a `docker compose` plugin spawned by the docker CLI stops with it.
func configureGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
}

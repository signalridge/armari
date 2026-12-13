// Package procguard is a test-only safety net: a process started by a test
// binary exits when that test binary is gone, so a killed or timed-out
// `go test` cannot leave orphaned daemons behind (PPID 1).
package procguard

import (
	"os"
	"strconv"
	"syscall"
	"time"
)

// EnvParentPID names the environment variable holding the PID of the test
// process the current process must not outlive. It is set only by test
// binaries (see ExportParent) and is ignored in production.
const EnvParentPID = "ARMARI_TEST_PARENT_PID"

const (
	pollInterval = 500 * time.Millisecond
	hardExitWait = 15 * time.Second
)

// ExportParent makes every process the calling test binary spawns with an
// inherited environment exit once the caller is gone. Call it from TestMain.
func ExportParent() {
	_ = os.Setenv(EnvParentPID, strconv.Itoa(os.Getpid()))
}

// ExitWithParent starts a watcher when EnvParentPID is set: once that process
// is gone it sends SIGTERM to the current process (graceful drain) and, if
// that does not end the process within hardExitWait, exits hard. It returns
// immediately and is a no-op when the variable is unset or names this process.
func ExitWithParent() {
	pid, err := strconv.Atoi(os.Getenv(EnvParentPID))
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return
	}
	go func() {
		t := time.NewTicker(pollInterval)
		defer t.Stop()
		for range t.C {
			if processGone(pid) {
				terminateSelf()
				time.Sleep(hardExitWait)
				os.Exit(1)
			}
		}
	}()
}

func terminateSelf() {
	if p, err := os.FindProcess(os.Getpid()); err == nil {
		_ = p.Signal(syscall.SIGTERM)
	}
}

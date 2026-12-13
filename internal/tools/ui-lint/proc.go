package main

import (
	"context"
	"os/exec"
	"time"
)

// childWaitDelay bounds how long Wait lingers on a cancelled child's I/O after
// the process group has been signalled.
const childWaitDelay = 5 * time.Second

// parentPollInterval is how often watchParent compares the parent PID.
const parentPollInterval = 500 * time.Millisecond

// startableCommand builds an exec.Cmd for a long-lived child that is placed in
// its own process group. Cancelling ctx signals the whole group, so anything
// the child spawned dies with it; Wait is bounded by childWaitDelay.
func startableCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	configureGroup(cmd)
	cmd.WaitDelay = childWaitDelay
	return cmd
}

// watchParent cancels as soon as the parent process changes (it exited or was
// killed, for example `go run` receiving SIGTERM), so ui-lint never outlives
// the process that launched it and holds children alive. getppid is injected
// for tests.
func watchParent(ctx context.Context, cancel context.CancelFunc, getppid func() int, every time.Duration) {
	orig := getppid()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if getppid() != orig {
				cancel()
				return
			}
		}
	}
}

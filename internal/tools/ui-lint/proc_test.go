//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestFakeChild is not a test: it is the re-exec entry point for the fake
// child used by TestStartableCommand_CancelKillsWholeGroup. It spawns a
// grandchild, reports both PIDs, then sleeps.
func TestFakeChild(t *testing.T) {
	out := os.Getenv("UILINT_FAKE_CHILD_OUT")
	if out == "" {
		t.Skip("helper process only")
	}
	gc := exec.Command("sleep", "300")
	if err := gc.Start(); err != nil {
		os.Exit(2)
	}
	_ = os.WriteFile(out, []byte(fmt.Sprintf("%d %d", os.Getpid(), gc.Process.Pid)), 0o600)
	time.Sleep(5 * time.Minute)
}

func pidGone(pid int) bool {
	for i := 0; i < 100; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func TestStartableCommand_CancelKillsWholeGroup(t *testing.T) {
	out := filepath.Join(t.TempDir(), "pids")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := startableCommand(ctx, os.Args[0], "-test.run=^TestFakeChild$")
	cmd.Env = append(os.Environ(), "UILINT_FAKE_CHILD_OUT="+out)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var child, grand int
	for i := 0; i < 200; i++ {
		if b, err := os.ReadFile(out); err == nil {
			if f := strings.Fields(string(b)); len(f) == 2 {
				child, _ = strconv.Atoi(f[0])
				grand, _ = strconv.Atoi(f[1])
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if child == 0 || grand == 0 {
		t.Fatal("fake child never reported its pids")
	}
	t.Cleanup(func() { _ = syscall.Kill(grand, syscall.SIGKILL) })

	cancel() // what a SIGTERM to ui-lint does via signal.NotifyContext
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("child did not exit after cancel")
	}
	killGroup(cmd)
	if !pidGone(child) {
		t.Errorf("child %d still alive", child)
	}
	if !pidGone(grand) {
		t.Errorf("grandchild %d orphaned and still alive", grand)
	}
}

func TestWatchParent_CancelsWhenParentChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ppid := make(chan int, 1)
	cur := 100
	getppid := func() int {
		select {
		case v := <-ppid:
			cur = v
		default:
		}
		return cur
	}
	fired := make(chan struct{})
	wctx, wcancel := context.WithCancel(ctx)
	go func() { <-wctx.Done(); close(fired) }()
	go watchParent(ctx, wcancel, getppid, 5*time.Millisecond)

	select {
	case <-fired:
		t.Fatal("cancelled while parent unchanged")
	case <-time.After(50 * time.Millisecond):
	}
	ppid <- 1
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("not cancelled after parent changed")
	}
}

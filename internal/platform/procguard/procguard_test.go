package procguard

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

const envHelper = "PROCGUARD_TEST_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(envHelper) != "" {
		ExitWithParent()
		time.Sleep(time.Minute) // the guard must end this long before
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestChildExitsWhenWatchedProcessIsGone starts a short-lived "parent", then a
// guarded child watching it, and requires the child to be terminated shortly
// after the parent is gone rather than sleeping out its minute.
func TestChildExitsWhenWatchedProcessIsGone(t *testing.T) {
	parent := exec.Command("sleep", "30")
	if err := parent.Start(); err != nil {
		t.Skipf("no sleep binary: %v", err)
	}
	parentDone := make(chan struct{})
	go func() { _ = parent.Wait(); close(parentDone) }()
	t.Cleanup(func() { _ = parent.Process.Kill(); <-parentDone })

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe)
	child.Env = append(os.Environ(), envHelper+"=1", EnvParentPID+"="+strconv.Itoa(parent.Process.Pid))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	childDone := make(chan error, 1)
	go func() { childDone <- child.Wait() }()
	t.Cleanup(func() { _ = child.Process.Kill() })

	select {
	case <-childDone:
		t.Fatal("guarded child exited while its watched process was still alive")
	case <-time.After(1500 * time.Millisecond):
	}
	_ = parent.Process.Kill()
	<-parentDone
	select {
	case err := <-childDone:
		if err == nil {
			t.Fatal("child exited cleanly; expected termination by the guard")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("guarded child outlived its watched process")
	}
}

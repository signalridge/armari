//go:build darwin

package wire_test

import (
	"os"
	"syscall"
	"testing"

	"github.com/ebitengine/purego"
)

func readProcessRSS(tb testing.TB) (currentBytes, peakBytes uint64) {
	tb.Helper()
	type usageV0 struct {
		UUID                                [16]byte
		User, System                        uint64
		IdleWakeups, InterruptWakeups       uint64
		Pageins, Wired, Resident, Footprint uint64
		Start, Exit                         uint64
	}
	var usage usageV0
	var query func(int32, int32, *usageV0) int32
	purego.RegisterLibFunc(&query, purego.RTLD_DEFAULT, "proc_pid_rusage")
	if query(int32(os.Getpid()), 0, &usage) != 0 {
		tb.Fatalf("proc_pid_rusage failed")
	}
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		tb.Fatalf("Getrusage: %v", err)
	}
	return usage.Resident, uint64(ru.Maxrss)
}

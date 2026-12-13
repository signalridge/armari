package main

import (
	"os"
	"syscall"
	"testing"

	"github.com/ebitengine/purego"
)

func init() {
	// libproc's RUSAGE_INFO_V0 layout from <sys/resource.h>.
	readResident = func(tb testing.TB) (uint64, uint64) {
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
			tb.Fatal("proc_pid_rusage failed")
		}
		var peak syscall.Rusage
		check(tb, syscall.Getrusage(syscall.RUSAGE_SELF, &peak))
		return usage.Resident, uint64(peak.Maxrss)
	}
}

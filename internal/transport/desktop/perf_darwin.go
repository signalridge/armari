//go:build darwin

package desktop

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// osProcessStart returns the kernel's start time for this process (microsecond
// resolution), or the zero time when it cannot be read.
func osProcessStart() time.Time {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid())
	if err != nil {
		return time.Time{}
	}
	tv := kp.Proc.P_starttime
	return time.Unix(int64(tv.Sec), int64(tv.Usec)*1000)
}

//go:build unix && !darwin && !linux

package modelstore

import "syscall"

func statCtime(st *syscall.Stat_t) (int64, int64) {
	return int64(st.Mtim.Sec), int64(st.Mtim.Nsec)
}

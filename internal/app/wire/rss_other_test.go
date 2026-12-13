//go:build !darwin

package wire_test

import (
	"runtime"
	"testing"
)

func readProcessRSS(_ testing.TB) (currentBytes, peakBytes uint64) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapInuse, m.Sys
}

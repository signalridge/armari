package sched

import (
	"errors"
	"testing"
	"time"
)

// Whatever feeds a provider pause or a job deferral, a remote-controlled
// Retry-After cannot stretch it past an hour.
func TestPauseAndDeferAreBoundedByRetryAfterCeiling(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	pool := NewProviderPool(1, time.Second)
	pool.now = func() time.Time { return now }
	if until := pool.Pause("p", 366*24*time.Hour); until.Sub(now) != time.Hour {
		t.Fatalf("pool paused for %v, want 1h", until.Sub(now))
	}
	var se *StageError
	if err := DeferError(48*time.Hour, errors.New("x")); !errors.As(err, &se) || se.Delay != time.Hour {
		t.Fatalf("DeferError delay = %v, want 1h", se)
	}
	if err := DeferError(-time.Second, errors.New("x")); !errors.As(err, &se) || se.Delay != 0 {
		t.Fatalf("negative DeferError delay = %v, want 0", se.Delay)
	}
}

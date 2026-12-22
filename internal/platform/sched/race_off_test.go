//go:build !race

package sched

import "time"

// wakeBound is how long a test waits for an event-driven wakeup. See
// race_on_test.go for why the race build stretches it.
func wakeBound(d time.Duration) time.Duration { return d }

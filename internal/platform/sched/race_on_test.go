//go:build race

package sched

import "time"

// wakeBound is how long a test waits for an event-driven wakeup. The race
// detector on a shared CI runner needs more room; every bound still stays below
// the 30s DefaultFetchPollInterval that a missed wakeup would fall back to.
func wakeBound(d time.Duration) time.Duration { return 3 * d }

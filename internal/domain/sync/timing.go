package sync

import "time"

// Timing defaults shared by the engine options and the WebDAV transport.
const (
	// WebDAVLockRefreshInterval is how often an active WebDAV lock updates refreshedAt (G1/H2).
	WebDAVLockRefreshInterval = 5 * time.Minute

	// WebDAVLockStaleTimeout is the age after which an unrefreshed WebDAV lock is considered stale (G1/H2).
	WebDAVLockStaleTimeout = 30 * time.Minute

	// WebDAVLockSafetyMargin is the minimum safety margin separating writer lease
	// stop (staleTimeout - margin) from GC staleness (staleTimeout + margin) (J4).
	WebDAVLockSafetyMargin = 5 * time.Minute

	// WebDAVGCMinInterval is the minimum interval between WebDAV GC prune runs (at most daily, G1).
	WebDAVGCMinInterval = 24 * time.Hour
	// WebDAVGCGracePeriod is the default minimum age an unreferenced object SHA
	// must spend in manifest gc_candidates before sweep may delete it (R3).
	WebDAVGCGracePeriod = 7 * 24 * time.Hour
)

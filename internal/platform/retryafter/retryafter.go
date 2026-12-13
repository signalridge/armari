// Package retryafter parses HTTP Retry-After header values and bounds the
// pauses they cause. A remote server (or whoever sits in front of it) controls
// the header, so every pause, cooldown or deferral derived from it goes
// through Clamp: one bad value must not park a provider for days.
package retryafter

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Max is the longest pause a Retry-After value may cause. Providers that need
// a longer, intentional wait (a documented daily-budget reset) compute it
// themselves from ParseUnclamped and decide what to do with it.
const Max = time.Hour

// maxUnclamped keeps a garbage seconds value from overflowing time.Duration.
const maxUnclamped = 366 * 24 * time.Hour

// Clamp bounds d to [0, Max].
func Clamp(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return min(d, Max)
}

// Parse reads a Retry-After value (delta-seconds or HTTP-date) relative to now
// and returns the wait clamped to Max. Empty, invalid or past values give 0.
func Parse(raw string, now time.Time) time.Duration {
	return Clamp(ParseUnclamped(raw, now))
}

// ParseUnclamped is Parse without the Max bound (it is still capped at 366 days
// so the arithmetic cannot overflow). Use it only where the caller classifies
// the value, for example to detect a daily budget reset, and clamps before it
// pauses anything.
func ParseUnclamped(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > int64(maxUnclamped/time.Second) {
			return maxUnclamped
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		return min(d, maxUnclamped)
	}
	return 0
}

//go:build !darwin

package desktop

import "time"

// osProcessStart is only available on macOS; elsewhere the probe measures from Go init.
func osProcessStart() time.Time { return time.Time{} }

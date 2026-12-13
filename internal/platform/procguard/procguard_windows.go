//go:build windows

package procguard

// processGone is never true on Windows: the guard is a Unix-only test aid.
func processGone(int) bool { return false }

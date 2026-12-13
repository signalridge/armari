package desktop

import "runtime"

// AppInfo tells the page about the process it runs in.
type AppInfo struct{}

// Platform is what the page needs to adapt to the OS (spec.md §12.4).
type Platform struct {
	OS   string `json:"os"` // darwin, windows, linux
	Arch string `json:"arch"`
}

// Platform returns the OS and architecture. The page sets
// data-platform on <html> from it instead of sniffing the user agent.
func (AppInfo) Platform() Platform {
	return Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}
}

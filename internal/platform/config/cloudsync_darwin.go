//go:build darwin

package config

import "golang.org/x/sys/unix"

// fileProviderDomainID reports whether p carries the
// com.apple.file-provider-domain-id extended attribute that macOS sets on
// folders managed by iCloud Drive and other File Provider domains.
func fileProviderDomainID(p string) bool {
	n, err := unix.Getxattr(p, "com.apple.file-provider-domain-id", nil)
	return err == nil && n > 0
}

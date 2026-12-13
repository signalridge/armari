//go:build darwin

package config

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestFileProviderDomainIDDetectsXattr(t *testing.T) {
	dir := t.TempDir()
	if fileProviderDomainID(dir) {
		t.Fatal("plain directory must not be reported as cloud-synced")
	}
	if err := unix.Setxattr(dir, "com.apple.file-provider-domain-id", []byte("com.apple.CloudDocs"), 0); err != nil {
		t.Skipf("cannot set xattr: %v", err)
	}
	if !fileProviderDomainID(dir) {
		t.Fatal("directory with the file-provider xattr must be detected")
	}
}

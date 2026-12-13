//go:build !windows

package secret

import (
	"fmt"
	"os"
	"syscall"
)

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("secret: create private dir %q: %w", dir, err)
	}
	return verifyPrivateDir(dir)
}

func ensurePrivateFileSecurity(string) error {
	return nil
}

func verifyPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("secret: stat private dir %q: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %q is not a private directory", ErrInsecurePermissions, dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: directory %q mode %04o must not grant group/other access (want 0700)", ErrInsecurePermissions, dir, info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%w: directory %q is not owned by current user", ErrInsecurePermissions, dir)
		}
	}
	return nil
}

func verifyPrivateFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrInsecurePermissions, path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: file %q mode %04o must not grant group/other access (want 0600)", ErrInsecurePermissions, path, info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%w: file %q is not owned by current user", ErrInsecurePermissions, path)
		}
	}
	return nil
}

package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const defaultContainerSecretsDir = "/run/secrets"

// FileBackend is a read-only secret backend that reads credential files from
// systemd $CREDENTIALS_DIRECTORY and/or container secret mounts (M-C-21).
type FileBackend struct {
	dirs []string
}

// NewFileBackend constructs a read-only FileBackend searching dirs in order.
func NewFileBackend(dirs ...string) *FileBackend {
	cleaned := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		cleaned = append(cleaned, filepath.Clean(d))
	}
	return &FileBackend{dirs: cleaned}
}

// NewDefaultFileBackend constructs a FileBackend using $CREDENTIALS_DIRECTORY
// (if set) followed by /run/secrets (when it exists).
func NewDefaultFileBackend(getenv func(string) string) *FileBackend {
	if getenv == nil {
		getenv = os.Getenv
	}
	var dirs []string
	if credDir := strings.TrimSpace(getenv(EnvCredentialsDirectory)); credDir != "" {
		dirs = append(dirs, credDir)
	}
	if info, err := os.Stat(defaultContainerSecretsDir); err == nil && info.IsDir() {
		dirs = append(dirs, defaultContainerSecretsDir)
	}
	return NewFileBackend(dirs...)
}

// Name returns "file".
func (b *FileBackend) Name() string {
	return "file"
}

// Get reads the secret for slot from the configured read-only credential
// directories using the exact normalized slot name (no lossy filename fallback).
func (b *FileBackend) Get(ctx context.Context, slot string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if b == nil || len(b.dirs) == 0 {
		return "", ErrUnavailable
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "", err
	}

	for _, dir := range b.dirs {
		root, err := os.OpenRoot(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", fmt.Errorf("secret: open credential dir %q: %w", dir, err)
		}
		val, found, readErr := readExactFromRoot(root, norm)
		_ = root.Close()
		if readErr != nil {
			return "", readErr
		}
		if found {
			return val, nil
		}
	}
	return "", ErrNotFound
}

// Set always returns ErrReadOnly for FileBackend.
func (b *FileBackend) Set(context.Context, string, string) error {
	return ErrReadOnly
}

// Delete always returns ErrReadOnly for FileBackend.
func (b *FileBackend) Delete(context.Context, string) error {
	return ErrReadOnly
}

// Status probes whether slot is available in the configured credential directories.
func (b *FileBackend) Status(ctx context.Context, slot string) (SlotStatus, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return SlotStatus{}, err
	}
	_, err = b.Get(ctx, norm)
	return statusFromErr(norm, b.Name(), err)
}

func readExactFromRoot(root *os.Root, name string) (string, bool, error) {
	if !filepath.IsLocal(name) {
		return "", false, nil
	}
	f, err := root.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("secret: open credential file %q: %w", name, err)
	}
	val, readErr := readBoundedSecretFile(f, name)
	_ = f.Close()
	if readErr != nil {
		if errors.Is(readErr, ErrNotFound) {
			return "", false, nil
		}
		return "", false, readErr
	}
	return val, true, nil
}

func readBoundedSecretFile(f *os.File, name string) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("secret: stat %q: %w", name, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %q is not a regular file", ErrInvalidRef, name)
	}
	return readBoundedSecret(f, name, true)
}

package secret

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
)

const (
	defaultPlaintextFileName = "secrets.json"
	plaintextLockFileName    = "secrets.lock"
)

// PlaintextFileOptions configures NewPlaintextFileBackend (M-C-22).
type PlaintextFileOptions struct {
	// Dir is the private directory (0700) holding the secrets file (0600).
	Dir string
	// OptIn must be true to explicitly enable the plaintext file backend.
	OptIn bool
	// FileName overrides the secrets JSON file name inside Dir (default "secrets.json").
	FileName string
}

// PlaintextFileBackend stores secrets in a 0600 file inside a 0700 directory.
// It is never selected automatically and requires explicit operator opt-in (M-C-22).
type PlaintextFileBackend struct {
	dir      string
	filePath string
	lockPath string
}

// NewPlaintextFileBackend creates an explicit opt-in plaintext file backend.
func NewPlaintextFileBackend(opts PlaintextFileOptions) (*PlaintextFileBackend, error) {
	if !opts.OptIn {
		return nil, fmt.Errorf("%w: plaintext file backend requires explicit opt-in", ErrUnavailable)
	}
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return nil, fmt.Errorf("%w: plaintext file backend requires a directory", ErrUnavailable)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("secret: resolve plaintext dir: %w", err)
	}
	fileName := strings.TrimSpace(opts.FileName)
	if fileName == "" {
		fileName = defaultPlaintextFileName
	}
	if fileName == "." || fileName == ".." || strings.ContainsAny(fileName, `/\`) || filepath.Base(fileName) != fileName {
		return nil, fmt.Errorf("secret: invalid plaintext filename %q", fileName)
	}
	if err := ensurePrivateDir(absDir); err != nil {
		return nil, err
	}
	filePath := filepath.Join(absDir, fileName)
	if _, err := os.Lstat(filePath); err == nil {
		if err := verifyPrivateFile(filePath); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("secret: stat plaintext file: %w", err)
	}

	return &PlaintextFileBackend{
		dir:      absDir,
		filePath: filePath,
		lockPath: filepath.Join(absDir, plaintextLockFileName),
	}, nil
}

// Name returns "plaintext_file".
func (b *PlaintextFileBackend) Name() string {
	return "plaintext_file"
}

// Get retrieves the secret stored at slot from the private plaintext file.
func (b *PlaintextFileBackend) Get(ctx context.Context, slot string) (string, error) {
	if b == nil {
		return "", ErrUnavailable
	}
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "", err
	}

	var val string
	err = b.withLock(true, func() error {
		items, err := b.readAllLocked()
		if err != nil {
			return err
		}
		v, ok := items[norm]
		if !ok || strings.TrimSpace(v) == "" {
			return ErrNotFound
		}
		val = v
		return nil
	})
	if err != nil {
		return "", err
	}
	return val, nil
}

// Set stores or replaces value at slot in the 0600 plaintext file.
func (b *PlaintextFileBackend) Set(ctx context.Context, slot, value string) error {
	if b == nil {
		return ErrUnavailable
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return err
	}
	if err := validateSecretValue(value); err != nil {
		return err
	}

	return b.withLock(false, func() error {
		items, err := b.readAllLocked()
		if err != nil {
			return err
		}
		items[norm] = value
		return b.writeAllLocked(items)
	})
}

// Delete removes slot from the plaintext file (no-op if absent).
func (b *PlaintextFileBackend) Delete(ctx context.Context, slot string) error {
	if b == nil {
		return ErrUnavailable
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return err
	}

	return b.withLock(false, func() error {
		items, err := b.readAllLocked()
		if err != nil {
			return err
		}
		if _, ok := items[norm]; !ok {
			return nil
		}
		delete(items, norm)
		return b.writeAllLocked(items)
	})
}

// Status probes whether slot is present in the plaintext file.
func (b *PlaintextFileBackend) Status(ctx context.Context, slot string) (SlotStatus, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return SlotStatus{}, err
	}
	_, err = b.Get(ctx, norm)
	return statusFromErr(norm, b.Name(), err)
}

func (b *PlaintextFileBackend) withLock(shared bool, fn func() error) error {
	if err := verifyPrivateDir(b.dir); err != nil {
		return err
	}
	fl := flock.New(b.lockPath)
	if shared {
		if err := fl.RLock(); err != nil {
			return fmt.Errorf("secret: rlock %q: %w", b.lockPath, err)
		}
	} else {
		if err := fl.Lock(); err != nil {
			return fmt.Errorf("secret: lock %q: %w", b.lockPath, err)
		}
	}
	defer func() {
		_ = fl.Unlock()
	}()
	return fn()
}

func (b *PlaintextFileBackend) readAllLocked() (map[string]string, error) {
	if _, err := os.Lstat(b.filePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]string), nil
		}
		return nil, fmt.Errorf("secret: stat %q: %w", b.filePath, err)
	}
	if err := verifyPrivateFile(b.filePath); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(b.filePath)
	if err != nil {
		return nil, fmt.Errorf("secret: read %q: %w", b.filePath, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return make(map[string]string), nil
	}
	var items map[string]string
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("secret: decode %q: %w", b.filePath, err)
	}
	if items == nil {
		items = make(map[string]string)
	}
	return items, nil
}

func (b *PlaintextFileBackend) writeAllLocked(items map[string]string) error {
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return fmt.Errorf("secret: encode plaintext store: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(b.dir, ".secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("secret: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secret: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secret: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secret: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("secret: close temp file: %w", err)
	}
	if err := ensurePrivateFileSecurity(tmpName); err != nil {
		return err
	}
	if err := os.Rename(tmpName, b.filePath); err != nil {
		return fmt.Errorf("secret: publish plaintext store: %w", err)
	}
	cleanup = false
	return nil
}

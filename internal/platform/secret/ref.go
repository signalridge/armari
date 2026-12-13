package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RefKind identifies the source of a configuration secret reference (M-C-23).
type RefKind string

const (
	// RefKindEnv resolves from an environment variable ({env="NAME"}).
	RefKindEnv RefKind = "env"
	// RefKindFile resolves from a secret file ({file="/path/to/secret"}).
	RefKindFile RefKind = "file"
	// RefKindStore resolves from the configured secret store ({store="slot"}).
	RefKindStore RefKind = "store"
	// RefKindCommand is reserved for future {command=[...]} support; rejected in v1.
	RefKindCommand RefKind = "command"
)

// Ref represents a typed configuration secret reference decoded from config
// ({env=}, {file=}, {store=}). Exactly one field may be present; Command is
// rejected even if empty.
type Ref struct {
	Env     string   `json:"env,omitempty" toml:"env,omitempty"`
	File    string   `json:"file,omitempty" toml:"file,omitempty"`
	Store   string   `json:"store,omitempty" toml:"store,omitempty"`
	Command []string `json:"command,omitempty" toml:"command,omitempty"`
}

// Kind returns the RefKind and validates that exactly one source field is set.
func (r Ref) Kind() (RefKind, error) {
	setCount := 0
	var kind RefKind
	if r.Env != "" {
		setCount++
		kind = RefKindEnv
	}
	if r.File != "" {
		setCount++
		kind = RefKindFile
	}
	if r.Store != "" {
		setCount++
		kind = RefKindStore
	}
	if r.Command != nil {
		setCount++
		kind = RefKindCommand
	}
	if setCount == 0 {
		return "", fmt.Errorf("%w: empty reference (expected env, file, or store)", ErrInvalidRef)
	}
	if setCount > 1 {
		return "", fmt.Errorf("%w: reference must specify exactly one of env, file, or store", ErrInvalidRef)
	}
	return kind, nil
}

// Validate checks that r is a well-formed, supported v1 secret reference.
func (r Ref) Validate() error {
	kind, err := r.Kind()
	if err != nil {
		return err
	}
	switch kind {
	case RefKindCommand:
		return ErrCommandRefUnsupported
	case RefKindEnv:
		return validateEnvRefName(r.Env)
	case RefKindFile:
		p := strings.TrimSpace(r.File)
		if p == "" || !filepath.IsAbs(p) {
			return fmt.Errorf("%w: file reference %q must be an absolute path", ErrInvalidRef, r.File)
		}
		return nil
	case RefKindStore:
		if _, err := NormalizeSlot(r.Store); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRef, err)
		}
		return nil
	default:
		return ErrInvalidRef
	}
}

// ResolveRef resolves a typed Ref into its secret value for internal backend callers.
func (s *Store) ResolveRef(ctx context.Context, r Ref) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err := r.Validate(); err != nil {
		return "", err
	}
	kind, err := r.Kind()
	if err != nil {
		return "", err
	}
	switch kind {
	case RefKindEnv:
		getenv := os.Getenv
		if s != nil && s.getenv != nil {
			getenv = s.getenv
		}
		val := stripSingleTrailingLineEnding(getenv(strings.TrimSpace(r.Env)))
		if strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("%w: env var %q is not set", ErrNotFound, r.Env)
		}
		if len(val) > MaxSecretSize {
			return "", fmt.Errorf("%w: env var %q exceeds max size (%d bytes)", ErrInvalidValue, r.Env, MaxSecretSize)
		}
		return val, nil
	case RefKindFile:
		return readSecretFilePath(strings.TrimSpace(r.File))
	case RefKindStore:
		if s == nil {
			return "", ErrUnavailable
		}
		return s.Get(ctx, r.Store)
	default:
		return "", ErrInvalidRef
	}
}

func readSecretFilePath(path string) (string, error) {
	clean := filepath.Clean(path)
	f, err := os.Open(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: file %q", ErrNotFound, clean)
		}
		return "", fmt.Errorf("secret: open %q: %w", clean, err)
	}
	defer f.Close()
	return readBoundedSecretFile(f, clean)
}

func validateEnvRefName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name {
		return fmt.Errorf("%w: invalid env var name %q", ErrInvalidRef, name)
	}
	if strings.ContainsAny(trimmed, "=\x00 \t\r\n") {
		return fmt.Errorf("%w: invalid env var name %q", ErrInvalidRef, name)
	}
	return nil
}

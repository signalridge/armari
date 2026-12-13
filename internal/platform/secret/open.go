package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Mode controls default backend selection when BackendAuto is passed.
type Mode int

const (
	// ModeDesktop defaults to the OS keychain (never falls back if unavailable).
	ModeDesktop Mode = iota
	// ModeHeadless defaults to read-only env -> credential file lookup.
	ModeHeadless
)

// BackendKind identifies the caller-configured secret backend (from config).
type BackendKind string

const (
	// BackendAuto selects keychain for ModeDesktop and read-only env+file for ModeHeadless.
	BackendAuto BackendKind = ""
	// BackendKeychain selects the OS keychain backend (no silent fallback).
	BackendKeychain BackendKind = "keychain"
	// BackendHeadlessReadOnly selects read-only env -> credential file lookup.
	BackendHeadlessReadOnly BackendKind = "headless_readonly"
	// BackendPlaintextFile selects the explicit opt-in 0700/0600 plaintext file backend.
	BackendPlaintextFile BackendKind = "plaintext_file"
	// BackendMemory selects the in-memory backend (used for tests).
	BackendMemory BackendKind = "memory"
)

// OpenOptions configures Open. Production backend selection is passed by the
// caller in Backend (from configuration); ARMARI_SECRET_STORE=memory is the
// sole environment override reserved for tests (spec §20.1).
type OpenOptions struct {
	Mode          Mode
	Backend       BackendKind
	Keychain      KeychainOptions
	PlaintextFile PlaintextFileOptions
	FileDirs      []string
	Getenv        func(string) string
}

// Open constructs a Store for the configured backend.
//
// When ARMARI_SECRET_STORE=memory, Open returns an in-memory Store for testing.
// All other ARMARI_SECRET_STORE values are ignored; selection comes from opts.Backend
// (or opts.Mode when opts.Backend is BackendAuto).
func Open(opts OpenOptions) (*Store, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	if strings.EqualFold(strings.TrimSpace(getenv(EnvSecretStore)), "memory") {
		return &Store{
			backend: NewMemoryBackend(),
			getenv:  getenv,
		}, nil
	}

	sel := opts.Backend
	if sel == BackendAuto {
		if opts.Mode == ModeHeadless {
			sel = BackendHeadlessReadOnly
		} else {
			sel = BackendKeychain
		}
	}

	var backend Backend
	switch sel {
	case BackendMemory:
		backend = NewMemoryBackend()
	case BackendKeychain:
		backend = NewKeychainBackend(opts.Keychain)
	case BackendHeadlessReadOnly:
		backend = NewReadOnlyChainBackend(
			NewEnvBackend(getenv),
			fileBackendFromOpts(opts, getenv),
		)
	case BackendPlaintextFile:
		b, err := NewPlaintextFileBackend(opts.PlaintextFile)
		if err != nil {
			return nil, err
		}
		backend = b
	default:
		return nil, fmt.Errorf("%w: unrecognized secret backend %q", ErrUnavailable, sel)
	}

	return &Store{
		backend: backend,
		getenv:  getenv,
	}, nil
}

func fileBackendFromOpts(opts OpenOptions, getenv func(string) string) *FileBackend {
	if len(opts.FileDirs) > 0 {
		return NewFileBackend(opts.FileDirs...)
	}
	return NewDefaultFileBackend(getenv)
}

// ReadOnlyChainBackend checks multiple read-only backends in order for Get and
// Status, and rejects all Set/Delete calls with ErrReadOnly.
type ReadOnlyChainBackend struct {
	backends []Backend
}

// NewReadOnlyChainBackend chains read-only backends in precedence order.
func NewReadOnlyChainBackend(backends ...Backend) *ReadOnlyChainBackend {
	filtered := make([]Backend, 0, len(backends))
	for _, b := range backends {
		if b != nil {
			filtered = append(filtered, b)
		}
	}
	return &ReadOnlyChainBackend{backends: filtered}
}

// Name returns "headless_readonly".
func (b *ReadOnlyChainBackend) Name() string {
	return "headless_readonly"
}

// Get returns the first matching secret across chained backends.
func (b *ReadOnlyChainBackend) Get(ctx context.Context, slot string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if b == nil || len(b.backends) == 0 {
		return "", ErrUnavailable
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "", err
	}
	allUnavailable := true
	for _, sub := range b.backends {
		val, err := sub.Get(ctx, norm)
		if err == nil {
			return val, nil
		}
		if errors.Is(err, ErrNotFound) {
			allUnavailable = false
			continue
		}
		if errors.Is(err, ErrUnavailable) {
			continue
		}
		return "", err
	}
	if allUnavailable {
		return "", ErrUnavailable
	}
	return "", ErrNotFound
}

// Set always returns ErrReadOnly.
func (b *ReadOnlyChainBackend) Set(context.Context, string, string) error {
	return ErrReadOnly
}

// Delete always returns ErrReadOnly.
func (b *ReadOnlyChainBackend) Delete(context.Context, string) error {
	return ErrReadOnly
}

// Status probes each chained backend and returns the highest-priority status.
func (b *ReadOnlyChainBackend) Status(ctx context.Context, slot string) (SlotStatus, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return SlotStatus{}, err
	}
	_, err = b.Get(ctx, norm)
	return statusFromErr(norm, b.Name(), err)
}

package secret

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const defaultKeychainReadTimeout = 3 * time.Second

// KeychainClient abstracts an OS credential store (such as mygo.Secrets)
// without importing GUI libraries into platform packages.
type KeychainClient interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Delete(key string) error
}

// KeychainOptions configures NewKeychainBackend.
type KeychainOptions struct {
	Client        KeychainClient
	ReadTimeout   time.Duration
	MaxSize       int
	ClassifyError func(error) error
}

// KeychainBackend stores secrets in the OS keychain without falling back to
// memory or disk when the keychain is unavailable (M-C-21).
type KeychainBackend struct {
	client      KeychainClient
	readTimeout time.Duration
	maxSize     int
	classify    func(error) error
	wg          sync.WaitGroup
}

// NewKeychainBackend constructs a KeychainBackend. When opts.Client is nil,
// all operations fail with ErrUnavailable.
func NewKeychainBackend(opts KeychainOptions) *KeychainBackend {
	timeout := opts.ReadTimeout
	if timeout <= 0 {
		timeout = defaultKeychainReadTimeout
	}
	maxSize := opts.MaxSize
	if maxSize <= 0 {
		maxSize = MaxSecretSize
	}
	return &KeychainBackend{
		client:      opts.Client,
		readTimeout: timeout,
		maxSize:     maxSize,
		classify:    opts.ClassifyError,
	}
}

// Name returns "keychain".
func (b *KeychainBackend) Name() string {
	return "keychain"
}

// Wait blocks until all in-flight keychain calls started by Get have returned.
func (b *KeychainBackend) Wait() {
	if b != nil {
		b.wg.Wait()
	}
}

// Get reads slot from the keychain with bounded timeout and context cancellation.
func (b *KeychainBackend) Get(ctx context.Context, slot string) (string, error) {
	if b == nil || b.client == nil {
		return "", ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "", err
	}

	type getResult struct {
		val string
		err error
	}
	ch := make(chan getResult, 1)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		raw, err := b.client.Get(norm)
		if err != nil {
			ch <- getResult{err: b.mapErr("get", norm, err)}
			return
		}
		if len(raw) == 0 {
			ch <- getResult{err: ErrNotFound}
			return
		}
		ch <- getResult{val: string(raw)}
	}()

	timer := time.NewTimer(b.readTimeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		return res.val, res.err
	case <-timer.C:
		return "", fmt.Errorf("%w: timed out after %s reading %q", ErrLocked, b.readTimeout, norm)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Set stores value at slot in the keychain. Never falls back if unavailable.
func (b *KeychainBackend) Set(ctx context.Context, slot, value string) error {
	if b == nil || b.client == nil {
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
	if len(value) > b.maxSize {
		return fmt.Errorf("%w: exceeds keychain max size (%d bytes)", ErrInvalidValue, b.maxSize)
	}
	if err := b.client.Set(norm, []byte(value)); err != nil {
		return b.mapErr("set", norm, err)
	}
	return nil
}

// Delete removes slot from the keychain (no error if absent).
func (b *KeychainBackend) Delete(ctx context.Context, slot string) error {
	if b == nil || b.client == nil {
		return ErrUnavailable
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return err
	}
	if err := b.client.Delete(norm); err != nil {
		mapped := b.mapErr("delete", norm, err)
		if errors.Is(mapped, ErrNotFound) {
			return nil
		}
		return mapped
	}
	return nil
}

// Status probes slot in the keychain without exposing its secret value.
func (b *KeychainBackend) Status(ctx context.Context, slot string) (SlotStatus, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return SlotStatus{}, err
	}
	_, err = b.Get(ctx, norm)
	return statusFromErr(norm, b.Name(), err)
}

func (b *KeychainBackend) mapErr(op, slot string, err error) error {
	if err == nil {
		return nil
	}
	if b.classify != nil {
		if classified := b.classify(err); classified != nil {
			if errors.Is(classified, ErrNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: %s %q: %w", classified, op, slot, err)
		}
	}
	if errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	if errors.Is(err, ErrUnavailable) || errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("%w: %s %q: %w", ErrUnavailable, op, slot, err)
	}
	if errors.Is(err, ErrLocked) {
		return fmt.Errorf("%w: %s %q: %w", ErrLocked, op, slot, err)
	}
	return fmt.Errorf("secret: keychain %s %q: %w", op, slot, err)
}

package secret

import (
	"context"
	"sync"
)

// MemoryBackend keeps secrets only in process memory (selected by
// ARMARI_SECRET_STORE=memory for tests and desktop-test.sh).
type MemoryBackend struct {
	mu   sync.RWMutex
	data map[string]string
}

// NewMemoryBackend constructs an empty in-memory secret backend.
func NewMemoryBackend() *MemoryBackend {
	return &MemoryBackend{
		data: make(map[string]string),
	}
}

// Name returns "memory".
func (b *MemoryBackend) Name() string {
	return "memory"
}

// Get retrieves the secret stored at slot, or ErrNotFound.
func (b *MemoryBackend) Get(ctx context.Context, slot string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "", err
	}
	b.mu.RLock()
	val, ok := b.data[norm]
	b.mu.RUnlock()
	if !ok || val == "" {
		return "", ErrNotFound
	}
	return val, nil
}

// Set stores or replaces value at slot in memory.
func (b *MemoryBackend) Set(ctx context.Context, slot, value string) error {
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
	b.mu.Lock()
	if b.data == nil {
		b.data = make(map[string]string)
	}
	b.data[norm] = value
	b.mu.Unlock()
	return nil
}

// Delete removes slot from memory (no-op if absent).
func (b *MemoryBackend) Delete(ctx context.Context, slot string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return err
	}
	b.mu.Lock()
	delete(b.data, norm)
	b.mu.Unlock()
	return nil
}

// Status probes whether slot is present in memory.
func (b *MemoryBackend) Status(ctx context.Context, slot string) (SlotStatus, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return SlotStatus{}, err
	}
	_, err = b.Get(ctx, norm)
	return statusFromErr(norm, b.Name(), err)
}

package sched

import (
	"context"
	"sync"
)

type docMutex struct {
	ch   chan struct{}
	refs int
}

// DocLocker serializes concurrent worker executions sharing the same document key
// while honoring context cancellation while waiting.
type DocLocker struct {
	mu    sync.Mutex
	locks map[string]*docMutex
}

// NewDocLocker constructs a DocLocker.
func NewDocLocker() *DocLocker {
	return &DocLocker{
		locks: make(map[string]*docMutex),
	}
}

// Acquire acquires an exclusive lock for docKey until the returned release func is called.
// An empty docKey is a no-op.
func (l *DocLocker) Acquire(ctx context.Context, docKey string) (func(), error) {
	if l == nil || docKey == "" {
		return func() {}, nil
	}

	l.mu.Lock()
	entry, ok := l.locks[docKey]
	if !ok {
		entry = &docMutex{ch: make(chan struct{}, 1)}
		l.locks[docKey] = entry
	}
	entry.refs++
	l.mu.Unlock()

	releaseRef := func() {
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 && l.locks[docKey] == entry {
			delete(l.locks, docKey)
		}
		l.mu.Unlock()
	}

	select {
	case entry.ch <- struct{}{}:
		return func() {
			<-entry.ch
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

package embedlife

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// ErrDrainTimeout is returned by Registry.Wait when an in-flight embedder or
// reranker fails to drain within DefaultDrainTimeout; any active closer stays
// retired and is closed when its last in-flight reference releases.
var ErrDrainTimeout = errors.New("embedlife: timed out waiting for retired embedder to drain")

// DefaultDrainTimeout bounds Registry.Wait.
const DefaultDrainTimeout = 2 * time.Second

// ErrRetired is returned when a lease is requested on a retired resource.
var ErrRetired = errors.New("embedlife: embedder retired")

type retirable interface {
	retire()
}

// Closer reference-counts active callers of a closable resource so Close() is
// deferred until all in-flight batches or queries release their lease.
type Closer struct {
	closer          io.Closer
	onPendingRetire func(*Closer)
	onDone          func(*Closer)

	mu      sync.Mutex
	refs    int
	retired bool
	closed  bool
	doneCh  chan struct{}
}

func newCloser(closer io.Closer, onPendingRetire, onDone func(*Closer)) *Closer {
	return &Closer{
		closer:          closer,
		onPendingRetire: onPendingRetire,
		onDone:          onDone,
		doneCh:          make(chan struct{}),
	}
}

// Acquire takes a lease; it reports false once the resource is retired or closed.
func (m *Closer) Acquire() bool {
	m.mu.Lock()
	if m.retired || m.closed {
		m.mu.Unlock()
		return false
	}
	m.refs++
	m.mu.Unlock()
	return true
}

// Release drops a lease and closes the resource if it was retired meanwhile.
func (m *Closer) Release() {
	m.mu.Lock()
	m.refs--
	shouldClose := m.retired && !m.closed && m.refs == 0
	if shouldClose {
		m.closed = true
	}
	m.mu.Unlock()
	if shouldClose {
		m.finishClose()
	}
}

func (m *Closer) retire() {
	m.mu.Lock()
	if m.retired {
		m.mu.Unlock()
		return
	}
	m.retired = true
	shouldClose := !m.closed && m.refs == 0
	if shouldClose {
		m.closed = true
	} else if !m.closed && m.onPendingRetire != nil {
		m.onPendingRetire(m)
	}
	m.mu.Unlock()
	if shouldClose {
		m.finishClose()
	}
}

func (m *Closer) finishClose() {
	if m.closer != nil {
		_ = m.closer.Close()
	}
	close(m.doneCh)
	if m.onDone != nil {
		m.onDone(m)
	}
}

// IsRetired reports whether retire has been requested.
func (m *Closer) IsRetired() bool {
	m.mu.Lock()
	r := m.retired
	m.mu.Unlock()
	return r
}

func (m *Closer) wait(ctx context.Context) error {
	if ctx == nil {
		<-m.doneCh
		return nil
	}
	select {
	case <-m.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Registry tracks retired closers that still have in-flight leases. The zero
// value is ready to use and a nil *Registry is a no-op.
type Registry struct {
	mu      sync.Mutex
	pending map[*Closer]struct{}
}

func (r *Registry) track(m *Closer) {
	if r == nil || m == nil {
		return
	}
	r.mu.Lock()
	if r.pending == nil {
		r.pending = make(map[*Closer]struct{})
	}
	r.pending[m] = struct{}{}
	r.mu.Unlock()
}

func (r *Registry) untrack(m *Closer) {
	if r == nil || m == nil {
		return
	}
	r.mu.Lock()
	delete(r.pending, m)
	r.mu.Unlock()
}

// Pending returns how many retired closers are still waiting for leases.
func (r *Registry) Pending() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// Wait blocks until every pending retired closer has closed, bounded by
// DefaultDrainTimeout (and ctx); it returns ErrDrainTimeout on expiry.
func (r *Registry) Wait(ctx context.Context) error {
	if r == nil {
		return nil
	}
	drainCtx := ctx
	if drainCtx == nil {
		drainCtx = context.Background()
	}
	drainCtx, cancel := context.WithTimeout(drainCtx, DefaultDrainTimeout)
	defer cancel()

	r.mu.Lock()
	pending := make([]*Closer, 0, len(r.pending))
	for m := range r.pending {
		pending = append(pending, m)
	}
	r.mu.Unlock()

	var timedOut bool
	for _, m := range pending {
		if err := m.wait(drainCtx); err != nil {
			timedOut = true
			break
		}
	}
	if timedOut {
		return fmt.Errorf("%w: %w", ErrDrainTimeout, drainCtx.Err())
	}
	return nil
}

// CloseRetired retires (or closes) every distinct item in oldItems except keepA
// and keepB. Managed resources retire lazily once their leases drain.
func CloseRetired(keepA, keepB any, oldItems ...any) {
	seen := make(map[any]bool, len(oldItems))
	for _, it := range oldItems {
		if it == nil || it == keepA || it == keepB || seen[it] {
			continue
		}
		seen[it] = true
		if r, ok := it.(retirable); ok {
			r.retire()
			continue
		}
		if cl, ok := it.(io.Closer); ok {
			_ = cl.Close()
		}
	}
}

// CloseUnique retires or closes each distinct item.
func CloseUnique(items ...any) {
	CloseRetired(nil, nil, items...)
}

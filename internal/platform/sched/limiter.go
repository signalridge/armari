package sched

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/platform/retryafter"
)

// PoolPausedError is returned by ProviderPool.Acquire when the provider pool is
// temporarily paused (e.g. after HTTP 429).
type PoolPausedError struct {
	Provider   string
	RetryAfter time.Duration
}

// Error implements error.
func (e *PoolPausedError) Error() string {
	return fmt.Sprintf("sched: provider pool %q paused for %s", e.Provider, e.RetryAfter.Round(time.Millisecond))
}

type waiter struct {
	ready chan struct{}
}

type providerState struct {
	limit       int
	reserve     int // extra slots only interactive requests may use (opt-in)
	inUse       int
	pausedUntil time.Time
	highWaiters []*waiter
	lowWaiters  []*waiter
}

// ProviderPool enforces per-provider concurrency limits with interactive
// priority and provider-wide 429 pause windows. Providers that opt in through
// SetInteractiveReserve let interactive requests (priority <=
// PriorityInteractive) use extra slots beyond the limit, so background requests
// never block them. Other providers keep the strict limit for every request.
type ProviderPool struct {
	mu           sync.Mutex
	defaultLimit int
	defaultPause time.Duration
	now          func() time.Time
	providers    map[string]*providerState
}

// NewProviderPool creates a ProviderPool with default concurrency limit and 429 pause duration.
func NewProviderPool(defaultLimit int, defaultPause time.Duration) *ProviderPool {
	if defaultLimit <= 0 {
		defaultLimit = 1
	}
	if defaultPause <= 0 {
		defaultPause = DefaultProviderPause
	}
	return &ProviderPool{
		defaultLimit: defaultLimit,
		defaultPause: defaultPause,
		now:          time.Now,
		providers:    make(map[string]*providerState),
	}
}

func (p *ProviderPool) getOrCreateLocked(provider string) *providerState {
	if provider == "" {
		provider = "default"
	}
	st, ok := p.providers[provider]
	if !ok {
		st = &providerState{limit: p.defaultLimit}
		p.providers[provider] = st
	}
	return st
}

// SetLimit configures the maximum concurrent requests allowed for provider.
func (p *ProviderPool) SetLimit(provider string, limit int) {
	if limit <= 0 {
		limit = 1
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.getOrCreateLocked(provider)
	st.limit = limit
	p.wakeWaitersLocked(st)
}

// SetInteractiveReserve lets interactive requests on provider use n slots
// beyond its limit. The default is 0 (strict limit); only providers whose
// background work can hang while a user waits (AI embed/LLM/rerank) opt in.
func (p *ProviderPool) SetInteractiveReserve(provider string, n int) {
	if n < 0 {
		n = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.getOrCreateLocked(provider)
	if st.reserve == n {
		return
	}
	st.reserve = n
	p.wakeWaitersLocked(st)
}

// Pause pauses the entire pool for provider until now + retryAfter (or defaultPause if <= 0).
func (p *ProviderPool) Pause(provider string, retryAfter time.Duration) time.Time {
	retryAfter = retryafter.Clamp(retryAfter)
	if retryAfter <= 0 {
		retryAfter = p.defaultPause
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.getOrCreateLocked(provider)
	until := p.now().Add(retryAfter)
	if until.After(st.pausedUntil) {
		st.pausedUntil = until
	}
	return st.pausedUntil
}

// Resume clears any active pause window for provider.
func (p *ProviderPool) Resume(provider string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.getOrCreateLocked(provider)
	st.pausedUntil = time.Time{}
}

// PausedUntil returns the active pause deadline for provider, if currently paused.
func (p *ProviderPool) PausedUntil(provider string) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.providers[provider]
	if !ok {
		return time.Time{}, false
	}
	now := p.now()
	if now.Before(st.pausedUntil) {
		return st.pausedUntil, true
	}
	return time.Time{}, false
}

// Acquire acquires a concurrency slot for provider, giving strict priority to
// interactive requests (priority <= PriorityInteractive) over background jobs.
// Returns *PoolPausedError if the provider pool is currently paused.
func (p *ProviderPool) Acquire(ctx context.Context, provider string, priority int) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	st := p.getOrCreateLocked(provider)
	now := p.now()
	if now.Before(st.pausedUntil) {
		rem := st.pausedUntil.Sub(now)
		p.mu.Unlock()
		return nil, &PoolPausedError{Provider: provider, RetryAfter: rem}
	}
	if st.inUse < capFor(st, priority <= PriorityInteractive) && (priority <= PriorityInteractive || len(st.highWaiters) == 0) {
		st.inUse++
		p.mu.Unlock()
		return p.releaseFunc(provider), nil
	}

	w := &waiter{ready: make(chan struct{})}
	isHigh := priority <= PriorityInteractive
	if isHigh {
		st.highWaiters = append(st.highWaiters, w)
	} else {
		st.lowWaiters = append(st.lowWaiters, w)
	}
	p.mu.Unlock()

	select {
	case <-w.ready:
		// Check whether the pool was paused while waiting.
		p.mu.Lock()
		now = p.now()
		if now.Before(st.pausedUntil) {
			rem := st.pausedUntil.Sub(now)
			st.inUse--
			p.wakeWaitersLocked(st)
			p.mu.Unlock()
			return nil, &PoolPausedError{Provider: provider, RetryAfter: rem}
		}
		p.mu.Unlock()
		return p.releaseFunc(provider), nil
	case <-ctx.Done():
		p.mu.Lock()
		// If w.ready was already closed by a concurrent wake before we got the lock,
		// release the granted slot cleanly.
		select {
		case <-w.ready:
			st.inUse--
			p.wakeWaitersLocked(st)
		default:
			if isHigh {
				st.highWaiters = removeWaiter(st.highWaiters, w)
			} else {
				st.lowWaiters = removeWaiter(st.lowWaiters, w)
			}
		}
		p.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (p *ProviderPool) releaseFunc(provider string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			st := p.getOrCreateLocked(provider)
			if st.inUse > 0 {
				st.inUse--
			}
			p.wakeWaitersLocked(st)
		})
	}
}

// capFor returns the in-flight cap for a request class: on providers that opted
// in, interactive requests may use the reserved slots beyond the provider limit
// so a stuck background request cannot starve user-facing work.
func capFor(st *providerState, interactive bool) int {
	if interactive {
		return st.limit + st.reserve
	}
	return st.limit
}

func (p *ProviderPool) wakeWaitersLocked(st *providerState) {
	for {
		var w *waiter
		if len(st.highWaiters) > 0 && st.inUse < capFor(st, true) {
			w = st.highWaiters[0]
			st.highWaiters = st.highWaiters[1:]
		} else if len(st.lowWaiters) > 0 && st.inUse < capFor(st, false) {
			w = st.lowWaiters[0]
			st.lowWaiters = st.lowWaiters[1:]
		} else {
			break
		}
		st.inUse++
		close(w.ready)
	}
}

func removeWaiter(list []*waiter, target *waiter) []*waiter {
	for i, w := range list {
		if w == target {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

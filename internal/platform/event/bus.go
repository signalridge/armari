package event

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultSubscriberBuf = 64
	defaultHistoryCap    = 256
	maxCoalescedIDs      = 64
)

// Domain identifies the generation counter updated by an event (M-A-13).
type Domain string

const (
	DomainPaper  Domain = "paper"
	DomainJob    Domain = "job"
	DomainConfig Domain = "config"
)

// Generation tracks per-domain monotonic change counters inside a bus epoch.
type Generation struct {
	Paper  uint64 `json:"paper"`
	Job    uint64 `json:"job"`
	Config uint64 `json:"config"`
}

// Envelope is a single broadcast notification. It is a hint to re-read
// authoritative database state, never a durable event log (M-A-13).
type Envelope struct {
	Epoch      uint64     `json:"epoch"`
	Seq        uint64     `json:"seq"`
	Domain     Domain     `json:"domain"`
	Generation Generation `json:"generation"`
	IDs        []string   `json:"ids,omitzero"`
	// LibraryID names the library whose data changed when the event came from a
	// library-scoped publisher (Bus.Scoped); empty for process-wide events such
	// as configuration changes. Consumers viewing one library drop envelopes
	// tagged with another library.
	LibraryID string `json:"libraryId,omitzero"`
	Resync    bool   `json:"resync,omitzero"`
	// Private marks an event caused solely by private items (M-R-09), or one
	// that cannot be attributed to public data. Local consumers treat it like
	// any other event; the remote event stream never delivers it, so remote
	// callers cannot observe the timing or volume of private activity even
	// though they never see IDs.
	Private   bool  `json:"private,omitzero"`
	Timestamp int64 `json:"timestamp"`
}

// Snapshot captures the bus state at a point in time for gap/resync detection.
type Snapshot struct {
	Epoch      uint64     `json:"epoch"`
	Seq        uint64     `json:"seq"`
	Generation Generation `json:"generation"`
}

// SinceResult is returned by Bus.Since for pull-based catch-up (e.g. long-poll).
type SinceResult struct {
	Snapshot Snapshot   `json:"snapshot"`
	Events   []Envelope `json:"events"`
	Gap      bool       `json:"gap,omitzero"`
}

// Options configures a Bus.
type Options struct {
	Epoch      uint64
	HistoryCap int
	Now        func() time.Time
}

// Bus is a bounded, drop-on-overflow in-process broadcast hub.
// Slow subscribers never block publishers.
//
// A Bus returned by Scoped is a view over the same hub that stamps its
// library id on every envelope it publishes.
type Bus struct {
	*busCore
	scope *libraryScope
}

// PrivacyClassifier reports which of ids name private entities in domain
// (papers for DomainPaper, jobs for DomainJob). Any id it cannot resolve must be
// reported as private: unknown means unknown, never public.
type PrivacyClassifier func(domain Domain, ids []string) map[string]bool

// libraryScope holds the library id a scoped Bus view stamps on its envelopes.
// The id may be bound after the view is created because a library's id is only
// known once its container has opened.
type libraryScope struct {
	id         atomic.Pointer[string]
	classifier atomic.Pointer[PrivacyClassifier]
}

// SetPrivacyClassifier installs the classifier a scoped view uses to mark
// envelopes about private entities. It is a no-op for an unscoped Bus.
func (b *Bus) SetPrivacyClassifier(fn PrivacyClassifier) {
	if b == nil || b.scope == nil {
		return
	}
	if fn == nil {
		b.scope.classifier.Store(nil)
		return
	}
	b.scope.classifier.Store(&fn)
}

func (b *Bus) classifier() PrivacyClassifier {
	if b == nil || b.scope == nil {
		return nil
	}
	if p := b.scope.classifier.Load(); p != nil {
		return *p
	}
	return nil
}

// busCore is the state shared by a Bus and all of its scoped views.
type busCore struct {
	epoch      uint64
	historyCap int
	now        func() time.Time

	pubMu   sync.Mutex // Serializes seq assignment and non-blocking subscriber push order.
	mu      sync.Mutex
	seq     uint64
	gen     Generation
	history []Envelope
	subs    map[*Subscription]struct{}
}

// NewBus constructs a new event Bus.
func NewBus(opts Options) *Bus {
	epoch := opts.Epoch
	if epoch == 0 {
		epoch = uint64(time.Now().UnixNano())
		if epoch == 0 {
			epoch = 1
		}
	}
	histCap := opts.HistoryCap
	if histCap <= 0 {
		histCap = defaultHistoryCap
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Bus{busCore: &busCore{
		epoch:      epoch,
		historyCap: histCap,
		now:        now,
		subs:       make(map[*Subscription]struct{}),
	}}
}

// Scoped returns a view of b whose Publish calls tag envelopes with a library
// id. Subscriptions, history and sequence numbers stay shared with b. The id
// may be empty and bound later with BindLibrary.
func (b *Bus) Scoped(libraryID string) *Bus {
	if b == nil {
		return nil
	}
	v := &Bus{busCore: b.busCore, scope: &libraryScope{}}
	v.BindLibrary(libraryID)
	return v
}

// BindLibrary sets the library id a scoped view stamps on later envelopes. It
// is a no-op for an unscoped Bus or an empty id.
func (b *Bus) BindLibrary(libraryID string) {
	if b == nil || b.scope == nil || libraryID == "" {
		return
	}
	b.scope.id.Store(&libraryID)
}

// LibraryID returns the library id stamped by a scoped view, or "".
func (b *Bus) LibraryID() string {
	if b == nil || b.scope == nil {
		return ""
	}
	if p := b.scope.id.Load(); p != nil {
		return *p
	}
	return ""
}

// Snapshot returns the current epoch, sequence number, and domain generations.
func (b *Bus) Snapshot() Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Snapshot{
		Epoch:      b.epoch,
		Seq:        b.seq,
		Generation: b.gen,
	}
}

// Publish emits a notification for domain with optional coalesced entity IDs.
// It preserves sequence order across concurrent publishers and notifies
// subscribers without blocking on slow consumers. When the view has a privacy
// classifier, ids that name private entities are published in their own
// Private envelope.
func (b *Bus) Publish(domain Domain, ids ...string) Envelope {
	return b.PublishAbout(domain, ids, ids...)
}

// With a classifier installed, Publish reads the database (one indexed query per
// few hundred ids, on the reader pool) on the caller's goroutine, so call it
// after the write transaction has committed, never inside one.
//
// PublishAbout is Publish for a change whose subject entities (about) are not
// necessarily the ids to deliver, for example a progress tick for one job that
// carries no IDs. The subjects only drive privacy classification: when every
// one of them is private the envelope is marked Private; a mix of private and
// public subjects splits the envelope so private ids never share one with
// public ones.
func (b *Bus) PublishAbout(domain Domain, about []string, ids ...string) Envelope {
	cls := b.classifier()
	if cls == nil || len(about) == 0 {
		return b.publish(domain, ids, false)
	}
	priv := cls(domain, about)
	if len(priv) == 0 {
		return b.publish(domain, ids, false)
	}
	var privIDs, pubIDs []string
	for _, id := range ids {
		if priv[id] {
			privIDs = append(privIDs, id)
		} else {
			pubIDs = append(pubIDs, id)
		}
	}
	anyPublicSubject := false
	for _, a := range about {
		if !priv[a] {
			anyPublicSubject = true
			break
		}
	}
	var last Envelope
	if len(privIDs) > 0 || !anyPublicSubject {
		last = b.publish(domain, privIDs, true)
	}
	if anyPublicSubject {
		last = b.publish(domain, pubIDs, false)
	}
	return last
}

// PublishPrivate emits a notification that is delivered to local consumers only,
// for changes that cannot be attributed to public data (for example a database
// change noticed by polling).
func (b *Bus) PublishPrivate(domain Domain, ids ...string) Envelope {
	return b.publish(domain, ids, true)
}

func (b *Bus) publish(domain Domain, ids []string, private bool) Envelope {
	cleanIDs, resync := normalizeIDs(ids)

	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	b.mu.Lock()
	b.seq++
	switch domain {
	case DomainPaper:
		b.gen.Paper++
	case DomainJob:
		b.gen.Job++
	case DomainConfig:
		b.gen.Config++
	}
	env := Envelope{
		Epoch:      b.epoch,
		Seq:        b.seq,
		Domain:     domain,
		Generation: b.gen,
		IDs:        cleanIDs,
		LibraryID:  b.LibraryID(),
		Resync:     resync,
		Private:    private,
		Timestamp:  b.now().UnixMilli(),
	}
	b.history = append(b.history, env)
	if len(b.history) > b.historyCap {
		excess := len(b.history) - b.historyCap
		copy(b.history, b.history[excess:])
		b.history = b.history[:b.historyCap]
	}
	subs := make([]*Subscription, 0, len(b.subs))
	for s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.Unlock()

	for _, s := range subs {
		s.push(env)
	}
	return env
}

// Since returns coalesced events strictly after (afterEpoch, afterSeq).
// If the epoch changed or older events were evicted from the bounded ring,
// Gap is true so the caller knows to re-read from the database.
func (b *Bus) Since(afterEpoch, afterSeq uint64) SinceResult {
	b.mu.Lock()
	snap := Snapshot{
		Epoch:      b.epoch,
		Seq:        b.seq,
		Generation: b.gen,
	}
	if afterEpoch != b.epoch {
		b.mu.Unlock()
		return SinceResult{
			Snapshot: snap,
			Gap:      true,
		}
	}
	if afterSeq >= b.seq {
		b.mu.Unlock()
		return SinceResult{
			Snapshot: snap,
		}
	}
	if len(b.history) == 0 || afterSeq+1 < b.history[0].Seq {
		b.mu.Unlock()
		return SinceResult{
			Snapshot: snap,
			Gap:      true,
		}
	}
	var matching []Envelope
	for _, ev := range b.history {
		if ev.Seq > afterSeq {
			matching = append(matching, ev)
		}
	}
	b.mu.Unlock()

	return SinceResult{
		Snapshot: snap,
		Events:   Coalesce(matching),
	}
}

// Subscribe creates a bounded subscription. When bufferSize <= 0, a default
// buffer size is used. Call Close() when done to detach from the bus.
func (b *Bus) Subscribe(bufferSize int) *Subscription {
	if bufferSize <= 0 {
		bufferSize = defaultSubscriberBuf
	}
	s := &Subscription{
		bus: b,
		ch:  make(chan Envelope, bufferSize),
	}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

func (b *Bus) unsubscribe(s *Subscription) {
	b.mu.Lock()
	delete(b.subs, s)
	b.mu.Unlock()
}

// Subscription receives bounded broadcast notifications from a Bus.
type Subscription struct {
	bus     *Bus
	ch      chan Envelope
	mu      sync.Mutex
	closed  bool
	dropped atomic.Uint64
}

// C returns the read-only notification channel. It is closed on Subscription.Close.
func (s *Subscription) C() <-chan Envelope {
	return s.ch
}

// Dropped returns the number of older events evicted due to subscriber overflow.
func (s *Subscription) Dropped() uint64 {
	return s.dropped.Load()
}

// Drain reads all currently queued events from the subscription without blocking
// and returns them coalesced by domain.
func (s *Subscription) Drain() []Envelope {
	var batch []Envelope
	for {
		select {
		case ev, ok := <-s.ch:
			if !ok {
				return Coalesce(batch)
			}
			batch = append(batch, ev)
		default:
			return Coalesce(batch)
		}
	}
}

// Close unsubscribes from the bus and closes the subscription channel.
func (s *Subscription) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.ch)
	s.mu.Unlock()

	if s.bus != nil {
		s.bus.unsubscribe(s)
	}
}

func (s *Subscription) push(env Envelope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.ch <- env:
		return
	default:
	}

	// Overflow: evict the oldest buffered event and coalesce its metadata into
	// the newest envelope so the subscriber wakes up with a Resync signal and gap.
	var evicted Envelope
	var hadEvicted bool
	select {
	case evicted = <-s.ch:
		hadEvicted = true
		s.dropped.Add(1)
	default:
	}
	env.Resync = true
	if hadEvicted && evicted.Domain == env.Domain && evicted.LibraryID == env.LibraryID && evicted.Private == env.Private {
		merged, overflowIDs := mergeIDs(evicted.IDs, env.IDs)
		env.IDs = merged
		if overflowIDs {
			env.IDs = nil
		}
	}
	select {
	case s.ch <- env:
	default:
		s.dropped.Add(1)
	}
}

// Coalesce collapses a sequence of Envelopes into at most one latest Envelope
// per Domain and library, preserving the newest Generation/Seq and unioning IDs up to maxCoalescedIDs. Private and public envelopes are never merged.
func Coalesce(envs []Envelope) []Envelope {
	if len(envs) <= 1 {
		return slices.Clone(envs)
	}
	type key struct {
		domain  Domain
		library string
		private bool
	}
	byDomain := make(map[key]int, 3)
	out := make([]Envelope, 0, 3)
	for _, ev := range envs {
		k := key{ev.Domain, ev.LibraryID, ev.Private}
		idx, ok := byDomain[k]
		if !ok {
			byDomain[k] = len(out)
			cp := ev
			cp.IDs = slices.Clone(ev.IDs)
			out = append(out, cp)
			continue
		}
		prev := out[idx]
		resync := prev.Resync || ev.Resync
		var mergedIDs []string
		if !resync {
			var overflow bool
			mergedIDs, overflow = mergeIDs(prev.IDs, ev.IDs)
			if overflow {
				resync = true
				mergedIDs = nil
			}
		}
		next := ev
		if prev.Seq > ev.Seq && prev.Epoch == ev.Epoch {
			next = prev
		}
		next.IDs = mergedIDs
		next.Resync = resync
		out[idx] = next
	}
	return out
}

// GapTracker tracks received sequence numbers, epochs, and domain generations
// so a consumer knows when to re-read authoritative database state (M-A-13).
type GapTracker struct {
	initialized bool
	epoch       uint64
	seq         uint64
	gen         Generation
}

// NewGapTracker initializes a tracker from a Bus.Snapshot().
func NewGapTracker(snap Snapshot) *GapTracker {
	return &GapTracker{
		initialized: true,
		epoch:       snap.Epoch,
		seq:         snap.Seq,
		gen:         snap.Generation,
	}
}

// Observation describes what changed and whether a sequence/epoch gap occurred.
type Observation struct {
	Gap            bool
	ChangedDomains []Domain
}

// Observe advances the tracker with env and reports whether a gap/resync occurred
// and which domains advanced since the last observed generation.
func (t *GapTracker) Observe(env Envelope) Observation {
	if !t.initialized {
		t.initialized = true
		t.epoch = env.Epoch
		t.seq = env.Seq
		t.gen = env.Generation
		return Observation{
			Gap:            env.Resync,
			ChangedDomains: []Domain{env.Domain},
		}
	}

	if env.Epoch != t.epoch {
		t.epoch = env.Epoch
		t.seq = env.Seq
		t.gen = env.Generation
		return Observation{
			Gap:            true,
			ChangedDomains: []Domain{DomainPaper, DomainJob, DomainConfig},
		}
	}

	// Discard stale or out-of-order envelopes without rolling back seq or generations.
	if env.Seq <= t.seq {
		return Observation{Gap: env.Resync}
	}

	gap := env.Resync || env.Seq > t.seq+1
	var changed []Domain
	if env.Generation.Paper > t.gen.Paper {
		changed = append(changed, DomainPaper)
	}
	if env.Generation.Job > t.gen.Job {
		changed = append(changed, DomainJob)
	}
	if env.Generation.Config > t.gen.Config {
		changed = append(changed, DomainConfig)
	}
	if len(changed) == 0 && env.Domain != "" {
		changed = append(changed, env.Domain)
	}

	t.seq = env.Seq
	t.gen = env.Generation

	return Observation{
		Gap:            gap,
		ChangedDomains: changed,
	}
}

func normalizeIDs(ids []string) ([]string, bool) {
	if len(ids) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, min(len(ids), maxCoalescedIDs))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		if len(out) >= maxCoalescedIDs {
			return nil, true
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, false
}

func mergeIDs(a, b []string) ([]string, bool) {
	if len(a) == 0 && len(b) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, min(len(a)+len(b), maxCoalescedIDs))
	for _, list := range [][]string{a, b} {
		for _, id := range list {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			if len(out) >= maxCoalescedIDs {
				return nil, true
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, false
}

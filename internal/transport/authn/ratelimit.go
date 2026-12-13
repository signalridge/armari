package authn

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// DefaultAuthFailureRate is the sustained refill rate of failed auth attempts per IP.
	DefaultAuthFailureRate = rate.Limit(1.0 / 6.0) // 10 attempts per minute
	// DefaultAuthFailureBurst is the initial burst of failed auth attempts per IP.
	DefaultAuthFailureBurst = 10
	// DefaultMaxConcurrentPerToken caps concurrent remote requests per token (M-R-26).
	DefaultMaxConcurrentPerToken = 8
	// DefaultMaxRequestBytes caps remote HTTP request bodies (4 MiB).
	DefaultMaxRequestBytes int64 = 4 << 20
	// DefaultMaxResponseBytes caps remote HTTP response bodies (16 MiB).
	DefaultMaxResponseBytes int64 = 16 << 20
	// defaultMaxTrackedIPs bounds memory usage of per-IP rate limit buckets.
	defaultMaxTrackedIPs = 10000
	// defaultIPIdleTTL evicts stale per-IP buckets after inactivity.
	defaultIPIdleTTL = 30 * time.Minute
)

// RateLimitConfig configures the in-process remote rate limiters (M-R-26).
type RateLimitConfig struct {
	AuthFailureRate       rate.Limit
	AuthFailureBurst      int
	MaxConcurrentPerToken int
	MaxRequestBytes       int64
	MaxResponseBytes      int64
	MaxTrackedIPs         int
	Now                   func() time.Time
}

type ipBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// RateLimiter enforces per-source-IP failed-authentication throttling and
// per-token concurrent request caps (spec.md §22.5, M-R-26).
type RateLimiter struct {
	cfg RateLimitConfig
	now func() time.Time

	ipMu      sync.Mutex
	ipBuckets map[string]*ipBucket

	actionMu      sync.Mutex
	actionBuckets map[string]*ipBucket

	concMu   sync.Mutex
	inFlight map[string]int
}

// NewRateLimiter creates a RateLimiter with safe defaults.
func NewRateLimiter(cfg RateLimitConfig) *RateLimiter {
	if cfg.AuthFailureRate <= 0 {
		cfg.AuthFailureRate = DefaultAuthFailureRate
	}
	if cfg.AuthFailureBurst <= 0 {
		cfg.AuthFailureBurst = DefaultAuthFailureBurst
	}
	if cfg.MaxConcurrentPerToken <= 0 {
		cfg.MaxConcurrentPerToken = DefaultMaxConcurrentPerToken
	}
	if cfg.MaxRequestBytes <= 0 {
		cfg.MaxRequestBytes = DefaultMaxRequestBytes
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = DefaultMaxResponseBytes
	}
	if cfg.MaxTrackedIPs <= 0 {
		cfg.MaxTrackedIPs = defaultMaxTrackedIPs
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &RateLimiter{
		cfg:           cfg,
		now:           nowFn,
		ipBuckets:     make(map[string]*ipBucket),
		actionBuckets: make(map[string]*ipBucket),
		inFlight:      make(map[string]int),
	}
}

// MaxRequestBytes returns the configured request body limit.
func (rl *RateLimiter) MaxRequestBytes() int64 {
	if rl == nil {
		return DefaultMaxRequestBytes
	}
	return rl.cfg.MaxRequestBytes
}

// MaxResponseBytes returns the configured response body limit.
func (rl *RateLimiter) MaxResponseBytes() int64 {
	if rl == nil {
		return DefaultMaxResponseBytes
	}
	return rl.cfg.MaxResponseBytes
}

// RecordAuthFailure consumes one token from sourceAddr's failure bucket.
// Returns (allowed, retryAfterSeconds). When allowed is false, callers should
// respond with 429 Too Many Requests and Retry-After.
func (rl *RateLimiter) RecordAuthFailure(sourceAddr string) (allowed bool, retryAfterSeconds int) {
	if rl == nil {
		return true, 0
	}
	key := bucketKey(sourceAddr)
	now := rl.now()

	rl.ipMu.Lock()
	defer rl.ipMu.Unlock()

	b, ok := rl.ipBuckets[key]
	if !ok {
		if len(rl.ipBuckets) >= rl.cfg.MaxTrackedIPs {
			rl.evictStaleLocked(now)
		}
		b = &ipBucket{
			limiter:  rate.NewLimiter(rl.cfg.AuthFailureRate, rl.cfg.AuthFailureBurst),
			lastSeen: now,
		}
		rl.ipBuckets[key] = b
	}
	b.lastSeen = now
	if b.limiter.AllowN(now, 1) {
		return true, 0
	}
	res := b.limiter.ReserveN(now, 1)
	delay := res.DelayFrom(now)
	res.CancelAt(now)
	secs := int(delay.Seconds()) + 1
	if secs < 1 {
		secs = 1
	}
	return false, secs
}

// AllowIPAction applies a bounded per-(action, sourceAddr) token bucket for
// endpoint-specific throttling (e.g. passkey login/begin, CIMD fetch, DCR).
func (rl *RateLimiter) AllowIPAction(action, sourceAddr string, r rate.Limit, burst int) (allowed bool, retryAfterSeconds int) {
	if rl == nil {
		return true, 0
	}
	key := action + ":" + bucketKey(sourceAddr)
	now := rl.now()

	rl.actionMu.Lock()
	defer rl.actionMu.Unlock()

	b, ok := rl.actionBuckets[key]
	if !ok {
		if len(rl.actionBuckets) >= rl.cfg.MaxTrackedIPs {
			evictOldestBucketLocked(rl.actionBuckets, rl.cfg.MaxTrackedIPs, now)
		}
		b = &ipBucket{
			limiter:  rate.NewLimiter(r, burst),
			lastSeen: now,
		}
		rl.actionBuckets[key] = b
	}
	b.lastSeen = now
	if b.limiter.AllowN(now, 1) {
		return true, 0
	}
	res := b.limiter.ReserveN(now, 1)
	delay := res.DelayFrom(now)
	res.CancelAt(now)
	secs := int(delay.Seconds()) + 1
	if secs < 1 {
		secs = 1
	}
	return false, secs
}

func (rl *RateLimiter) evictStaleLocked(now time.Time) {
	evictOldestBucketLocked(rl.ipBuckets, rl.cfg.MaxTrackedIPs, now)
}

func evictOldestBucketLocked(buckets map[string]*ipBucket, maxTracked int, now time.Time) {
	cutoff := now.Add(-defaultIPIdleTTL)
	for k, b := range buckets {
		if b.lastSeen.Before(cutoff) {
			delete(buckets, k)
		}
	}
	if len(buckets) < maxTracked {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	for k, b := range buckets {
		if oldestKey == "" || b.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = b.lastSeen
		}
	}
	if oldestKey != "" {
		delete(buckets, oldestKey)
	}
}

// AcquireTokenSlot acquires one concurrency slot for tokenID.
// When ok is false, the caller should return 429 Too Many Requests with Retry-After.
func (rl *RateLimiter) AcquireTokenSlot(tokenID string) (release func(), ok bool, retryAfterSeconds int) {
	if rl == nil || strings.TrimSpace(tokenID) == "" {
		return func() {}, true, 0
	}
	key := strings.TrimSpace(tokenID)
	rl.concMu.Lock()
	cur := rl.inFlight[key]
	if cur >= rl.cfg.MaxConcurrentPerToken {
		rl.concMu.Unlock()
		return func() {}, false, 1
	}
	rl.inFlight[key] = cur + 1
	rl.concMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			rl.concMu.Lock()
			if n := rl.inFlight[key]; n <= 1 {
				delete(rl.inFlight, key)
			} else {
				rl.inFlight[key] = n - 1
			}
			rl.concMu.Unlock()
		})
	}, true, 0
}

// PeerIP extracts the remote peer IP from r.RemoteAddr, intentionally ignoring
// untrusted forwarding headers such as X-Forwarded-For (M-R-02).
func PeerIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	return normalizeSourceAddr(r.RemoteAddr)
}

// ClientIP returns the address used to key rate limits and audit entries for r.
// Forwarding headers are honoured ONLY when the TCP peer is inside trusted
// (the configured trustedProxies): the result is then the right-most
// X-Forwarded-For entry that is not itself a trusted proxy. Otherwise, and on
// any malformed header, it is the TCP peer (M-R-02).
func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	peer := PeerIP(r)
	trusted = NarrowForwardedProxies(trusted)
	if r == nil || len(trusted) == 0 {
		return peer
	}
	peerAddr, err := netip.ParseAddr(peer)
	if err != nil || !prefixesContain(trusted, peerAddr) {
		return peer
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hops = append(hops, h)
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(hops[i], "["), "]"))
		if err != nil {
			return peer
		}
		if prefixesContain(trusted, addr) {
			continue
		}
		return addr.Unmap().String()
	}
	return peer
}

// NarrowForwardedProxies returns the prefixes whose forwarded headers may be
// believed: a wide range (for example a /16 subnet) is accepted for the
// plaintext-listener peer check, but would let any host in it forge client
// addresses, so only /24 (IPv4) or /64 (IPv6) and narrower count here.
func NarrowForwardedProxies(prefixes []netip.Prefix) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range prefixes {
		if p.Bits() >= minTrustedProxyBits(p.Addr()) {
			out = append(out, p)
		}
	}
	return out
}

// WideTrustedProxies lists the prefixes NarrowForwardedProxies drops.
func WideTrustedProxies(prefixes []netip.Prefix) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range prefixes {
		if p.Bits() < minTrustedProxyBits(p.Addr()) {
			out = append(out, p)
		}
	}
	return out
}

func prefixesContain(prefixes []netip.Prefix, addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// bucketKey is the rate-limit bucket for a source address: IPv6 addresses are
// grouped by /64 so a single host cannot dodge limits by rotating interface IDs.
func bucketKey(raw string) string {
	key := normalizeSourceAddr(raw)
	if addr, err := netip.ParseAddr(key); err == nil && addr.Is6() && !addr.Is4In6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.String()
		}
	}
	return key
}

func normalizeSourceAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
		return host
	}
	return strings.TrimPrefix(strings.TrimSuffix(s, "]"), "[")
}

// RevocationHub cancels active request and SSE stream contexts immediately when
// a token, OAuth grant family, library publication, or owner session is revoked
// (spec.md §22.1, §22.7).
type RevocationHub struct {
	mu      sync.Mutex
	nextID  uint64
	entries map[uint64]revocationEntry
}

type revocationEntry struct {
	tokenID     string
	ancestorIDs []string
	familyID    string
	libraryID   string
	passkeyID   string
	sessionHash string
	cancel      context.CancelFunc
}

// TrackBinding identifies the revocation keys associated with an active request or stream.
type TrackBinding struct {
	TokenID     string
	AncestorIDs []string
	FamilyID    string
	LibraryID   string
	PasskeyID   string
	SessionHash string
}

// NewRevocationHub creates a new RevocationHub.
func NewRevocationHub() *RevocationHub {
	return &RevocationHub{
		entries: make(map[uint64]revocationEntry),
	}
}

// Track returns a derived context that is canceled if any bound token, ancestor
// at any depth, family, library, passkey, or session is revoked. Callers must
// invoke the returned stop function when the request or stream finishes.
func (h *RevocationHub) Track(ctx context.Context, b TrackBinding) (context.Context, func()) {
	if h == nil {
		return ctx, func() {}
	}
	var ancestors []string
	if len(b.AncestorIDs) > 0 {
		ancestors = make([]string, 0, len(b.AncestorIDs))
		for _, a := range b.AncestorIDs {
			if trimmed := strings.TrimSpace(a); trimmed != "" {
				ancestors = append(ancestors, trimmed)
			}
		}
	}
	derived, cancel := context.WithCancel(ctx)
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.entries[id] = revocationEntry{
		tokenID:     strings.TrimSpace(b.TokenID),
		ancestorIDs: ancestors,
		familyID:    strings.TrimSpace(b.FamilyID),
		libraryID:   strings.TrimSpace(b.LibraryID),
		passkeyID:   strings.TrimSpace(b.PasskeyID),
		sessionHash: strings.TrimSpace(b.SessionHash),
		cancel:      cancel,
	}
	h.mu.Unlock()

	var once sync.Once
	return derived, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.entries, id)
			h.mu.Unlock()
			cancel()
		})
	}
}

// CancelToken immediately cancels all tracked contexts bound to tokenID or
// derived (directly or transitively at any depth) from tokenID.
func (h *RevocationHub) CancelToken(tokenID string) {
	if h == nil {
		return
	}
	id := strings.TrimSpace(tokenID)
	if id == "" {
		return
	}
	h.cancelWhere(func(e revocationEntry) bool {
		return e.tokenID == id || slices.Contains(e.ancestorIDs, id)
	})
}

// CancelPasskey immediately cancels all tracked owner session contexts issued
// by passkeyID.
func (h *RevocationHub) CancelPasskey(passkeyID string) {
	if h == nil {
		return
	}
	id := strings.TrimSpace(passkeyID)
	if id == "" {
		return
	}
	h.cancelWhere(func(e revocationEntry) bool { return e.passkeyID == id })
}

// CancelFamily immediately cancels all tracked contexts belonging to OAuth familyID.
func (h *RevocationHub) CancelFamily(familyID string) {
	if h == nil {
		return
	}
	fam := strings.TrimSpace(familyID)
	if fam == "" {
		return
	}
	h.cancelWhere(func(e revocationEntry) bool { return e.familyID == fam })
}

// CancelLibrary immediately cancels all tracked remote contexts bound to libraryID
// (e.g. when a library switches to offline mode, M-R-13).
func (h *RevocationHub) CancelLibrary(libraryID string) {
	if h == nil {
		return
	}
	lib := strings.TrimSpace(libraryID)
	if lib == "" {
		return
	}
	h.cancelWhere(func(e revocationEntry) bool { return e.libraryID == lib })
}

// CancelSession immediately cancels all tracked contexts bound to sessionHash.
func (h *RevocationHub) CancelSession(sessionHash string) {
	if h == nil {
		return
	}
	hash := strings.TrimSpace(sessionHash)
	if hash == "" {
		return
	}
	h.cancelWhere(func(e revocationEntry) bool { return e.sessionHash == hash })
}

// CancelAllOAuth immediately cancels every tracked context that belongs to an
// OAuth grant family (e.g. when the owner credential is rotated or a passkey is
// revoked and all OAuth grants are revoked with it).
func (h *RevocationHub) CancelAllOAuth() {
	if h == nil {
		return
	}
	h.cancelWhere(func(e revocationEntry) bool { return e.familyID != "" })
}

// CancelAllSessions immediately cancels all tracked owner session contexts
// (e.g. on owner credential rotation).
func (h *RevocationHub) CancelAllSessions() {
	if h == nil {
		return
	}
	h.cancelWhere(func(e revocationEntry) bool { return e.sessionHash != "" })
}

func (h *RevocationHub) cancelWhere(pred func(revocationEntry) bool) {
	h.mu.Lock()
	var toCancel []context.CancelFunc
	for id, e := range h.entries {
		if pred(e) {
			toCancel = append(toCancel, e.cancel)
			delete(h.entries, id)
		}
	}
	h.mu.Unlock()
	for _, fn := range toCancel {
		fn()
	}
}

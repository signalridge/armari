// Package privacy decides, for every outgoing request, whether the network mode
// and private papers allow it (spec.md §13.3).
package privacy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"

	"github.com/signalridge/armari/internal/platform/netutil"
)

// NetworkMode controls which external network requests are allowed (spec.md §13.3).
type NetworkMode string

const (
	// ModeOffline disallows all external network requests.
	ModeOffline NetworkMode = "offline"
	// ModeIdentifiersOnly allows sending paper identifiers (DOI, arXiv ID) and
	// downloading PDFs by identifier, but blocks title searches.
	ModeIdentifiersOnly NetworkMode = "identifiers_only"
	// ModeIdentifiersAndTitle allows sending identifiers and guessed titles.
	ModeIdentifiersAndTitle NetworkMode = "identifiers_and_title"
)

// Valid reports whether m is a recognized NetworkMode.
func (m NetworkMode) Valid() bool {
	switch m {
	case ModeOffline, ModeIdentifiersOnly, ModeIdentifiersAndTitle:
		return true
	default:
		return false
	}
}

// RequestKind identifies a data-flow category from spec.md §13.3.
type RequestKind string

const (
	// KindScrapeIdentifier queries metadata sources using a DOI or arXiv ID.
	KindScrapeIdentifier RequestKind = "scrape_identifier"
	// KindScrapeTitle queries metadata sources using a guessed paper title.
	KindScrapeTitle RequestKind = "scrape_title"
	// KindFetchPDF downloads an open-access PDF.
	KindFetchPDF RequestKind = "fetch_pdf"
	// KindParse sends a PDF to an external layout/header parser (GROBID, Docling, MinerU).
	KindParse RequestKind = "parse"
	// KindEmbed sends text to an embedding service.
	KindEmbed RequestKind = "embed"
	// KindModelDownload downloads pinned local ML model weights (e.g. from Hugging Face).
	KindModelDownload RequestKind = "model_download"
	// KindRerank sends query and passage text to a reranking service.
	KindRerank RequestKind = "rerank"
	// KindLLM sends text to an LLM for structured extraction.
	KindLLM RequestKind = "llm"
	// KindUpdateCheck queries the release server for application updates.
	KindUpdateCheck RequestKind = "update_check"
	// KindSync syncs library data to a remote git or WebDAV target.
	KindSync RequestKind = "sync"
)

// Valid reports whether k is a known RequestKind.
func (k RequestKind) Valid() bool {
	switch k {
	case KindScrapeIdentifier,
		KindScrapeTitle,
		KindFetchPDF,
		KindParse,
		KindEmbed,
		KindModelDownload,
		KindRerank,
		KindLLM,
		KindUpdateCheck,
		KindSync:
		return true
	default:
		return false
	}
}

// IsLocalCapable reports whether this kind is expected to talk to a local
// loopback service by default and only needs remote confirmation when pointed
// at a non-loopback address (spec.md §8.5, §13.3).
func (k RequestKind) IsLocalCapable() bool {
	switch k {
	case KindParse, KindEmbed, KindRerank, KindLLM:
		return true
	default:
		return false
	}
}

// Sentinel errors returned when a request is denied by privacy policy.
// Every denial error unwraps to both ErrDenied and one of the specific reasons.
var (
	ErrDenied  = errors.New("privacy: request denied")
	ErrOffline = errors.New("privacy: network mode is offline")
	// ErrNoUpstream is the denial for no_upstream mode. It also matches ErrOffline
	// because both modes block third-party requests.
	ErrNoUpstream             error = noUpstreamError{}
	ErrInvalidMode                  = errors.New("privacy: unknown or invalid network mode")
	ErrTitleQueryNotAllowed         = errors.New("privacy: title queries are not allowed in identifiers-only mode")
	ErrPrivatePaper                 = errors.New("privacy: private papers cannot be sent to external services")
	ErrFeatureDisabled              = errors.New("privacy: request category is disabled")
	ErrNonLoopbackUnconfirmed       = errors.New("privacy: non-loopback endpoint has not been confirmed")
	ErrMissingRequestMeta           = errors.New("privacy: outgoing request is missing RequestMeta in context")
	ErrInvalidRequestKind           = errors.New("privacy: unknown or invalid request kind")
	ErrInvalidURL                   = errors.New("privacy: invalid or unsupported target URL")
	ErrApprovalRevoked              = errors.New("privacy: approval for this origin was revoked")
)

type noUpstreamError struct{}

func (noUpstreamError) Error() string { return "privacy: network mode is no_upstream" }

// Is makes ErrNoUpstream match ErrOffline.
func (noUpstreamError) Is(target error) bool { return target == ErrOffline }

// DeniedError describes why an outgoing request was blocked.
type DeniedError struct {
	Reason error
	Kind   RequestKind
	Host   string
	Detail string
}

// Error implements the error interface.
func (e *DeniedError) Error() string {
	var b strings.Builder
	b.WriteString(e.Reason.Error())
	if e.Kind != "" {
		b.WriteString(" (kind=")
		b.WriteString(string(e.Kind))
		if e.Host != "" {
			b.WriteString(", host=")
			b.WriteString(e.Host)
		}
		b.WriteByte(')')
	} else if e.Host != "" {
		b.WriteString(" (host=")
		b.WriteString(e.Host)
		b.WriteByte(')')
	}
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	return b.String()
}

// Unwrap returns ErrDenied and the specific denial reason for errors.Is.
func (e *DeniedError) Unwrap() []error {
	if e.Reason == nil || errors.Is(e.Reason, ErrDenied) {
		return []error{ErrDenied}
	}
	return []error{ErrDenied, e.Reason}
}

// RequestMeta describes the privacy-relevant context of an outgoing request.
// Every outgoing HTTP request routed through RoundTripper must carry RequestMeta
// on its context.
type RequestMeta struct {
	Kind    RequestKind
	PaperID string
	Private bool
	Source  string
	// Purpose names the approval purpose (M-C-20) the request is made under,
	// e.g. PurposeDiscover. Empty means the kind's default purpose
	// (see DefaultPurpose).
	Purpose string
	// JobOrigins lists extra https origins ("scheme://host:port") that the
	// service named by this request's approved origin handed out for this one
	// job, such as the presigned upload and download hosts of a cloud parser.
	// They count as confirmed for local-capable kinds without an approval of
	// their own, but every other rule still applies to them: network mode,
	// private papers, revocation and the https and public-host requirements.
	// Only code that read the origin out of a response of an approved service
	// may add to it.
	JobOrigins []string
}

// Approval purposes that share request kinds with the metadata flows. The
// values match the purpose identifiers stored in device.db (M-C-20).
const (
	PurposeMetadata   = "metadata"
	PurposeOAPDF      = "oa_pdf"
	PurposeDiscover   = "discover"
	PurposeParse      = "parse"
	PurposeFeed       = "feed"
	PurposeGraph      = "graph"
	PurposeSiteScrape = "site_scrape"
	PurposeSync       = "sync"
)

// DefaultPurpose returns the approval purpose of requests of kind that do not
// set RequestMeta.Purpose.
func DefaultPurpose(kind RequestKind) string {
	switch kind {
	case KindScrapeIdentifier, KindScrapeTitle:
		return PurposeMetadata
	case KindFetchPDF:
		return PurposeOAPDF
	case KindSync:
		return PurposeSync
	default:
		return string(kind)
	}
}

// EffectivePurpose returns m.Purpose, or the kind's default purpose when unset.
func (m RequestMeta) EffectivePurpose() string {
	if m.Purpose != "" {
		return m.Purpose
	}
	return DefaultPurpose(m.Kind)
}

type contextKey struct{}

// WithRequestMeta attaches meta to ctx for outgoing request inspection.
func WithRequestMeta(ctx context.Context, meta RequestMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, contextKey{}, meta)
}

// WithJobOrigin returns a context whose RequestMeta also lists u's origin in
// JobOrigins (see RequestMeta.JobOrigins). Without RequestMeta on ctx, or with
// an unusable u, it returns ctx unchanged so the request still fails closed.
func WithJobOrigin(ctx context.Context, u *url.URL) context.Context {
	meta, ok := RequestMetaFromContext(ctx)
	if !ok {
		return ctx
	}
	origin, err := normalizeOrigin(u)
	if err != nil {
		return ctx
	}
	meta.JobOrigins = append(append([]string(nil), meta.JobOrigins...), origin)
	return WithRequestMeta(ctx, meta)
}

// RequestMetaFromContext extracts RequestMeta from ctx, if present.
func RequestMetaFromContext(ctx context.Context) (RequestMeta, bool) {
	if ctx == nil {
		return RequestMeta{}, false
	}
	meta, ok := ctx.Value(contextKey{}).(RequestMeta)
	return meta, ok
}

// Policy configures network privacy rules (spec.md §13.3).
// The zero value fails closed (denies all requests because Mode is empty).
type Policy struct {
	// Mode selects offline, identifiers_only, or identifiers_and_title.
	Mode NetworkMode

	// NoUpstream marks an offline-equivalent Mode that was chosen as no_upstream
	// (no third party is contacted, but the owner may still read remotely). The
	// requests it blocks are the same as offline; only the denial names the mode.
	NoUpstream bool

	// DisabledKinds disables specific RequestKind flows individually.
	DisabledKinds map[RequestKind]bool

	// ConfirmedNonLoopback records non-loopback origins ("scheme://host[:port]"
	// lowercased) that the user explicitly confirmed for a given RequestKind.
	ConfirmedNonLoopback map[RequestKind]map[string]bool

	// RevokedOrigins records, per approval purpose, origins whose approval was
	// revoked and not granted again (M-C-20). External requests are governed by
	// the network mode alone until an origin is revoked for the request's
	// purpose; a revoked origin is then refused on every request and redirect
	// hop of that purpose only.
	RevokedOrigins map[string]map[string]bool
}

// DefaultPolicy returns a Policy with the specified NetworkMode and all
// standard flows enabled (non-loopback services still require confirmation).
func DefaultPolicy(mode NetworkMode) Policy {
	return Policy{
		Mode:                 mode,
		DisabledKinds:        make(map[RequestKind]bool),
		ConfirmedNonLoopback: make(map[RequestKind]map[string]bool),
	}
}

// Clone returns a deep copy of p.
func (p Policy) Clone() Policy {
	out := Policy{
		Mode:       p.Mode,
		NoUpstream: p.NoUpstream,
	}
	if p.DisabledKinds != nil {
		out.DisabledKinds = make(map[RequestKind]bool, len(p.DisabledKinds))
		for k, v := range p.DisabledKinds {
			out.DisabledKinds[k] = v
		}
	}
	if p.ConfirmedNonLoopback != nil {
		out.ConfirmedNonLoopback = make(map[RequestKind]map[string]bool, len(p.ConfirmedNonLoopback))
		for k, origins := range p.ConfirmedNonLoopback {
			copied := make(map[string]bool, len(origins))
			for origin, v := range origins {
				copied[origin] = v
			}
			out.ConfirmedNonLoopback[k] = copied
		}
	}
	if p.RevokedOrigins != nil {
		out.RevokedOrigins = make(map[string]map[string]bool, len(p.RevokedOrigins))
		for k, origins := range p.RevokedOrigins {
			copied := make(map[string]bool, len(origins))
			for origin, v := range origins {
				copied[origin] = v
			}
			out.RevokedOrigins[k] = copied
		}
	}
	return out
}

// MarkRevoked records origin as revoked for purpose (see Policy.RevokedOrigins).
func (p *Policy) MarkRevoked(purpose, origin string) {
	if p.RevokedOrigins == nil {
		p.RevokedOrigins = make(map[string]map[string]bool)
	}
	if p.RevokedOrigins[purpose] == nil {
		p.RevokedOrigins[purpose] = make(map[string]bool)
	}
	p.RevokedOrigins[purpose][origin] = true
}

// IsRevoked reports whether u's origin was revoked for purpose.
func (p Policy) IsRevoked(purpose string, u *url.URL) bool {
	if u == nil || len(p.RevokedOrigins[purpose]) == 0 {
		return false
	}
	origin, err := normalizeOrigin(u)
	return err == nil && p.RevokedOrigins[purpose][origin]
}

// ConfirmNonLoopback marks rawURL's origin as confirmed for kind.
func (p *Policy) ConfirmNonLoopback(kind RequestKind, rawURL string) error {
	if !kind.Valid() {
		return &DeniedError{Reason: ErrInvalidRequestKind, Kind: kind}
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return &DeniedError{Reason: ErrInvalidURL, Kind: kind, Detail: err.Error()}
	}
	origin, err := normalizeOrigin(u)
	if err != nil {
		return &DeniedError{Reason: ErrInvalidURL, Kind: kind, Detail: err.Error()}
	}
	if p.ConfirmedNonLoopback == nil {
		p.ConfirmedNonLoopback = make(map[RequestKind]map[string]bool)
	}
	if p.ConfirmedNonLoopback[kind] == nil {
		p.ConfirmedNonLoopback[kind] = make(map[string]bool)
	}
	p.ConfirmedNonLoopback[kind][origin] = true
	return nil
}

// IsNonLoopbackConfirmed reports whether u's origin is explicitly confirmed for kind.
func (p Policy) IsNonLoopbackConfirmed(kind RequestKind, u *url.URL) bool {
	if u == nil || p.ConfirmedNonLoopback == nil {
		return false
	}
	origins := p.ConfirmedNonLoopback[kind]
	if len(origins) == 0 {
		return false
	}
	origin, err := normalizeOrigin(u)
	if err != nil {
		return false
	}
	return origins[origin]
}

// IsKindEnabled reports whether kind is not explicitly disabled.
func (p Policy) IsKindEnabled(kind RequestKind) bool {
	if !kind.Valid() {
		return false
	}
	if p.DisabledKinds != nil && p.DisabledKinds[kind] {
		return false
	}
	return true
}

// Check evaluates whether a request with meta targeting targetURL is allowed.
// If targetURL is nil, endpoint host checks are skipped (useful for pre-flight
// checks of whether a RequestKind/Paper is permitted before building a URL);
// for local-capable kinds with nil targetURL, Check conservatively assumes a
// remote check is not yet satisfied unless targetURL is known to be loopback.
func (p Policy) Check(meta RequestMeta, targetURL *url.URL) error {
	if !meta.Kind.Valid() {
		return &DeniedError{Reason: ErrInvalidRequestKind, Kind: meta.Kind}
	}
	if !p.IsKindEnabled(meta.Kind) {
		return &DeniedError{Reason: ErrFeatureDisabled, Kind: meta.Kind}
	}

	var host string
	var isLoopback bool
	if targetURL != nil {
		if _, err := normalizeOrigin(targetURL); err != nil {
			return &DeniedError{Reason: ErrInvalidURL, Kind: meta.Kind, Detail: err.Error()}
		}
		host = targetURL.Hostname()
		isLoopback = IsLoopbackHost(host)
	}

	// Local-capable services (parse, embed, llm):
	// - Loopback addresses are allowed even for private papers and in offline mode.
	// - Non-loopback addresses require online mode, non-private paper, and explicit confirmation.
	if meta.Kind.IsLocalCapable() {
		if targetURL != nil && isLoopback {
			return nil
		}
		if meta.Private {
			return &DeniedError{
				Reason: ErrPrivatePaper,
				Kind:   meta.Kind,
				Host:   host,
				Detail: "private paper cannot be sent to non-loopback service",
			}
		}
		if err := p.checkNetworkMode(meta.Kind, host); err != nil {
			return err
		}
		if targetURL == nil || !(p.IsNonLoopbackConfirmed(meta.Kind, targetURL) || p.allowsJobOrigin(meta, targetURL)) {
			return &DeniedError{
				Reason: ErrNonLoopbackUnconfirmed,
				Kind:   meta.Kind,
				Host:   host,
			}
		}
		return nil
	}

	// Internet/external kinds (scrape, fetch_pdf, update_check, sync):
	if meta.Private {
		return &DeniedError{
			Reason: ErrPrivatePaper,
			Kind:   meta.Kind,
			Host:   host,
			Detail: "private paper cannot trigger external requests",
		}
	}
	if err := p.checkNetworkMode(meta.Kind, host); err != nil {
		return err
	}
	if p.IsRevoked(meta.EffectivePurpose(), targetURL) {
		return &DeniedError{Reason: ErrApprovalRevoked, Kind: meta.Kind, Host: host}
	}
	if meta.Kind == KindScrapeTitle && p.Mode == ModeIdentifiersOnly {
		return &DeniedError{
			Reason: ErrTitleQueryNotAllowed,
			Kind:   meta.Kind,
			Host:   host,
		}
	}
	return nil
}

// allowsJobOrigin reports whether u is an origin that an approved service named
// for this job (meta.JobOrigins). Only public https hosts qualify, and an origin
// whose approval for the request's purpose was revoked never does.
func (p Policy) allowsJobOrigin(meta RequestMeta, u *url.URL) bool {
	if len(meta.JobOrigins) == 0 || u == nil {
		return false
	}
	origin, err := normalizeOrigin(u)
	if err != nil || !strings.HasPrefix(origin, "https://") || IsPrivateOrLocalIP(u.Hostname()) {
		return false
	}
	if p.IsRevoked(meta.EffectivePurpose(), u) {
		return false
	}
	for _, o := range meta.JobOrigins {
		if o == origin {
			return true
		}
	}
	return false
}

func (p Policy) checkNetworkMode(kind RequestKind, host string) error {
	switch p.Mode {
	case ModeOffline:
		if p.NoUpstream {
			return &DeniedError{Reason: ErrNoUpstream, Kind: kind, Host: host}
		}
		return &DeniedError{Reason: ErrOffline, Kind: kind, Host: host}
	case ModeIdentifiersOnly, ModeIdentifiersAndTitle:
		return nil
	default:
		return &DeniedError{
			Reason: ErrInvalidMode,
			Kind:   kind,
			Host:   host,
			Detail: fmt.Sprintf("unrecognized mode %q", p.Mode),
		}
	}
}

// Checker evaluates outgoing request permissions.
type Checker interface {
	Check(meta RequestMeta, targetURL *url.URL) error
}

// ContextChecker is an optional Checker extension that receives the request context.
type ContextChecker interface {
	Checker
	CheckContext(ctx context.Context, meta RequestMeta, targetURL *url.URL) error
}

// PolicySnapshot pairs a Policy with its committed configuration revision.
type PolicySnapshot struct {
	Policy   Policy
	Revision int64
}

// PolicySource supplies the committed configuration revision and loads the
// authoritative Policy whenever the revision changes.
type PolicySource interface {
	Revision(ctx context.Context) (int64, error)
	Load(ctx context.Context) (PolicySnapshot, error)
}

// Manager holds a thread-safe, dynamically updatable Policy and implements Checker.
type Manager struct {
	mu        sync.RWMutex
	policy    Policy
	revision  int64
	hasRev    bool
	lastErr   error
	source    PolicySource
	refreshMu sync.Mutex
}

// NewManager creates a Manager initialized with p.
func NewManager(p Policy) *Manager {
	return &Manager{policy: p.Clone()}
}

// NewDynamicManager creates a Manager backed by source so every policy check
// validates against the latest committed configuration revision.
func NewDynamicManager(p Policy, revision int64, source PolicySource) *Manager {
	return &Manager{
		policy:   p.Clone(),
		revision: revision,
		hasRev:   source != nil,
		source:   source,
	}
}

// Policy returns a copy of the current Policy (refreshing from source if configured).
func (m *Manager) Policy() Policy {
	return m.PolicyContext(context.Background())
}

// PolicyContext returns a copy of the current Policy, failing closed on source errors.
func (m *Manager) PolicyContext(ctx context.Context) Policy {
	p, err := m.refreshPolicy(ctx)
	if err != nil {
		return DefaultPolicy(ModeOffline)
	}
	return p
}

// SetPolicy replaces the current Policy.
func (m *Manager) SetPolicy(p Policy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.policy = p.Clone()
	m.lastErr = nil
	if m.source != nil {
		m.hasRev = false
	}
}

// SetPolicyWithRevision replaces the current Policy and records its committed revision.
func (m *Manager) SetPolicyWithRevision(p Policy, revision int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.policy = p.Clone()
	m.revision = revision
	m.hasRev = true
	m.lastErr = nil
}

// FailClosed forces the cached Policy to ModeOffline and records err.
func (m *Manager) FailClosed(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.policy = DefaultPolicy(ModeOffline)
	m.hasRev = false
	m.lastErr = err
}

// Check evaluates meta and targetURL against the current Policy.
func (m *Manager) Check(meta RequestMeta, targetURL *url.URL) error {
	return m.CheckContext(context.Background(), meta, targetURL)
}

// CheckContext evaluates meta and targetURL against the latest committed Policy.
func (m *Manager) CheckContext(ctx context.Context, meta RequestMeta, targetURL *url.URL) error {
	p, err := m.refreshPolicy(ctx)
	if err != nil {
		var host string
		if targetURL != nil {
			host = targetURL.Hostname()
		}
		return &DeniedError{
			Reason: ErrInvalidMode,
			Kind:   meta.Kind,
			Host:   host,
			Detail: fmt.Sprintf("privacy policy unavailable: %v", err),
		}
	}
	return p.Check(meta, targetURL)
}

func (m *Manager) refreshPolicy(ctx context.Context) (Policy, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	src := m.source
	if src == nil {
		p := m.policy.Clone()
		err := m.lastErr
		m.mu.RUnlock()
		return p, err
	}
	m.mu.RUnlock()

	if err := ctx.Err(); err != nil {
		return DefaultPolicy(ModeOffline), err
	}

	rev, err := src.Revision(ctx)
	if err != nil {
		m.recordSourceError(ctx, err)
		return DefaultPolicy(ModeOffline), err
	}

	m.mu.RLock()
	if m.hasRev && m.revision == rev && m.lastErr == nil {
		p := m.policy.Clone()
		m.mu.RUnlock()
		return p, nil
	}
	m.mu.RUnlock()

	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	rev, err = src.Revision(ctx)
	if err != nil {
		m.recordSourceError(ctx, err)
		return DefaultPolicy(ModeOffline), err
	}

	m.mu.RLock()
	if m.hasRev && m.revision == rev && m.lastErr == nil {
		p := m.policy.Clone()
		m.mu.RUnlock()
		return p, nil
	}
	m.mu.RUnlock()

	snap, err := src.Load(ctx)
	if err != nil {
		m.recordSourceError(ctx, err)
		return DefaultPolicy(ModeOffline), err
	}

	m.mu.Lock()
	m.policy = snap.Policy.Clone()
	m.revision = snap.Revision
	m.hasRev = true
	m.lastErr = nil
	p := m.policy.Clone()
	m.mu.Unlock()
	return p, nil
}

func (m *Manager) recordSourceError(ctx context.Context, err error) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	m.mu.Lock()
	m.policy = DefaultPolicy(ModeOffline)
	m.hasRev = false
	m.lastErr = err
	m.mu.Unlock()
}

// IsLoopbackHost reports whether host (without port) is a loopback address.
func IsLoopbackHost(host string) bool {
	return netutil.IsLoopbackHost(host)
}

func normalizeOrigin(u *url.URL) (string, error) {
	return netutil.NormalizeApprovalOrigin(u)
}

// RoundTripper wraps an http.RoundTripper and enforces privacy policy on every
// outgoing HTTP request (including redirect hops).
type RoundTripper struct {
	Base    http.RoundTripper
	Checker Checker
}

// NewRoundTripper creates a RoundTripper enforcing checker before delegating to base.
// If base is nil, http.DefaultTransport is used.
func NewRoundTripper(base http.RoundTripper, checker Checker) *RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &RoundTripper{
		Base:    base,
		Checker: checker,
	}
}

// RoundTrip validates req's context RequestMeta and URL against Checker before
// forwarding the request to Base.
func (rt *RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, &DeniedError{Reason: ErrInvalidURL, Detail: "nil request"}
	}
	if rt.Checker == nil {
		return nil, &DeniedError{Reason: ErrInvalidMode, Detail: "nil privacy checker"}
	}
	meta, ok := RequestMetaFromContext(req.Context())
	if !ok {
		var host string
		if req.URL != nil {
			host = req.URL.Hostname()
		}
		return nil, &DeniedError{Reason: ErrMissingRequestMeta, Host: host}
	}
	if cc, ok := rt.Checker.(ContextChecker); ok {
		if err := cc.CheckContext(req.Context(), meta, req.URL); err != nil {
			return nil, err
		}
	} else if err := rt.Checker.Check(meta, req.URL); err != nil {
		return nil, err
	}
	base := rt.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix   = netip.MustParsePrefix("0.0.0.0/8")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	reservedV4      = netip.MustParsePrefix("240.0.0.0/4")
)

// IsPrivateOrLocalIP reports whether host (without port) is an IP literal
// belonging to a loopback, private (RFC 1918 / ULA), link-local, unspecified,
// multicast, CGNAT, or reserved IPv4 range. Zoned IPv6 literals are accepted.
func IsPrivateOrLocalIP(host string) bool {
	if host == "" {
		return false
	}
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsUnspecified() ||
		addr.IsMulticast() {
		return true
	}
	if addr.Is4() {
		return thisNetPrefix.Contains(addr) ||
			cgnatPrefix.Contains(addr) ||
			benchmarkPrefix.Contains(addr) ||
			reservedV4.Contains(addr)
	}
	return false
}

// SameOrigin reports whether a and b have the same normalized scheme, host, and port.
func SameOrigin(a, b *url.URL) bool {
	return netutil.SameOrigin(a, b)
}

// CheckRedirect enforces armari's redirect security and privacy policy on every
// HTTP redirect hop (§13.3):
//   - caps redirect depth at 10 hops
//   - blocks https -> http scheme downgrades
//   - blocks redirects from non-loopback origins into loopback or cross-origin
//     private/link-local IP addresses (SSRF protection)
//   - requires explicit privacy approval for cross-origin non-loopback redirects
//   - strips provider API-key headers on cross-origin redirects
//   - re-checks Checker on every redirect hop when checker != nil
func CheckRedirect(req *http.Request, via []*http.Request, checker Checker, defaultKind RequestKind, defaultSource string) error {
	if req == nil || req.URL == nil {
		return &DeniedError{Reason: ErrInvalidURL, Kind: defaultKind, Detail: "missing redirect URL"}
	}
	if len(via) >= 10 {
		return errors.New("privacy: stopped after 10 redirects")
	}
	targetScheme := strings.ToLower(strings.TrimSpace(req.URL.Scheme))
	if targetScheme != "http" && targetScheme != "https" {
		return &DeniedError{
			Reason: ErrInvalidURL,
			Kind:   defaultKind,
			Host:   req.URL.Hostname(),
			Detail: fmt.Sprintf("unsupported redirect scheme %q", req.URL.Scheme),
		}
	}
	targetHost := req.URL.Hostname()
	if targetHost == "" {
		return &DeniedError{Reason: ErrInvalidURL, Kind: defaultKind, Detail: "missing redirect host"}
	}

	var origin *url.URL
	var prev *url.URL
	if len(via) > 0 {
		if via[0] != nil {
			origin = via[0].URL
		}
		if last := via[len(via)-1]; last != nil {
			prev = last.URL
		}
	}

	if origin != nil {
		originHTTPS := strings.EqualFold(origin.Scheme, "https")
		prevHTTPS := prev != nil && strings.EqualFold(prev.Scheme, "https")
		if (originHTTPS || prevHTTPS) && targetScheme != "https" {
			return &DeniedError{
				Reason: ErrNonLoopbackUnconfirmed,
				Kind:   defaultKind,
				Host:   targetHost,
				Detail: fmt.Sprintf("redirect from https to %s is blocked", targetScheme),
			}
		}

		sameOrigin := SameOrigin(origin, req.URL)
		if !sameOrigin {
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("x-api-key")
			req.Header.Del("x-goog-api-key")
		}

		originLoopback := IsLoopbackHost(origin.Hostname())
		targetLoopback := IsLoopbackHost(targetHost)
		if !originLoopback {
			if targetLoopback {
				return &DeniedError{
					Reason: ErrNonLoopbackUnconfirmed,
					Kind:   defaultKind,
					Host:   targetHost,
					Detail: "redirect from remote endpoint to loopback host is blocked",
				}
			}
			if !sameOrigin && IsPrivateOrLocalIP(targetHost) {
				return &DeniedError{
					Reason: ErrNonLoopbackUnconfirmed,
					Kind:   defaultKind,
					Host:   targetHost,
					Detail: "redirect from remote endpoint to private/local IP is blocked",
				}
			}
		}

		if !sameOrigin && !targetLoopback {
			if targetScheme != "https" {
				return &DeniedError{
					Reason: ErrNonLoopbackUnconfirmed,
					Kind:   defaultKind,
					Host:   targetHost,
					Detail: "cross-origin non-loopback redirect requires https",
				}
			}
			if checker == nil {
				return &DeniedError{
					Reason: ErrNonLoopbackUnconfirmed,
					Kind:   defaultKind,
					Host:   targetHost,
					Detail: "cross-origin redirect to non-loopback host requires privacy approval",
				}
			}
		}
	}

	if checker != nil {
		ctx := req.Context()
		meta, ok := RequestMetaFromContext(ctx)
		if !ok {
			if defaultKind == "" {
				return &DeniedError{Reason: ErrMissingRequestMeta, Host: targetHost}
			}
			meta = RequestMeta{
				Kind:   defaultKind,
				Source: defaultSource,
			}
		} else {
			if meta.Kind == "" {
				meta.Kind = defaultKind
			}
			if meta.Source == "" {
				meta.Source = defaultSource
			}
		}
		if cc, ok := checker.(ContextChecker); ok {
			if err := cc.CheckContext(ctx, meta, req.URL); err != nil {
				return err
			}
		} else if err := checker.Check(meta, req.URL); err != nil {
			return err
		}
	}
	return nil
}

// WrapClient returns a shallow copy of client whose Transport and CheckRedirect
// enforce checker on every outgoing hop. If client is nil, a new http.Client
// with default settings is returned.
func WrapClient(client *http.Client, checker Checker) *http.Client {
	var cp http.Client
	if client != nil {
		cp = *client
	}
	cp.Transport = NewRoundTripper(cp.Transport, checker)
	prevCheck := cp.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := CheckRedirect(req, via, checker, "", ""); err != nil {
			return err
		}
		if prevCheck != nil {
			return prevCheck(req, via)
		}
		return nil
	}
	return &cp
}

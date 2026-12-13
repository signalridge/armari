package authn

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

// IsRemoteTokenFormat reports whether raw carries a remote token prefix
// (PAT, OAuth access, or OAuth refresh). Used for cross-surface isolation (M-R-15).
func IsRemoteTokenFormat(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, device.PATPrefix) ||
		strings.HasPrefix(s, device.OAuthAccessPrefix) ||
		strings.HasPrefix(s, device.OAuthRefreshPrefix)
}

// RemoteScopePolicy defines which remote business scopes this server permits.
// Per M-R-11, remote v1 defaults to read-only (armari:read and armari:content);
// admin is never a valid remote scope (M-R-07).
type RemoteScopePolicy struct {
	AllowWrite  bool
	AllowOnline bool
}

// AllowedScopes returns the list of business scopes currently permitted on remote surfaces.
func (p RemoteScopePolicy) AllowedScopes() []string {
	out := []string{device.ScopeRead, device.ScopeContent}
	if p.AllowOnline {
		out = append(out, device.ScopeOnline)
	}
	if p.AllowWrite {
		out = append(out, device.ScopeWrite)
	}
	return out
}

// AllowsScope reports whether scope is permitted by this remote policy.
func (p RemoteScopePolicy) AllowsScope(scope string) bool {
	switch scope {
	case device.ScopeRead, device.ScopeContent:
		return true
	case device.ScopeOnline:
		return p.AllowOnline
	case device.ScopeWrite:
		return p.AllowWrite
	default:
		return false
	}
}

// EffectiveScopes intersects granted token scopes with the server's remote policy (M-R-08).
func (p RemoteScopePolicy) EffectiveScopes(granted []string) map[op.AuthScope]bool {
	out := make(map[op.AuthScope]bool, len(granted))
	for _, sc := range granted {
		if p.AllowsScope(sc) {
			out[op.AuthScope(sc)] = true
		}
	}
	return out
}

// TokenManagerConfig configures TokenManager.
type TokenManagerConfig struct {
	Device      *device.Store
	Policy      RemoteScopePolicy
	RateLimiter *RateLimiter
	Revocations *RevocationHub
}

// TokenManager verifies remote Bearer tokens (PAT and OAuth access tokens) and
// coordinates live revocation cancellation with RevocationHub (spec.md §22.2–22.5).
// Token issuance business logic lives solely in device.Store (IssuePAT / IssueDerivedPAT).
type TokenManager struct {
	device      *device.Store
	policy      RemoteScopePolicy
	rateLimiter *RateLimiter
	revocations *RevocationHub
}

// NewTokenManager constructs a TokenManager backed by cfg.Device.
func NewTokenManager(cfg TokenManagerConfig) (*TokenManager, error) {
	if cfg.Device == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "authn: device store is required")
	}
	return &TokenManager{
		device:      cfg.Device,
		policy:      cfg.Policy,
		rateLimiter: cfg.RateLimiter,
		revocations: cfg.Revocations,
	}, nil
}

// Policy returns the active RemoteScopePolicy.
func (m *TokenManager) Policy() RemoteScopePolicy {
	return m.policy
}

// Revocations returns the RevocationHub associated with this TokenManager.
func (m *TokenManager) Revocations() *RevocationHub {
	return m.revocations
}

// RateLimiter returns the RateLimiter associated with this TokenManager.
func (m *TokenManager) RateLimiter() *RateLimiter {
	return m.rateLimiter
}

// Device returns the underlying device.Store.
func (m *TokenManager) Device() *device.Store {
	return m.device
}

// RevokeToken immediately revokes tokenID, all derived descendants, and (if OAuth)
// its entire grant family in device.db, canceling all active tracked streams.
func (m *TokenManager) RevokeToken(ctx context.Context, tokenID, reason string) error {
	res, err := m.device.RevokeToken(ctx, tokenID, reason)
	if err != nil {
		return mapDeviceTokenErr(err)
	}
	if m.revocations != nil {
		m.revocations.CancelToken(tokenID)
		if res.FamilyID != "" {
			m.revocations.CancelFamily(res.FamilyID)
		}
	}
	return nil
}

// RevokeFamily immediately revokes all tokens in familyID and cancels active streams.
func (m *TokenManager) RevokeFamily(ctx context.Context, familyID, reason string) (int64, error) {
	n, err := m.device.RevokeTokenFamily(ctx, familyID, reason)
	if err != nil {
		return 0, mapDeviceTokenErr(err)
	}
	if m.revocations != nil {
		m.revocations.CancelFamily(familyID)
	}
	return n, nil
}

// AuthResult is returned by AuthenticateBearer on success.
type AuthResult struct {
	Caller     op.Caller
	Token      device.TokenRecord
	Context    context.Context
	Release    func()
	RetryAfter int
}

// AuthenticateBearer verifies a remote Bearer token (PAT armp_ or OAuth access
// token armoa_), enforcing cross-surface isolation (M-R-15), target library ID &
// library UUID binding (§22.2), RFC 8707 resource binding (M-R-17), per-library
// offline policy (M-R-13), and per-token concurrency limits (M-R-26).
//
// Well-formed bearer tokens are verified before consulting the per-IP failed-auth
// bucket so bad traffic sharing a reverse-proxy or NAT IP cannot DoS valid tokens. Missing Authorization headers return 401 WWW-Authenticate directly.
func (m *TokenManager) AuthenticateBearer(
	ctx context.Context,
	authHeader string,
	expectedLibraryID string,
	expectedResource string,
	transport op.Transport,
	sourceAddr string,
) (AuthResult, error) {
	return m.authenticateBearer(ctx, authHeader, expectedLibraryID, false, expectedResource, transport, sourceAddr)
}

// AuthenticateAnyBoundBearer verifies a remote Bearer token across any bound,
// non-offline library on the device (for multi-library daemon hosts), enforcing
// unique non-empty library_uuid matching (M-R-14, M-C-24).
func (m *TokenManager) AuthenticateAnyBoundBearer(
	ctx context.Context,
	authHeader string,
	expectedResource string,
	transport op.Transport,
	sourceAddr string,
) (AuthResult, error) {
	return m.authenticateBearer(ctx, authHeader, "", true, expectedResource, transport, sourceAddr)
}

func (m *TokenManager) authenticateBearer(
	ctx context.Context,
	authHeader string,
	expectedLibraryID string,
	allowAnyBoundLibrary bool,
	expectedResource string,
	transport op.Transport,
	sourceAddr string,
) (AuthResult, error) {
	targetLibID := strings.TrimSpace(expectedLibraryID)
	if !allowAnyBoundLibrary && targetLibID == "" {
		return AuthResult{}, errs.New(errs.CodeUnavailable, "target library binding is not configured")
	}
	rawToken, ok := parseBearerHeader(authHeader)
	if !ok {
		return AuthResult{}, errs.New(errs.CodeUnauthenticated, "missing bearer token")
	}

	// Cross-surface isolation (M-R-15): reject non-remote token formats (e.g. local mcp.http_token)
	// and reject refresh tokens presented as bearer tokens.
	var expectedKind device.TokenKind
	switch {
	case strings.HasPrefix(rawToken, device.PATPrefix):
		expectedKind = device.TokenKindPAT
	case strings.HasPrefix(rawToken, device.OAuthAccessPrefix):
		expectedKind = device.TokenKindOAuthAccess
	default:
		return m.recordAuthFailure(ctx, sourceAddr, "invalid_token_format", errs.New(errs.CodeUnauthenticated, "invalid remote bearer token"))
	}

	rec, err := m.device.LookupTokenByHash(ctx, device.HashToken(rawToken), expectedKind)
	if err != nil {
		return m.recordAuthFailure(ctx, sourceAddr, "invalid_token", errs.New(errs.CodeUnauthenticated, "invalid, expired, or revoked bearer token"))
	}

	// Fail closed on cross-library or empty-library token presentation BEFORE
	// touching last_used_at, concurrency slots, or RevocationHub (M-R-01, M-R-14).
	if strings.TrimSpace(rec.LibraryID) == "" || (!allowAnyBoundLibrary && rec.LibraryID != targetLibID) {
		return m.recordAuthFailure(ctx, sourceAddr, "library_mismatch", errs.New(errs.CodeUnauthenticated, "token is not authorized for target library"))
	}

	// RFC 8707 resource binding check for OAuth access tokens (M-R-17, §22.7).
	if rec.Kind == device.TokenKindOAuthAccess {
		if !ResourceMatches(rec.Resource, expectedResource) {
			return m.recordAuthFailure(ctx, sourceAddr, "resource_mismatch", errs.New(errs.CodeUnauthenticated, "token audience does not match target resource"))
		}
	}

	// Per-library binding, unique non-empty UUID verification (§20.3, §22.2, M-C-24)
	// and offline check (M-R-13).
	libs, lerr := m.device.ListLibraries(ctx)
	if lerr != nil {
		return AuthResult{}, errs.Wrap(errs.CodeUnavailable, "lookup library binding", lerr)
	}
	var (
		lib        device.LibraryBinding
		foundLib   bool
		uuidCounts int
	)
	for _, b := range libs {
		if b.ID == rec.LibraryID {
			lib = b
			foundLib = true
		}
		if rec.LibraryUUID != "" && b.LibraryUUID == rec.LibraryUUID {
			uuidCounts++
		}
	}
	if !foundLib || strings.TrimSpace(lib.LibraryUUID) == "" || lib.LibraryUUID != rec.LibraryUUID || uuidCounts != 1 {
		return m.recordAuthFailure(ctx, sourceAddr, "library_uuid_mismatch", errs.New(errs.CodeUnauthenticated, "token library binding is no longer valid"))
	}
	if lib.NetworkMode == device.NetworkOffline {
		return AuthResult{}, errs.New(errs.CodePolicyDenied, "remote access is disabled while library network mode is offline")
	}

	// Per-token concurrent request limit (M-R-26).
	releaseSlot := func() {}
	if m.rateLimiter != nil {
		var slotOK bool
		var retryAfter int
		releaseSlot, slotOK, retryAfter = m.rateLimiter.AcquireTokenSlot(rec.ID)
		if !slotOK {
			return AuthResult{RetryAfter: retryAfter}, errs.New(errs.CodeRateLimited, "token concurrent request limit exceeded").
				WithDetail("retryAfter", retryAfter)
		}
	}

	policyRev, _ := m.device.PolicyRevision(ctx)
	_ = m.device.TouchTokenLastUsed(ctx, rec.ID)

	derivedCtx, untrack := m.revocations.Track(ctx, TrackBinding{
		TokenID:     rec.ID,
		AncestorIDs: rec.AncestorIDs,
		FamilyID:    rec.FamilyID,
		LibraryID:   rec.LibraryID,
	})
	release := func() {
		untrack()
		releaseSlot()
	}

	clientID := rec.ClientID
	if clientID == "" {
		clientID = string(rec.Kind)
	}
	var toolWhitelist map[string]bool
	if rec.ToolAllowlist != nil {
		toolWhitelist = make(map[string]bool, len(rec.ToolAllowlist))
		for _, t := range rec.ToolAllowlist {
			toolWhitelist[t] = true
		}
	}

	caller := op.Caller{
		Transport:        transport,
		Locality:         op.LocalityRemote,
		LibraryID:        rec.LibraryID,
		Principal:        RedactedPrincipal(rec.Kind, rec.ID),
		ClientID:         clientID,
		Scopes:           m.policy.EffectiveScopes(rec.Scopes),
		Host:             op.HostCapabilities{Paths: false, ReadLocalFiles: false, Dialogs: false},
		PolicyRevision:   uint64(policyRev),
		AllowPrivate:     false,
		AllowTrash:       false,
		MCPToolWhitelist: toolWhitelist,
	}

	return AuthResult{
		Caller:  caller,
		Token:   rec,
		Context: derivedCtx,
		Release: release,
	}, nil
}

func (m *TokenManager) recordAuthFailure(ctx context.Context, sourceAddr, reason string, authErr *errs.Error) (AuthResult, error) {
	RecordAuthFailureAudit(ctx, m.device, sourceAddr, reason)
	if m.rateLimiter != nil {
		if allowed, retryAfter := m.rateLimiter.RecordAuthFailure(sourceAddr); !allowed {
			return AuthResult{RetryAfter: retryAfter}, errs.New(errs.CodeRateLimited, "too many authentication failures").
				WithDetail("retryAfter", retryAfter)
		}
	}
	return AuthResult{}, authErr
}

// RedactedPrincipal formats a privacy-safe, non-secret subject identifier for
// audit logs and Caller.Principal (M-R-24).
func RedactedPrincipal(kind device.TokenKind, tokenID string) string {
	id := strings.TrimSpace(tokenID)
	if len(id) > 12 {
		id = id[:12]
	}
	return string(kind) + ":" + id
}

// ResourceMatches reports whether tokenResource satisfies RFC 8707 audience
// binding for expectedResource: exact canonical origin match, and either exact
// path match or tokenResource is the canonical root of expectedResource.
// Distinct endpoints (e.g. /mcp vs /other, or library A vs library B) never match.
func ResourceMatches(tokenResource, expectedResource string) bool {
	tokNorm, ok1 := NormalizeResourceURI(tokenResource)
	expNorm, ok2 := NormalizeResourceURI(expectedResource)
	if !ok1 || !ok2 {
		return false
	}
	if tokNorm == expNorm {
		return true
	}
	tu, err1 := url.Parse(tokNorm)
	eu, err2 := url.Parse(expNorm)
	if err1 != nil || err2 != nil {
		return false
	}
	if tu.Scheme != eu.Scheme || tu.Host != eu.Host {
		return false
	}
	if tu.Path == "" {
		return true
	}
	return eu.Path == tu.Path || strings.HasPrefix(eu.Path, tu.Path+"/")
}

// NormalizeResourceURI normalizes an RFC 8707 resource indicator URI (scheme and
// host lowercased, trailing slash trimmed, no fragment or query).
func NormalizeResourceURI(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "#") {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", false
	}
	path := strings.TrimRight(u.Path, "/")
	return scheme + "://" + strings.ToLower(u.Host) + path, true
}

func parseBearerHeader(authHeader string) (string, bool) {
	fields := strings.Fields(authHeader)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return "", false
	}
	return fields[1], true
}

func mapDeviceTokenErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, device.ErrScopeDisallowed):
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	case errors.Is(err, device.ErrInvalidArgument):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, device.ErrNotFound):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, device.ErrAlreadyExists):
		return errs.Wrap(errs.CodeAlreadyExists, err.Error(), err)
	case errors.Is(err, device.ErrTokenExpired), errors.Is(err, device.ErrTokenRevoked):
		return errs.Wrap(errs.CodeUnauthenticated, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}

package authn

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

const (
	// SessionCookieName is the owner session cookie name used when Secure
	// cookies are disabled (httptest only). Real deployments use
	// HostSessionCookieName.
	SessionCookieName = "armari_session"
	// HostSessionCookieName is the HttpOnly/Secure/SameSite=Strict cookie
	// holding the random owner session ID (M-R-25). The __Host- prefix makes
	// browsers refuse a Domain attribute or a non-Secure copy, so sibling
	// subdomains cannot overwrite or fixate it.
	HostSessionCookieName = "__Host-armari_session"

	// DefaultFreshAuthMaxAge is how recent a passkey assertion must be to count
	// as "fresh" for approving clients that are not preregistered (H2).
	DefaultFreshAuthMaxAge = 5 * time.Minute
	// maxPendingLoginsPerSource caps unauthenticated login ceremonies a single
	// client address may hold, so one caller cannot evict the owner's.
	maxPendingLoginsPerSource = 8

	// DefaultOwnerSessionTTL is the default owner Web UI / consent session lifetime.
	DefaultOwnerSessionTTL = 12 * time.Hour
	// defaultCeremonyTTL bounds pending WebAuthn registration/login challenges.
	defaultCeremonyTTL = 5 * time.Minute
	// maxPendingCeremonies caps in-memory WebAuthn ceremony state.
	maxPendingCeremonies = 1024

	ownerUserHandle = "armari-owner-v1"
)

// OwnerAuthConfig configures OwnerAuthService (WebAuthn passkey login,
// bootstrap links, and owner Web UI sessions; M-R-21, M-R-25).
type OwnerAuthConfig struct {
	Device        *device.Store
	PublicURL     string // Canonical root URL (e.g. "https://armari.example.com")
	SourceURL     string // Corresponding source URL offered under AGPL §13
	RPID          string // Optional WebAuthn RPID override (defaults to PublicURL hostname)
	RPDisplayName string // Defaults to "Armari"
	// OwnerCredentialHash optionally seeds the initial owner credential hash if none
	// exists in device.db yet (SHA-256 hex of the owner credential).
	OwnerCredentialHash string
	SessionTTL          time.Duration
	CeremonyTTL         time.Duration
	// DisableSecureCookieForTest allows non-HTTPS cookies in local httptest only.
	DisableSecureCookieForTest bool
	RateLimiter                *RateLimiter
	Revocations                *RevocationHub
	// TrustedProxies lists the proxies whose X-Forwarded-For is believed when
	// keying rate limits (see ClientIP).
	TrustedProxies []netip.Prefix
	Now            func() time.Time
}

type pendingCeremony struct {
	kind      string // "register", "login" or "reauth"
	sessionID string // owner session ID for registration and reauth ceremonies
	src       string // client address that began the ceremony (login only)
	data      *webauthn.SessionData
	expiresAt time.Time
}

// OwnerAuthService implements single-owner WebAuthn passkey enrollment/login,
// locally-issued one-time bootstrap links, and hashed owner session cookies (M-R-21, M-R-25).
type OwnerAuthService struct {
	device       *device.Store
	wa           *webauthn.WebAuthn
	publicOrigin string
	sourceURL    string
	rpID         string
	secureCookie bool
	sessionTTL   time.Duration
	ceremonyTTL  time.Duration
	rateLimiter  *RateLimiter
	revocations  *RevocationHub
	cop          *http.CrossOriginProtection
	trusted      []netip.Prefix
	cookieName   string
	now          func() time.Time

	ceremonyMu      sync.Mutex
	regCeremonies   map[string]pendingCeremony
	loginCeremonies map[string]pendingCeremony

	freshMu   sync.Mutex
	freshAuth map[string]time.Time // owner session ID -> last passkey assertion
}

// NewOwnerAuthService constructs an OwnerAuthService backed by go-webauthn and device.db.
func NewOwnerAuthService(cfg OwnerAuthConfig) (*OwnerAuthService, error) {
	if cfg.Device == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "authn: device store is required")
	}
	pub := strings.TrimSpace(cfg.PublicURL)
	u, err := url.Parse(pub)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("authn: invalid PublicURL %q", cfg.PublicURL))
	}
	if u.Scheme != "https" && !cfg.DisableSecureCookieForTest {
		return nil, errs.New(errs.CodePolicyDenied, "authn: PublicURL must use https")
	}
	rpID := strings.ToLower(strings.TrimSpace(cfg.RPID))
	if rpID == "" {
		rpID = strings.ToLower(u.Hostname())
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	displayName := strings.TrimSpace(cfg.RPDisplayName)
	if displayName == "" {
		displayName = "Armari"
	}

	wa, err := webauthn.New(&webauthn.Config{
		RPID:          rpID,
		RPDisplayName: displayName,
		RPOrigins:     []string{origin},
	})
	if err != nil {
		return nil, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("initialize webauthn relying party: %v", err), err)
	}

	sessionTTL := cfg.SessionTTL
	if sessionTTL <= 0 {
		sessionTTL = DefaultOwnerSessionTTL
	}
	ceremonyTTL := cfg.CeremonyTTL
	if ceremonyTTL <= 0 {
		ceremonyTTL = defaultCeremonyTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	cop := http.NewCrossOriginProtection()
	_ = cop.AddTrustedOrigin(origin)

	sourceURL := strings.TrimSpace(cfg.SourceURL)
	if sourceURL == "" {
		sourceURL = config.DefaultSourceURL
	}

	svc := &OwnerAuthService{
		device:          cfg.Device,
		wa:              wa,
		publicOrigin:    origin,
		sourceURL:       sourceURL,
		rpID:            rpID,
		secureCookie:    !cfg.DisableSecureCookieForTest,
		sessionTTL:      sessionTTL,
		ceremonyTTL:     ceremonyTTL,
		rateLimiter:     cfg.RateLimiter,
		revocations:     cfg.Revocations,
		cop:             cop,
		trusted:         append([]netip.Prefix(nil), cfg.TrustedProxies...),
		cookieName:      HostSessionCookieName,
		freshAuth:       make(map[string]time.Time),
		now:             nowFn,
		regCeremonies:   make(map[string]pendingCeremony),
		loginCeremonies: make(map[string]pendingCeremony),
	}

	if cfg.DisableSecureCookieForTest {
		svc.cookieName = SessionCookieName
	}

	if h := strings.TrimSpace(cfg.OwnerCredentialHash); h != "" {
		cur, err := cfg.Device.OwnerCredentialHash(context.Background())
		if err != nil {
			return nil, fmt.Errorf("authn: read owner credential hash: %w", err)
		}
		if cur != h {
			if _, err := cfg.Device.SetOwnerCredentialHash(context.Background(), h); err != nil {
				return nil, fmt.Errorf("authn: sync owner credential hash: %w", err)
			}
		}
	}

	return svc, nil
}

// PublicOrigin returns the canonical scheme://host[:port] origin configured for this service.
func (s *OwnerAuthService) PublicOrigin() string {
	return s.publicOrigin
}

// SessionCookieName returns the cookie name this service sets and reads.
func (s *OwnerAuthService) SessionCookieName() string {
	return s.cookieName
}

// ClientIP returns the rate-limit/audit address for r, honouring
// X-Forwarded-For only from the configured trusted proxies.
func (s *OwnerAuthService) ClientIP(r *http.Request) string {
	return ClientIP(r, s.trusted)
}

// RPID returns the WebAuthn Relying Party ID (effective domain).
func (s *OwnerAuthService) RPID() string {
	return s.rpID
}

// RotateOwnerCredential updates the bound owner credential hash in device.db,
// immediately invalidating all existing passkeys, active owner sessions and
// every OAuth grant (M-R-21).
func (s *OwnerAuthService) RotateOwnerCredential(ctx context.Context, newCredentialSecret string) (int64, error) {
	trimmed := strings.TrimSpace(newCredentialSecret)
	if trimmed == "" {
		return 0, errs.New(errs.CodeInvalidArgument, "owner credential secret must not be empty")
	}
	newHash := device.HashToken(trimmed)
	rev, err := s.device.SetOwnerCredentialHash(ctx, newHash)
	if err != nil {
		return 0, mapDeviceTokenErr(err)
	}
	if s.revocations != nil {
		s.revocations.CancelAllSessions()
		s.revocations.CancelAllOAuth()
	}
	s.clearAllCeremonies()
	s.clearFreshAuth()
	return rev, nil
}

// EnsureOwnerCredentialHash ensures device.db has an initialized owner credential hash,
// generating a random initial one if none exists yet.
func (s *OwnerAuthService) EnsureOwnerCredentialHash(ctx context.Context) (string, error) {
	cur, err := s.device.OwnerCredentialHash(ctx)
	if err != nil {
		return "", fmt.Errorf("authn: read owner credential hash: %w", err)
	}
	if cur != "" {
		return cur, nil
	}
	raw, err := device.GenerateOpaqueToken(device.OwnerSeedPrefix)
	if err != nil {
		return "", err
	}
	h := device.HashToken(raw)
	if _, err := s.device.SetOwnerCredentialHash(ctx, h); err != nil {
		return "", fmt.Errorf("authn: set initial owner credential hash: %w", err)
	}
	return h, nil
}

// RedeemBootstrapToken consumes a one-time bootstrap token and creates a fresh
// owner session, setting the HttpOnly/Secure/SameSite=Strict cookie on w.
func (s *OwnerAuthService) RedeemBootstrapToken(ctx context.Context, w http.ResponseWriter, r *http.Request, rawToken string) (device.OwnerSessionRecord, error) {
	src := s.ClientIP(r)
	tok := strings.TrimSpace(rawToken)
	if tok == "" {
		return device.OwnerSessionRecord{}, errs.New(errs.CodeInvalidArgument, "bootstrap token is required")
	}
	if _, err := s.device.ConsumeBootstrapLink(ctx, device.HashToken(tok)); err != nil {
		RecordAuthFailureAudit(ctx, s.device, src, "bootstrap_failed")
		if s.rateLimiter != nil {
			if allowed, retryAfter := s.rateLimiter.RecordAuthFailure(src); !allowed {
				return device.OwnerSessionRecord{}, errs.New(errs.CodeRateLimited, "too many authentication failures").
					WithDetail("retryAfter", retryAfter)
			}
		}
		return device.OwnerSessionRecord{}, errs.New(errs.CodeUnauthenticated, "invalid, expired, or already used bootstrap link")
	}
	ownerHash, err := s.EnsureOwnerCredentialHash(ctx)
	if err != nil {
		return device.OwnerSessionRecord{}, errs.Wrap(errs.CodeInternal, "owner credential unavailable", err)
	}
	return s.issueRotatedSessionCookie(ctx, w, r, ownerHash, "")
}

// BeginRegistration starts a WebAuthn passkey registration ceremony for the
// authenticated owner session.
func (s *OwnerAuthService) BeginRegistration(ctx context.Context, sessionID string) (*protocol.CredentialCreation, string, error) {
	user, err := s.loadOwnerUser(ctx)
	if err != nil {
		return nil, "", err
	}
	exclusions := make([]protocol.CredentialDescriptor, 0, len(user.creds))
	for _, c := range user.creds {
		exclusions = append(exclusions, c.Descriptor())
	}
	creation, sd, err := s.wa.BeginRegistration(
		user,
		webauthn.WithExclusions(exclusions),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			// Discoverable credentials let login begin without naming (and so
			// leaking) the owner's credential IDs to unauthenticated callers.
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		}),
	)
	if err != nil {
		return nil, "", errs.Wrap(errs.CodeInternal, "begin passkey registration", err)
	}
	ceremonyID, err := s.storeCeremony(pendingCeremony{
		kind:      "register",
		sessionID: sessionID,
		data:      sd,
		expiresAt: s.now().Add(s.ceremonyTTL),
	})
	if err != nil {
		return nil, "", err
	}
	return creation, ceremonyID, nil
}

// FinishRegistration verifies a WebAuthn attestation response and persists the
// passkey public key bound to the current owner credential hash in device.db (M-R-21).
func (s *OwnerAuthService) FinishRegistration(
	ctx context.Context,
	sessionID string,
	ceremonyID string,
	label string,
	parsed *protocol.ParsedCredentialCreationData,
) (device.PasskeyRecord, error) {
	if parsed == nil {
		return device.PasskeyRecord{}, errs.New(errs.CodeInvalidArgument, "missing credential creation payload")
	}
	ceremony, ok := s.takeCeremony(ceremonyID, "register")
	if !ok || ceremony.sessionID != sessionID {
		return device.PasskeyRecord{}, errs.New(errs.CodeUnauthenticated, "invalid or expired passkey registration ceremony")
	}
	user, err := s.loadOwnerUser(ctx)
	if err != nil {
		return device.PasskeyRecord{}, err
	}
	cred, err := s.wa.CreateCredential(user, *ceremony.data, parsed)
	if err != nil {
		return device.PasskeyRecord{}, errs.Wrap(errs.CodeUnauthenticated, "verify passkey attestation failed", err)
	}
	ownerHash, err := s.EnsureOwnerCredentialHash(ctx)
	if err != nil {
		return device.PasskeyRecord{}, errs.Wrap(errs.CodeInternal, "read owner credential hash", err)
	}
	credJSON, err := json.Marshal(cred)
	if err != nil {
		return device.PasskeyRecord{}, errs.Wrap(errs.CodeInternal, "marshal passkey credential", err)
	}
	credID := base64.RawURLEncoding.EncodeToString(cred.ID)
	rec, err := s.device.StorePasskey(ctx, device.StorePasskeyInput{
		CredentialID:   credID,
		OwnerCredHash:  ownerHash,
		Label:          label,
		CredentialJSON: credJSON,
	})
	if err != nil {
		return device.PasskeyRecord{}, mapDeviceTokenErr(err)
	}
	RecordAudit(ctx, s.device, AuditEvent{
		Subject:     "owner",
		OpName:      "passkey.register",
		OutcomeCode: "ok",
	})
	return rec, nil
}

// BeginLogin starts a discoverable WebAuthn passkey login ceremony for the
// single owner. No credential IDs are sent to the (unauthenticated) caller. src
// is the caller's client address, used to bound how many pending ceremonies one
// source may hold.
func (s *OwnerAuthService) BeginLogin(ctx context.Context, src string) (*protocol.CredentialAssertion, string, error) {
	user, err := s.loadOwnerUser(ctx)
	if err != nil {
		return nil, "", err
	}
	if len(user.creds) == 0 {
		return nil, "", errs.New(errs.CodeNotFound, "no active passkeys are registered")
	}
	assertion, sd, err := s.wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, "", errs.Wrap(errs.CodeInternal, "begin passkey login", err)
	}
	ceremonyID, err := s.storeCeremony(pendingCeremony{
		kind:      "login",
		src:       bucketKey(src),
		data:      sd,
		expiresAt: s.now().Add(s.ceremonyTTL),
	})
	if err != nil {
		return nil, "", err
	}
	return assertion, ceremonyID, nil
}

// BeginReauth starts a passkey assertion for an already authenticated owner
// session; a successful FinishReauth marks that session "fresh" (H2).
func (s *OwnerAuthService) BeginReauth(ctx context.Context, sessionID string) (*protocol.CredentialAssertion, string, error) {
	user, err := s.loadOwnerUser(ctx)
	if err != nil {
		return nil, "", err
	}
	if len(user.creds) == 0 {
		return nil, "", errs.New(errs.CodeNotFound, "no active passkeys are registered")
	}
	assertion, sd, err := s.wa.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, "", errs.Wrap(errs.CodeInternal, "begin passkey reauthentication", err)
	}
	ceremonyID, err := s.storeCeremony(pendingCeremony{
		kind:      "reauth",
		sessionID: sessionID,
		data:      sd,
		expiresAt: s.now().Add(s.ceremonyTTL),
	})
	if err != nil {
		return nil, "", err
	}
	return assertion, ceremonyID, nil
}

// FinishReauth verifies a passkey assertion (user verification required) for
// sessionID and records the time, so FreshPasskeyAuth(sessionID) holds.
func (s *OwnerAuthService) FinishReauth(ctx context.Context, r *http.Request, sessionID, ceremonyID string, parsed *protocol.ParsedCredentialAssertionData) error {
	src := s.ClientIP(r)
	if parsed == nil {
		return errs.New(errs.CodeInvalidArgument, "missing credential assertion payload")
	}
	ceremony, ok := s.takeCeremony(ceremonyID, "reauth")
	if !ok || ceremony.sessionID != sessionID {
		_, err := s.failPasskeyLogin(ctx, src, "invalid or expired passkey reauthentication ceremony")
		return err
	}
	user, err := s.loadOwnerUser(ctx)
	if err != nil {
		return err
	}
	if len(user.creds) == 0 {
		_, err := s.failPasskeyLogin(ctx, src, "no active passkeys are registered")
		return err
	}
	cred, err := s.wa.ValidateLogin(user, *ceremony.data, parsed)
	if err != nil {
		_, ferr := s.failPasskeyLogin(ctx, src, "passkey verification failed")
		return ferr
	}
	if _, err := s.acceptAssertedCredential(ctx, src, cred); err != nil {
		return err
	}
	s.markFresh(sessionID)
	RecordAudit(ctx, s.device, AuditEvent{
		Subject:     "owner",
		OpName:      "passkey.reauth",
		OutcomeCode: "ok",
	})
	return nil
}

// FreshPasskeyAuth reports whether sessionID completed a passkey assertion
// within maxAge (<=0 means DefaultFreshAuthMaxAge).
func (s *OwnerAuthService) FreshPasskeyAuth(sessionID string, maxAge time.Duration) bool {
	if maxAge <= 0 {
		maxAge = DefaultFreshAuthMaxAge
	}
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	at, ok := s.freshAuth[sessionID]
	return ok && s.now().Sub(at) <= maxAge
}

func (s *OwnerAuthService) markFresh(sessionID string) {
	if sessionID == "" {
		return
	}
	now := s.now()
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	for id, at := range s.freshAuth {
		if now.Sub(at) > s.sessionTTL {
			delete(s.freshAuth, id)
		}
	}
	s.freshAuth[sessionID] = now
}

// ClearFreshAuth forgets every session's passkey-freshness mark (called when a
// passkey is revoked or the owner credential rotates).
func (s *OwnerAuthService) ClearFreshAuth() { s.clearFreshAuth() }

func (s *OwnerAuthService) clearFreshAuth() {
	s.freshMu.Lock()
	s.freshAuth = make(map[string]time.Time)
	s.freshMu.Unlock()
}

// acceptAssertedCredential applies the checks shared by login and reauth to a
// credential go-webauthn has just validated: clone warning, still-active
// passkey, persisted sign count, and a matching owner credential.
func (s *OwnerAuthService) acceptAssertedCredential(ctx context.Context, src string, cred *webauthn.Credential) (device.PasskeyRecord, error) {
	fail := func(msg string) (device.PasskeyRecord, error) {
		_, err := s.failPasskeyLogin(ctx, src, msg)
		return device.PasskeyRecord{}, err
	}
	if cred.Authenticator.CloneWarning {
		return fail("passkey authenticator sign count anomaly detected")
	}
	credID := base64.RawURLEncoding.EncodeToString(cred.ID)
	pkRec, err := s.device.GetPasskeyByCredentialID(ctx, credID)
	if err != nil {
		return fail("passkey is revoked or invalidated")
	}
	updatedJSON, err := json.Marshal(cred)
	if err != nil {
		return device.PasskeyRecord{}, errs.Wrap(errs.CodeInternal, "marshal updated passkey", err)
	}
	if err := s.device.UpdatePasskeyCredential(ctx, pkRec.ID, updatedJSON); err != nil {
		return device.PasskeyRecord{}, mapDeviceTokenErr(err)
	}
	ownerHash, err := s.device.OwnerCredentialHash(ctx)
	if err != nil || ownerHash == "" || ownerHash != pkRec.OwnerCredHash {
		return fail("owner credential changed")
	}
	return pkRec, nil
}

// FinishLogin verifies a discoverable WebAuthn assertion response, updates
// credential signCount, rejects cloned authenticators, and issues a rotated
// HttpOnly/Secure/SameSite=Strict session cookie (M-R-21, M-R-25).
func (s *OwnerAuthService) FinishLogin(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	ceremonyID string,
	parsed *protocol.ParsedCredentialAssertionData,
) (device.OwnerSessionRecord, error) {
	src := s.ClientIP(r)
	if parsed == nil {
		return device.OwnerSessionRecord{}, errs.New(errs.CodeInvalidArgument, "missing credential assertion payload")
	}
	ceremony, ok := s.takeCeremony(ceremonyID, "login")
	if !ok {
		return s.failPasskeyLogin(ctx, src, "invalid or expired passkey login ceremony")
	}
	user, err := s.loadOwnerUser(ctx)
	if err != nil {
		return device.OwnerSessionRecord{}, err
	}
	if len(user.creds) == 0 {
		return s.failPasskeyLogin(ctx, src, "no active passkeys are registered")
	}
	_, cred, err := s.wa.ValidatePasskeyLogin(func(_, userHandle []byte) (webauthn.User, error) {
		if string(userHandle) != ownerUserHandle {
			return nil, fmt.Errorf("unknown user handle")
		}
		return user, nil
	}, *ceremony.data, parsed)
	if err != nil {
		return s.failPasskeyLogin(ctx, src, "passkey verification failed")
	}
	pkRec, err := s.acceptAssertedCredential(ctx, src, cred)
	if err != nil {
		return device.OwnerSessionRecord{}, err
	}
	ownerHash, err := s.device.OwnerCredentialHash(ctx)
	if err != nil {
		return device.OwnerSessionRecord{}, errs.Wrap(errs.CodeInternal, "read owner credential hash", err)
	}
	sess, err := s.issueRotatedSessionCookie(ctx, w, r, ownerHash, pkRec.ID)
	if err != nil {
		return device.OwnerSessionRecord{}, err
	}
	s.markFresh(sess.ID)
	RecordAudit(ctx, s.device, AuditEvent{
		Subject:     "owner",
		OpName:      "passkey.login",
		OutcomeCode: "ok",
	})
	return sess, nil
}

func (s *OwnerAuthService) failPasskeyLogin(ctx context.Context, src, msg string) (device.OwnerSessionRecord, error) {
	RecordAuthFailureAudit(ctx, s.device, src, "passkey_login_failed")
	if s.rateLimiter != nil {
		if allowed, retryAfter := s.rateLimiter.RecordAuthFailure(src); !allowed {
			return device.OwnerSessionRecord{}, errs.New(errs.CodeRateLimited, "too many authentication failures").
				WithDetail("retryAfter", retryAfter)
		}
	}
	return device.OwnerSessionRecord{}, errs.New(errs.CodeUnauthenticated, msg)
}

// AuthenticateSession verifies the HttpOnly session cookie on r against device.db
// and returns both the session record and its SHA-256 hash for revocation tracking.
func (s *OwnerAuthService) AuthenticateSession(r *http.Request) (device.OwnerSessionRecord, string, error) {
	if r == nil {
		return device.OwnerSessionRecord{}, "", errs.New(errs.CodeUnauthenticated, "missing request")
	}
	c, err := r.Cookie(s.cookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return device.OwnerSessionRecord{}, "", errs.New(errs.CodeUnauthenticated, "owner session cookie required")
	}
	hash := device.HashToken(strings.TrimSpace(c.Value))
	rec, err := s.device.LookupOwnerSession(r.Context(), hash)
	if err != nil {
		return device.OwnerSessionRecord{}, "", errs.New(errs.CodeUnauthenticated, "owner session is invalid, expired, or revoked")
	}
	return rec, hash, nil
}

// Device returns the underlying device.Store.
func (s *OwnerAuthService) Device() *device.Store {
	return s.device
}

// Revocations returns the RevocationHub associated with this service.
func (s *OwnerAuthService) Revocations() *RevocationHub {
	return s.revocations
}

// Logout revokes the current owner session cookie in device.db and clears it on w.
// A storage failure is returned (the cookie is still cleared and live streams cancelled).
func (s *OwnerAuthService) Logout(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	var revokeErr error
	if c, err := r.Cookie(s.cookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		hash := device.HashToken(strings.TrimSpace(c.Value))
		if err := s.device.RevokeOwnerSession(ctx, hash); err != nil {
			revokeErr = fmt.Errorf("revoke owner session: %w", err)
		}
		if s.revocations != nil {
			s.revocations.CancelSession(hash)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteStrictMode,
	})
	return revokeErr
}

func (s *OwnerAuthService) issueRotatedSessionCookie(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	ownerCredHash string,
	passkeyID string,
) (device.OwnerSessionRecord, error) {
	var oldHash string
	if r != nil {
		if c, err := r.Cookie(s.cookieName); err == nil && strings.TrimSpace(c.Value) != "" {
			oldHash = device.HashToken(strings.TrimSpace(c.Value))
		}
	}
	rawSession, err := device.GenerateOpaqueToken(device.OwnerSessionPrefix)
	if err != nil {
		return device.OwnerSessionRecord{}, errs.Wrap(errs.CodeInternal, "generate session token", err)
	}
	newHash := device.HashToken(rawSession)
	expiresAt := s.now().Add(s.sessionTTL).UnixMilli()
	rec, err := s.device.RotateOwnerSession(ctx, oldHash, newHash, ownerCredHash, passkeyID, expiresAt)
	if err != nil {
		return device.OwnerSessionRecord{}, mapDeviceTokenErr(err)
	}
	if oldHash != "" && s.revocations != nil {
		s.revocations.CancelSession(oldHash)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName,
		Value:    rawSession,
		Path:     "/",
		Expires:  time.UnixMilli(expiresAt),
		MaxAge:   int(s.sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteStrictMode,
	})
	return rec, nil
}

// CheckCSRF enforces M-R-25 CSRF defense using Go stdlib http.NewCrossOriginProtection
// combined with explicit Sec-Fetch-Site and Origin validation (including rejecting
// Origin: null and cross-site sensitive reads).
func (s *OwnerAuthService) CheckCSRF(r *http.Request, sensitiveRead bool) error {
	if err := s.cop.Check(r); err != nil {
		return errs.Wrap(errs.CodePolicyDenied, "cross-origin request rejected", err)
	}
	return CheckOriginAndFetchSite(r, s.publicOrigin, sensitiveRead)
}

// CheckOriginAndFetchSite validates Origin and Sec-Fetch-Site headers against expectedOrigin.
// It rejects Origin: null, mismatched Origin headers, and cross-site Sec-Fetch-Site headers
// on state-changing requests and sensitive reads (M-R-25).
func CheckOriginAndFetchSite(r *http.Request, expectedOrigin string, sensitiveRead bool) error {
	if r == nil {
		return errs.New(errs.CodePolicyDenied, "missing request")
	}
	exp := strings.ToLower(strings.TrimSpace(expectedOrigin))
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if strings.EqualFold(origin, "null") {
			return errs.New(errs.CodePolicyDenied, "Origin: null is rejected")
		}
		if exp != "" && !strings.EqualFold(strings.TrimRight(origin, "/"), strings.TrimRight(exp, "/")) {
			return errs.New(errs.CodePolicyDenied, "cross-origin request is not allowed")
		}
	}

	isSafe := r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
	if !isSafe || sensitiveRead {
		sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
		if sfs != "" && sfs != "same-origin" && sfs != "none" {
			return errs.New(errs.CodePolicyDenied, "cross-site browser request rejected")
		}
	}
	return nil
}

func (s *OwnerAuthService) loadOwnerUser(ctx context.Context) (*ownerWebAuthnUser, error) {
	pks, err := s.device.ListPasskeys(ctx, false)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "load owner passkeys", err)
	}
	creds := make([]webauthn.Credential, 0, len(pks))
	for _, pk := range pks {
		var c webauthn.Credential
		if err := json.Unmarshal(pk.CredentialJSON, &c); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, fmt.Sprintf("corrupt passkey credential %s", pk.ID), err)
		}
		creds = append(creds, c)
	}
	return &ownerWebAuthnUser{creds: creds}, nil
}

func (s *OwnerAuthService) storeCeremony(c pendingCeremony) (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errs.Wrap(errs.CodeInternal, "generate ceremony id", err)
	}
	id := base64.RawURLEncoding.EncodeToString(raw[:])
	now := s.now()

	s.ceremonyMu.Lock()
	defer s.ceremonyMu.Unlock()
	target := s.loginCeremonies
	if c.kind != "login" {
		target = s.regCeremonies
	}
	for k, existing := range target {
		if now.After(existing.expiresAt) {
			delete(target, k)
		}
	}
	// A single source may hold only a few pending login ceremonies: it evicts
	// its own oldest first, so an unauthenticated flood cannot push the owner's
	// ceremony out of the table.
	if c.kind == "login" && c.src != "" {
		evictOldestLocked(target, func(e pendingCeremony) bool { return e.src == c.src }, maxPendingLoginsPerSource)
	}
	if len(target) >= maxPendingCeremonies {
		// Table full: drop the oldest ceremony of the busiest source.
		perSrc := make(map[string]int, len(target))
		busiest, most := "", 0
		for _, e := range target {
			perSrc[e.src]++
			if perSrc[e.src] > most {
				busiest, most = e.src, perSrc[e.src]
			}
		}
		evictOldestLocked(target, func(e pendingCeremony) bool { return e.src == busiest }, most)
	}
	target[id] = c
	return id, nil
}

// evictOldestLocked deletes the oldest entries matching pred until fewer than
// limit remain (so one more can be added). ceremonyMu must be held.
func evictOldestLocked(m map[string]pendingCeremony, pred func(pendingCeremony) bool, limit int) {
	for {
		n := 0
		var oldestKey string
		var oldestExp time.Time
		for k, e := range m {
			if !pred(e) {
				continue
			}
			n++
			if oldestKey == "" || e.expiresAt.Before(oldestExp) {
				oldestKey, oldestExp = k, e.expiresAt
			}
		}
		if n < limit || oldestKey == "" {
			return
		}
		delete(m, oldestKey)
	}
}

func (s *OwnerAuthService) takeCeremony(id, kind string) (pendingCeremony, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return pendingCeremony{}, false
	}
	now := s.now()
	s.ceremonyMu.Lock()
	defer s.ceremonyMu.Unlock()
	target := s.loginCeremonies
	if kind != "login" {
		target = s.regCeremonies
	}
	c, ok := target[id]
	if !ok {
		return pendingCeremony{}, false
	}
	delete(target, id)
	if c.kind != kind || now.After(c.expiresAt) {
		return pendingCeremony{}, false
	}
	return c, true
}

func (s *OwnerAuthService) clearAllCeremonies() {
	s.ceremonyMu.Lock()
	s.regCeremonies = make(map[string]pendingCeremony)
	s.loginCeremonies = make(map[string]pendingCeremony)
	s.ceremonyMu.Unlock()
}

type ownerWebAuthnUser struct {
	creds []webauthn.Credential
}

func (u *ownerWebAuthnUser) WebAuthnID() []byte                         { return []byte(ownerUserHandle) }
func (u *ownerWebAuthnUser) WebAuthnName() string                       { return "owner" }
func (u *ownerWebAuthnUser) WebAuthnDisplayName() string                { return "Armari Owner" }
func (u *ownerWebAuthnUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/time/rate"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/authn"
)

const (
	// DefaultAuthCodeTTL is the single-use authorization code lifetime.
	DefaultAuthCodeTTL = 60 * time.Second
	// DefaultAccessTokenTTL is the opaque OAuth access token lifetime.
	DefaultAccessTokenTTL = 15 * time.Minute
	// DefaultRefreshTokenTTL is the opaque OAuth refresh token lifetime.
	DefaultRefreshTokenTTL = 30 * 24 * time.Hour
	// DefaultRefreshFamilyMaxAge is the absolute lifetime of a refresh grant
	// family from its first code redemption (RFC 9700 §4.14.2; matches the PAT
	// default of 90 days). Rotation never extends a family past it.
	DefaultRefreshFamilyMaxAge = 90 * 24 * time.Hour
	// DefaultConsentTTL bounds pending HTML consent CSRF nonces.
	DefaultConsentTTL = 5 * time.Minute
	// DefaultCIMDCacheTTL bounds cached Client ID Metadata Documents.
	DefaultCIMDCacheTTL = 15 * time.Minute
	// maxCIMDBytes caps fetched CIMD JSON metadata responses.
	maxCIMDBytes = 64 << 10
	// maxPendingConsents bounds in-memory consent nonces.
	maxPendingConsents = 256

	scopeOfflineAccess = "offline_access"
)

// Config configures the built-in single-owner OAuth 2.1 Authorization Server (M-R-17).
// Device store, RateLimiter, RevocationHub, and default PublicURL are derived
// directly from Tokens and OwnerAuth so components cannot drift out of sync.
type Config struct {
	Tokens    *authn.TokenManager
	OwnerAuth *authn.OwnerAuthService
	// PublicURL optionally overrides OwnerAuth.PublicOrigin() (must match root URL rules).
	PublicURL string
	// SourceURL specifies the Corresponding Source URL offered under AGPL §13.
	SourceURL string

	// DefaultLibraryID binds root/mcp/api resources to this library ID when
	// ResourceResolver is nil.
	DefaultLibraryID string

	// ResourceResolver maps an incoming RFC 8707 resource parameter to its target
	// (libraryID, canonicalResource, ok). When nil, DefaultLibraryID handles
	// <PublicURL>, <PublicURL>/mcp, and <PublicURL>/api/v1.
	ResourceResolver func(ctx context.Context, resource string) (libraryID string, canonicalResource string, ok bool)

	// EnableCIMD controls Client ID Metadata Document resolution (M-R-20).
	// Defaults to true when nil; automatically suppressed in no_upstream/offline mode.
	EnableCIMD *bool

	// EnableDCR controls Dynamic Client Registration at POST /oauth/register (M-R-20).
	// Defaults to false (disabled).
	EnableDCR bool

	// CIMDHTTPClient optionally overrides the HTTP client used to fetch CIMD
	// documents (e.g. for httptest with custom TLS certs).
	CIMDHTTPClient *http.Client
	// AllowLoopbackCIMDForTest skips SSRF private-IP blocking for CIMD URLs in tests.
	AllowLoopbackCIMDForTest bool

	// LoginRedirectURL is where unauthenticated GET /oauth/authorize requests redirect.
	// Defaults to "/auth/login".
	LoginRedirectURL string

	AuthCodeTTL     time.Duration
	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration
	// RefreshFamilyMaxAge caps how long a grant can keep rotating refresh
	// tokens; zero selects DefaultRefreshFamilyMaxAge.
	RefreshFamilyMaxAge time.Duration
	ConsentTTL          time.Duration
	Now                 func() time.Time
}

type pendingConsent struct {
	ownerSessionID string
	clientID       string
	clientKind     device.OAuthClientKind
	clientName     string
	libraryID      string
	redirectURI    string
	resource       string
	scopes         []string
	wantRefresh    bool
	codeChallenge  string
	state          string
	expiresAt      time.Time
}

// Server implements Armari's built-in single-owner OAuth 2.1 Authorization Server.
type Server struct {
	device        *device.Store
	tokens        *authn.TokenManager
	ownerAuth     *authn.OwnerAuthService
	publicURL     string
	sourceURL     string
	rateLimiter   *authn.RateLimiter
	revocations   *authn.RevocationHub
	defaultLibID  string
	resResolver   func(ctx context.Context, resource string) (string, string, bool)
	enableCIMD    bool
	enableDCR     bool
	cimdClient    *http.Client
	allowLoopCIMD bool
	loginURL      string
	authCodeTTL   time.Duration
	accessTTL     time.Duration
	refreshTTL    time.Duration
	familyMaxAge  time.Duration
	consentTTL    time.Duration
	now           func() time.Time

	consentMu sync.Mutex
	consents  map[string]pendingConsent
}

// NewServer constructs a built-in OAuth 2.1 Authorization Server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Tokens == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "oauth: token manager is required")
	}
	if cfg.OwnerAuth == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "oauth: owner auth service is required")
	}
	devStore := cfg.Tokens.Device()
	if devStore == nil || cfg.OwnerAuth.Device() != devStore {
		return nil, errs.New(errs.CodeInvalidArgument, "oauth: token manager and owner auth must share the same device store")
	}
	rawPub := strings.TrimSpace(cfg.PublicURL)
	if rawPub == "" {
		rawPub = cfg.OwnerAuth.PublicOrigin()
	}
	pubNorm, ok := authn.NormalizeResourceURI(rawPub)
	if !ok {
		return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("oauth: invalid PublicURL %q", rawPub))
	}
	enableCIMD := true
	if cfg.EnableCIMD != nil {
		enableCIMD = *cfg.EnableCIMD
	}
	authCodeTTL := cfg.AuthCodeTTL
	if authCodeTTL <= 0 {
		authCodeTTL = DefaultAuthCodeTTL
	}
	accessTTL := cfg.AccessTokenTTL
	if accessTTL <= 0 {
		accessTTL = DefaultAccessTokenTTL
	}
	refreshTTL := cfg.RefreshTokenTTL
	if refreshTTL <= 0 {
		refreshTTL = DefaultRefreshTokenTTL
	}
	familyMaxAge := cfg.RefreshFamilyMaxAge
	if familyMaxAge <= 0 {
		familyMaxAge = DefaultRefreshFamilyMaxAge
	}
	consentTTL := cfg.ConsentTTL
	if consentTTL <= 0 {
		consentTTL = DefaultConsentTTL
	}
	loginURL := strings.TrimSpace(cfg.LoginRedirectURL)
	if loginURL == "" {
		loginURL = "/auth/login"
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	cimdClient := cfg.CIMDHTTPClient
	if cimdClient == nil {
		cimdClient = newSSRFProtectedCIMDClient(cfg.AllowLoopbackCIMDForTest)
	}

	sourceURL := strings.TrimSpace(cfg.SourceURL)
	if sourceURL == "" {
		sourceURL = config.DefaultSourceURL
	}

	s := &Server{
		device:        devStore,
		tokens:        cfg.Tokens,
		ownerAuth:     cfg.OwnerAuth,
		publicURL:     pubNorm,
		sourceURL:     sourceURL,
		rateLimiter:   cfg.Tokens.RateLimiter(),
		revocations:   cfg.Tokens.Revocations(),
		defaultLibID:  strings.TrimSpace(cfg.DefaultLibraryID),
		resResolver:   cfg.ResourceResolver,
		enableCIMD:    enableCIMD,
		enableDCR:     cfg.EnableDCR,
		cimdClient:    cimdClient,
		allowLoopCIMD: cfg.AllowLoopbackCIMDForTest,
		loginURL:      loginURL,
		authCodeTTL:   authCodeTTL,
		accessTTL:     accessTTL,
		refreshTTL:    refreshTTL,
		familyMaxAge:  familyMaxAge,
		consentTTL:    consentTTL,
		now:           nowFn,
		consents:      make(map[string]pendingConsent),
	}
	return s, nil
}

// Issuer returns the canonical OAuth 2.1 issuer URL.
func (s *Server) Issuer() string {
	return s.publicURL
}

// RegisterRoutes mounts all OAuth 2.1 metadata, authorization, token,
// revocation, and registration endpoints onto mux.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/{path...}", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /oauth/authorize", s.handleAuthorizeGet)
	mux.HandleFunc("POST /oauth/authorize", s.handleAuthorizePost)
	mux.HandleFunc("POST /oauth/token", s.handleToken)
	mux.HandleFunc("POST /oauth/revoke", s.handleRevoke)
	mux.HandleFunc("POST /oauth/register", s.handleRegister)
}

// Handler returns a standalone http.Handler serving all OAuth 2.1 endpoints.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	return mux
}

// RegisterPreregisteredClient registers a local preregistered OAuth client in device.db.
// If secret is non-empty, only its SHA-256 hash is stored.
func (s *Server) RegisterPreregisteredClient(ctx context.Context, clientID, name string, redirectURIs []string, secret string) (device.OAuthClientRecord, error) {
	for _, ruri := range redirectURIs {
		if err := device.ValidateOAuthRedirectURI(ruri); err != nil {
			return device.OAuthClientRecord{}, err
		}
	}
	authMethod := "none"
	secretHash := ""
	if strings.TrimSpace(secret) != "" {
		authMethod = "client_secret_post"
		secretHash = device.HashToken(secret)
	}
	return s.device.UpsertOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:                clientID,
		Kind:                    device.OAuthClientPreregistered,
		Name:                    name,
		RedirectURIs:            redirectURIs,
		SecretHash:              secretHash,
		TokenEndpointAuthMethod: authMethod,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		Scopes:                  s.tokens.Policy().AllowedScopes(),
	})
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	scopes := append([]string(nil), s.tokens.Policy().AllowedScopes()...)
	scopes = append(scopes, scopeOfflineAccess)

	cimdSupported := s.enableCIMD && !s.isCIMDBlockedByNetworkMode(r.Context(), s.defaultLibID)
	type authServerMetadata struct {
		Issuer                                     string   `json:"issuer"`
		AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
		TokenEndpoint                              string   `json:"token_endpoint"`
		RegistrationEndpoint                       string   `json:"registration_endpoint,omitempty"`
		RevocationEndpoint                         string   `json:"revocation_endpoint"`
		ScopesSupported                            []string `json:"scopes_supported"`
		ResponseTypesSupported                     []string `json:"response_types_supported"`
		GrantTypesSupported                        []string `json:"grant_types_supported"`
		TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
		RevocationEndpointAuthMethodsSupported     []string `json:"revocation_endpoint_auth_methods_supported"`
		CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
		ClientIDMetadataDocumentSupported          bool     `json:"client_id_metadata_document_supported,omitempty"`
		AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
	}
	meta := authServerMetadata{
		Issuer:                                     s.publicURL,
		AuthorizationEndpoint:                      s.publicURL + "/oauth/authorize",
		TokenEndpoint:                              s.publicURL + "/oauth/token",
		RevocationEndpoint:                         s.publicURL + "/oauth/revoke",
		ScopesSupported:                            scopes,
		ResponseTypesSupported:                     []string{"code"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:          []string{"none", "client_secret_post", "client_secret_basic"},
		RevocationEndpointAuthMethodsSupported:     []string{"none", "client_secret_post", "client_secret_basic"},
		CodeChallengeMethodsSupported:              []string{"S256"},
		ClientIDMetadataDocumentSupported:          cimdSupported,
		AuthorizationResponseIssParameterSupported: true,
	}
	if s.enableDCR {
		meta.RegistrationEndpoint = s.publicURL + "/oauth/register"
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	sub := strings.Trim(strings.TrimSpace(r.PathValue("path")), "/")
	resource := s.publicURL
	switch sub {
	case "":
	case "mcp", "api/v1":
		resource = s.publicURL + "/" + sub
	default:
		// Only resources a Resource Server endpoint actually accepts are advertised.
		writeOAuthJSONError(w, http.StatusNotFound, "not_found", "unknown protected resource")
		return
	}
	meta := oauthex.ProtectedResourceMetadata{
		Resource:               resource,
		AuthorizationServers:   []string{s.publicURL},
		ScopesSupported:        s.tokens.Policy().AllowedScopes(),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Armari",
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	setConsentSecurityHeaders(w)
	q := r.URL.Query()
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	responseType := strings.TrimSpace(q.Get("response_type"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	codeChallengeMethod := strings.TrimSpace(q.Get("code_challenge_method"))
	resourceRaw := strings.TrimSpace(q.Get("resource"))
	scopeRaw := strings.TrimSpace(q.Get("scope"))
	state := q.Get("state")

	// Resolve target resource & library (local DB only, no outbound requests).
	libID, canonicalResource, resOK := s.resolveResource(r.Context(), resourceRaw)
	if !resOK {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_target", "resource parameter is missing or does not match an allowed Armari resource")
		return
	}
	lib, err := s.device.GetLibrary(r.Context(), libID)
	if err != nil || lib.NetworkMode == device.NetworkOffline {
		writeOAuthJSONError(w, http.StatusForbidden, "access_denied", "target library is offline or unavailable for remote access")
		return
	}

	// Authenticate the owner BEFORE resolving any external CIMD client_id so
	// unauthenticated callers can never trigger outbound SSRF or oauth_clients writes.
	sess, _, err := s.ownerAuth.AuthenticateSession(r)
	if err != nil {
		if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") {
			writeOAuthJSONError(w, http.StatusUnauthorized, "login_required", "owner login required")
			return
		}
		http.Redirect(w, r, s.loginURL+"?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}

	// Validate client_id and exact redirect_uri BEFORE redirecting any error.
	client, status, err := s.resolveClient(r.Context(), clientID, lib.NetworkMode, s.ownerAuth.ClientIP(r))
	if err != nil {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "5")
			writeOAuthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many client metadata fetches; retry shortly")
			return
		}
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_client", clientErrorText(err))
		return
	}
	if !redirectURIMatches(client.RedirectURIs, redirectURI) {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_request", "redirect_uri does not match registered client redirect URIs")
		return
	}

	if responseType != "code" {
		s.redirectAuthError(w, r, redirectURI, "unsupported_response_type", "only response_type=code is supported", state)
		return
	}
	if codeChallenge == "" || codeChallengeMethod != "S256" {
		s.redirectAuthError(w, r, redirectURI, "invalid_request", "PKCE with code_challenge_method=S256 is required", state)
		return
	}

	businessScopes, wantRefresh, err := s.validateRequestedScopesForClient(scopeRaw, client)
	if err != nil {
		s.redirectAuthError(w, r, redirectURI, "invalid_scope", err.Error(), state)
		return
	}

	consentToken, err := s.storeConsent(pendingConsent{
		ownerSessionID: sess.ID,
		clientID:       client.ClientID,
		clientKind:     client.Kind,
		clientName:     client.Name,
		libraryID:      libID,
		redirectURI:    redirectURI,
		resource:       canonicalResource,
		scopes:         businessScopes,
		wantRefresh:    wantRefresh,
		codeChallenge:  codeChallenge,
		state:          state,
		expiresAt:      s.now().Add(s.consentTTL),
	})
	if err != nil {
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "failed to create consent state")
		return
	}

	displayScopes := append([]string(nil), businessScopes...)
	if wantRefresh {
		displayScopes = append(displayScopes, scopeOfflineAccess)
	}
	view := buildConsentView(pickConsentLocale(r.Header.Get("Accept-Language")), client, redirectURI)
	view.NeedPasskey = needsFreshPasskey(client.Kind) && !s.ownerAuth.FreshPasskeyAuth(sess.ID, 0)
	view.Resource = canonicalResource
	view.Scopes = strings.Join(displayScopes, " ")
	view.Token = consentToken
	view.SourceURL = s.sourceURL
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = consentTmpl.Execute(w, view)
}

func (s *Server) handleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	setConsentSecurityHeaders(w)
	if err := s.ownerAuth.CheckCSRF(r, false); err != nil {
		writeOAuthJSONError(w, http.StatusForbidden, "access_denied", "cross-origin consent submission rejected")
		return
	}
	sess, _, err := s.ownerAuth.AuthenticateSession(r)
	if err != nil {
		writeOAuthJSONError(w, http.StatusUnauthorized, "login_required", "owner login required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}
	consentToken := strings.TrimSpace(r.PostFormValue("consent_token"))
	decision := strings.TrimSpace(r.PostFormValue("decision"))

	pending, ok := s.takeConsent(consentToken)
	if !ok || pending.ownerSessionID != sess.ID {
		writeOAuthJSONError(w, http.StatusForbidden, "invalid_request", "invalid or expired consent token")
		return
	}
	if decision != "approve" {
		s.redirectAuthError(w, r, pending.redirectURI, "access_denied", "owner denied authorization", pending.state)
		return
	}
	// Clients that are not preregistered need a fresh passkey assertion (H2).
	// Keep the nonce usable so the owner can verify and press Approve again.
	if needsFreshPasskey(pending.clientKind) && !s.ownerAuth.FreshPasskeyAuth(sess.ID, 0) {
		s.restoreConsent(consentToken, pending)
		writeOAuthJSONError(w, http.StatusForbidden, "access_denied", "fresh passkey verification is required to approve this client")
		return
	}

	// Re-check library network mode at consent approval time.
	lib, err := s.device.GetLibrary(r.Context(), pending.libraryID)
	if err != nil || lib.NetworkMode == device.NetworkOffline {
		s.redirectAuthError(w, r, pending.redirectURI, "access_denied", "target library is offline", pending.state)
		return
	}

	code, err := device.GenerateOpaqueToken(device.OAuthCodePrefix)
	if err != nil {
		s.redirectAuthError(w, r, pending.redirectURI, "server_error", "failed to generate authorization code", pending.state)
		return
	}
	famUUID, err := uuid.NewV7()
	if err != nil {
		s.redirectAuthError(w, r, pending.redirectURI, "server_error", "failed to generate grant family", pending.state)
		return
	}
	if err := s.device.StoreOAuthAuthCode(r.Context(), device.OAuthAuthCodeInput{
		CodeHash:            device.HashToken(code),
		ClientID:            pending.clientID,
		LibraryID:           pending.libraryID,
		RedirectURI:         pending.redirectURI,
		Resource:            pending.resource,
		Scopes:              pending.scopes,
		WantRefresh:         pending.wantRefresh,
		CodeChallenge:       pending.codeChallenge,
		CodeChallengeMethod: "S256",
		FamilyID:            famUUID.String(),
		ExpiresAt:           s.now().Add(s.authCodeTTL).UnixMilli(),
	}); err != nil {
		s.redirectAuthError(w, r, pending.redirectURI, "server_error", "failed to persist authorization code", pending.state)
		return
	}

	authn.RecordAudit(r.Context(), s.device, authn.AuditEvent{
		LibraryID:   pending.libraryID,
		Subject:     "owner",
		ClientID:    pending.clientID,
		OpName:      "oauth.authorize",
		OutcomeCode: "ok",
	})

	u, _ := url.Parse(pending.redirectURI)
	vals := u.Query()
	vals.Set("code", code)
	vals.Set("iss", s.publicURL) // RFC 9207 issuer identification
	if pending.state != "" {
		vals.Set("state", pending.state)
	}
	u.RawQuery = vals.Encode()
	navigateTo(w, r, u.String())
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	src := s.ownerAuth.ClientIP(r)

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	grantType := strings.TrimSpace(r.PostFormValue("grant_type"))
	switch grantType {
	case "authorization_code":
		s.handleAuthCodeGrant(w, r, src)
	case "refresh_token":
		s.handleRefreshGrant(w, r, src)
	default:
		writeOAuthJSONError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token grants are supported")
	}
}

func (s *Server) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request, src string) {
	clientID, clientSecret, err := extractClientCredentials(r)
	if err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	code := strings.TrimSpace(r.PostFormValue("code"))
	redirectURI := strings.TrimSpace(r.PostFormValue("redirect_uri"))
	codeVerifier := strings.TrimSpace(r.PostFormValue("code_verifier"))
	resourceRaw := strings.TrimSpace(r.PostFormValue("resource"))

	if clientID == "" || code == "" || redirectURI == "" || codeVerifier == "" {
		s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_request", "client_id, code, redirect_uri, and code_verifier are required")
		return
	}

	client, err := s.device.GetOAuthClient(r.Context(), clientID)
	if err != nil || client.RevokedAt != nil || !verifyClientAuth(client, clientSecret) {
		s.failTokenEndpoint(r.Context(), w, src, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	// Consume the code and store the tokens in ONE transaction (L1): a replay
	// racing with this redemption can never find the code used but its tokens
	// not yet stored.
	type mintFailure struct {
		status  int
		errCode string
		desc    string
		offline bool
	}
	var failure *mintFailure
	var access, refresh string
	var granted []string
	res, err := s.device.ExchangeOAuthAuthCode(r.Context(), device.ExchangeOAuthCodeInput{
		CodeHash: device.HashToken(code),
		Mint: func(rec device.OAuthAuthCodeRecord) ([]device.StoreTokenInput, error) {
			fail := func(status int, errCode, desc string) ([]device.StoreTokenInput, error) {
				failure = &mintFailure{status: status, errCode: errCode, desc: desc}
				return nil, errors.New(desc)
			}
			if rec.ClientID != clientID || rec.RedirectURI != redirectURI {
				return fail(http.StatusBadRequest, "invalid_grant", "authorization code binding mismatch")
			}
			if !verifyPKCES256(codeVerifier, rec.CodeChallenge) {
				return fail(http.StatusBadRequest, "invalid_grant", "PKCE S256 verification failed")
			}
			// RFC 8707 resource check at token endpoint.
			if resourceRaw != "" {
				normRes, ok := authn.NormalizeResourceURI(resourceRaw)
				if !ok || normRes != rec.Resource {
					return fail(http.StatusBadRequest, "invalid_target", "resource parameter does not match authorized resource")
				}
			}
			lib, lErr := s.device.GetLibrary(r.Context(), rec.LibraryID)
			if lErr != nil || lib.NetworkMode == device.NetworkOffline {
				failure = &mintFailure{status: http.StatusForbidden, errCode: "access_denied", desc: "target library is offline", offline: true}
				return nil, errors.New("target library is offline")
			}
			granted = intersectScopes(rec.Scopes, client.Scopes)
			if len(granted) == 0 {
				return fail(http.StatusBadRequest, "invalid_scope", "no authorized scopes remain permitted for client")
			}
			var genErr error
			if access, genErr = device.GenerateOpaqueToken(device.OAuthAccessPrefix); genErr != nil {
				return nil, genErr
			}
			now := s.now()
			inputs := []device.StoreTokenInput{{
				Kind:      device.TokenKindOAuthAccess,
				LibraryID: rec.LibraryID,
				Label:     client.Name,
				TokenHash: device.HashToken(access),
				Scopes:    granted,
				ClientID:  rec.ClientID,
				Resource:  rec.Resource,
				FamilyID:  rec.FamilyID,
				ExpiresAt: now.Add(s.accessTTL).UnixMilli(),
			}}
			// Only mint a refresh token when offline_access was requested and approved.
			if rec.WantRefresh {
				if refresh, genErr = device.GenerateOpaqueToken(device.OAuthRefreshPrefix); genErr != nil {
					return nil, genErr
				}
				inputs = append(inputs, device.StoreTokenInput{
					Kind:      device.TokenKindOAuthRefresh,
					LibraryID: rec.LibraryID,
					Label:     client.Name,
					TokenHash: device.HashToken(refresh),
					Scopes:    granted,
					ClientID:  rec.ClientID,
					Resource:  rec.Resource,
					FamilyID:  rec.FamilyID,
					ExpiresAt: now.Add(minDuration(s.refreshTTL, s.familyMaxAge)).UnixMilli(),
				})
			}
			return inputs, nil
		},
	})
	if err != nil {
		if errors.Is(err, device.ErrTokenReused) && res.Code.FamilyID != "" && s.revocations != nil {
			s.revocations.CancelFamily(res.Code.FamilyID)
		}
		if errors.Is(err, device.ErrTokenReused) || errors.Is(err, device.ErrNotFound) || errors.Is(err, device.ErrTokenExpired) {
			s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_grant", "authorization code is invalid, expired, or already used")
			return
		}
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	if res.MintErr != nil {
		if failure == nil {
			writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
			return
		}
		if failure.offline {
			writeOAuthJSONError(w, failure.status, failure.errCode, failure.desc)
			return
		}
		s.failTokenEndpoint(r.Context(), w, src, failure.status, failure.errCode, failure.desc)
		return
	}
	rec := res.Code
	accessRec := res.Tokens[0]

	respBody := map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   int(s.accessTTL.Seconds()),
		"scope":        strings.Join(granted, " "),
	}
	if refresh != "" {
		respBody["refresh_token"] = refresh
		respBody["scope"] = strings.Join(append(append([]string(nil), granted...), scopeOfflineAccess), " ")
	}

	authn.RecordAudit(r.Context(), s.device, authn.AuditEvent{
		LibraryID:   rec.LibraryID,
		Subject:     authn.RedactedPrincipal(device.TokenKindOAuthAccess, accessRec.ID),
		TokenID:     accessRec.ID,
		ClientID:    rec.ClientID,
		OpName:      "oauth.token",
		OutcomeCode: "ok",
	})

	writeJSON(w, http.StatusOK, respBody)
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func (s *Server) handleRefreshGrant(w http.ResponseWriter, r *http.Request, src string) {
	clientID, clientSecret, err := extractClientCredentials(r)
	if err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	// OAuth 2.1 §4.3.1: always require client identification and authenticate confidential
	// clients before inspecting or rotating the refresh token.
	if clientID == "" {
		s.failTokenEndpoint(r.Context(), w, src, http.StatusUnauthorized, "invalid_client", "client_id is required")
		return
	}
	client, err := s.device.GetOAuthClient(r.Context(), clientID)
	if err != nil || client.RevokedAt != nil || !verifyClientAuth(client, clientSecret) {
		s.failTokenEndpoint(r.Context(), w, src, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	refreshToken := strings.TrimSpace(r.PostFormValue("refresh_token"))
	resourceRaw := strings.TrimSpace(r.PostFormValue("resource"))
	scopeRaw := strings.TrimSpace(r.PostFormValue("scope"))

	if refreshToken == "" || !strings.HasPrefix(refreshToken, device.OAuthRefreshPrefix) {
		s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_grant", "invalid refresh token")
		return
	}

	var expectedRes string
	if resourceRaw != "" {
		norm, ok := authn.NormalizeResourceURI(resourceRaw)
		if !ok {
			s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_target", "invalid resource parameter")
			return
		}
		expectedRes = norm
	}

	var reqScopes []string
	if scopeRaw != "" {
		bs, _, err := s.validateRequestedScopesForClient(scopeRaw, client)
		if err != nil {
			s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_scope", "requested scope is not permitted for this client")
			return
		}
		reqScopes = bs
	}

	// Pre-check bound library network mode before rotating tokens.
	if existing, err := s.device.LookupTokenForRevocation(r.Context(), device.HashToken(refreshToken)); err == nil && existing.ClientID == client.ClientID {
		if lib, lErr := s.device.GetLibrary(r.Context(), existing.LibraryID); lErr == nil && lib.NetworkMode == device.NetworkOffline {
			writeOAuthJSONError(w, http.StatusForbidden, "access_denied", "target library is offline")
			return
		}
	}

	newAccessPlain, err := device.GenerateOpaqueToken(device.OAuthAccessPrefix)
	if err != nil {
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "failed to generate access token")
		return
	}
	newRefreshPlain, err := device.GenerateOpaqueToken(device.OAuthRefreshPrefix)
	if err != nil {
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "failed to generate refresh token")
		return
	}

	now := s.now()
	res, err := s.device.RotateOAuthRefreshToken(r.Context(), device.RotateOAuthRefreshInput{
		RefreshTokenHash:  device.HashToken(refreshToken),
		ExpectedClientID:  client.ClientID,
		ExpectedResource:  expectedRes,
		RequestedScopes:   reqScopes,
		NewAccessHash:     device.HashToken(newAccessPlain),
		NewAccessExpires:  now.Add(s.accessTTL).UnixMilli(),
		NewRefreshHash:    device.HashToken(newRefreshPlain),
		NewRefreshExpires: now.Add(s.refreshTTL).UnixMilli(),
		MaxFamilyAgeMs:    s.familyMaxAge.Milliseconds(),
	})
	if err != nil {
		if errors.Is(err, device.ErrTokenReused) {
			if res.FamilyID != "" && s.revocations != nil {
				s.revocations.CancelFamily(res.FamilyID)
			}
			s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_grant", "refresh token reuse detected; grant family revoked")
			return
		}
		if errors.Is(err, device.ErrTokenExpired) && res.FamilyID != "" {
			// The grant outlived its absolute lifetime: the family was revoked; fresh consent is required.
			if s.revocations != nil {
				s.revocations.CancelFamily(res.FamilyID)
			}
			s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_grant", "grant lifetime exceeded; authorize again")
			return
		}
		if errors.Is(err, device.ErrInvalidArgument) || errors.Is(err, device.ErrScopeDisallowed) {
			oauthErr, desc := "invalid_scope", "requested scope is not permitted for this grant"
			if strings.Contains(err.Error(), "resource mismatch") {
				oauthErr, desc = "invalid_target", "resource parameter does not match authorized resource"
			}
			s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, oauthErr, desc)
			return
		}
		s.failTokenEndpoint(r.Context(), w, src, http.StatusBadRequest, "invalid_grant", "refresh token is invalid, expired, or revoked")
		return
	}

	authn.RecordAudit(r.Context(), s.device, authn.AuditEvent{
		LibraryID:   res.AccessToken.LibraryID,
		Subject:     authn.RedactedPrincipal(device.TokenKindOAuthAccess, res.AccessToken.ID),
		TokenID:     res.AccessToken.ID,
		ClientID:    res.AccessToken.ClientID,
		OpName:      "oauth.refresh",
		OutcomeCode: "ok",
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  newAccessPlain,
		"token_type":    "Bearer",
		"expires_in":    int(s.accessTTL.Seconds()),
		"refresh_token": newRefreshPlain,
		"scope":         strings.Join(append(append([]string(nil), res.AccessToken.Scopes...), scopeOfflineAccess), " "),
	})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	src := s.ownerAuth.ClientIP(r)

	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	// Authenticate the client BEFORE checking token existence (RFC 7009 §2.1):
	// prevents token-existence oracles, enforces confidential client auth, and rate-limits failures.
	clientID, clientSecret, err := extractClientCredentials(r)
	if err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if clientID == "" {
		s.failTokenEndpoint(r.Context(), w, src, http.StatusUnauthorized, "invalid_client", "client_id is required")
		return
	}
	client, err := s.device.GetOAuthClient(r.Context(), clientID)
	if err != nil || client.RevokedAt != nil || !verifyClientAuth(client, clientSecret) {
		s.failTokenEndpoint(r.Context(), w, src, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	tok := strings.TrimSpace(r.PostFormValue("token"))
	if tok == "" {
		w.WriteHeader(http.StatusOK)
		return
	}

	rec, err := s.device.LookupTokenForRevocation(r.Context(), device.HashToken(tok))
	if errors.Is(err, device.ErrNotFound) {
		// RFC 7009 §2.2: unknown tokens still return 200 OK.
		w.WriteHeader(http.StatusOK)
		return
	}
	if err != nil {
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "token revocation failed")
		return
	}
	// Restrict /oauth/revoke strictly to OAuth token kinds owned by this client.
	if (rec.Kind != device.TokenKindOAuthAccess && rec.Kind != device.TokenKindOAuthRefresh) || rec.ClientID != client.ClientID {
		w.WriteHeader(http.StatusOK)
		return
	}

	var revokeErr error
	if rec.FamilyID != "" {
		_, revokeErr = s.tokens.RevokeFamily(r.Context(), rec.FamilyID, "oauth_revoked")
	} else {
		revokeErr = s.tokens.RevokeToken(r.Context(), rec.ID, "oauth_revoked")
	}
	if revokeErr != nil {
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "token revocation failed")
		return
	}
	authn.RecordAudit(r.Context(), s.device, authn.AuditEvent{
		LibraryID:   rec.LibraryID,
		Subject:     authn.RedactedPrincipal(rec.Kind, rec.ID),
		TokenID:     rec.ID,
		ClientID:    rec.ClientID,
		OpName:      "oauth.revoke",
		OutcomeCode: "ok",
	})
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.enableDCR {
		// M-R-20: Dynamic Client Registration is disabled by default (M-I-25: 403 policyDenied, no challenge).
		e := errs.New(errs.CodePolicyDenied, "dynamic client registration is disabled")
		writeJSON(w, http.StatusForbidden, map[string]any{"error": e})
		return
	}
	// M-R-20 / M-R-26 / rate-limit DCR registrations per IP.
	if s.rateLimiter != nil {
		if allowed, retryAfter := s.rateLimiter.AllowIPAction("oauth_dcr", s.ownerAuth.ClientIP(r), rate.Limit(1.0/10.0), 5); !allowed {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
			writeOAuthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", "dynamic client registration rate limit exceeded")
			return
		}
	}
	var req oauthex.ClientRegistrationMetadata
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid registration JSON")
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris is required")
		return
	}
	for _, ruri := range req.RedirectURIs {
		if err := device.ValidateOAuthRedirectURI(ruri); err != nil {
			writeOAuthJSONError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	if authMethod != "none" && authMethod != "client_secret_post" && authMethod != "client_secret_basic" {
		writeOAuthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}
	clientID, err := device.GenerateOpaqueToken(device.OAuthClientIDPrefix)
	if err != nil {
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "generate client id")
		return
	}
	var clientSecret, secretHash string
	if authMethod != "none" {
		clientSecret, err = device.GenerateOpaqueToken(device.OAuthClientSecretPrefix)
		if err != nil {
			writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "generate client secret")
			return
		}
		secretHash = device.HashToken(clientSecret)
	}

	rec, err := s.device.UpsertOAuthClient(r.Context(), device.OAuthClientRecord{
		ClientID:                clientID,
		Kind:                    device.OAuthClientDCR,
		Name:                    strings.TrimSpace(req.ClientName),
		RedirectURIs:            req.RedirectURIs,
		SecretHash:              secretHash,
		TokenEndpointAuthMethod: authMethod,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		Scopes:                  s.tokens.Policy().AllowedScopes(),
	})
	if err != nil {
		if errors.Is(err, device.ErrQuotaExceeded) {
			w.Header().Set("Retry-After", "60")
			writeOAuthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", err.Error())
			return
		}
		writeOAuthJSONError(w, http.StatusInternalServerError, "server_error", "store registered client")
		return
	}
	resp := map[string]any{
		"client_id":                  rec.ClientID,
		"client_name":                rec.Name,
		"redirect_uris":              rec.RedirectURIs,
		"token_endpoint_auth_method": rec.TokenEndpointAuthMethod,
		"grant_types":                rec.GrantTypes,
		"response_types":             rec.ResponseTypes,
		"client_id_issued_at":        rec.CreatedAt / 1000,
	}
	if clientSecret != "" {
		resp["client_secret"] = clientSecret
		resp["client_secret_expires_at"] = 0
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) resolveResource(ctx context.Context, raw string) (libraryID, canonical string, ok bool) {
	if s.resResolver != nil {
		return s.resResolver(ctx, raw)
	}
	if s.defaultLibID == "" {
		return "", "", false
	}
	norm, valid := authn.NormalizeResourceURI(raw)
	if !valid {
		return "", "", false
	}
	switch norm {
	case s.publicURL, s.publicURL + "/mcp", s.publicURL + "/api/v1":
		return s.defaultLibID, norm, true
	default:
		return "", "", false
	}
}

var (
	errClientRequired     = errors.New("client_id is required")
	errClientRevoked      = errors.New("OAuth client is revoked")
	errClientUnregistered = errors.New("unregistered client_id")
	errCIMDDisabled       = errors.New("CIMD metadata fetch is disabled in no_upstream or offline mode")
)

func (s *Server) resolveClient(ctx context.Context, clientID string, libMode device.NetworkMode, sourceAddr string) (device.OAuthClientRecord, int, error) {
	id := strings.TrimSpace(clientID)
	if id == "" {
		return device.OAuthClientRecord{}, http.StatusBadRequest, errClientRequired
	}
	if rec, err := s.device.GetOAuthClient(ctx, id); err == nil {
		if rec.RevokedAt != nil {
			return device.OAuthClientRecord{}, http.StatusBadRequest, errClientRevoked
		}
		if rec.Kind != device.OAuthClientCIMD {
			return rec, http.StatusOK, nil
		}
		if rec.CachedUntil != nil && s.now().UnixMilli() < *rec.CachedUntil {
			return rec, http.StatusOK, nil
		}
	}

	if !s.enableCIMD || !isHTTPSClientIDURL(id) {
		return device.OAuthClientRecord{}, http.StatusBadRequest, errClientUnregistered
	}
	if libMode == device.NetworkNoUpstream || libMode == device.NetworkOffline {
		return device.OAuthClientRecord{}, http.StatusBadRequest, errCIMDDisabled
	}
	if s.rateLimiter != nil {
		if allowed, _ := s.rateLimiter.AllowIPAction("cimd_fetch", sourceAddr, rate.Limit(1.0/3.0), 10); !allowed {
			return device.OAuthClientRecord{}, http.StatusTooManyRequests, errors.New("CIMD fetch rate limit exceeded")
		}
	}
	rec, err := s.fetchAndCacheCIMD(ctx, id)
	if err != nil {
		return device.OAuthClientRecord{}, http.StatusBadRequest, err
	}
	return rec, http.StatusOK, nil
}

func intersectScopes(granted, registered []string) []string {
	if len(registered) == 0 {
		return append([]string(nil), granted...)
	}
	out := make([]string, 0, len(granted))
	for _, sc := range granted {
		if slices.Contains(registered, sc) {
			out = append(out, sc)
		}
	}
	return out
}

func (s *Server) validateRequestedScopesForClient(scopeRaw string, client device.OAuthClientRecord) ([]string, bool, error) {
	fields := strings.Fields(scopeRaw)
	if len(fields) == 0 {
		if !s.tokens.Policy().AllowsScope(device.ScopeRead) {
			return nil, false, fmt.Errorf("scope %q is not allowed on remote surface", device.ScopeRead)
		}
		if len(client.Scopes) > 0 && !slices.Contains(client.Scopes, device.ScopeRead) {
			for _, sc := range client.Scopes {
				if device.ValidScope(sc) && s.tokens.Policy().AllowsScope(sc) {
					return []string{sc}, false, nil
				}
			}
			return nil, false, fmt.Errorf("no default scope is permitted for client %q", client.ClientID)
		}
		return []string{device.ScopeRead}, false, nil
	}
	var business []string
	var wantRefresh bool
	seen := make(map[string]bool, len(fields))
	for _, sc := range fields {
		if sc == scopeOfflineAccess {
			wantRefresh = true
			continue
		}
		if sc == "admin" || !device.ValidScope(sc) {
			return nil, false, fmt.Errorf("unsupported scope %q", sc)
		}
		if !s.tokens.Policy().AllowsScope(sc) {
			return nil, false, fmt.Errorf("scope %q is not allowed on remote surface", sc)
		}
		if len(client.Scopes) > 0 && !slices.Contains(client.Scopes, sc) {
			return nil, false, fmt.Errorf("scope %q is not allowed for client %q", sc, client.ClientID)
		}
		if !seen[sc] {
			seen[sc] = true
			business = append(business, sc)
		}
	}
	if len(business) == 0 {
		return nil, false, errors.New("at least one armari business scope is required")
	}
	return business, wantRefresh, nil
}

func (s *Server) storeConsent(c pendingConsent) (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(raw[:])
	now := s.now()

	s.consentMu.Lock()
	defer s.consentMu.Unlock()
	for k, existing := range s.consents {
		if now.After(existing.expiresAt) {
			delete(s.consents, k)
		}
	}
	if len(s.consents) >= maxPendingConsents {
		var oldestKey string
		var oldestExp time.Time
		for k, existing := range s.consents {
			if oldestKey == "" || existing.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = existing.expiresAt
			}
		}
		if oldestKey != "" {
			delete(s.consents, oldestKey)
		}
	}
	s.consents[tok] = c
	return tok, nil
}

func (s *Server) takeConsent(tok string) (pendingConsent, bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return pendingConsent{}, false
	}
	now := s.now()
	s.consentMu.Lock()
	defer s.consentMu.Unlock()
	c, ok := s.consents[tok]
	if !ok {
		return pendingConsent{}, false
	}
	delete(s.consents, tok)
	if now.After(c.expiresAt) {
		return pendingConsent{}, false
	}
	return c, true
}

// redirectAuthError reports an authorization error to the (already validated)
// redirect_uri. From the consent POST it navigates via a 200 page (see
// navigateTo); from the authorize GET a plain 302 is fine.
func (s *Server) redirectAuthError(w http.ResponseWriter, r *http.Request, redirectURI, errCode, desc, state string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeOAuthJSONError(w, http.StatusBadRequest, errCode, desc)
		return
	}
	vals := u.Query()
	vals.Set("error", errCode)
	if desc != "" {
		vals.Set("error_description", desc)
	}
	vals.Set("iss", s.publicURL)
	if state != "" {
		vals.Set("state", state)
	}
	u.RawQuery = vals.Encode()
	if r.Method == http.MethodPost {
		navigateTo(w, r, u.String())
		return
	}
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) failTokenEndpoint(ctx context.Context, w http.ResponseWriter, src string, status int, errCode, desc string) {
	authn.RecordAuthFailureAudit(ctx, s.device, src, "oauth_"+errCode)
	if s.rateLimiter != nil {
		if allowed, retryAfter := s.rateLimiter.RecordAuthFailure(src); !allowed {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
			writeOAuthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many authentication failures")
			return
		}
	}
	writeOAuthJSONError(w, status, errCode, desc)
}

func verifyPKCES256(verifier, expectedChallenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(expectedChallenge)) == 1
}

// extractClientCredentials extracts client_id and client_secret from either HTTP
// Basic Auth or POST form body, strictly rejecting requests that combine both
// mechanisms or supply conflicting client_ids (OAuth 2.1 §3.2.1).
func extractClientCredentials(r *http.Request) (clientID, clientSecret string, err error) {
	bodyID := strings.TrimSpace(r.PostFormValue("client_id"))
	bodySecret := r.PostFormValue("client_secret")
	basicUser, basicPass, hasBasic := r.BasicAuth()
	if hasBasic {
		if du, e := url.QueryUnescape(basicUser); e == nil {
			basicUser = du
		}
		if dp, e := url.QueryUnescape(basicPass); e == nil {
			basicPass = dp
		}
		basicUser = strings.TrimSpace(basicUser)
		if bodySecret != "" {
			return "", "", errors.New("multiple client authentication methods are not allowed")
		}
		if bodyID != "" && bodyID != basicUser {
			return "", "", errors.New("conflicting client_id between Basic auth and request body")
		}
		return basicUser, basicPass, nil
	}
	return bodyID, bodySecret, nil
}

func verifyClientAuth(client device.OAuthClientRecord, presentedSecret string) bool {
	if client.TokenEndpointAuthMethod == "none" && client.SecretHash == "" {
		return presentedSecret == ""
	}
	if client.SecretHash == "" || presentedSecret == "" {
		return false
	}
	gotHash := device.HashToken(presentedSecret)
	return subtle.ConstantTimeCompare([]byte(gotHash), []byte(client.SecretHash)) == 1
}

func setConsentSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	// same-origin, not no-referrer: with no-referrer Chromium sends "Origin: null"
	// on the consent form POST, which CheckOriginAndFetchSite rightly rejects.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
}

// setNavigateHeaders is the header set of the post-consent navigation page. It
// carries no form-action directive: the page has no form, and the navigation it
// performs must not be restricted by one.
func setNavigateHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
}

// restoreConsent puts a taken nonce back (same expiry) after a recoverable refusal.
func (s *Server) restoreConsent(tok string, c pendingConsent) {
	tok = strings.TrimSpace(tok)
	s.consentMu.Lock()
	defer s.consentMu.Unlock()
	if _, exists := s.consents[tok]; !exists && s.now().Before(c.expiresAt) {
		s.consents[tok] = c
	}
}

// redirectURIMatches implements redirect_uri comparison: exact string match,
// except that for an http loopback IP-literal URI (127.0.0.1 or [::1]) the port
// is ignored (RFC 8252 §7.3, OAuth 2.1 §8.4.2) as long as scheme, host, path
// and query are identical.
func redirectURIMatches(registered []string, requested string) bool {
	if slices.Contains(registered, requested) {
		return true
	}
	req, ok := loopbackRedirect(requested)
	if !ok {
		return false
	}
	for _, r := range registered {
		if reg, ok := loopbackRedirect(r); ok && reg.Hostname() == req.Hostname() && reg.Path == req.Path && reg.RawQuery == req.RawQuery {
			return true
		}
	}
	return false
}

func loopbackRedirect(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" {
		return nil, false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.IsLoopback() {
		return nil, false
	}
	return u, true
}

// clientErrorText maps client resolution errors to fixed strings so internal
// details (DNS answers, upstream errors) never reach the response.
func clientErrorText(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errClientRevoked):
		return "OAuth client is revoked"
	case errors.Is(err, errClientUnregistered):
		return "unregistered client_id"
	case errors.Is(err, errCIMDDisabled):
		return "client metadata documents are disabled in this network mode"
	case errors.Is(err, errClientRequired):
		return "client_id is required"
	default:
		return "client metadata could not be retrieved or is invalid"
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthJSONError(w http.ResponseWriter, status int, errCode, desc string) {
	payload := map[string]string{
		"error": errCode,
	}
	if desc != "" {
		payload["error_description"] = desc
	}
	writeJSON(w, status, payload)
}

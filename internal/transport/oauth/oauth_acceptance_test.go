package oauth_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/httpapi"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/mcp/mcptest"
	"github.com/signalridge/armari/internal/transport/oauth"
)

var navMetaRE = regexp.MustCompile(`<meta http-equiv="refresh" content="0;url=([^"]+)"`)

// navigationTarget extracts the redirect target from the post-consent navigation page.
func navigationTarget(t testing.TB, body []byte) string {
	t.Helper()
	m := navMetaRE.FindSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("navigation page has no meta refresh: %s", body)
	}
	return html.UnescapeString(string(m[1]))
}

var consentTokenInputRE = regexp.MustCompile(`<input[^>]*name="consent_token"[^>]*value="([^"]+)"`)

type seededPDFResolver struct {
	seeded *testkit.SeededLibrary
}

func (r seededPDFResolver) ResolvePDF(_ context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error) {
	for _, p := range r.seeded.Papers {
		for _, a := range p.Attachments {
			if a.ID == attachmentID {
				if p.Paper.Private && !caller.CanSeePrivate() {
					return pdfserve.ResolvedAttachment{}, os.ErrNotExist
				}
				return pdfserve.ResolvedAttachment{
					Path:        a.AbsPath,
					ContentType: "application/pdf",
				}, nil
			}
		}
	}
	return pdfserve.ResolvedAttachment{}, os.ErrNotExist
}

type remoteTestStack struct {
	t         *testing.T
	seeded    *testkit.SeededLibrary
	devStore  *device.Store
	libA      device.LibraryBinding
	libB      device.LibraryBinding
	tokens    *authn.TokenManager
	ownerAuth *authn.OwnerAuthService
	oauthSrv  *oauth.Server
	revHub    *authn.RevocationHub
	bus       *event.Bus
	reg       *op.Registry
	tlsSrv    *httptest.Server
	publicURL string
	client    *http.Client
	cookie    *http.Cookie
	passkey   *testkit.SoftPasskey
	signCount uint32
	// noAutoReauth makes approveConsent skip the passkey step, so tests can
	// observe the refusal for unverified clients.
	noAutoReauth bool
}

// ownerPost issues a same-origin POST to the owner auth handlers as the owner session.
func (s *remoteTestStack) ownerPost(path string, body []byte) (*http.Response, []byte) {
	s.t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.publicURL+path, bytes.NewReader(body))
	if err != nil {
		s.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Origin", s.publicURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(s.cookie)
	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// enrollPasskey registers a software passkey for the owner session.
func (s *remoteTestStack) enrollPasskey() {
	s.t.Helper()
	resp, body := s.ownerPost("/auth/passkey/register/begin", nil)
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("register/begin: %d %s", resp.StatusCode, body)
	}
	var out struct {
		CeremonyID string                      `json:"ceremonyId"`
		Options    protocol.CredentialCreation `json:"options"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		s.t.Fatalf("decode register/begin: %v", err)
	}
	u, _ := url.Parse(s.publicURL)
	s.passkey = testkit.NewSoftPasskey(s.t, u.Hostname(), s.publicURL)
	att := s.passkey.CreateAttestationJSON(s.t, out.Options.Response.Challenge)
	resp, body = s.ownerPost("/auth/passkey/register/finish?ceremonyId="+out.CeremonyID+"&label=test", att)
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("register/finish: %d %s", resp.StatusCode, body)
	}
}

// reauth performs a fresh passkey assertion for the owner session.
func (s *remoteTestStack) reauth() error {
	s.t.Helper()
	if s.passkey == nil {
		s.enrollPasskey()
	}
	resp, body := s.ownerPost("/auth/passkey/reauth/begin", nil)
	if resp.StatusCode != http.StatusOK {
		return errs.New(errs.CodeUnauthenticated, "reauth/begin: "+string(body))
	}
	var out struct {
		CeremonyID string                       `json:"ceremonyId"`
		Options    protocol.CredentialAssertion `json:"options"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return err
	}
	s.signCount++
	assertion := s.passkey.CreateAssertionJSON(s.t, out.Options.Response.Challenge, s.signCount)
	resp, body = s.ownerPost("/auth/passkey/reauth/finish?ceremonyId="+out.CeremonyID, assertion)
	if resp.StatusCode != http.StatusOK {
		return errs.New(errs.CodeUnauthenticated, "reauth/finish: "+string(body))
	}
	return nil
}

// stackOpts tweaks newRemoteTestStack.
type stackOpts struct {
	now                 func() time.Time
	authCodeTTL         time.Duration
	consentTTL          time.Duration
	refreshFamilyMaxAge time.Duration
	authFailureBurst    int
}

type stackOpt func(*stackOpts)

func withClock(now func() time.Time) stackOpt { return func(o *stackOpts) { o.now = now } }
func withAuthFailureBurst(n int) stackOpt     { return func(o *stackOpts) { o.authFailureBurst = n } }
func withConsentTTL(d time.Duration) stackOpt { return func(o *stackOpts) { o.consentTTL = d } }
func withFamilyMaxAge(d time.Duration) stackOpt {
	return func(o *stackOpts) { o.refreshFamilyMaxAge = d }
}

func newRemoteTestStack(t *testing.T, libMode device.NetworkMode, enableDCR bool, cimdClient *http.Client, opts ...stackOpt) *remoteTestStack {
	t.Helper()
	var so stackOpts
	for _, o := range opts {
		o(&so)
	}
	nowFn := so.now
	if nowFn == nil {
		nowFn = time.Now
	}
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)

	devDir := t.TempDir()
	devStore, err := device.Open(ctx, devDir, device.Options{Now: nowFn})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	libA, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "lib-a",
		LibraryUUID:   "01950000-0000-7000-8000-000000000201",
		DBPath:        seeded.DB.DBPath(),
		AttachmentDir: seeded.LibraryDir,
		NetworkMode:   libMode,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary A: %v", err)
	}
	libBDir := t.TempDir()
	libB, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "lib-b",
		LibraryUUID:   "01950000-0000-7000-8000-000000000202",
		DBPath:        filepath.Join(libBDir, "lib-b.sqlite"),
		AttachmentDir: filepath.Join(libBDir, "files"),
		NetworkMode:   libMode,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary B: %v", err)
	}

	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
		},
		Paper: ops.PaperDeps{
			Papers:     seeded.Library,
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
		},
		Notes: ops.NoteDeps{
			CommonDeps: ops.CommonDeps{DB: seeded.DB, LibraryDir: seeded.LibraryDir},
		},
		Attachments: ops.AttachmentDeps{
			CommonDeps: ops.CommonDeps{DB: seeded.DB, LibraryDir: seeded.LibraryDir},
		},
		Auth: ops.AuthDeps{
			Device: devStore,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	bus := event.NewBus(event.Options{})
	revHub := authn.NewRevocationHub()
	rl := authn.NewRateLimiter(authn.RateLimitConfig{
		MaxConcurrentPerToken: 16,
		AuthFailureBurst:      so.authFailureBurst,
	})
	tm, err := authn.NewTokenManager(authn.TokenManagerConfig{
		Device:      devStore,
		RateLimiter: rl,
		Revocations: revHub,
	})
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	// Create TLS httptest server with late-bound handler; use example.com:<port>
	// (which is in Go stdlib httptest's TLS SANs) so WebAuthn RPID is a valid domain.
	var activeHandler http.Handler
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		activeHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(tlsSrv.Close)

	listenAddr := tlsSrv.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(listenAddr)
	publicURL := "https://example.com:" + port
	u, _ := url.Parse(publicURL)

	baseTransport := tlsSrv.Client().Transport.(*http.Transport).Clone()
	baseTransport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, listenAddr)
	}
	httpClient := &http.Client{Transport: baseTransport}
	t.Cleanup(baseTransport.CloseIdleConnections)

	ownerAuth, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:              devStore,
		PublicURL:           publicURL,
		OwnerCredentialHash: device.HashToken("owner-master-secret"),
		RateLimiter:         rl,
		Revocations:         revHub,
		Now:                 nowFn,
	})
	if err != nil {
		t.Fatalf("NewOwnerAuthService: %v", err)
	}

	oauthSrv, err := oauth.NewServer(oauth.Config{
		Tokens:                   tm,
		OwnerAuth:                ownerAuth,
		PublicURL:                publicURL,
		DefaultLibraryID:         libA.ID,
		EnableDCR:                enableDCR,
		CIMDHTTPClient:           cimdClient,
		AllowLoopbackCIMDForTest: true,
		Now:                      nowFn,
		ConsentTTL:               so.consentTTL,
		RefreshFamilyMaxAge:      so.refreshFamilyMaxAge,
		ResourceResolver: func(_ context.Context, raw string) (string, string, bool) {
			norm, ok := authn.NormalizeResourceURI(raw)
			if !ok {
				return "", "", false
			}
			switch norm {
			case publicURL, publicURL + "/mcp", publicURL + "/api/v1":
				return libA.ID, norm, true
			case publicURL + "/libraries/" + libB.ID + "/mcp":
				return libB.ID, norm, true
			default:
				return "", "", false
			}
		},
	})
	if err != nil {
		t.Fatalf("oauth.NewServer: %v", err)
	}

	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{})
	if err != nil {
		t.Fatalf("NewRegistryServer: %v", err)
	}
	mcpHandler := mcpserver.NewRemoteRegistryHTTPHandler(rs, httpapi.CallerFromRequest, nil)

	// Attachment PDF serving uses the canonical /api/v1/attachments/{id}/pdf route
	// backed by pdfserve (M-H-09, §22.6).
	h, err := httpapi.NewHandler(httpapi.Config{
		Registry:     reg,
		Bus:          bus,
		MCPHandler:   mcpHandler,
		PDFResolver:  seededPDFResolver{seeded: seeded},
		PDFConfig:    pdfserve.Config{DataDir: seeded.LibraryDir},
		SSEKeepAlive: -1,
		Remote: &httpapi.RemoteConfig{
			LibraryID:    libA.ID,
			PublicURL:    publicURL,
			AllowedHosts: []string{u.Host},
			Tokens:       tm,
			OwnerAuth:    ownerAuth,
			PublicMux: func(mux *http.ServeMux) {
				oauthSrv.RegisterRoutes(mux)
				mux.Handle("/auth/", ownerAuth.Handler())
			},
		},
		AuditRecorder: func(ctx context.Context, ev authn.AuditEvent) {
			authn.RecordAudit(ctx, devStore, ev)
		},
	})
	if err != nil {
		t.Fatalf("httpapi.NewHandler: %v", err)
	}
	activeHandler = h

	// Establish an authenticated owner session via single-format form POST to /auth/bootstrap.
	boot, err := devStore.IssueBootstrapLink(ctx, "test-owner", 15*time.Minute, false)
	if err != nil {
		t.Fatalf("IssueBootstrapLink: %v", err)
	}
	bootForm := url.Values{"token": {boot.Token}}.Encode()
	bootReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, publicURL+"/auth/bootstrap", strings.NewReader(bootForm))
	bootReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bootReq.Header.Set("Origin", publicURL)
	bootReq.Header.Set("Sec-Fetch-Site", "same-origin")
	bootResp, err := httpClient.Do(bootReq)
	if err != nil {
		t.Fatalf("POST /auth/bootstrap: %v", err)
	}
	_ = bootResp.Body.Close()
	if bootResp.StatusCode != http.StatusOK || len(bootResp.Cookies()) == 0 {
		t.Fatalf("bootstrap failed: status=%d cookies=%v", bootResp.StatusCode, bootResp.Cookies())
	}

	return &remoteTestStack{
		t:         t,
		seeded:    seeded,
		devStore:  devStore,
		libA:      libA,
		libB:      libB,
		tokens:    tm,
		ownerAuth: ownerAuth,
		oauthSrv:  oauthSrv,
		revHub:    revHub,
		bus:       bus,
		reg:       reg,
		tlsSrv:    tlsSrv,
		publicURL: publicURL,
		client:    httpClient,
		cookie:    bootResp.Cookies()[0],
	}
}

// approveConsent simulates the owner's browser loading /oauth/authorize, verifying
// anti-clickjacking headers, and posting the single-use CSRF consent token.
func (s *remoteTestStack) approveConsent(ctx context.Context, authURL string) (*auth.AuthorizationResult, error) {
	noFollow := &http.Client{
		Transport: s.client.Transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL, nil)
	if err != nil {
		return nil, err
	}
	getReq.AddCookie(s.cookie)
	getResp, err := noFollow.Do(getReq)
	if err != nil {
		return nil, err
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(getResp.Body)
		return nil, errs.New(errs.CodeUnauthenticated, "consent GET failed: "+string(body))
	}
	if getResp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(getResp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		s.t.Fatalf("consent page missing clickjacking defense headers: XFO=%q CSP=%q",
			getResp.Header.Get("X-Frame-Options"), getResp.Header.Get("Content-Security-Policy"))
	}
	if getResp.Header.Get("X-Armari-Consent-Token") != "" {
		s.t.Fatalf("unexpected X-Armari-Consent-Token header leaked: %q", getResp.Header.Get("X-Armari-Consent-Token"))
	}
	htmlBody, _ := io.ReadAll(getResp.Body)
	m := consentTokenInputRE.FindSubmatch(htmlBody)
	if len(m) != 2 || len(m[1]) == 0 {
		s.t.Fatalf("missing hidden consent_token input in consent HTML: %s", string(htmlBody))
	}
	consentTok := string(m[1])
	if bytes.Contains(htmlBody, []byte(`id="passkey-reauth"`)) && !s.noAutoReauth {
		if err := s.reauth(); err != nil {
			return nil, err
		}
	}

	form := url.Values{
		"consent_token": {consentTok},
		"decision":      {"approve"},
	}
	postReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.publicURL+"/oauth/authorize", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("Origin", s.publicURL)
	postReq.Header.Set("Sec-Fetch-Site", "same-origin")
	postReq.AddCookie(s.cookie)
	postResp, err := noFollow.Do(postReq)
	if err != nil {
		return nil, err
	}
	defer postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(postResp.Body)
		return nil, errs.New(errs.CodeUnauthenticated, "consent POST failed: "+string(body))
	}
	// H1: the approval is answered with a 200 navigation page (a 302 would be
	// blocked by the consent page's form-action CSP in Chromium/WebKit).
	if got := postResp.Header.Get("Location"); got != "" {
		s.t.Fatalf("consent POST must not redirect with Location, got %q", got)
	}
	if csp := postResp.Header.Get("Content-Security-Policy"); strings.Contains(csp, "form-action") {
		s.t.Fatalf("navigation page CSP must not restrict form-action: %q", csp)
	}
	navBody, _ := io.ReadAll(postResp.Body)
	loc, err := url.Parse(navigationTarget(s.t, navBody))
	if err != nil {
		return nil, err
	}
	q := loc.Query()
	if errCode := q.Get("error"); errCode != "" {
		return nil, errs.New(errs.CodeUnauthenticated, "oauth redirect error: "+errCode+": "+q.Get("error_description"))
	}
	return &auth.AuthorizationResult{
		Code:  q.Get("code"),
		State: q.Get("state"),
		Iss:   q.Get("iss"),
	}, nil
}

// TestSection22_7_RealMCPOAuthFlowBothVersions verifies the complete spec §22.7
// acceptance flow using the official MCP Go SDK OAuth 2.1 client on both MCP
// 2025-11-25 (with initialize) and 2026-07-28 (stateless without handshake):
//   - 401 challenge + RFC 9728 / RFC 8414 metadata discovery
//   - Authorization Code + PKCE S256
//   - Initial armari:read grant + privacy/path isolation
//   - Content scope step-up (403 insufficient_scope -> automatic re-auth -> list_notes succeeds)
//   - RFC 8707 resource binding (wrong audience/library rejected)
//   - Refresh token rotation & reuse detection (revokes entire family)
//   - Revocation cuts off active SSE stream and rejects reconnects immediately
func TestSection22_7_RealMCPOAuthFlowBothVersions(t *testing.T) {
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const clientID = "claude-mcp-test"
	const redirectURI = "http://127.0.0.1:44444/callback"
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, clientID, "Claude Test Client", []string{redirectURI}, ""); err != nil {
		t.Fatalf("RegisterPreregisteredClient: %v", err)
	}

	mcpURL := stack.publicURL + "/mcp"

	// 1. Unauthenticated /mcp returns 401 with RFC 9728 resource_metadata challenge.
	resp401, err := stack.client.Post(mcpURL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("unauthenticated POST /mcp: %v", err)
	}
	_ = resp401.Body.Close()
	if resp401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp401.StatusCode)
	}
	wwwAuth := resp401.Header.Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, `resource_metadata="`+stack.publicURL+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("401 WWW-Authenticate missing resource_metadata: %q", wwwAuth)
	}

	// 1b. Removed /.well-known/jwks.json is unserved and AS metadata omits jwks_uri.
	asMetaResp, err := stack.client.Get(stack.publicURL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("GET /.well-known/oauth-authorization-server: %v", err)
	}
	asMetaBody, _ := io.ReadAll(asMetaResp.Body)
	_ = asMetaResp.Body.Close()
	if asMetaResp.StatusCode != http.StatusOK || strings.Contains(string(asMetaBody), "jwks_uri") {
		t.Fatalf("AS metadata: status=%d body=%s (must be 200 and omit jwks_uri)", asMetaResp.StatusCode, string(asMetaBody))
	}
	jwksResp, err := stack.client.Get(stack.publicURL + "/.well-known/jwks.json")
	if err != nil {
		t.Fatalf("GET /.well-known/jwks.json: %v", err)
	}
	_ = jwksResp.Body.Close()
	if jwksResp.StatusCode == http.StatusOK {
		t.Fatalf("GET /.well-known/jwks.json: status=%d, must not serve empty JWKS", jwksResp.StatusCode)
	}

	// 2. Connect real MCP 2025-11-25 client via StreamableClientTransport + AuthorizationCodeHandler!
	// ScopeFilter narrows the initial authorization to armari:read only so we prove step-up to armari:content.
	var authCount atomic.Int32
	var latestToken *oauth2.Token
	oauthHandler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		PreregisteredClient: &oauthex.ClientCredentials{
			ClientID: clientID,
		},
		RedirectURL:         redirectURI,
		RequestRefreshToken: true,
		Client:              stack.client,
		ScopeFilter: func(discovered []string) []string {
			// First round: request only armari:read. Step-up round passes challenged scope armari:content.
			if authCount.Load() == 0 {
				return []string{device.ScopeRead}
			}
			return discovered
		},
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			authCount.Add(1)
			return stack.approveConsent(ctx, args.URL)
		},
		NewTokenSource: func(ctx context.Context, cfg *oauth2.Config, tok *oauth2.Token) (oauth2.TokenSource, error) {
			latestToken = tok
			return cfg.TokenSource(ctx, tok), nil
		},
	})
	if err != nil {
		t.Fatalf("NewAuthorizationCodeHandler: %v", err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "real-mcp-2025", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             mcpURL,
		HTTPClient:           stack.client,
		OAuthHandler:         oauthHandler,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("MCP 2025-11-25 OAuth connect: %v", err)
	}
	defer session.Close()

	if authCount.Load() != 1 {
		t.Fatalf("expected 1 initial OAuth authorization round, got %d", authCount.Load())
	}
	if latestToken == nil || !strings.HasPrefix(latestToken.AccessToken, device.OAuthAccessPrefix) || !strings.HasPrefix(latestToken.RefreshToken, device.OAuthRefreshPrefix) {
		t.Fatalf("expected opaque armoa_/armr_ tokens, got %+v", latestToken)
	}

	// 3. With armari:read only: public paper succeeds, private paper returns notFound, NO local paths!
	pubID := stack.seeded.Papers[0].Paper.ID
	privID := stack.seeded.Papers[1].Paper.ID
	pubRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": pubID}},
	})
	if err != nil || pubRes.IsError {
		t.Fatalf("get_paper public: res=%+v err=%v", pubRes, err)
	}
	pubJSON, ok := mcptest.ExtractResultJSON(pubRes)
	if !ok {
		t.Fatalf("public paper response missing JSON: %+v", pubRes)
	}
	pubText := string(pubJSON)
	if !strings.Contains(pubText, pubID) {
		t.Fatalf("public paper response missing ID: %s", pubText)
	}
	if strings.Contains(pubText, stack.seeded.LibraryDir) {
		t.Fatalf("remote response leaked local filesystem path %q: %s", stack.seeded.LibraryDir, pubText)
	}

	privRes, privErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": privID}},
	})
	e, isErr := mcptest.ExtractError(privRes, privErr)
	if !isErr || e.Code != errs.CodeNotFound {
		t.Fatalf("remote private get_paper: want notFound, got res=%+v err=%v", privRes, privErr)
	}

	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_papers",
		Arguments: map[string]any{},
	})
	if err != nil || listRes.IsError {
		t.Fatalf("list_papers: res=%+v err=%v", listRes, err)
	}
	listJSON, ok := mcptest.ExtractResultJSON(listRes)
	if !ok {
		t.Fatalf("list_papers response missing JSON: %+v", listRes)
	}
	listText := string(listJSON)
	if strings.Contains(listText, privID) || strings.Contains(listText, stack.seeded.Papers[1].Paper.Title) {
		t.Fatalf("remote list_papers leaked private paper: %s", listText)
	}

	// 4. Content scope step-up: calling list_notes requires armari:content!
	// Server responds 403 + WWW-Authenticate insufficient_scope -> AuthorizationCodeHandler
	// automatically triggers 2nd OAuth authorization round and retries list_notes!
	readOnlyToken := latestToken.AccessToken
	notesRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_notes",
		Arguments: map[string]any{"selector": map[string]any{"id": pubID}},
	})
	if err != nil || notesRes.IsError {
		t.Fatalf("step-up list_notes failed: res=%+v err=%v", notesRes, err)
	}
	if authCount.Load() != 2 {
		t.Fatalf("expected 2nd OAuth round for armari:content step-up, got %d", authCount.Load())
	}
	steppedToken := latestToken
	if steppedToken.AccessToken == readOnlyToken {
		t.Fatal("expected new stepped-up access token after content scope upgrade")
	}

	// 5. MCP 2026-07-28 stateless (no initialize handshake) using OAuth tokens!
	// 5a. Read-only token calling list_notes gets 403 + WWW-Authenticate insufficient_scope.
	call2026 := func(token, tool string, args map[string]any) (*http.Response, string) {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      42,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      tool,
				"arguments": args,
				"_meta": map[string]any{
					"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
					"io.modelcontextprotocol/clientCapabilities": map[string]any{},
				},
			},
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, mcpURL, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", tool)
		resp, err := stack.client.Do(req)
		if err != nil {
			t.Fatalf("2026-07-28 POST /mcp: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(b)
	}

	respRO, _ := call2026(readOnlyToken, "list_notes", map[string]any{"selector": map[string]any{"id": pubID}})
	if respRO.StatusCode != http.StatusForbidden || !strings.Contains(respRO.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`) {
		t.Fatalf("2026-07-28 read-only list_notes: status=%d www=%q, want 403 insufficient_scope", respRO.StatusCode, respRO.Header.Get("WWW-Authenticate"))
	}
	// 5b. Stepped-up token succeeds on 2026-07-28 stateless call!
	respStep, bodyStep := call2026(steppedToken.AccessToken, "list_notes", map[string]any{"selector": map[string]any{"id": pubID}})
	if respStep.StatusCode != http.StatusOK || !strings.Contains(bodyStep, pubID) {
		t.Fatalf("2026-07-28 stepped-up list_notes: status=%d body=%s", respStep.StatusCode, bodyStep)
	}

	// 6. RFC 8707 Resource Binding:
	// 6a. Authorizing against an unrecognized external audience is rejected (invalid_target).
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMNO"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	badResURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {"https://other-host.example.com/mcp"},
	}.Encode()
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, badResURL, nil)
	badReq.AddCookie(stack.cookie)
	badResp, err := stack.client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong resource authorize: status=%d, want 400 invalid_target", badResp.StatusCode)
	}

	// 6b. Token minted for Library B's resource MUST be rejected when sent to Library A's /mcp!
	libBRes := stack.publicURL + "/libraries/" + stack.libB.ID + "/mcp"
	libBAuthURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {libBRes},
	}.Encode()
	libBAuthRes, err := stack.approveConsent(ctx, libBAuthURL)
	if err != nil {
		t.Fatalf("approveConsent libB: %v", err)
	}
	tokRespB, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {libBAuthRes.Code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {libBRes},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tokB struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(tokRespB.Body).Decode(&tokB)
	_ = tokRespB.Body.Close()
	if tokRespB.StatusCode != http.StatusOK || tokB.AccessToken == "" {
		t.Fatalf("libB token exchange failed: status=%d", tokRespB.StatusCode)
	}
	respWrongAud, _ := call2026(tokB.AccessToken, "get_paper", map[string]any{"selector": map[string]any{"id": pubID}})
	if respWrongAud.StatusCode != http.StatusUnauthorized {
		t.Fatalf("libB token used on libA /mcp: status=%d, want 401", respWrongAud.StatusCode)
	}

	// 7. Refresh Token Rotation & Reuse Detection!
	r1 := steppedToken.RefreshToken
	rotResp1, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {r1},
		"resource":      {mcpURL},
	})
	if err != nil {
		t.Fatal(err)
	}
	var rot1 struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(rotResp1.Body).Decode(&rot1)
	_ = rotResp1.Body.Close()
	if rotResp1.StatusCode != http.StatusOK || rot1.AccessToken == "" || rot1.RefreshToken == "" || rot1.RefreshToken == r1 {
		t.Fatalf("refresh rotation failed: status=%d tok=%+v", rotResp1.StatusCode, rot1)
	}
	// Rotated access token A2 works.
	respA2, _ := call2026(rot1.AccessToken, "get_paper", map[string]any{"selector": map[string]any{"id": pubID}})
	if respA2.StatusCode != http.StatusOK {
		t.Fatalf("rotated access token A2 failed: status=%d", respA2.StatusCode)
	}
	// Replay already-rotated R1 -> reuse detected -> entire family revoked (A2 and R2 immediately rejected)!
	reuseResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {r1},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = reuseResp.Body.Close()
	if reuseResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed refresh token R1: status=%d, want 400 invalid_grant", reuseResp.StatusCode)
	}
	respA2AfterReuse, _ := call2026(rot1.AccessToken, "get_paper", map[string]any{"selector": map[string]any{"id": pubID}})
	if respA2AfterReuse.StatusCode != http.StatusUnauthorized {
		t.Fatalf("A2 after R1 reuse: status=%d, want 401 (family revoked)", respA2AfterReuse.StatusCode)
	}

	// 8. Revocation cuts off active SSE stream immediately AND blocks reconnects!
	// Mint a root-resource OAuth token so it can access both /api/v1/events and /mcp.
	rootAuthURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL},
	}.Encode()
	rootCodeRes, err := stack.approveConsent(ctx, rootAuthURL)
	if err != nil {
		t.Fatalf("approveConsent root: %v", err)
	}
	rootTokResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {rootCodeRes.Code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL},
	})
	if err != nil {
		t.Fatal(err)
	}
	var rootTok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(rootTokResp.Body).Decode(&rootTok)
	_ = rootTokResp.Body.Close()

	// Open active SSE stream with rootTok.AccessToken.
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.publicURL+"/api/v1/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+rootTok.AccessToken)
	sseResp, err := stack.client.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK {
		_ = sseResp.Body.Close()
		t.Fatalf("SSE status=%d, want 200", sseResp.StatusCode)
	}
	sseClosed := make(chan struct{})
	go func() {
		defer close(sseClosed)
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
		}
		_ = sseResp.Body.Close()
	}()

	// Revoke via POST /oauth/revoke -> active SSE stream must terminate immediately!
	revResp, err := stack.client.PostForm(stack.publicURL+"/oauth/revoke", url.Values{
		"token":     {rootTok.AccessToken},
		"client_id": {clientID},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /oauth/revoke: status=%d, want 200", revResp.StatusCode)
	}

	select {
	case <-sseClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("active SSE stream did not close immediately after OAuth token revocation")
	}

	// Subsequent request with revoked token is rejected with 401.
	respAfterRevoke, _ := call2026(rootTok.AccessToken, "get_paper", map[string]any{"selector": map[string]any{"id": pubID}})
	if respAfterRevoke.StatusCode != http.StatusUnauthorized {
		t.Fatalf("request after revoke: status=%d, want 401", respAfterRevoke.StatusCode)
	}
}

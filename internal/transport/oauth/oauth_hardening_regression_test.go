package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/httpapi"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/oauth"
)

// TestMCPJSONv2ParserDifferentialFailsClosed verifies:
//   - Duplicate JSON object keys (rejected by encoding/json/v2, accepted by stdlib v1)
//     return 400 invalidArgument BEFORE reaching MCPHandler, so disabled tools in
//     MCPToolToggles cannot execute, insufficient_scope cannot be bypassed, and
//     audit_logs records mcp.invalid / invalidArgument.
func TestMCPJSONv2ParserDifferentialFailsClosed(t *testing.T) {
	ctx := context.Background()
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)
	pubID := stack.seeded.Papers[0].Paper.ID

	patRO, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: stack.libA.ID,
		Label:     "r2-f1-pat",
		Scopes:    []string{device.ScopeRead},
		TTL:       time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	toggles := func() map[string]bool {
		return map[string]bool{
			"get_paper":   false, // Disabled!
			"list_papers": true,
			"list_notes":  true,
		}
	}
	rs, err := mcpserver.NewRegistryServer(stack.reg, mcpserver.RegistryInvoker(stack.reg), mcpserver.RegistryConfig{
		ToolToggles: toggles,
	})
	if err != nil {
		t.Fatal(err)
	}
	var lastOp, lastOutcome string
	h, err := httpapi.NewHandler(httpapi.Config{
		Registry:         stack.reg,
		DisableHostCheck: true,
		MCPHandler:       mcpserver.NewRemoteRegistryHTTPHandler(rs, httpapi.CallerFromRequest, nil),
		Remote: &httpapi.RemoteConfig{
			LibraryID:      stack.libA.ID,
			PublicURL:      stack.publicURL,
			Tokens:         stack.tokens,
			MCPToolToggles: toggles,
		},
		AuditRecorder: func(_ context.Context, ev authn.AuditEvent) {
			lastOp = ev.OpName
			lastOutcome = ev.OutcomeCode
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	sendMCP := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, stack.publicURL+"/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", "list_papers")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1a. Duplicate key targeting disabled get_paper -> 400 invalidArgument (never 200 OK!).
	dupDisabled := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_papers","name":"get_paper","arguments":{"selector":{"id":"` + pubID + `"}}}}`
	rec1 := sendMCP(dupDisabled)
	if rec1.Code != http.StatusBadRequest || strings.Contains(rec1.Body.String(), pubID) {
		t.Fatalf("duplicate-key disabled tool bypass: status=%d body=%s, want 400 without paper data", rec1.Code, rec1.Body.String())
	}
	if lastOp != "mcp.invalid" || lastOutcome != string(errs.CodeInvalidArgument) {
		t.Fatalf("duplicate-key audit: op=%q outcome=%q, want mcp.invalid / invalidArgument", lastOp, lastOutcome)
	}

	// 1b. Duplicate key targeting list_notes (insufficient scope) -> 400 invalidArgument.
	dupScope := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_papers","name":"list_notes","arguments":{"selector":{"id":"` + pubID + `"}}}}`
	if rec2 := sendMCP(dupScope); rec2.Code != http.StatusBadRequest {
		t.Fatalf("duplicate-key scope bypass: status=%d body=%s, want 400", rec2.Code, rec2.Body.String())
	}

	// 1c. Empty body, empty batch [], and malformed JSON all fail closed with 400.
	for name, payload := range map[string]string{
		"empty":       "",
		"empty_batch": "[]",
		"malformed":   `{"jsonrpc":"2.0"`,
		"scalar":      `"hello"`,
	} {
		if rec := sendMCP(payload); rec.Code != http.StatusBadRequest {
			t.Fatalf("payload %s: status=%d, want 400", name, rec.Code)
		}
	}
}

// TestCIMDCachePreservesLiveGrantsAndRevokedTombstones verifies:
//   - CIMD cache cleanup after 15m TTL does NOT delete clients holding active 30-day refresh tokens
//     so /oauth/token refresh and /oauth/revoke continue to succeed
//   - Revoked CIMD clients are NEVER deleted by cache cleanup or resurrected by cache refresh
//   - Refresh with mismatched resource returns OAuth error "invalid_target" (RFC 8707)
func TestCIMDCachePreservesLiveGrantsAndRevokedTombstones(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	var cimdSrv *httptest.Server
	cimdSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  cimdSrv.URL + r.URL.Path,
			"client_name":                "CIMD " + r.URL.Path,
			"redirect_uris":              []string{"http://127.0.0.1:49111/cb"},
			"token_endpoint_auth_method": "none",
		})
	}))
	defer cimdSrv.Close()

	seeded := testkit.VisibilityFixture(t)
	devStore, err := device.Open(ctx, t.TempDir(), device.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	lib, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "cimd-lib",
		LibraryUUID:   "01950000-0000-7000-8000-000000000999",
		DBPath:        seeded.DB.DBPath(),
		AttachmentDir: seeded.LibraryDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatal(err)
	}

	var activeHandler http.Handler
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		activeHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(tlsSrv.Close)
	listenAddr := tlsSrv.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(listenAddr)
	publicURL := "https://example.com:" + port
	u, _ := url.Parse(publicURL)

	tr := tlsSrv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, listenAddr)
	}
	httpClient := &http.Client{Transport: tr}
	t.Cleanup(tr.CloseIdleConnections)

	tm, err := authn.NewTokenManager(authn.TokenManagerConfig{Device: devStore, Revocations: authn.NewRevocationHub()})
	if err != nil {
		t.Fatal(err)
	}
	ownerAuth, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:              devStore,
		PublicURL:           publicURL,
		OwnerCredentialHash: device.HashToken("r2-f2-owner"),
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	oauthSrv, err := oauth.NewServer(oauth.Config{
		Tokens:                   tm,
		OwnerAuth:                ownerAuth,
		PublicURL:                publicURL,
		DefaultLibraryID:         lib.ID,
		CIMDHTTPClient:           cimdSrv.Client(),
		AllowLoopbackCIMDForTest: true,
		Now:                      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := op.NewRegistry()
	h, err := httpapi.NewHandler(httpapi.Config{
		Registry: reg,
		Remote: &httpapi.RemoteConfig{
			LibraryID:    lib.ID,
			PublicURL:    publicURL,
			AllowedHosts: []string{u.Host},
			Tokens:       tm,
			OwnerAuth:    ownerAuth,
			PublicMux: func(mux *http.ServeMux) {
				oauthSrv.RegisterRoutes(mux)
				mux.Handle("/auth/", ownerAuth.Handler())
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	activeHandler = h

	// Establish owner session cookie.
	boot, err := devStore.IssueBootstrapLink(ctx, "r2-f2", 15*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	bReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, publicURL+"/auth/bootstrap", strings.NewReader(url.Values{"token": {boot.Token}}.Encode()))
	bReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bReq.Header.Set("Origin", publicURL)
	bReq.Header.Set("Sec-Fetch-Site", "same-origin")
	bResp, err := httpClient.Do(bReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = bResp.Body.Close()
	cookie := bResp.Cookies()[0]

	stack := &remoteTestStack{t: t, publicURL: publicURL, client: httpClient, cookie: cookie}
	verifier := "r2-f2-pkce-verifier-0123456789-ABCDEFGHIJKLMNOPQR"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authorizeCIMD := func(clientID string) (string, string) {
		authURL := publicURL + "/oauth/authorize?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {clientID},
			"redirect_uri":          {"http://127.0.0.1:49111/cb"},
			"scope":                 {device.ScopeRead + " offline_access"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"resource":              {publicURL + "/api/v1"},
		}.Encode()
		res, err := stack.approveConsent(ctx, authURL)
		if err != nil {
			t.Fatalf("approveConsent %s: %v", clientID, err)
		}
		tokResp, err := httpClient.PostForm(publicURL+"/oauth/token", url.Values{
			"grant_type":    {"authorization_code"},
			"client_id":     {clientID},
			"code":          {res.Code},
			"redirect_uri":  {"http://127.0.0.1:49111/cb"},
			"code_verifier": {verifier},
			"resource":      {publicURL + "/api/v1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		_ = json.NewDecoder(tokResp.Body).Decode(&out)
		_ = tokResp.Body.Close()
		if tokResp.StatusCode != http.StatusOK || out.RefreshToken == "" {
			t.Fatalf("exchange %s failed: status=%d out=%+v", clientID, tokResp.StatusCode, out)
		}
		return out.AccessToken, out.RefreshToken
	}

	c1 := cimdSrv.URL + "/c1.json"
	c2 := cimdSrv.URL + "/c2.json"
	c3 := cimdSrv.URL + "/c3.json"

	// Authorize C1 (gets 30d refresh token) and C2.
	_, c1Refresh := authorizeCIMD(c1)
	_, _ = authorizeCIMD(c2)

	// Explicitly revoke C2.
	if err := devStore.RevokeOAuthClient(ctx, c2); err != nil {
		t.Fatalf("RevokeOAuthClient c2: %v", err)
	}

	// Advance clock by 16 minutes (> 15m CIMD cache TTL) and authorize C3 to trigger CIMD cache cleanup!
	now = now.Add(16 * time.Minute)
	_, _ = authorizeCIMD(c3)

	// 2a. C1's 30-day refresh token MUST still rotate cleanly (200 OK, not 401 invalid_client)!
	// First check mismatched resource returns invalid_target.
	badResResp, err := httpClient.PostForm(publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {c1},
		"refresh_token": {c1Refresh},
		"resource":      {publicURL + "/mcp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	badResBody, _ := io.ReadAll(badResResp.Body)
	_ = badResResp.Body.Close()
	if badResResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(badResBody), `"invalid_target"`) {
		t.Fatalf("refresh mismatched resource: status=%d body=%s, want 400 invalid_target", badResResp.StatusCode, string(badResBody))
	}

	rotResp, err := httpClient.PostForm(publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {c1},
		"refresh_token": {c1Refresh},
		"resource":      {publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var rotOut struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(rotResp.Body).Decode(&rotOut)
	_ = rotResp.Body.Close()
	if rotResp.StatusCode != http.StatusOK || rotOut.RefreshToken == "" {
		t.Fatalf("CIMD refresh after 16m cache expiry: status=%d out=%+v, want 200", rotResp.StatusCode, rotOut)
	}

	// 2b. C1's /oauth/revoke MUST also succeed (200 OK)!
	revResp, err := httpClient.PostForm(publicURL+"/oauth/revoke", url.Values{
		"token":     {rotOut.AccessToken},
		"client_id": {c1},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("CIMD /oauth/revoke after 16m cache expiry: status=%d, want 200", revResp.StatusCode)
	}

	// 2c. Revoked C2 MUST NOT be resurrected after 16m cache cleanup!
	c2Req, _ := http.NewRequestWithContext(ctx, http.MethodGet, publicURL+"/oauth/authorize?"+url.Values{
		"response_type":         {"code"},
		"client_id":             {c2},
		"redirect_uri":          {"http://127.0.0.1:49111/cb"},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {publicURL + "/api/v1"},
	}.Encode(), nil)
	c2Req.AddCookie(cookie)
	c2Resp, err := httpClient.Do(c2Req)
	if err != nil {
		t.Fatal(err)
	}
	_ = c2Resp.Body.Close()
	if c2Resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("revoked CIMD client C2 after 16m cleanup: status=%d, want 400 (revocation tombstone preserved)", c2Resp.StatusCode)
	}
}

// TestFloodSurvivalLoginRouteAndCrossOrigin verifies:
//   - After draining the per-IP failed-auth bucket via bogus Bearer probes,
//     valid /oauth/token (auth_code + refresh_token), /oauth/revoke, and /auth/bootstrap ALL succeed (200 OK)
//   - Unauthenticated GET /oauth/authorize redirects to /auth/login?next=... which serves 200 HTML
//   - Unauthenticated request from an AllowedOrigins browser without armari_session cookie
//     receives 401 unauthenticated WITH WWW-Authenticate (not 403 policyDenied)
func TestFloodSurvivalLoginRouteAndCrossOrigin(t *testing.T) {
	ctx := context.Background()
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)

	const clientID = "r2-f3-client"
	const redirectURI = "http://127.0.0.1:49222/cb"
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, clientID, "R2 F3", []string{redirectURI}, ""); err != nil {
		t.Fatal(err)
	}

	verifier := "r2-f3-pkce-verifier-0123456789-ABCDEFGHIJKLMNOPQR"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	// Prepare an auth code AND an active refresh token BEFORE the bogus-token flood.
	makeAuthCode := func() string {
		u := stack.publicURL + "/oauth/authorize?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {clientID},
			"redirect_uri":          {redirectURI},
			"scope":                 {device.ScopeRead + " offline_access"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"resource":              {stack.publicURL + "/api/v1"},
		}.Encode()
		res, err := stack.approveConsent(ctx, u)
		if err != nil {
			t.Fatalf("approveConsent: %v", err)
		}
		return res.Code
	}
	codeForRefresh := makeAuthCode()
	initResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {codeForRefresh},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var initTok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(initResp.Body).Decode(&initTok)
	_ = initResp.Body.Close()

	codePending := makeAuthCode()
	bootPending, err := stack.devStore.IssueBootstrapLink(ctx, "r2-f3-boot", 15*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}

	// Drain the shared loopback IP's failed-auth bucket until bogus Bearer gets 429!
	var saw429 bool
	for i := 0; i < 20; i++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.publicURL+"/api/v1/ops", nil)
		req.Header.Set("Authorization", "Bearer armp_bogus_flood_token")
		r, err := stack.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode == http.StatusTooManyRequests {
			saw429 = true
			break
		}
	}
	if !saw429 {
		t.Fatal("expected bogus Bearer flood to exhaust failed-auth bucket (429)")
	}

	// 3a. Valid authorization_code exchange MUST succeed (200 OK)!
	exResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {codePending},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = exResp.Body.Close()
	if exResp.StatusCode != http.StatusOK {
		t.Fatalf("valid auth_code exchange under failed-auth flood: status=%d, want 200", exResp.StatusCode)
	}

	// 3b. Valid refresh_token rotation MUST succeed (200 OK)!
	refResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {initTok.RefreshToken},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var refOut struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(refResp.Body).Decode(&refOut)
	_ = refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK || refOut.AccessToken == "" {
		t.Fatalf("valid refresh_token under failed-auth flood: status=%d, want 200", refResp.StatusCode)
	}

	// 3c. Valid /oauth/revoke MUST succeed (200 OK)!
	revResp, err := stack.client.PostForm(stack.publicURL+"/oauth/revoke", url.Values{
		"token":     {refOut.AccessToken},
		"client_id": {clientID},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("valid /oauth/revoke under failed-auth flood: status=%d, want 200", revResp.StatusCode)
	}

	// 3d. Valid /auth/bootstrap MUST succeed (200 OK)!
	bootReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/auth/bootstrap",
		strings.NewReader(url.Values{"token": {bootPending.Token}}.Encode()))
	bootReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bootReq.Header.Set("Origin", stack.publicURL)
	bootReq.Header.Set("Sec-Fetch-Site", "same-origin")
	bootResp, err := stack.client.Do(bootReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = bootResp.Body.Close()
	if bootResp.StatusCode != http.StatusOK {
		t.Fatalf("valid /auth/bootstrap under failed-auth flood: status=%d, want 200", bootResp.StatusCode)
	}

	// 4a. Unauthenticated browser GET /oauth/authorize -> 302 /auth/login?next=... -> following returns 200 HTML!
	authURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/api/v1"},
	}.Encode()
	followResp, err := stack.client.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	followBody, _ := io.ReadAll(followResp.Body)
	_ = followResp.Body.Close()
	if followResp.StatusCode != http.StatusOK || !strings.Contains(string(followBody), `/auth/auth.js`) {
		t.Fatalf("unauthenticated /oauth/authorize -> /auth/login: status=%d body=%s, want 200 login HTML", followResp.StatusCode, string(followBody))
	}

	// 4d. Unauthenticated request from an AllowedOrigins browser WITHOUT armari_session cookie
	// MUST return 401 unauthenticated WITH WWW-Authenticate (not 403 policyDenied)!
	const allowedExternalOrigin = "https://allowed-app.example.com"
	extHandler, err := httpapi.NewHandler(httpapi.Config{
		Registry:         stack.reg,
		AllowedOrigins:   []string{allowedExternalOrigin},
		DisableHostCheck: true,
		Remote: &httpapi.RemoteConfig{
			LibraryID: stack.libA.ID,
			PublicURL: stack.publicURL,
			Tokens:    stack.tokens,
			OwnerAuth: stack.ownerAuth,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	extReq := httptest.NewRequest(http.MethodPost, stack.publicURL+"/api/v1/ops/paper.get", strings.NewReader(`{"selector":{"id":"x"}}`))
	extReq.Header.Set("Origin", allowedExternalOrigin)
	extReq.Header.Set("Sec-Fetch-Site", "cross-site")
	extReq.Header.Set("Content-Type", "application/json")
	extRec := httptest.NewRecorder()
	extHandler.ServeHTTP(extRec, extReq)
	if extRec.Code != http.StatusUnauthorized || !strings.Contains(extRec.Header().Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("unauthenticated AllowedOrigins request without cookie: status=%d www=%q body=%s, want 401 with WWW-Authenticate",
			extRec.Code, extRec.Header().Get("WWW-Authenticate"), extRec.Body.String())
	}
}

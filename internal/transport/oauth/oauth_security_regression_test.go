package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/httpapi"
	"github.com/signalridge/armari/internal/transport/oauth"
)

// TestConfidentialClientAuthRefreshAndRevoke verifies:
//   - Confidential client refresh_token grants require client_id + client_secret (401 invalid_client)
//   - /oauth/revoke requires client_id + confidential client auth BEFORE checking token existence (no oracle)
//   - Failed client auth on /oauth/revoke is rate-limited (429 + Retry-After)
//   - /oauth/revoke rejects revoking PATs (armp_) and tokens belonging to another client
//   - Mixed HTTP Basic and form client_secret returns 400 invalid_request
func TestConfidentialClientAuthRefreshAndRevoke(t *testing.T) {
	ctx := context.Background()
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)

	const confID = "conf-finding-1"
	const confSecret = "finding-1-super-secret"
	const confRedirect = "http://127.0.0.1:48111/cb"
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, confID, "Conf F1", []string{confRedirect}, confSecret); err != nil {
		t.Fatalf("RegisterPreregisteredClient: %v", err)
	}

	verifier := "finding1-pkce-verifier-0123456789-ABCDEFGHIJKLMNOP"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {confID},
		"redirect_uri":          {confRedirect},
		"scope":                 {device.ScopeRead + " offline_access"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/api/v1"},
	}.Encode()
	codeRes, err := stack.approveConsent(ctx, authURL)
	if err != nil {
		t.Fatalf("approveConsent: %v", err)
	}

	tokResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {confID},
		"client_secret": {confSecret},
		"code":          {codeRes.Code},
		"redirect_uri":  {confRedirect},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tok)
	_ = tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK || tok.AccessToken == "" || tok.RefreshToken == "" {
		t.Fatalf("initial exchange failed: status=%d tok=%+v", tokResp.StatusCode, tok)
	}

	// 1a. Refresh without client_id/client_secret MUST fail 401 invalid_client!
	for name, vals := range map[string]url.Values{
		"missing_client_id": {
			"grant_type":    {"refresh_token"},
			"refresh_token": {tok.RefreshToken},
		},
		"missing_client_secret": {
			"grant_type":    {"refresh_token"},
			"client_id":     {confID},
			"refresh_token": {tok.RefreshToken},
		},
		"wrong_client_secret": {
			"grant_type":    {"refresh_token"},
			"client_id":     {confID},
			"client_secret": {"not-the-secret"},
			"refresh_token": {tok.RefreshToken},
		},
	} {
		resp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", vals)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("refresh %s: status=%d, want 401", name, resp.StatusCode)
		}
	}

	// 1b. Mixed HTTP Basic + body client_secret returns 400 invalid_request.
	mixedReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/oauth/token",
		strings.NewReader(url.Values{
			"grant_type":    {"refresh_token"},
			"client_id":     {confID},
			"client_secret": {confSecret},
			"refresh_token": {tok.RefreshToken},
		}.Encode()))
	mixedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mixedReq.SetBasicAuth(confID, confSecret)
	mixedResp, err := stack.client.Do(mixedReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = mixedResp.Body.Close()
	if mixedResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mixed Basic + form client_secret: status=%d, want 400", mixedResp.StatusCode)
	}

	// 1c. /oauth/revoke without client_id or with wrong secret returns 401 and leaves token active.
	revNoClient, err := stack.client.PostForm(stack.publicURL+"/oauth/revoke", url.Values{"token": {tok.AccessToken}})
	if err != nil {
		t.Fatal(err)
	}
	_ = revNoClient.Body.Close()
	if revNoClient.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/oauth/revoke without client_id: status=%d, want 401", revNoClient.StatusCode)
	}

	// Same 401 for wrong secret whether token is real or unknown (no existence oracle).
	revWrongKnown, _ := stack.client.PostForm(stack.publicURL+"/oauth/revoke", url.Values{
		"token":         {tok.AccessToken},
		"client_id":     {confID},
		"client_secret": {"wrong"},
	})
	_ = revWrongKnown.Body.Close()
	revWrongUnknown, _ := stack.client.PostForm(stack.publicURL+"/oauth/revoke", url.Values{
		"token":         {"armoa_does_not_exist"},
		"client_id":     {confID},
		"client_secret": {"wrong"},
	})
	_ = revWrongUnknown.Body.Close()
	if revWrongKnown.StatusCode != http.StatusUnauthorized || revWrongUnknown.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoke oracle check: known=%d unknown=%d, want both 401", revWrongKnown.StatusCode, revWrongUnknown.StatusCode)
	}

	// 1d. /oauth/revoke cannot revoke a PAT (armp_) even with valid client credentials!
	pat, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: stack.libA.ID,
		Label:     "f1-pat",
		Scopes:    []string{device.ScopeRead},
		TTL:       time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT: %v", err)
	}
	revPAT, err := stack.client.PostForm(stack.publicURL+"/oauth/revoke", url.Values{
		"token":         {pat.Plaintext},
		"client_id":     {confID},
		"client_secret": {confSecret},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = revPAT.Body.Close()
	// PAT must still be valid!
	if _, err := stack.devStore.LookupTokenByHash(ctx, device.HashToken(pat.Plaintext), device.TokenKindPAT); err != nil {
		t.Fatalf("PAT was revoked via /oauth/revoke: %v", err)
	}

	// Original OAuth access token is still active after rejected revoke attempts, and valid refresh succeeds.
	okRefresh, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {confID},
		"client_secret": {confSecret},
		"refresh_token": {tok.RefreshToken},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = okRefresh.Body.Close()
	if okRefresh.StatusCode != http.StatusOK {
		t.Fatalf("valid confidential refresh failed: status=%d", okRefresh.StatusCode)
	}

	// 1e. Repeated bad client_secret attempts on /oauth/revoke hit rate limit (429 + Retry-After).
	var got429 bool
	for i := 0; i < 40; i++ {
		r, err := stack.client.PostForm(stack.publicURL+"/oauth/revoke", url.Values{
			"token":         {"armoa_probe"},
			"client_id":     {confID},
			"client_secret": {"bad-guess"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode == http.StatusTooManyRequests {
			if r.Header.Get("Retry-After") == "" {
				t.Fatal("429 on /oauth/revoke missing Retry-After header")
			}
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected 429 rate limit on repeated failed /oauth/revoke client auth")
	}
}

// TestCrossLibraryPATAndUUIDBinding verifies:
//   - A PAT minted for Library B is rejected with 401 on Library A's /api/v1/ops/* and /mcp
//   - Rotating library_bindings.library_uuid immediately invalidates existing PATs bound to the old UUID
func TestCrossLibraryPATAndUUIDBinding(t *testing.T) {
	ctx := context.Background()
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)
	pubID := stack.seeded.Papers[0].Paper.ID

	patLibB, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: stack.libB.ID,
		Label:     "lib-b-pat",
		Scopes:    []string{device.ScopeRead},
		TTL:       time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT libB: %v", err)
	}

	// PAT for Library B rejected with 401 on Library A's /api/v1/ops/paper.get
	opReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/paper.get",
		strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
	opReq.Header.Set("Authorization", "Bearer "+patLibB.Plaintext)
	opReq.Header.Set("Content-Type", "application/json")
	opResp, err := stack.client.Do(opReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = opResp.Body.Close()
	if opResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("libB PAT on libA /api/v1/ops/paper.get: status=%d, want 401", opResp.StatusCode)
	}

	// PAT for Library B rejected with 401 on Library A's /mcp
	mcpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
	mcpReq.Header.Set("Authorization", "Bearer "+patLibB.Plaintext)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	mcpReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	mcpResp, err := stack.client.Do(mcpReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("libB PAT on libA /mcp: status=%d, want 401", mcpResp.StatusCode)
	}

	// PAT minted for Library A works, then mutating Library A's library_uuid invalidates it immediately.
	patLibA, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: stack.libA.ID,
		Label:     "lib-a-pat",
		Scopes:    []string{device.ScopeRead},
		TTL:       time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT libA: %v", err)
	}
	okReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/paper.get",
		strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
	okReq.Header.Set("Authorization", "Bearer "+patLibA.Plaintext)
	okReq.Header.Set("Content-Type", "application/json")
	okResp, err := stack.client.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("libA PAT before UUID change: status=%d, want 200", okResp.StatusCode)
	}

	// Re-registering Library A with a new library_uuid simulates a recreated library at the same binding.
	if _, err := stack.devStore.DB().Writer().ExecContext(ctx, `UPDATE library_bindings SET library_uuid = ? WHERE id = ?`,
		"01950000-0000-7000-8000-999999999999", stack.libA.ID); err != nil {
		t.Fatalf("update library_uuid: %v", err)
	}
	staleReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/paper.get",
		strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
	staleReq.Header.Set("Authorization", "Bearer "+patLibA.Plaintext)
	staleReq.Header.Set("Content-Type", "application/json")
	staleResp, err := stack.client.Do(staleReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("libA PAT after library_uuid change: status=%d, want 401", staleResp.StatusCode)
	}
}

// TestUnauthenticatedCIMDSSRFAndDCRLimits verifies:
//   - Unauthenticated GET /oauth/authorize on an online library triggers ZERO CIMD fetches and ZERO oauth_clients writes
//   - IsDisallowedCIMDIP blocks Tailscale/CGNAT (100.64.0.0/10), 0.0.0.0/8, 198.18.0.0/15, doc ranges, private/loopback/link-local
//   - DCR rate-limits rapid requests with 429 + Retry-After
func TestUnauthenticatedCIMDSSRFAndDCRLimits(t *testing.T) {
	ctx := context.Background()

	var cimdHits atomic.Int32
	var cimdSrv *httptest.Server
	cimdSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cimdHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  cimdSrv.URL + "/client.json",
			"client_name":                "CIMD F5",
			"redirect_uris":              []string{"http://127.0.0.1:48555/cb"},
			"token_endpoint_auth_method": "none",
		})
	}))
	defer cimdSrv.Close()

	stack := newRemoteTestStack(t, device.NetworkIdentifiersOnly, true, cimdSrv.Client())
	verifier := "finding5-pkce-verifier-0123456789-ABCDEFGHIJKLMNOP"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	// 5a. Unauthenticated GET /oauth/authorize must NOT trigger CIMD fetch or write oauth_clients!
	noFollow := &http.Client{
		Transport:     stack.client.Transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	unauthURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {cimdSrv.URL + "/client.json"},
		"redirect_uri":          {"http://127.0.0.1:48555/cb"},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/mcp"},
	}.Encode()
	unauthResp, err := noFollow.Get(unauthURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusFound {
		t.Fatalf("unauthenticated /oauth/authorize: status=%d, want 302 login redirect", unauthResp.StatusCode)
	}
	if cimdHits.Load() != 0 {
		t.Fatalf("unauthenticated /oauth/authorize triggered %d CIMD outbound fetches (want 0)", cimdHits.Load())
	}
	var clientCount int
	if err := stack.devStore.DB().Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_clients`).Scan(&clientCount); err != nil {
		t.Fatal(err)
	}
	if clientCount != 0 {
		t.Fatalf("unauthenticated /oauth/authorize wrote %d oauth_clients rows (want 0)", clientCount)
	}

	// 5b. SSRF IP blocklist covers Tailscale/CGNAT, 0.0.0.0/8, benchmark, documentation, private, loopback, link-local.
	disallowed := []string{
		"100.64.0.1",
		"100.100.100.100",
		"0.0.0.1",
		"198.18.0.1",
		"192.0.2.1",
		"198.51.100.1",
		"203.0.113.1",
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"::1",
		"fc00::1",
		"fe80::1",
		"2001:db8::1",
		"::ffff:100.64.0.1",
	}
	for _, s := range disallowed {
		addr := netip.MustParseAddr(s)
		if !oauth.IsDisallowedCIMDIP(addr) {
			t.Errorf("IsDisallowedCIMDIP(%s) = false, want true", s)
		}
	}
	for _, s := range []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"} {
		addr := netip.MustParseAddr(s)
		if oauth.IsDisallowedCIMDIP(addr) {
			t.Errorf("IsDisallowedCIMDIP(%s) = true, want false", s)
		}
	}

	// 5c. DCR is rate-limited (429 + Retry-After).
	var gotDCR429 bool
	for i := 0; i < 30; i++ {
		r, err := stack.client.Post(stack.publicURL+"/oauth/register", "application/json",
			strings.NewReader(`{"client_name":"Flood","redirect_uris":["http://127.0.0.1:48666/cb"]}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode == http.StatusTooManyRequests {
			if r.Header.Get("Retry-After") == "" {
				t.Fatal("429 on /oauth/register missing Retry-After")
			}
			gotDCR429 = true
			break
		}
	}
	if !gotDCR429 {
		t.Fatal("expected 429 rate limit on repeated /oauth/register requests")
	}
}

// TestWebUICookieSameOriginAndFailClosedHost verifies:
//   - Same-origin Web UI requests to /api/v1/ops/* authenticate via armari_session cookie + CSRF
//   - Sec-Fetch-Site: same-site is rejected with 403 policyDenied
//   - armari_session cookie is rejected (401) on /mcp even with same-origin headers
//   - Remote httpapi handler with empty AllowedHosts & empty PublicURL fails closed (403 policyDenied)
func TestWebUICookieSameOriginAndFailClosedHost(t *testing.T) {
	ctx := context.Background()
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)
	pubID := stack.seeded.Papers[0].Paper.ID

	// 6a. Same-origin Web UI cookie succeeds on /api/v1/ops/paper.get.
	uiReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/paper.get",
		strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
	uiReq.Header.Set("Content-Type", "application/json")
	uiReq.Header.Set("Origin", stack.publicURL)
	uiReq.Header.Set("Sec-Fetch-Site", "same-origin")
	uiReq.AddCookie(stack.cookie)
	uiResp, err := stack.client.Do(uiReq)
	if err != nil {
		t.Fatal(err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK || !strings.Contains(string(uiBody), pubID) {
		t.Fatalf("same-origin Web UI cookie /api/v1/ops/paper.get: status=%d body=%s", uiResp.StatusCode, string(uiBody))
	}

	// 6b. Sec-Fetch-Site: same-site (e.g. sibling subdomain) MUST be rejected with 403!
	subReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/paper.get",
		strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
	subReq.Header.Set("Content-Type", "application/json")
	subReq.Header.Set("Origin", stack.publicURL)
	subReq.Header.Set("Sec-Fetch-Site", "same-site")
	subReq.AddCookie(stack.cookie)
	subResp, err := stack.client.Do(subReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = subResp.Body.Close()
	if subResp.StatusCode != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site=same-site: status=%d, want 403", subResp.StatusCode)
	}

	// 6c. Same-origin Web UI cookie on /mcp MUST still be rejected with 401!
	mcpUIReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpUIReq.Header.Set("Content-Type", "application/json")
	mcpUIReq.Header.Set("Origin", stack.publicURL)
	mcpUIReq.Header.Set("Sec-Fetch-Site", "same-origin")
	mcpUIReq.AddCookie(stack.cookie)
	mcpUIResp, err := stack.client.Do(mcpUIReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = mcpUIResp.Body.Close()
	if mcpUIResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("same-origin Web UI cookie on /mcp: status=%d, want 401", mcpUIResp.StatusCode)
	}

	// 6d. Remote handler fails closed at construction time when Tokens, LibraryID, or AllowedHosts/PublicURL are missing.
	for name, rc := range map[string]*httpapi.RemoteConfig{
		"missing_tokens":        {LibraryID: stack.libA.ID, PublicURL: stack.publicURL},
		"missing_library_id":    {Tokens: stack.tokens, PublicURL: stack.publicURL},
		"missing_hosts_and_url": {Tokens: stack.tokens, LibraryID: stack.libA.ID},
	} {
		if _, err := httpapi.NewHandler(httpapi.Config{Registry: stack.reg, Remote: rc}); err == nil {
			t.Fatalf("NewHandler(%s) unexpectedly succeeded; want fail-closed error", name)
		}
	}
}

// TestResponseCapOfflineAccessAndJSONRPCBatchGate verifies:
//   - Disabled remote scopes (armari:write, armari:online) return 403 policyDenied WITHOUT WWW-Authenticate (M-I-25)
//   - /mcp over MaxResponseBytes returns 429 + Retry-After (never truncated 200) and audits rateLimited
//   - Spoofed Mcp-Method/Mcp-Name headers and JSON-RPC batch arrays cannot bypass scope enforcement
//   - OAuth refresh_token is ONLY minted when offline_access is requested & shown on consent page
//   - Audit logs record actual MCP tool names and non-200 attachment PDF outcomes (e.g. "404")
func TestResponseCapOfflineAccessAndJSONRPCBatchGate(t *testing.T) {
	ctx := context.Background()
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)
	pubID := stack.seeded.Papers[0].Paper.ID

	patRO, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: stack.libA.ID,
		Label:     "f78-ro-pat",
		Scopes:    []string{device.ScopeRead},
		TTL:       time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT: %v", err)
	}
	patContent, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: stack.libA.ID,
		Label:     "f78-content-pat",
		Scopes:    []string{device.ScopeRead, device.ScopeContent},
		TTL:       time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT content: %v", err)
	}

	// 7.1a: Disabled remote scope (armari:write via paper.delete) -> 403 policyDenied WITHOUT WWW-Authenticate!
	writeReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/paper.delete",
		strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
	writeReq.Header.Set("Authorization", "Bearer "+patContent.Plaintext)
	writeReq.Header.Set("Content-Type", "application/json")
	writeResp, err := stack.client.Do(writeReq)
	if err != nil {
		t.Fatal(err)
	}
	writeBody, _ := io.ReadAll(writeResp.Body)
	_ = writeResp.Body.Close()
	if writeResp.StatusCode != http.StatusForbidden || writeResp.Header.Get("WWW-Authenticate") != "" || !strings.Contains(string(writeBody), `"policyDenied"`) {
		t.Fatalf("disabled armari:write op: status=%d www=%q body=%s, want 403 policyDenied without WWW-Authenticate",
			writeResp.StatusCode, writeResp.Header.Get("WWW-Authenticate"), string(writeBody))
	}

	// 7.1b: EffectNetwork op requires armari:online via op.EffectiveScopes -> 403 policyDenied WITHOUT WWW-Authenticate.
	if err := op.Register(stack.reg, op.Spec{
		Name:           "ping.check",
		Description:    "synthetic network op for M-I-25 test",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), HTTP: op.On(), MCP: op.Off(op.ReasonProtocolOnly)},
		RequiredScopes: []op.AuthScope{op.ScopeRead},
		Effect:         op.EffectNetwork,
	}, func(context.Context, op.Caller, struct{}) (struct{}, error) {
		return struct{}{}, nil
	}); err != nil {
		t.Fatalf("register synthetic network op: %v", err)
	}
	netReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/ping.check", strings.NewReader(`{}`))
	netReq.Header.Set("Authorization", "Bearer "+patContent.Plaintext)
	netReq.Header.Set("Content-Type", "application/json")
	netResp, err := stack.client.Do(netReq)
	if err != nil {
		t.Fatal(err)
	}
	netBody, _ := io.ReadAll(netResp.Body)
	_ = netResp.Body.Close()
	if netResp.StatusCode != http.StatusForbidden || netResp.Header.Get("WWW-Authenticate") != "" || !strings.Contains(string(netBody), `"policyDenied"`) {
		t.Fatalf("disabled armari:online op: status=%d www=%q body=%s, want 403 policyDenied without WWW-Authenticate",
			netResp.StatusCode, netResp.Header.Get("WWW-Authenticate"), string(netBody))
	}

	// 8.1a: Spoofed Mcp-Method/Mcp-Name headers cannot bypass armari:content scope check on list_notes!
	spoofBody := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"list_notes","arguments":{"selector":{"id":"` + pubID + `"}},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	spoofReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/mcp", strings.NewReader(spoofBody))
	spoofReq.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
	spoofReq.Header.Set("Content-Type", "application/json")
	spoofReq.Header.Set("Accept", "application/json, text/event-stream")
	spoofReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	spoofReq.Header.Set("Mcp-Method", "tools/call")
	spoofReq.Header.Set("Mcp-Name", "get_paper") // Spoofed read-only tool header!
	spoofResp, err := stack.client.Do(spoofReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = spoofResp.Body.Close()
	if spoofResp.StatusCode != http.StatusForbidden || !strings.Contains(spoofResp.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`) {
		t.Fatalf("spoofed Mcp-Name header: status=%d www=%q, want 403 insufficient_scope",
			spoofResp.StatusCode, spoofResp.Header.Get("WWW-Authenticate"))
	}

	// 8.1b: JSON-RPC batch array [get_paper, list_notes] is gated on EVERY item -> 403 insufficient_scope!
	batchBody := `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_paper","arguments":{"selector":{"id":"` + pubID + `"}}}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_notes","arguments":{"selector":{"id":"` + pubID + `"}}}}]`
	batchReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/mcp", strings.NewReader(batchBody))
	batchReq.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
	batchReq.Header.Set("Content-Type", "application/json")
	batchReq.Header.Set("Accept", "application/json, text/event-stream")
	batchReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	batchResp, err := stack.client.Do(batchReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = batchResp.Body.Close()
	if batchResp.StatusCode != http.StatusForbidden || !strings.Contains(batchResp.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`) {
		t.Fatalf("JSON-RPC batch [get_paper, list_notes]: status=%d www=%q, want 403 insufficient_scope",
			batchResp.StatusCode, batchResp.Header.Get("WWW-Authenticate"))
	}

	// 7.3: OAuth grant WITHOUT offline_access MUST NOT mint refresh_token; WITH offline_access MUST mint refresh_token
	// and display offline_access on the consent screen!
	const offlineClientID = "offline-check-client"
	const offlineRedirect = "http://127.0.0.1:48222/cb"
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, offlineClientID, "Offline Check", []string{offlineRedirect}, ""); err != nil {
		t.Fatal(err)
	}
	verifier := "finding73-pkce-verifier-0123456789-ABCDEFGHIJKLMNO"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	noOfflineURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {offlineClientID},
		"redirect_uri":          {offlineRedirect},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/api/v1"},
	}.Encode()
	noOffCode, err := stack.approveConsent(ctx, noOfflineURL)
	if err != nil {
		t.Fatalf("approveConsent without offline_access: %v", err)
	}
	noOffResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {offlineClientID},
		"code":          {noOffCode.Code},
		"redirect_uri":  {offlineRedirect},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var noOffTok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(noOffResp.Body).Decode(&noOffTok)
	_ = noOffResp.Body.Close()
	if noOffResp.StatusCode != http.StatusOK || noOffTok.AccessToken == "" || noOffTok.RefreshToken != "" {
		t.Fatalf("grant without offline_access: status=%d tok=%+v, want access_token only (no refresh_token)", noOffResp.StatusCode, noOffTok)
	}

	withOfflineURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {offlineClientID},
		"redirect_uri":          {offlineRedirect},
		"scope":                 {device.ScopeRead + " offline_access"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/api/v1"},
	}.Encode()
	// Verify consent HTML discloses offline_access.
	consentGetReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, withOfflineURL, nil)
	consentGetReq.AddCookie(stack.cookie)
	consentGetResp, err := stack.client.Do(consentGetReq)
	if err != nil {
		t.Fatal(err)
	}
	consentHTML, _ := io.ReadAll(consentGetResp.Body)
	_ = consentGetResp.Body.Close()
	if !strings.Contains(string(consentHTML), "offline_access") {
		t.Fatalf("consent HTML missing offline_access disclosure: %s", string(consentHTML))
	}
	withOffCode, err := stack.approveConsent(ctx, withOfflineURL)
	if err != nil {
		t.Fatalf("approveConsent with offline_access: %v", err)
	}
	withOffResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {offlineClientID},
		"code":          {withOffCode.Code},
		"redirect_uri":  {offlineRedirect},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var withOffTok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(withOffResp.Body).Decode(&withOffTok)
	_ = withOffResp.Body.Close()
	if withOffResp.StatusCode != http.StatusOK || withOffTok.AccessToken == "" || withOffTok.RefreshToken == "" {
		t.Fatalf("grant with offline_access: status=%d tok=%+v, want both access and refresh tokens", withOffResp.StatusCode, withOffTok)
	}

	// 7.2: /mcp over MaxResponseBytes returns 429 + Retry-After (never truncated 200) and audits rateLimited!
	var recordedOp, recordedOutcome string
	tinyCapHandler, err := httpapi.NewHandler(httpapi.Config{
		Registry:         stack.reg,
		DisableHostCheck: true,
		MaxResponseBytes: 32, // Tiny cap so normal JSON-RPC MCP response overflows.
		Remote: &httpapi.RemoteConfig{
			LibraryID: stack.libA.ID,
			PublicURL: stack.publicURL,
			Tokens:    stack.tokens,
		},
		MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"this payload exceeds 32 bytes cleanly"}]}}`))
		}),
		AuditRecorder: func(_ context.Context, ev authn.AuditEvent) {
			recordedOp = ev.OpName
			recordedOutcome = ev.OutcomeCode
		},
	})
	if err != nil {
		t.Fatalf("NewHandler tinyCap: %v", err)
	}
	capReq := httptest.NewRequest(http.MethodPost, stack.publicURL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_paper","arguments":{"selector":{"id":"`+pubID+`"}}}}`))
	capReq.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
	capReq.Header.Set("Content-Type", "application/json")
	capRec := httptest.NewRecorder()
	tinyCapHandler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusTooManyRequests || capRec.Header().Get("Retry-After") == "" {
		t.Fatalf("/mcp over MaxResponseBytes: status=%d retryAfter=%q body=%s, want 429 with Retry-After",
			capRec.Code, capRec.Header().Get("Retry-After"), capRec.Body.String())
	}
	if recordedOp != "mcp.get_paper" || recordedOutcome != string(errs.CodeRateLimited) {
		t.Fatalf("/mcp overflow audit: op=%q outcome=%q, want mcp.get_paper / rateLimited", recordedOp, recordedOutcome)
	}

	// 7.4: Missing attachment PDF records "404" in audit_logs (not "ok")!
	missReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.publicURL+"/api/v1/attachments/01950000-0000-7000-8000-00000000ffff/pdf", nil)
	missReq.Header.Set("Authorization", "Bearer "+patContent.Plaintext)
	missResp, err := stack.client.Do(missReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = missResp.Body.Close()
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing attachment pdf: status=%d, want 404", missResp.StatusCode)
	}
	pdfAudits, err := stack.devStore.QueryAuditLogs(ctx, device.AuditFilter{Limit: 50})
	if err != nil {
		t.Fatalf("QueryAuditLogs attachment.pdf: %v", err)
	}
	found404 := false
	for _, a := range pdfAudits {
		if a.OpName == "attachment.pdf" && a.OutcomeCode == "404" {
			found404 = true
			break
		}
	}
	if !found404 {
		t.Fatalf("expected attachment.pdf audit entry with outcome_code=404, got %+v", pdfAudits)
	}
}

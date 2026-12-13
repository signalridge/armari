package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
)

// Conformance tests for the built-in OAuth 2.1 AS (RFC 9700, OAuth 2.1, MCP
// authorization spec), covering the gaps listed in the OAuth security review.

const (
	confClientA = "conf-a"
	confRedirA  = "http://127.0.0.1:47001/cb"
	confRedirA2 = "http://127.0.0.1:47001/cb2"
	confClientB = "conf-b"
	confRedirB  = "http://127.0.0.1:47002/cb"
	confVerif   = "conformance-verifier-0123456789-abcdefghijklmnopqrstuv" // 55 chars
)

// fakeClock is a settable clock shared by the server under test.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type confEnv struct {
	*remoteTestStack
	noFollow *http.Client
}

func newConfEnv(t *testing.T, opts ...stackOpt) *confEnv {
	t.Helper()
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil, opts...)
	ctx := context.Background()
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, confClientA, "Conf A", []string{confRedirA, confRedirA2}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, confClientB, "Conf B", []string{confRedirB}, ""); err != nil {
		t.Fatal(err)
	}
	return &confEnv{
		remoteTestStack: stack,
		noFollow: &http.Client{
			Transport:     stack.client.Transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func s256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *confEnv) authQuery(client, redirect string, override map[string]string) url.Values {
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {client},
		"redirect_uri":          {redirect},
		"scope":                 {device.ScopeRead + " offline_access"},
		"code_challenge":        {s256(confVerif)},
		"code_challenge_method": {"S256"},
		"resource":              {e.publicURL + "/mcp"},
		"state":                 {"st-conf-1"},
	}
	for k, v := range override {
		if v == "" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
	}
	return q
}

func (e *confEnv) authURL(q url.Values) string { return e.publicURL + "/oauth/authorize?" + q.Encode() }

// code obtains an approved authorization code for client/redirect (S256 of confVerif).
func (e *confEnv) code(client, redirect string, override map[string]string) string {
	e.t.Helper()
	res, err := e.approveConsent(context.Background(), e.authURL(e.authQuery(client, redirect, override)))
	if err != nil {
		e.t.Fatalf("approveConsent: %v", err)
	}
	return res.Code
}

func (e *confEnv) do(req *http.Request) (*http.Response, []byte) {
	e.t.Helper()
	resp, err := e.noFollow.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (e *confEnv) getAuthorize(q url.Values) (*http.Response, []byte) {
	req, _ := http.NewRequest(http.MethodGet, e.authURL(q), nil)
	req.AddCookie(e.cookie)
	return e.do(req)
}

// token posts to /oauth/token and decodes the JSON body.
func (e *confEnv) token(form url.Values) (int, map[string]any, http.Header) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.publicURL+"/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, body := e.do(req)
	var out map[string]any
	_ = json.Unmarshal(body, &out)
	return resp.StatusCode, out, resp.Header
}

func (e *confEnv) codeForm(code, client, redirect, verifier string) url.Values {
	f := url.Values{
		"grant_type":   {"authorization_code"},
		"client_id":    {client},
		"code":         {code},
		"redirect_uri": {redirect},
		"resource":     {e.publicURL + "/mcp"},
	}
	if verifier != "" {
		f.Set("code_verifier", verifier)
	}
	return f
}

func (e *confEnv) tokens(client, redirect string) (access, refresh string) {
	e.t.Helper()
	status, out, _ := e.token(e.codeForm(e.code(client, redirect, nil), client, redirect, confVerif))
	if status != http.StatusOK {
		e.t.Fatalf("code exchange: %d %v", status, out)
	}
	access, _ = out["access_token"].(string)
	refresh, _ = out["refresh_token"].(string)
	return access, refresh
}

// apiStatus calls a Bearer-protected route and returns the HTTP status.
func (e *confEnv) apiStatus(bearer, path string) int {
	e.t.Helper()
	var req *http.Request
	if strings.HasPrefix(path, "/mcp") {
		req, _ = http.NewRequest(http.MethodPost, e.publicURL+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	} else {
		req, _ = http.NewRequest(http.MethodPost, e.publicURL+path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, _ := e.do(req)
	return resp.StatusCode
}

func errCode(out map[string]any) string {
	s, _ := out["error"].(string)
	return s
}

func TestConformance_AuthorizeRequiresPKCEAndEveryErrorRedirectCarriesIssAndState(t *testing.T) {
	e := newConfEnv(t)
	cases := map[string]struct {
		override map[string]string
		wantErr  string
	}{
		"no code_challenge":           {map[string]string{"code_challenge": "", "code_challenge_method": ""}, "invalid_request"},
		"method missing":              {map[string]string{"code_challenge_method": ""}, "invalid_request"},
		"S256 with empty challenge":   {map[string]string{"code_challenge": ""}, "invalid_request"},
		"plain method":                {map[string]string{"code_challenge_method": "plain"}, "invalid_request"},
		"unsupported response_type":   {map[string]string{"response_type": "token"}, "unsupported_response_type"},
		"unknown scope":               {map[string]string{"scope": "armari:nope"}, "invalid_scope"},
		"admin scope":                 {map[string]string{"scope": "admin"}, "invalid_scope"},
		"only offline_access":         {map[string]string{"scope": "offline_access"}, "invalid_scope"},
		"empty response_type missing": {map[string]string{"response_type": ""}, "unsupported_response_type"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resp, body := e.getAuthorize(e.authQuery(confClientA, confRedirA, tc.override))
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("status=%d body=%s, want 302 error redirect", resp.StatusCode, body)
			}
			loc, err := url.Parse(resp.Header.Get("Location"))
			if err != nil || !strings.HasPrefix(loc.String(), confRedirA+"?") {
				t.Fatalf("redirect must go to the registered redirect_uri, got %q", resp.Header.Get("Location"))
			}
			q := loc.Query()
			if q.Get("error") != tc.wantErr {
				t.Fatalf("error=%q, want %q (%s)", q.Get("error"), tc.wantErr, loc)
			}
			if q.Get("iss") != e.publicURL {
				t.Fatalf("iss=%q, want %q", q.Get("iss"), e.publicURL)
			}
			if q.Get("state") != "st-conf-1" {
				t.Fatalf("state=%q, want echo", q.Get("state"))
			}
			if q.Get("code") != "" {
				t.Fatalf("error redirect must not carry a code: %s", loc)
			}
		})
	}
}

func TestConformance_AuthorizationServerMetadataAndTokenResponseHeaders(t *testing.T) {
	e := newConfEnv(t)
	resp, err := e.client.Get(e.publicURL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Issuer      string   `json:"issuer"`
		Methods     []string `json:"code_challenge_methods_supported"`
		IssParam    bool     `json:"authorization_response_iss_parameter_supported"`
		GrantTypes  []string `json:"grant_types_supported"`
		ResponseTyp []string `json:"response_types_supported"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&meta)
	_ = resp.Body.Close()
	if meta.Issuer != e.publicURL || !meta.IssParam {
		t.Fatalf("issuer=%q iss_param=%v, want %q/true", meta.Issuer, meta.IssParam, e.publicURL)
	}
	if len(meta.Methods) != 1 || meta.Methods[0] != "S256" {
		t.Fatalf("code_challenge_methods_supported=%v, want [S256]", meta.Methods)
	}
	for _, g := range meta.GrantTypes {
		if g == "implicit" || g == "password" {
			t.Fatalf("metadata advertises forbidden grant %q", g)
		}
	}

	status, _, hdr := e.token(e.codeForm(e.code(confClientA, confRedirA, nil), confClientA, confRedirA, confVerif))
	if status != http.StatusOK || !strings.Contains(hdr.Get("Cache-Control"), "no-store") || hdr.Get("Pragma") != "no-cache" {
		t.Fatalf("token response: status=%d Cache-Control=%q Pragma=%q", status, hdr.Get("Cache-Control"), hdr.Get("Pragma"))
	}
	status, _, hdr = e.token(url.Values{"grant_type": {"authorization_code"}})
	if status == http.StatusOK || !strings.Contains(hdr.Get("Cache-Control"), "no-store") {
		t.Fatalf("token error response must also be no-store: status=%d Cache-Control=%q", status, hdr.Get("Cache-Control"))
	}

	// PRM exists only for resources a Resource Server endpoint accepts (L2).
	for path, want := range map[string]int{
		"/.well-known/oauth-protected-resource":               http.StatusOK,
		"/.well-known/oauth-protected-resource/mcp":           http.StatusOK,
		"/.well-known/oauth-protected-resource/api/v1":        http.StatusOK,
		"/.well-known/oauth-protected-resource/libraries/x":   http.StatusNotFound,
		"/.well-known/oauth-protected-resource/anything/else": http.StatusNotFound,
	} {
		r, err := e.client.Get(e.publicURL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("GET %s = %d, want %d", path, r.StatusCode, want)
		}
	}
}

func TestConformance_TokenEndpointPKCEAndCodeBindings(t *testing.T) {
	e := newConfEnv(t)
	cases := []struct {
		name     string
		verifier string
		wantErr  string
	}{
		{"wrong verifier", "another-verifier-0123456789-abcdefghijklmnopqrstuvwxyz", "invalid_grant"},
		{"verifier 42 chars", strings.Repeat("a", 42), "invalid_grant"},
		{"verifier 129 chars", strings.Repeat("a", 129), "invalid_grant"},
		{"verifier missing", "", "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code := e.code(confClientA, confRedirA, nil)
			status, out, _ := e.token(e.codeForm(code, confClientA, confRedirA, tc.verifier))
			if status != http.StatusBadRequest || errCode(out) != tc.wantErr {
				t.Fatalf("status=%d out=%v, want 400 %s", status, out, tc.wantErr)
			}
			if tc.wantErr != "invalid_grant" {
				return // malformed request rejected before the code is touched
			}
			// A failed redemption burns the code: the right verifier no longer works.
			status, out, _ = e.token(e.codeForm(code, confClientA, confRedirA, confVerif))
			if status == http.StatusOK {
				t.Fatalf("code must not be redeemable after a failed attempt: %v", out)
			}
		})
	}

	t.Run("code presented by another client", func(t *testing.T) {
		code := e.code(confClientA, confRedirA, nil)
		status, out, _ := e.token(e.codeForm(code, confClientB, confRedirB, confVerif))
		if status != http.StatusBadRequest || errCode(out) != "invalid_grant" {
			t.Fatalf("status=%d out=%v, want 400 invalid_grant", status, out)
		}
	})
	t.Run("code redeemed with a different registered redirect_uri", func(t *testing.T) {
		code := e.code(confClientA, confRedirA, nil)
		status, out, _ := e.token(e.codeForm(code, confClientA, confRedirA2, confVerif))
		if status != http.StatusBadRequest || errCode(out) != "invalid_grant" {
			t.Fatalf("status=%d out=%v, want 400 invalid_grant", status, out)
		}
	})
	t.Run("code redeemed with a different redirect port is not the authorized redirect", func(t *testing.T) {
		code := e.code(confClientA, confRedirA, nil)
		status, out, _ := e.token(e.codeForm(code, confClientA, "http://127.0.0.1:59999/cb", confVerif))
		if status != http.StatusBadRequest || errCode(out) != "invalid_grant" {
			t.Fatalf("status=%d out=%v, want 400 invalid_grant", status, out)
		}
	})
}

func TestConformance_CodeExpiryWithFakeClock(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := newConfEnv(t, withClock(clock))

	code := e.code(confClientA, confRedirA, nil)
	mu.Lock()
	now = now.Add(61 * time.Second) // DefaultAuthCodeTTL is 60 s
	mu.Unlock()
	status, out, _ := e.token(e.codeForm(code, confClientA, confRedirA, confVerif))
	if status != http.StatusBadRequest || errCode(out) != "invalid_grant" {
		t.Fatalf("expired code: status=%d out=%v, want 400 invalid_grant", status, out)
	}
	// Just inside the TTL it still works.
	code = e.code(confClientA, confRedirA, nil)
	mu.Lock()
	now = now.Add(59 * time.Second)
	mu.Unlock()
	if status, out, _ = e.token(e.codeForm(code, confClientA, confRedirA, confVerif)); status != http.StatusOK {
		t.Fatalf("code redeemed at 59 s: status=%d out=%v", status, out)
	}
}

// TestConformance_ConcurrentDoubleRedemptionLeavesNoSurvivingToken (L1): the code
// is consumed and its tokens stored in one transaction, so whichever racing
// redemption wins, the replay revokes the winner's family and nothing survives.
func TestConformance_ConcurrentDoubleRedemptionLeavesNoSurvivingToken(t *testing.T) {
	e := newConfEnv(t, withAuthFailureBurst(1000))
	for i := 0; i < 12; i++ {
		code := e.code(confClientA, confRedirA, nil)
		var wg sync.WaitGroup
		type result struct {
			status int
			out    map[string]any
		}
		results := make([]result, 2)
		for j := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, out, _ := e.token(e.codeForm(code, confClientA, confRedirA, confVerif))
				results[j] = result{st, out}
			}()
		}
		wg.Wait()
		ok := 0
		for _, r := range results {
			if r.status == http.StatusOK {
				ok++
			}
		}
		if ok != 1 {
			t.Fatalf("iteration %d: %d successful redemptions (%v), want exactly 1", i, ok, results)
		}
		for _, r := range results {
			if r.status != http.StatusOK {
				continue
			}
			access, _ := r.out["access_token"].(string)
			if got := e.apiStatus(access, "/mcp"); got != http.StatusUnauthorized {
				t.Fatalf("iteration %d: access token survived a code replay (status %d)", i, got)
			}
		}
	}
}

func TestConformance_ResourceMismatchAtTokenAndRefresh(t *testing.T) {
	e := newConfEnv(t)

	code := e.code(confClientA, confRedirA, nil)
	form := e.codeForm(code, confClientA, confRedirA, confVerif)
	form.Set("resource", e.publicURL+"/api/v1")
	if status, out, _ := e.token(form); status != http.StatusBadRequest || errCode(out) != "invalid_target" {
		t.Fatalf("code grant resource mismatch: status=%d out=%v, want 400 invalid_target", status, out)
	}

	access, refresh := e.tokens(confClientA, confRedirA)
	if refresh == "" || access == "" {
		t.Fatal("expected access and refresh token")
	}
	bad := url.Values{
		"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {refresh},
		"resource": {e.publicURL + "/api/v1"},
	}
	if status, out, _ := e.token(bad); status != http.StatusBadRequest || errCode(out) != "invalid_target" {
		t.Fatalf("refresh resource mismatch: status=%d out=%v, want 400 invalid_target", status, out)
	}
	// No rotation happened on the mismatch: the very same refresh token still works.
	good := url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {refresh}, "resource": {e.publicURL + "/mcp"}}
	if status, out, _ := e.token(good); status != http.StatusOK {
		t.Fatalf("refresh after mismatch must still work (no rotation): status=%d out=%v", status, out)
	}
}

func TestConformance_AudienceByPathAndRootResource(t *testing.T) {
	e := newConfEnv(t)
	mcpTok, _ := e.tokens(confClientA, confRedirA)

	code := e.code(confClientA, confRedirA, map[string]string{"resource": e.publicURL + "/api/v1"})
	form := e.codeForm(code, confClientA, confRedirA, confVerif)
	form.Set("resource", e.publicURL+"/api/v1")
	_, out, _ := e.token(form)
	apiTok, _ := out["access_token"].(string)

	code = e.code(confClientA, confRedirA, map[string]string{"resource": e.publicURL})
	form = e.codeForm(code, confClientA, confRedirA, confVerif)
	form.Set("resource", e.publicURL)
	_, out, _ = e.token(form)
	rootTok, _ := out["access_token"].(string)
	if mcpTok == "" || apiTok == "" || rootTok == "" {
		t.Fatalf("missing tokens: %q %q %q", mcpTok, apiTok, rootTok)
	}

	if got := e.apiStatus(mcpTok, "/api/v1/ops/paper.list"); got != http.StatusUnauthorized {
		t.Fatalf("/mcp-audience token on /api/v1 = %d, want 401", got)
	}
	if got := e.apiStatus(apiTok, "/mcp"); got != http.StatusUnauthorized {
		t.Fatalf("/api/v1-audience token on /mcp = %d, want 401", got)
	}
	if got := e.apiStatus(mcpTok, "/mcp"); got == http.StatusUnauthorized || got == http.StatusForbidden {
		t.Fatalf("/mcp token on /mcp = %d, want accepted", got)
	}
	if got := e.apiStatus(apiTok, "/api/v1/ops/paper.list"); got == http.StatusUnauthorized {
		t.Fatalf("/api/v1 token on /api/v1 = %d, want accepted", got)
	}
	// Pinned behaviour (L3): a root-resource token is valid for both endpoints.
	if got := e.apiStatus(rootTok, "/mcp"); got == http.StatusUnauthorized {
		t.Fatalf("root-resource token on /mcp = %d, want accepted", got)
	}
	if got := e.apiStatus(rootTok, "/api/v1/ops/paper.list"); got == http.StatusUnauthorized {
		t.Fatalf("root-resource token on /api/v1 = %d, want accepted", got)
	}
}

func TestConformance_RefreshTokenHandling(t *testing.T) {
	e := newConfEnv(t)
	access, refresh := e.tokens(confClientA, confRedirA)

	if got := e.apiStatus(refresh, "/mcp"); got != http.StatusUnauthorized {
		t.Fatalf("refresh token used as Bearer = %d, want 401", got)
	}
	// An access token is not a refresh token.
	status, out, _ := e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {access}})
	if status != http.StatusBadRequest || errCode(out) != "invalid_grant" {
		t.Fatalf("access token as refresh token: status=%d out=%v, want 400 invalid_grant", status, out)
	}
	// Another client cannot redeem the refresh token, and the legitimate holder is unaffected.
	status, out, _ = e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientB}, "refresh_token": {refresh}})
	if status != http.StatusBadRequest || errCode(out) != "invalid_grant" {
		t.Fatalf("refresh by another client: status=%d out=%v, want 400 invalid_grant", status, out)
	}
	if got := e.apiStatus(access, "/mcp"); got == http.StatusUnauthorized {
		t.Fatalf("access token revoked by another client's refresh attempt")
	}
	if status, out, _ = e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {refresh}}); status != http.StatusOK {
		t.Fatalf("owner refresh after foreign attempt: status=%d out=%v", status, out)
	}
}

func TestConformance_RevokeEndpointIsClientScoped(t *testing.T) {
	e := newConfEnv(t)
	access, refresh := e.tokens(confClientA, confRedirA)

	revoke := func(client, token string) int {
		req, _ := http.NewRequest(http.MethodPost, e.publicURL+"/oauth/revoke", strings.NewReader(url.Values{"client_id": {client}, "token": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, _ := e.do(req)
		return resp.StatusCode
	}
	if got := revoke(confClientB, refresh); got != http.StatusOK {
		t.Fatalf("foreign revoke = %d, want 200 (RFC 7009)", got)
	}
	if got := e.apiStatus(access, "/mcp"); got == http.StatusUnauthorized {
		t.Fatal("another client's revoke call revoked this client's token")
	}
	if got := revoke(confClientA, refresh); got != http.StatusOK {
		t.Fatalf("own revoke = %d, want 200", got)
	}
	if got := e.apiStatus(access, "/mcp"); got != http.StatusUnauthorized {
		t.Fatalf("access token after revoking its refresh token = %d, want 401 (whole family)", got)
	}
}

func TestConformance_ConsentPostCSRFNonceAndDeny(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := newConfEnv(t, withClock(clock), withConsentTTL(2*time.Minute))

	consentToken := func() string {
		resp, body := e.getAuthorize(e.authQuery(confClientA, confRedirA, nil))
		m := consentTokenInputRE.FindSubmatch(body)
		if resp.StatusCode != http.StatusOK || len(m) != 2 {
			t.Fatalf("consent page: %d %s", resp.StatusCode, body)
		}
		return string(m[1])
	}
	post := func(token, decision string, mod func(*http.Request)) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, e.publicURL+"/oauth/authorize", strings.NewReader(url.Values{"consent_token": {token}, "decision": {decision}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", e.publicURL)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(e.cookie)
		if mod != nil {
			mod(req)
		}
		return e.do(req)
	}

	for name, mod := range map[string]func(*http.Request){
		"foreign Origin":       func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"Origin null":          func(r *http.Request) { r.Header.Set("Origin", "null") },
		"Sec-Fetch-Site cross": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
	} {
		if resp, body := post(consentToken(), "approve", mod); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: status=%d body=%s, want 403", name, resp.StatusCode, body)
		}
	}

	// Single use: the second POST with the same nonce is refused.
	tok := consentToken()
	if resp, body := post(tok, "approve", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("first approve: %d %s", resp.StatusCode, body)
	}
	if resp, _ := post(tok, "approve", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("nonce reuse: status=%d, want 403", resp.StatusCode)
	}
	// Unknown nonce.
	if resp, _ := post("not-a-nonce", "approve", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unknown nonce: status=%d, want 403", resp.StatusCode)
	}
	// Another owner session's nonce is refused: bind a second session and use its cookie.
	tokOther := consentToken()
	boot, err := e.devStore.IssueBootstrapLink(context.Background(), "second", 15*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	breq, _ := http.NewRequest(http.MethodPost, e.publicURL+"/auth/bootstrap", strings.NewReader(url.Values{"token": {boot.Token}}.Encode()))
	breq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	breq.Header.Set("Origin", e.publicURL)
	breq.Header.Set("Sec-Fetch-Site", "same-origin")
	bresp, _ := e.do(breq)
	if len(bresp.Cookies()) == 0 {
		t.Fatalf("second bootstrap failed: %d", bresp.StatusCode)
	}
	other := bresp.Cookies()[0]
	if resp, _ := post(tokOther, "approve", func(r *http.Request) {
		r.Header.Del("Cookie")
		r.AddCookie(other)
	}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("nonce of another session: status=%d, want 403", resp.StatusCode)
	}

	// Expired nonce.
	tokOld := consentToken()
	mu.Lock()
	now = now.Add(3 * time.Minute)
	mu.Unlock()
	if resp, _ := post(tokOld, "approve", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expired nonce: status=%d, want 403", resp.StatusCode)
	}

	// Deny: navigates to the redirect_uri with access_denied, iss and state; no code.
	resp, body := post(consentToken(), "deny", nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Location") != "" {
		t.Fatalf("deny: status=%d Location=%q, want 200 navigation page", resp.StatusCode, resp.Header.Get("Location"))
	}
	target, err := url.Parse(navigationTarget(t, body))
	if err != nil {
		t.Fatal(err)
	}
	q := target.Query()
	if q.Get("error") != "access_denied" || q.Get("iss") != e.publicURL || q.Get("state") != "st-conf-1" || q.Get("code") != "" {
		t.Fatalf("deny redirect = %s", target)
	}
}

func TestConformance_LoopbackRedirectPortMatching(t *testing.T) {
	ctx := context.Background()
	e := newConfEnv(t)
	if _, err := e.oauthSrv.RegisterPreregisteredClient(ctx, "conf-loop", "Loop", []string{
		"http://127.0.0.1/cb", "http://[::1]/cb6", "http://localhost:5555/cb", "https://app.example.com:8443/cb", "myapp://callback",
	}, ""); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		redirect string
		want     bool
	}{
		{"http://127.0.0.1:61234/cb", true},        // ephemeral port on IPv4 loopback
		{"http://127.0.0.1/cb", true},              // exact
		{"http://[::1]:49152/cb6", true},           // ephemeral port on IPv6 loopback
		{"http://127.0.0.1:61234/other", false},    // different path
		{"http://127.0.0.1:61234/cb?x=1", false},   // different query
		{"http://localhost:5556/cb", false},        // localhost is exact-match only
		{"http://localhost:5555/cb", true},         // exact
		{"https://app.example.com:9443/cb", false}, // non-loopback: port must match
		{"https://app.example.com:8443/cb", true},
		{"myapp://callback", true},
		{"myapp://other", false},
		{"http://127.0.0.2:61234/cb", false}, // different host
	}
	for _, tc := range cases {
		resp, body := e.getAuthorize(e.authQuery("conf-loop", tc.redirect, nil))
		got := resp.StatusCode == http.StatusOK
		if got != tc.want {
			t.Fatalf("redirect %q: status=%d body=%.200s, want accepted=%v", tc.redirect, resp.StatusCode, body, tc.want)
		}
		if !tc.want && resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("redirect %q: status=%d, want 400 JSON error (never redirect to an unregistered URI)", tc.redirect, resp.StatusCode)
		}
	}
	// The code is bound to the port actually authorized.
	redirect := "http://127.0.0.1:61234/cb"
	res, err := e.approveConsent(ctx, e.authURL(e.authQuery("conf-loop", redirect, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if status, out, _ := e.token(e.codeForm(res.Code, "conf-loop", "http://127.0.0.1:61235/cb", confVerif)); status != http.StatusBadRequest {
		t.Fatalf("code redeemed on another port: status=%d out=%v, want 400", status, out)
	}
}

func TestConformance_OwnerCredentialRotationAndPasskeyRevokeRevokeOAuthGrants(t *testing.T) {
	ctx := context.Background()
	t.Run("owner credential rotation", func(t *testing.T) {
		e := newConfEnv(t)
		access, refresh := e.tokens(confClientA, confRedirA)
		if got := e.apiStatus(access, "/mcp"); got == http.StatusUnauthorized {
			t.Fatalf("token should work before rotation, got %d", got)
		}
		if _, err := e.ownerAuth.RotateOwnerCredential(ctx, "brand-new-owner-credential"); err != nil {
			t.Fatal(err)
		}
		if got := e.apiStatus(access, "/mcp"); got != http.StatusUnauthorized {
			t.Fatalf("access token after rotation = %d, want 401", got)
		}
		status, out, _ := e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {refresh}})
		if status == http.StatusOK {
			t.Fatalf("refresh token survived owner credential rotation: %v", out)
		}
	})
	t.Run("passkey revoke", func(t *testing.T) {
		e := newConfEnv(t)
		e.enrollPasskey()
		access, refresh := e.tokens(confClientA, confRedirA)
		pks, err := e.devStore.ListPasskeys(ctx, false)
		if err != nil || len(pks) != 1 {
			t.Fatalf("ListPasskeys: %v %v", pks, err)
		}
		if err := e.devStore.RevokePasskey(ctx, pks[0].ID); err != nil {
			t.Fatal(err)
		}
		if got := e.apiStatus(access, "/mcp"); got != http.StatusUnauthorized {
			t.Fatalf("access token after passkey revoke = %d, want 401", got)
		}
		if status, out, _ := e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {refresh}}); status == http.StatusOK {
			t.Fatalf("refresh token survived passkey revoke: %v", out)
		}
	})
}

func TestConformance_RefreshFamilyHasAbsoluteLifetime(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	e := newConfEnv(t, withClock(clock), withFamilyMaxAge(48*time.Hour))

	_, refresh := e.tokens(confClientA, confRedirA)
	for _, step := range []time.Duration{20 * time.Hour, 20 * time.Hour} { // t=20h, t=40h: still inside the family lifetime
		advance(step)
		status, out, _ := e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {refresh}})
		if status != http.StatusOK {
			t.Fatalf("refresh inside family lifetime: status=%d out=%v", status, out)
		}
		refresh, _ = out["refresh_token"].(string)
	}
	advance(10 * time.Hour) // t=50h > 48h
	status, out, _ := e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {confClientA}, "refresh_token": {refresh}})
	if status != http.StatusBadRequest || errCode(out) != "invalid_grant" {
		t.Fatalf("refresh past the family lifetime: status=%d out=%v, want 400 invalid_grant", status, out)
	}
}

// authorizeURLForTest builds an authorize URL (S256, state "e2e-state") for browser tests.
func (s *remoteTestStack) authorizeURLForTest(client, redirect, resource string) string {
	return s.publicURL + "/oauth/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect},
		"scope": {device.ScopeRead}, "code_challenge": {s256(confVerif)}, "code_challenge_method": {"S256"},
		"resource": {resource}, "state": {"e2e-state"},
	}.Encode()
}

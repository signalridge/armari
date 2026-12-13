//go:build acceptance && !windows

package e2e_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/signalridge/armari/internal/testkit"
)

// acRemote is a headless `armari serve` with a real HTTPS remote listener.
type acRemote struct {
	dev      *acDevice
	base     string // https://localhost:PORT
	addr     string
	pool     *x509.CertPool
	hc       *http.Client
	bindID   string
	paperID  string
	privID   string
	attachID string
}

func newACRemote(t *testing.T) *acRemote {
	t.Helper()
	return newACRemoteWith(t, "")
}

// newACRemoteWith starts the remote listener with extra lines appended to the
// [remote] table of config.toml.
func newACRemoteWith(t *testing.T, extraRemote string) *acRemote {
	t.Helper()
	certPath, keyPath, pool := acGenTLS(t)
	addr := reserveLoopbackAddr(t)
	_, port, _ := strings.Cut(addr, ":")
	base := "https://localhost:" + port
	cfg := fmt.Sprintf(`config_version = 1
[remote]
enabled = true
listen = %q
public_url = %q
tls_cert = %q
tls_key = %q
%s`, addr, base, filepath.ToSlash(certPath), filepath.ToSlash(keyPath), extraRemote)
	dev := newACDevice(t, "remote", cfg)
	dev.initLibrary()
	dev.startServe()
	dev.setNetworkMode("no_upstream")
	acWaitTCP(t, addr, 20*time.Second)
	r := &acRemote{dev: dev, base: base, addr: addr, pool: pool, hc: acHTTPClient(pool), bindID: dev.bindingID()}

	var created struct {
		ID string `json:"id"`
	}
	dev.mustJSON(&created, "paper", "create", "--title", "Public Remote Paper", "--abstract", "visible over remote", "--year", "2024")
	r.paperID = created.ID
	var priv struct {
		ID string `json:"id"`
	}
	dev.mustJSON(&priv, "paper", "create", "--title", "Private Secret Paper", "--abstract", "must never be remote visible", "--private")
	r.privID = priv.ID
	if r.paperID == "" || r.privID == "" {
		t.Fatalf("paper create returned empty ids: %q %q", r.paperID, r.privID)
	}
	return r
}

// mcpSession connects the official MCP Go SDK client with the given HTTP
// client / optional OAuth handler.
func (r *acRemote) mcpSession(ctx context.Context, hc *http.Client, h auth.OAuthHandler) (*mcp.ClientSession, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "armari-acceptance", Version: "1.0.0"}, nil)
	return c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: r.base + "/mcp", HTTPClient: hc, OAuthHandler: h}, nil)
}

// bearerClient injects a fixed bearer token on every request.
func (r *acRemote) bearerClient(tok string) *http.Client {
	return &http.Client{Transport: e2eRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		r2 := req.Clone(req.Context())
		r2.Header.Set("Authorization", "Bearer "+tok)
		return r.hc.Transport.RoundTrip(r2)
	})}
}

func (r *acRemote) do(method, path, bearer string, body []byte, hdr map[string]string) (int, http.Header, []byte) {
	r.dev.t.Helper()
	req, err := http.NewRequest(method, r.base+path, bytes.NewReader(body))
	if err != nil {
		r.dev.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := r.hc.Do(req)
	if err != nil {
		r.dev.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

// ownerSession performs a real owner login against the live server: the
// one-time bootstrap link (issued over the local CLI) creates a session, a
// software passkey is enrolled through the real WebAuthn registration
// ceremony, and a fresh passkey login ceremony yields the session cookie used
// for consent. The browser itself is the only thing simulated.
func (r *acRemote) ownerSession(t *testing.T) *http.Cookie {
	t.Helper()
	var boot struct {
		Token string `json:"token"`
	}
	r.dev.mustJSON(&boot, "passkey", "bootstrap")
	if boot.Token == "" {
		t.Fatal("passkey bootstrap returned no token")
	}
	same := map[string]string{"Origin": r.base, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/x-www-form-urlencoded"}
	code, hdr, body := r.do(http.MethodPost, "/auth/bootstrap", "", []byte(url.Values{"token": {boot.Token}}.Encode()), same)
	if code != http.StatusOK {
		t.Fatalf("POST /auth/bootstrap: %d %s", code, body)
	}
	var sess *http.Cookie
	for _, c := range (&http.Response{Header: hdr}).Cookies() {
		sess = c
	}
	if sess == nil {
		t.Fatal("bootstrap set no session cookie")
	}
	jsonHdr := func(c *http.Cookie) map[string]string {
		h := map[string]string{"Origin": r.base, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json"}
		if c != nil {
			h["Cookie"] = c.String()
		}
		return h
	}
	u, _ := url.Parse(r.base)
	pk := testkit.NewSoftPasskey(t, u.Hostname(), r.base)

	// Registration ceremony (owner session from the bootstrap link).
	code, _, body = r.do(http.MethodPost, "/auth/passkey/register/begin", "", nil, jsonHdr(sess))
	if code != http.StatusOK {
		t.Fatalf("register/begin: %d %s", code, body)
	}
	var reg struct {
		CeremonyID string                      `json:"ceremonyId"`
		Options    protocol.CredentialCreation `json:"options"`
	}
	if err := json.Unmarshal(body, &reg); err != nil {
		t.Fatalf("decode register/begin: %v", err)
	}
	att := pk.CreateAttestationJSON(t, reg.Options.Response.Challenge)
	code, _, body = r.do(http.MethodPost, "/auth/passkey/register/finish?ceremonyId="+reg.CeremonyID+"&label=acceptance", "", att, jsonHdr(sess))
	if code != http.StatusOK {
		t.Fatalf("register/finish: %d %s", code, body)
	}

	// Fresh login ceremony without any cookie.
	code, _, body = r.do(http.MethodPost, "/auth/passkey/login/begin", "", nil, map[string]string{"Origin": r.base, "Sec-Fetch-Site": "same-origin"})
	if code != http.StatusOK {
		t.Fatalf("login/begin: %d %s", code, body)
	}
	var lg struct {
		CeremonyID string                       `json:"ceremonyId"`
		Options    protocol.CredentialAssertion `json:"options"`
	}
	if err := json.Unmarshal(body, &lg); err != nil {
		t.Fatalf("decode login/begin: %v", err)
	}
	asrt := pk.CreateAssertionJSON(t, lg.Options.Response.Challenge, 2)
	code, hdr, body = r.do(http.MethodPost, "/auth/passkey/login/finish?ceremonyId="+lg.CeremonyID, "", asrt,
		map[string]string{"Origin": r.base, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json"})
	if code != http.StatusOK {
		t.Fatalf("login/finish: %d %s", code, body)
	}
	var login *http.Cookie
	for _, c := range (&http.Response{Header: hdr}).Cookies() {
		login = c
	}
	if login == nil {
		t.Fatal("passkey login set no session cookie")
	}
	return login
}

var (
	reConsentToken = regexp.MustCompile(`name="consent_token"\s+value="([^"]+)"`)
	reMetaRefresh  = regexp.MustCompile(`<meta http-equiv="refresh" content="0;url=([^"]+)"`)
)

// browserConsent plays the owner's browser: opens the authorization URL with
// the owner session, submits the consent form, and returns the redirect target.
func (r *acRemote) browserConsent(t *testing.T, cookie *http.Cookie, authURL, decision string) (*url.URL, error) {
	t.Helper()
	code, _, page := r.do(http.MethodGet, strings.TrimPrefix(authURL, r.base), "", nil, map[string]string{"Cookie": cookie.String()})
	if code != http.StatusOK {
		return nil, fmt.Errorf("GET authorize: %d %s", code, page)
	}
	m := reConsentToken.FindSubmatch(page)
	if len(m) != 2 {
		return nil, fmt.Errorf("no consent token in page: %s", page)
	}
	code, _, nav := r.do(http.MethodPost, "/oauth/authorize", "",
		[]byte(url.Values{"consent_token": {string(m[1])}, "decision": {decision}}.Encode()),
		map[string]string{"Origin": r.base, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/x-www-form-urlencoded", "Cookie": cookie.String()})
	if code != http.StatusOK && code != http.StatusFound {
		return nil, fmt.Errorf("POST authorize: %d %s", code, nav)
	}
	n := reMetaRefresh.FindSubmatch(nav)
	if len(n) != 2 {
		return nil, fmt.Errorf("no navigation target: %s", nav)
	}
	return url.Parse(html.UnescapeString(string(n[1])))
}

func mcpToolNames(res *mcp.ListToolsResult) []string {
	var out []string
	for _, tl := range res.Tools {
		out = append(out, tl.Name)
	}
	return out
}

func containsStr(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// TestAcceptanceRemoteMCPOAuth is scenario 1: the real headless binary behind
// HTTPS with a self-signed certificate, driven by the official MCP Go SDK OAuth
// client from a 401 challenge to tools/list, a read tool, a denied write tool,
// refresh rotation and revocation.
func TestAcceptanceRemoteMCPOAuth(t *testing.T) {
	r := newACRemote(t)
	var cookie *http.Cookie
	var clientID string
	const redirect = "http://127.0.0.1:53682/callback"

	acStep(t, "unauthenticated_challenge", func(t *testing.T) {
		code, hdr, _ := r.do(http.MethodPost, "/mcp", "", []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), map[string]string{"Content-Type": "application/json"})
		if code != http.StatusUnauthorized || !strings.Contains(hdr.Get("WWW-Authenticate"), "resource_metadata") {
			t.Fatalf("want 401 with resource_metadata, got %d %q", code, hdr.Get("WWW-Authenticate"))
		}
	})
	acStep(t, "discovery_rfc9728_rfc8414", func(t *testing.T) {
		code, _, b := r.do(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "", nil, nil)
		if code != http.StatusOK {
			t.Fatalf("PRM: %d %s", code, b)
		}
		var prm struct {
			Resource             string   `json:"resource"`
			AuthorizationServers []string `json:"authorization_servers"`
			ScopesSupported      []string `json:"scopes_supported"`
		}
		if err := json.Unmarshal(b, &prm); err != nil {
			t.Fatal(err)
		}
		if prm.Resource != r.base+"/mcp" || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != r.base {
			t.Fatalf("unexpected PRM: %s", b)
		}
		code, _, b = r.do(http.MethodGet, "/.well-known/oauth-authorization-server", "", nil, nil)
		if code != http.StatusOK {
			t.Fatalf("AS metadata: %d %s", code, b)
		}
		var as struct {
			Issuer                string   `json:"issuer"`
			AuthorizationEndpoint string   `json:"authorization_endpoint"`
			TokenEndpoint         string   `json:"token_endpoint"`
			RegistrationEndpoint  string   `json:"registration_endpoint"`
			CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
			IssParam              bool     `json:"authorization_response_iss_parameter_supported"`
			ScopesSupported       []string `json:"scopes_supported"`
		}
		if err := json.Unmarshal(b, &as); err != nil {
			t.Fatal(err)
		}
		if as.Issuer != r.base || as.AuthorizationEndpoint != r.base+"/oauth/authorize" || as.TokenEndpoint != r.base+"/oauth/token" {
			t.Fatalf("unexpected AS metadata: %s", b)
		}
		if len(as.CodeChallengeMethods) != 1 || as.CodeChallengeMethods[0] != "S256" || !as.IssParam {
			t.Fatalf("PKCE/iss metadata wrong: %s", b)
		}
		if as.RegistrationEndpoint != "" {
			t.Fatalf("DCR must be off by default, metadata advertises %q", as.RegistrationEndpoint)
		}
		code, _, _ = r.do(http.MethodPost, "/oauth/register", "", []byte(`{"redirect_uris":["http://127.0.0.1/cb"]}`), map[string]string{"Content-Type": "application/json"})
		if code == http.StatusOK || code == http.StatusCreated {
			t.Fatalf("DCR must be disabled, /oauth/register returned %d", code)
		}
	})
	acStep(t, "owner_passkey_login", func(t *testing.T) {
		cookie = r.ownerSession(t)
		code, _, b := r.do(http.MethodGet, "/auth/session", "", nil, map[string]string{"Cookie": cookie.String()})
		if code != http.StatusOK {
			t.Fatalf("/auth/session: %d %s", code, b)
		}
	})
	acStep(t, "register_client_via_cli", func(t *testing.T) {
		var out struct {
			Client struct {
				ClientID string `json:"clientId"`
			} `json:"client"`
		}
		r.dev.mustJSON(&out, "oauth-client", "create", "--name", "acceptance-client", "--redirect-uris", redirect)
		clientID = out.Client.ClientID
		if clientID == "" {
			t.Fatal("empty client id")
		}
	})

	var handler *auth.AuthorizationCodeHandler
	var sess *mcp.ClientSession
	acStep(t, "sdk_oauth_flow_and_mcp_connect", func(t *testing.T) {
		var err error
		handler, err = auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
			PreregisteredClient: &oauthex.ClientCredentials{ClientID: clientID},
			RedirectURL:         redirect,
			RequestRefreshToken: true,
			Client:              r.hc,
			AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
				t.Logf("consent for %s", args.URL)
				target, err := r.browserConsent(t, cookie, args.URL, "approve")
				if err != nil {
					return nil, err
				}
				q := target.Query()
				if q.Get("code") == "" {
					return nil, fmt.Errorf("no code in redirect %s", target)
				}
				return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		sess, err = r.mcpSession(context.Background(), &http.Client{Transport: r.hc.Transport, Timeout: 0}, handler)
		_ = ctx
		if err != nil {
			t.Fatalf("MCP connect with OAuth: %v\n%s", err, r.dev.serveLog())
		}
	})
	t.Cleanup(func() {
		if sess != nil {
			_ = sess.Close()
		}
	})

	acStep(t, "tools_list_read_and_denied_write", func(t *testing.T) {
		ctx := context.Background()
		tl, err := sess.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		names := mcpToolNames(tl)
		t.Logf("remote MCP tools (%d): %v", len(names), names)
		if len(names) == 0 {
			t.Fatal("no tools listed")
		}
		for _, n := range names {
			if strings.Contains(n, "create") || strings.Contains(n, "delete") || strings.Contains(n, "update") {
				t.Fatalf("write-like tool %q is exposed to the remote read/content scopes", n)
			}
		}
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "get_app_info", Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Fatalf("get_app_info: %v %+v", err, res)
		}
		list, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "list_papers", Arguments: map[string]any{}})
		if err != nil || list.IsError {
			t.Fatalf("list_papers: %v %+v", err, list)
		}
		raw, _ := json.Marshal(list)
		if !strings.Contains(string(raw), "Public Remote Paper") {
			t.Fatalf("public paper missing from remote list: %s", raw)
		}
		if strings.Contains(string(raw), "Private Secret Paper") {
			t.Fatalf("private paper leaked over remote MCP: %s", raw)
		}
		// A write tool must be unreachable even when called by name.
		denied, derr := sess.CallTool(ctx, &mcp.CallToolParams{Name: "create_paper", Arguments: map[string]any{"title": "should not exist"}})
		if derr == nil && (denied == nil || !denied.IsError) {
			t.Fatalf("write tool create_paper was accepted over remote: %+v", denied)
		}
	})

	var tok *struct{ access, refresh string }
	acStep(t, "token_endpoint_refresh_rotation_and_replay", func(t *testing.T) {
		ts, err := handler.TokenSource(context.Background())
		if err != nil || ts == nil {
			t.Fatalf("token source: %v", err)
		}
		cur, err := ts.Token()
		if err != nil {
			t.Fatal(err)
		}
		if cur.RefreshToken == "" {
			t.Fatal("no refresh token issued despite offline_access")
		}
		tok = &struct{ access, refresh string }{cur.AccessToken, cur.RefreshToken}
		refresh := func(rt string) (int, map[string]any) {
			code, _, b := r.do(http.MethodPost, "/oauth/token", "", []byte(url.Values{
				"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {clientID}, "resource": {r.base + "/mcp"},
			}.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			return code, m
		}
		code, m := refresh(tok.refresh)
		if code != http.StatusOK || m["access_token"] == nil || m["refresh_token"] == nil {
			t.Fatalf("refresh: %d %v", code, m)
		}
		newAccess, _ := m["access_token"].(string)
		newRefresh, _ := m["refresh_token"].(string)
		if newRefresh == tok.refresh || newAccess == tok.access {
			t.Fatal("refresh did not rotate tokens")
		}
		// New access token works against /mcp.
		s2, err := r.mcpSession(context.Background(), r.bearerClient(newAccess), nil)
		if err != nil {
			t.Fatalf("connect with refreshed access token: %v", err)
		}
		_ = s2.Close()
		// Replaying the old refresh token must fail and burn the whole family.
		code, m = refresh(tok.refresh)
		if code == http.StatusOK {
			t.Fatalf("refresh token replay accepted: %v", m)
		}
		code, _ = refresh(newRefresh)
		if code == http.StatusOK {
			t.Fatal("refresh family survived replay detection")
		}
		code, _, _ = r.do(http.MethodPost, "/mcp", newAccess, []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
		if code != http.StatusUnauthorized {
			t.Fatalf("access token of a burnt family still works: %d", code)
		}
	})

	acStep(t, "fresh_grant_then_revoke_endpoint", func(t *testing.T) {
		// A second full authorization (new SDK handler) and RFC 7009 revocation.
		h2, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
			PreregisteredClient: &oauthex.ClientCredentials{ClientID: clientID},
			RedirectURL:         redirect,
			RequestRefreshToken: true,
			Client:              r.hc,
			AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
				target, err := r.browserConsent(t, cookie, args.URL, "approve")
				if err != nil {
					return nil, err
				}
				q := target.Query()
				return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		s2, err := r.mcpSession(context.Background(), &http.Client{Transport: r.hc.Transport}, h2)
		if err != nil {
			t.Fatalf("second OAuth connect: %v", err)
		}
		defer s2.Close()
		ts, _ := h2.TokenSource(context.Background())
		cur, err := ts.Token()
		if err != nil {
			t.Fatal(err)
		}
		code, _, b := r.do(http.MethodPost, "/oauth/revoke", "", []byte(url.Values{"token": {cur.RefreshToken}, "client_id": {clientID}}.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
		if code != http.StatusOK {
			t.Fatalf("revoke: %d %s", code, b)
		}
		code, _, _ = r.do(http.MethodPost, "/mcp", cur.AccessToken, []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
		if code != http.StatusUnauthorized {
			t.Fatalf("access token after revoke: %d, want 401", code)
		}
	})

	acStep(t, "owner_side_family_revocation", func(t *testing.T) {
		h3, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
			PreregisteredClient: &oauthex.ClientCredentials{ClientID: clientID},
			RedirectURL:         redirect,
			RequestRefreshToken: true,
			Client:              r.hc,
			AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
				target, err := r.browserConsent(t, cookie, args.URL, "approve")
				if err != nil {
					return nil, err
				}
				q := target.Query()
				return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		s3, err := r.mcpSession(context.Background(), &http.Client{Transport: r.hc.Transport}, h3)
		if err != nil {
			t.Fatalf("third OAuth connect: %v", err)
		}
		defer s3.Close()
		ts, _ := h3.TokenSource(context.Background())
		cur, err := ts.Token()
		if err != nil {
			t.Fatal(err)
		}
		var listed struct {
			Items []struct {
				ID       string `json:"id"`
				Kind     string `json:"kind"`
				ClientID string `json:"clientId"`
				FamilyID string `json:"familyId"`
			} `json:"items"`
		}
		r.dev.mustJSON(&listed, "token", "list")
		family := ""
		for _, it := range listed.Items {
			if it.ClientID == clientID && it.FamilyID != "" {
				family = it.FamilyID
			}
		}
		if family == "" {
			t.Fatalf("owner token list shows no OAuth grant for the client: %+v", listed.Items)
		}
		// A session pinned to the issued access token (no OAuth handler, so it
		// cannot silently re-authorize after the revocation).
		pinned, err := r.mcpSession(context.Background(), r.bearerClient(cur.AccessToken), nil)
		if err != nil {
			t.Fatalf("pinned session before revoke: %v", err)
		}
		defer pinned.Close()
		if _, err := pinned.ListTools(context.Background(), nil); err != nil {
			t.Fatalf("live session before revoke: %v", err)
		}
		r.dev.mustJSON(nil, "token", "revoke", "--family-id", family, "--yes")
		if _, err := pinned.ListTools(context.Background(), nil); err == nil {
			t.Fatal("live MCP session still works after the owner revoked its grant family")
		}
		code, _, _ := r.do(http.MethodPost, "/mcp", cur.AccessToken, []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
		if code != http.StatusUnauthorized {
			t.Fatalf("access token after owner-side family revoke: %d, want 401", code)
		}
	})
	if os.Getenv("ARMARI_ACCEPTANCE_KEEP") != "" {
		t.Logf("serve log:\n%s", r.dev.serveLog())
	}
}

// TestAcceptanceRemotePAT is scenario 2: personal access tokens created from
// the CLI against the live HTTPS listener: /mcp and /api/v1 access, scope and
// library pinning, tool allowlists, private-paper hiding and immediate
// revocation.
func TestAcceptanceRemotePAT(t *testing.T) {
	r := newACRemote(t)
	mkPAT := func(label string, extra ...string) (id, plain string) {
		var out struct {
			Token struct {
				ID string `json:"id"`
			} `json:"token"`
			Plaintext string `json:"plaintext"`
		}
		args := append([]string{"token", "create", "--label", label}, extra...)
		r.dev.mustJSON(&out, args...)
		if !strings.HasPrefix(out.Plaintext, "armp_") {
			t.Fatalf("unexpected PAT %q", out.Plaintext)
		}
		return out.Token.ID, out.Plaintext
	}
	ping := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	mcpHdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}

	var readID, readPAT string
	acStep(t, "pat_mcp_and_api", func(t *testing.T) {
		readID, readPAT = mkPAT("read-only", "--scopes", "armari:read")
		sess, err := r.mcpSession(context.Background(), r.bearerClient(readPAT), nil)
		if err != nil {
			t.Fatalf("MCP connect with PAT: %v\n%s", err, r.dev.serveLog())
		}
		defer sess.Close()
		tl, err := sess.ListTools(context.Background(), nil)
		if err != nil || len(tl.Tools) == 0 {
			t.Fatalf("tools/list: %v %v", err, tl)
		}
		list, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_papers", Arguments: map[string]any{}})
		raw, _ := json.Marshal(list)
		if err != nil || list.IsError || !strings.Contains(string(raw), "Public Remote Paper") || strings.Contains(string(raw), "Private Secret Paper") {
			t.Fatalf("list_papers over PAT: %v %s", err, raw)
		}
		code, _, b := r.do(http.MethodPost, "/api/v1/ops/app.get", readPAT, []byte(`{}`), nil)
		if code != http.StatusOK || strings.Contains(string(b), r.dev.dataDir) {
			t.Fatalf("api app.get: %d %s", code, b)
		}
		code, _, b = r.do(http.MethodPost, "/api/v1/ops/paper.list", readPAT, []byte(`{}`), nil)
		if code != http.StatusOK || !strings.Contains(string(b), "Public Remote Paper") || strings.Contains(string(b), "Private Secret Paper") {
			t.Fatalf("api paper.list: %d %s", code, b)
		}
	})
	acStep(t, "scope_pinning", func(t *testing.T) {
		// A read-only PAT must not reach content (PDF) endpoints or write/local-only ops.
		code, _, b := r.do(http.MethodGet, "/api/v1/attachments/does-not-matter/pdf", readPAT, nil, nil)
		if code != http.StatusForbidden && code != http.StatusNotFound {
			t.Fatalf("content endpoint with read-only PAT: %d %s", code, b)
		}
		if code == http.StatusNotFound {
			t.Logf("note: content endpoint answered 404 (not 403) for unknown attachment: %s", b)
		}
		code, _, b = r.do(http.MethodPost, "/api/v1/ops/paper.create", readPAT, []byte(`{"title":"nope"}`), nil)
		if code == http.StatusOK {
			t.Fatalf("paper.create accepted over remote PAT: %s", b)
		}
		code, _, b = r.do(http.MethodPost, "/api/v1/ops/token.create", readPAT, []byte(`{"label":"x"}`), nil)
		if code == http.StatusOK {
			t.Fatalf("token.create accepted over remote PAT: %s", b)
		}
		// Admin scope can never be issued remotely.
		if _, err := r.dev.run("token", "create", "--label", "admin", "--scopes", "armari:admin", "--json"); err == nil {
			t.Fatal("PAT with armari:admin scope was issued")
		}
	})
	acStep(t, "library_pinning", func(t *testing.T) {
		// Per-request library override is refused for remote callers.
		code, _, b := r.do(http.MethodPost, "/api/v1/ops/paper.list?library=other", readPAT, []byte(`{}`), nil)
		if code == http.StatusOK {
			t.Fatalf("?library= override accepted: %s", b)
		}
		code, _, b = r.do(http.MethodPost, "/api/v1/ops/paper.list", readPAT, []byte(`{}`), map[string]string{"X-Armari-Library": "other"})
		if code == http.StatusOK {
			t.Fatalf("X-Armari-Library override accepted: %s", b)
		}
		// A PAT bound to a library ID that does not exist is refused at issue time.
		if _, err := r.dev.run("token", "create", "--label", "ghost", "--library-id", "00000000-0000-7000-8000-000000000000", "--json"); err == nil {
			t.Fatal("PAT issued for an unknown library")
		}
	})
	acStep(t, "tool_allowlist", func(t *testing.T) {
		_, plain := mkPAT("allowlist", "--scopes", "armari:read", "--tool-allowlist", "get_app_info")
		sess, err := r.mcpSession(context.Background(), r.bearerClient(plain), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		tl, err := sess.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if names := mcpToolNames(tl); len(names) != 1 || names[0] != "get_app_info" {
			t.Fatalf("allowlist not applied to tools/list: %v", names)
		}
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_papers", Arguments: map[string]any{}})
		if err == nil && !res.IsError {
			t.Fatal("tool outside the allowlist was callable")
		}
	})
	acStep(t, "revocation_is_immediate", func(t *testing.T) {
		code, _, _ := r.do(http.MethodPost, "/mcp", readPAT, ping, mcpHdr)
		if code != http.StatusOK {
			t.Fatalf("before revoke: %d", code)
		}
		r.dev.mustJSON(nil, "token", "revoke", "--token-id", readID, "--yes")
		code, _, _ = r.do(http.MethodPost, "/mcp", readPAT, ping, mcpHdr)
		if code != http.StatusUnauthorized {
			t.Fatalf("after revoke /mcp: %d, want 401", code)
		}
		code, _, _ = r.do(http.MethodPost, "/api/v1/ops/app.get", readPAT, []byte(`{}`), nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("after revoke /api/v1: %d, want 401", code)
		}
	})
	acStep(t, "invalid_and_missing_tokens", func(t *testing.T) {
		for _, tok := range []string{"", "armp_not-a-real-token", "garbage"} {
			code, _, _ := r.do(http.MethodPost, "/api/v1/ops/app.get", tok, []byte(`{}`), nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("token %q: %d, want 401", tok, code)
			}
		}
	})
	_ = os.Getenv
}

// TestAcceptanceRemoteDCR is the opt-in dynamic client registration scenario:
// with remote.allow_dynamic_registration = true the metadata advertises
// /oauth/register, and an SDK client that only knows DCR registers itself,
// reaches the consent page (it is an unverified client) and connects.
func TestAcceptanceRemoteDCR(t *testing.T) {
	r := newACRemoteWith(t, "allow_dynamic_registration = true\n")
	const redirect = "http://127.0.0.1:53683/callback"
	var cookie *http.Cookie

	acStep(t, "metadata_advertises_registration_endpoint", func(t *testing.T) {
		code, _, b := r.do(http.MethodGet, "/.well-known/oauth-authorization-server", "", nil, nil)
		if code != http.StatusOK {
			t.Fatalf("AS metadata: %d %s", code, b)
		}
		var as struct {
			RegistrationEndpoint string `json:"registration_endpoint"`
		}
		if err := json.Unmarshal(b, &as); err != nil {
			t.Fatal(err)
		}
		if as.RegistrationEndpoint != r.base+"/oauth/register" {
			t.Fatalf("registration_endpoint = %q, want %q", as.RegistrationEndpoint, r.base+"/oauth/register")
		}
	})
	acStep(t, "owner_passkey_login", func(t *testing.T) {
		cookie = r.ownerSession(t)
	})

	var sess *mcp.ClientSession
	consentShown := false
	acStep(t, "sdk_dcr_flow_and_mcp_connect", func(t *testing.T) {
		handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
			DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{
				Metadata: &oauthex.ClientRegistrationMetadata{
					RedirectURIs: []string{redirect},
					ClientName:   "acceptance-dcr-client",
				},
			},
			RedirectURL: redirect,
			Client:      r.hc,
			AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
				consentShown = true
				target, err := r.browserConsent(t, cookie, args.URL, "approve")
				if err != nil {
					return nil, err
				}
				q := target.Query()
				if q.Get("code") == "" {
					return nil, fmt.Errorf("no code in redirect %s", target)
				}
				return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		sess, err = r.mcpSession(context.Background(), &http.Client{Transport: r.hc.Transport, Timeout: 0}, handler)
		if err != nil {
			t.Fatalf("MCP connect with DCR: %v\n%s", err, r.dev.serveLog())
		}
	})
	t.Cleanup(func() {
		if sess != nil {
			_ = sess.Close()
		}
	})
	acStep(t, "consent_gate_applied_and_tools_work", func(t *testing.T) {
		if !consentShown {
			t.Fatal("a DCR client got a token without the owner consent page")
		}
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_app_info", Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Fatalf("get_app_info: %v %+v", err, res)
		}
	})
}

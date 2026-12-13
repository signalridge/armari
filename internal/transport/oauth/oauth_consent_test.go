package oauth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/transport/oauth"
)

// cimdServer serves a CIMD document for /c.json that registers redirects.
func cimdServer(t *testing.T, name string, redirects ...string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  srv.URL + "/c.json",
			"client_name":                name,
			"redirect_uris":              redirects,
			"token_endpoint_auth_method": "none",
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (e *confEnv) consentHTML(q url.Values, lang string) (int, string) {
	req, _ := http.NewRequest(http.MethodGet, e.authURL(q), nil)
	req.AddCookie(e.cookie)
	if lang != "" {
		req.Header.Set("Accept-Language", lang)
	}
	resp, body := e.do(req)
	return resp.StatusCode, string(body)
}

func (e *confEnv) postConsent(token, decision string) (*http.Response, []byte) {
	req, _ := http.NewRequest(http.MethodPost, e.publicURL+"/oauth/authorize", strings.NewReader(url.Values{"consent_token": {token}, "decision": {decision}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", e.publicURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(e.cookie)
	return e.do(req)
}

func TestConsent_UnverifiedCIMDClientIsLabelledAndNeedsFreshPasskey(t *testing.T) {
	cimd := cimdServer(t, "Claude \u202eDesktop", "http://127.0.0.1:47100/cb", "https://evil.example/cb")
	stack := newRemoteTestStack(t, device.NetworkIdentifiersOnly, false, cimd.Client())
	e := &confEnv{remoteTestStack: stack, noFollow: &http.Client{Transport: stack.client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	e.noAutoReauth = true
	clientID := cimd.URL + "/c.json"
	cimdHost := strings.Split(strings.TrimPrefix(cimd.URL, "https://"), ":")[0]

	// Native (loopback) redirect: client site + unverified label, no host-mismatch alarm.
	status, page := e.consentHTML(e.authQuery(clientID, "http://127.0.0.1:47100/cb", nil), "")
	if status != http.StatusOK {
		t.Fatalf("consent page: %d %s", status, page)
	}
	for _, want := range []string{clientID, "http://127.0.0.1:47100/cb", "Unverified client", "Client site", cimdHost, `id="passkey-reauth"`, "disabled"} {
		if !strings.Contains(page, want) {
			t.Fatalf("consent page missing %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "different site") {
		t.Fatalf("loopback redirect must not raise the host-mismatch warning:\n%s", page)
	}
	if strings.Contains(page, "\u202e") {
		t.Fatalf("bidi override characters must be stripped from the displayed client name:\n%s", page)
	}

	// https redirect to another site: explicit warning.
	_, page = e.consentHTML(e.authQuery(clientID, "https://evil.example/cb", nil), "")
	if !strings.Contains(page, "different site") || !strings.Contains(page, "https://evil.example/cb") {
		t.Fatalf("expected host-mismatch warning with the full redirect_uri:\n%s", page)
	}

	// Approving without a fresh passkey assertion is refused, and the nonce survives.
	_, page = e.consentHTML(e.authQuery(clientID, "http://127.0.0.1:47100/cb", nil), "")
	tok := string(consentTokenInputRE.FindSubmatch([]byte(page))[1])
	resp, body := e.postConsent(tok, "approve")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "access_denied") {
		t.Fatalf("approve without fresh passkey: status=%d body=%s, want 403 access_denied", resp.StatusCode, body)
	}
	if err := e.reauth(); err != nil {
		t.Fatalf("reauth: %v", err)
	}
	resp, body = e.postConsent(tok, "approve")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "code=armc_") {
		t.Fatalf("approve after passkey assertion: status=%d body=%s", resp.StatusCode, body)
	}

	// Fresh now: the next consent page enables Approve directly.
	_, page = e.consentHTML(e.authQuery(clientID, "http://127.0.0.1:47100/cb", nil), "")
	if strings.Contains(page, `id="passkey-reauth"`) || strings.Contains(page, "disabled") {
		t.Fatalf("fresh session should not ask for another passkey assertion:\n%s", page)
	}
}

func TestConsent_FreshnessExpires(t *testing.T) {
	cimd := cimdServer(t, "Stale", "http://127.0.0.1:47101/cb")
	now := newFakeClock()
	stack := newRemoteTestStack(t, device.NetworkIdentifiersOnly, false, cimd.Client(), withClock(now.Now))
	e := &confEnv{remoteTestStack: stack, noFollow: &http.Client{Transport: stack.client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	e.noAutoReauth = true
	clientID := cimd.URL + "/c.json"
	if err := e.reauth(); err != nil {
		t.Fatal(err)
	}
	_, page := e.consentHTML(e.authQuery(clientID, "http://127.0.0.1:47101/cb", nil), "")
	if strings.Contains(page, `id="passkey-reauth"`) {
		t.Fatal("fresh assertion should be accepted")
	}
	now.Advance(6 * time.Minute) // > 5 minute freshness window
	_, page = e.consentHTML(e.authQuery(clientID, "http://127.0.0.1:47101/cb", nil), "")
	if !strings.Contains(page, `id="passkey-reauth"`) {
		t.Fatal("assertion older than 5 minutes must no longer count as fresh")
	}
}

func TestConsent_DCRClientIsUnverifiedAndPreregisteredIsNot(t *testing.T) {
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, true, nil)
	e := &confEnv{remoteTestStack: stack, noFollow: &http.Client{Transport: stack.client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	e.noAutoReauth = true
	ctx := context.Background()
	if _, err := e.oauthSrv.RegisterPreregisteredClient(ctx, confClientA, "Conf A", []string{confRedirA}, ""); err != nil {
		t.Fatal(err)
	}

	regReq, _ := http.NewRequest(http.MethodPost, e.publicURL+"/oauth/register", strings.NewReader(`{"client_name":"Totally Legit","redirect_uris":["http://127.0.0.1:47200/cb"]}`))
	regReq.Header.Set("Content-Type", "application/json")
	regResp, regBody := e.do(regReq)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if regResp.StatusCode != http.StatusCreated || json.Unmarshal(regBody, &reg) != nil || reg.ClientID == "" {
		t.Fatalf("DCR: %d %s", regResp.StatusCode, regBody)
	}
	_, page := e.consentHTML(e.authQuery(reg.ClientID, "http://127.0.0.1:47200/cb", nil), "")
	for _, want := range []string{"Unverified client", "registered itself", `id="passkey-reauth"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("DCR consent page missing %q:\n%s", want, page)
		}
	}

	_, page = e.consentHTML(e.authQuery(confClientA, confRedirA, nil), "")
	if strings.Contains(page, "Unverified") || strings.Contains(page, `id="passkey-reauth"`) {
		t.Fatalf("preregistered client must not be labelled unverified or need a passkey:\n%s", page)
	}
	// ...and can be approved immediately with a bootstrap-only session.
	tok := string(consentTokenInputRE.FindSubmatch([]byte(page))[1])
	if resp, body := e.postConsent(tok, "approve"); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "code=armc_") {
		t.Fatalf("preregistered approve: %d %s", resp.StatusCode, body)
	}
}

func TestConsent_FiveLocalesAndNoInlineStyle(t *testing.T) {
	cimd := cimdServer(t, "Localised", "http://127.0.0.1:47300/cb")
	stack := newRemoteTestStack(t, device.NetworkIdentifiersOnly, false, cimd.Client())
	e := &confEnv{remoteTestStack: stack, noFollow: &http.Client{Transport: stack.client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	e.noAutoReauth = true
	clientID := cimd.URL + "/c.json"
	for lang, want := range map[string]string{
		"en-US,en;q=0.9": "Unverified client",
		"zh-CN,zh;q=0.9": "未验证的客户端",
		"zh-TW":          "未驗證的用戶端",
		"de-DE,de;q=0.8": "Nicht verifizierter Client",
		"ja,en;q=0.5":    "未確認のクライアント",
		"fr-FR,fr;q=0.9": "Unverified client", // unsupported -> English
		"":               "Unverified client",
		"xx, de;q=0.5":   "Nicht verifizierter Client", // unsupported tags are skipped
	} {
		_, page := e.consentHTML(e.authQuery(clientID, "http://127.0.0.1:47300/cb", nil), lang)
		if !strings.Contains(page, want) {
			t.Fatalf("Accept-Language %q: page lacks %q:\n%s", lang, want, page)
		}
		if strings.Contains(page, "style=") {
			t.Fatalf("consent page must not use inline style attributes (blocked by its own CSP):\n%s", page)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, e.authURL(e.authQuery(clientID, "http://127.0.0.1:47300/cb", nil)), nil)
	req.AddCookie(e.cookie)
	resp, _ := e.do(req)
	csp := resp.Header.Get("Content-Security-Policy")
	const wantCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"
	if csp != wantCSP {
		t.Fatalf("consent CSP = %q, want %q", csp, wantCSP)
	}
	if strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("consent CSP must not allow inline: %q", csp)
	}
	if _, page := e.consentHTML(e.authQuery(clientID, "http://127.0.0.1:47300/cb", nil), ""); !strings.Contains(page, `<link rel="stylesheet" href="/auth/auth.css">`) {
		t.Fatalf("consent page does not link /auth/auth.css:\n%s", page)
	}
}

func TestConsentHostDisplayShowsRegistrableDomainAndTruncatesMiddle(t *testing.T) {
	cases := []struct{ host, domain string }{
		{"claude.ai.padding.evil.example.com", "example.com"},
		{"app.example.co.uk", "example.co.uk"},
		{"127.0.0.1", "127.0.0.1"},
	}
	for _, c := range cases {
		if got := oauth.RegistrableDomainForTest(c.host); got != c.domain {
			t.Errorf("registrableDomain(%q) = %q, want %q", c.host, got, c.domain)
		}
	}
	long := "claude.ai." + strings.Repeat("a", 100) + ".evil.example"
	got := oauth.TruncateMiddleForTest(long, 48)
	if len([]rune(got)) > 48 || !strings.HasSuffix(got, "evil.example") || !strings.Contains(got, "…") {
		t.Fatalf("truncateMiddle = %q", got)
	}
}

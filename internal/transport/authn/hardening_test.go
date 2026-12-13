package authn_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/authn"
)

const hardeningOrigin = "https://armari.example.com"

type ownerEnv struct {
	t       *testing.T
	svc     *authn.OwnerAuthService
	handler http.Handler
	st      *device.Store
	now     *time.Time
	cookie  *http.Cookie
	passkey *testkit.SoftPasskey
	count   uint32
}

func newOwnerEnv(t *testing.T, proxies []netip.Prefix) *ownerEnv {
	t.Helper()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	st, _ := openTestDevice(t, &now)
	rl := authn.NewRateLimiter(authn.RateLimitConfig{Now: func() time.Time { return now }})
	svc, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:              st,
		PublicURL:           hardeningOrigin,
		OwnerCredentialHash: device.HashToken("hardening-owner"),
		RateLimiter:         rl,
		Revocations:         authn.NewRevocationHub(),
		TrustedProxies:      proxies,
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &ownerEnv{t: t, svc: svc, handler: svc.Handler(), st: st, now: &now}
	e.cookie = e.bootstrap()
	e.enroll()
	return e
}

func (e *ownerEnv) bootstrap() *http.Cookie {
	e.t.Helper()
	boot, err := e.st.IssueBootstrapLink(context.Background(), "t", 15*time.Minute, false)
	if err != nil {
		e.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, hardeningOrigin+"/auth/bootstrap", strings.NewReader(url.Values{"token": {boot.Token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", hardeningOrigin)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 1 {
		e.t.Fatalf("bootstrap: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies()[0]
}

func (e *ownerEnv) post(path string, body []byte, cookie *http.Cookie, remote string, hdr map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, hardeningOrigin+path, bytes.NewReader(body))
	req.Header.Set("Origin", hardeningOrigin)
	req.Header.Set("Content-Type", "application/json")
	if remote != "" {
		req.RemoteAddr = remote
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *ownerEnv) enroll() {
	e.t.Helper()
	rec := e.post("/auth/passkey/register/begin", nil, e.cookie, "", nil)
	var out struct {
		CeremonyID string                      `json:"ceremonyId"`
		Options    protocol.CredentialCreation `json:"options"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		e.t.Fatalf("register/begin: %d %s", rec.Code, rec.Body.String())
	}
	if sel := out.Options.Response.AuthenticatorSelection; sel.ResidentKey != protocol.ResidentKeyRequirementRequired {
		e.t.Fatalf("registration must require a discoverable credential, got residentKey=%q", sel.ResidentKey)
	}
	e.passkey = testkit.NewSoftPasskey(e.t, "armari.example.com", hardeningOrigin)
	rec = e.post("/auth/passkey/register/finish?ceremonyId="+out.CeremonyID+"&label=k", e.passkey.CreateAttestationJSON(e.t, out.Options.Response.Challenge), e.cookie, "", nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("register/finish: %d %s", rec.Code, rec.Body.String())
	}
}

type loginBegin struct {
	CeremonyID string                       `json:"ceremonyId"`
	Options    protocol.CredentialAssertion `json:"options"`
}

func (e *ownerEnv) loginBegin(remote string, hdr map[string]string) (*httptest.ResponseRecorder, loginBegin) {
	rec := e.post("/auth/passkey/login/begin", nil, nil, remote, hdr)
	var out loginBegin
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func (e *ownerEnv) loginFinish(lb loginBegin, assertion []byte, cookie *http.Cookie, remote string) *httptest.ResponseRecorder {
	return e.post("/auth/passkey/login/finish?ceremonyId="+lb.CeremonyID, assertion, cookie, remote, nil)
}

func (e *ownerEnv) assertion(a *testkit.SoftPasskey, challenge []byte) []byte {
	e.count++
	return a.CreateAssertionJSON(e.t, challenge, e.count)
}

func TestClientIPOnlyTrustsConfiguredProxies(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.2/32")}
	req := func(remote string, xff ...string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return r
	}
	cases := []struct {
		name    string
		r       *http.Request
		trusted []netip.Prefix
		want    string
	}{
		{"no proxies configured ignores XFF", req("198.51.100.9:1", "203.0.113.5"), nil, "198.51.100.9"},
		{"untrusted peer cannot forge XFF", req("198.51.100.9:1", "203.0.113.5"), proxies, "198.51.100.9"},
		{"trusted peer, single client", req("192.0.2.1:9", "203.0.113.5"), proxies, "203.0.113.5"},
		{"right-most untrusted hop wins over a forged left entry", req("192.0.2.1:9", "10.9.9.9, 203.0.113.5"), proxies, "203.0.113.5"},
		{"trusted chain is skipped", req("192.0.2.1:9", "203.0.113.5, 192.0.2.2"), proxies, "203.0.113.5"},
		{"multiple header lines", req("192.0.2.1:9", "10.9.9.9", "203.0.113.5"), proxies, "203.0.113.5"},
		{"malformed XFF falls back to the peer", req("192.0.2.1:9", "not-an-ip"), proxies, "192.0.2.1"},
		{"missing XFF falls back to the peer", req("192.0.2.1:9"), proxies, "192.0.2.1"},
		{"IPv6 client", req("192.0.2.1:9", "2001:db8::7"), proxies, "2001:db8::7"},
	}
	for _, tc := range cases {
		if got := authn.ClientIP(tc.r, tc.trusted); got != tc.want {
			t.Errorf("%s: ClientIP = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestWideTrustedProxiesAreAcceptedButNotTrustedForForwardedHeaders(t *testing.T) {
	for _, bad := range []string{"0.0.0.0/0", "::/0"} {
		if _, err := authn.ParseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("ParseTrustedProxies(%q) accepted a wildcard", bad)
		}
	}
	wide, err := authn.ParseTrustedProxies([]string{"10.0.0.0/8", "fd00::/8", "192.0.2.0/24", "::ffff:198.51.100.0/120"})
	if err != nil {
		t.Fatal(err)
	}
	if len(wide) != 4 || wide[3].String() != "198.51.100.0/24" {
		t.Fatalf("parsed = %v (4in6 prefixes must be unmapped)", wide)
	}
	if got := authn.WideTrustedProxies(wide); len(got) != 2 {
		t.Fatalf("WideTrustedProxies = %v, want the /8 and fd00::/8", got)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.1.2.3:4"
	r.Header.Set("X-Forwarded-For", "203.0.113.5")
	if got := authn.ClientIP(r, wide); got != "10.1.2.3" {
		t.Fatalf("ClientIP trusted a wide range: %q", got)
	}
	r.RemoteAddr = "192.0.2.9:4"
	if got := authn.ClientIP(r, wide); got != "203.0.113.5" {
		t.Fatalf("ClientIP via a /24 proxy = %q", got)
	}
}

func TestLoginBeginFloodBehindTrustedProxyDoesNotBlockOwner(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
	e := newOwnerEnv(t, proxies)

	viaProxy := func(client string) (*httptest.ResponseRecorder, loginBegin) {
		return e.loginBegin("192.0.2.1:4000", map[string]string{"X-Forwarded-For": client})
	}
	limited := false
	for i := 0; i < 40; i++ {
		if rec, _ := viaProxy("203.0.113.66"); rec.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("expected the flooding client to be rate limited")
	}
	// The owner reaches the same proxy from another address and is unaffected.
	rec, lb := viaProxy("198.51.100.7")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner login/begin behind the proxy was blocked by someone else's flood: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.loginFinish(lb, e.assertion(e.passkey, lb.Options.Response.Challenge), nil, "192.0.2.1:4000"); rec.Code != http.StatusOK {
		t.Fatalf("owner login/finish: %d %s", rec.Code, rec.Body.String())
	}

	// A direct (untrusted) peer cannot dodge limits by forging X-Forwarded-For.
	limited = false
	for i := 0; i < 40; i++ {
		rec, _ := e.loginBegin("198.51.100.200:1", map[string]string{"X-Forwarded-For": "203.0.113." + string(rune('1'+i%9))})
		if rec.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("untrusted peer rotating X-Forwarded-For must still hit one rate-limit bucket")
	}
}

func TestPendingLoginCeremoniesAreBoundedPerSource(t *testing.T) {
	e := newOwnerEnv(t, nil)
	owner, ownerLB := e.loginBegin("203.0.113.10:1", nil)
	if owner.Code != http.StatusOK {
		t.Fatalf("owner begin: %d", owner.Code)
	}
	// One abusive source starts as many ceremonies as its rate limit allows.
	var attacker []loginBegin
	for i := 0; i < 10; i++ {
		rec, lb := e.loginBegin("198.51.100.99:1", nil)
		if rec.Code != http.StatusOK {
			break
		}
		attacker = append(attacker, lb)
		*e.now = e.now.Add(time.Millisecond) // distinct ceremony ages: eviction removes the oldest
	}
	if len(attacker) < 9 {
		t.Fatalf("expected the burst to start >=9 ceremonies, got %d", len(attacker))
	}
	// The abuser's oldest ceremonies were evicted (per-source cap) ...
	if rec := e.loginFinish(attacker[0], e.assertion(e.passkey, attacker[0].Options.Response.Challenge), nil, "198.51.100.99:1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("oldest ceremony of the abusive source should be evicted, got %d", rec.Code)
	}
	// ... while the owner's ceremony is untouched.
	if rec := e.loginFinish(ownerLB, e.assertion(e.passkey, ownerLB.Options.Response.Challenge), nil, "203.0.113.10:1"); rec.Code != http.StatusOK {
		t.Fatalf("owner ceremony was evicted by another source's flood: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSessionCookieIsHostPrefixedAndRotatesOnLogin(t *testing.T) {
	e := newOwnerEnv(t, nil)
	if e.cookie.Name != authn.HostSessionCookieName || e.svc.SessionCookieName() != authn.HostSessionCookieName {
		t.Fatalf("cookie name = %q, want %q", e.cookie.Name, authn.HostSessionCookieName)
	}
	if e.cookie.Path != "/" || e.cookie.Domain != "" || !e.cookie.Secure || !e.cookie.HttpOnly || e.cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("__Host- cookie requirements violated: %+v", e.cookie)
	}

	// Session fixation: a cookie planted before login (here: a still-valid earlier
	// session value and an attacker-chosen value) must not survive passkey login.
	planted := &http.Cookie{Name: e.cookie.Name, Value: "attacker-chosen-session-value"}
	_, lb := e.loginBegin("203.0.113.10:1", nil)
	rec := e.loginFinish(lb, e.assertion(e.passkey, lb.Options.Response.Challenge), e.cookie, "203.0.113.10:1")
	if rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("login/finish: %d %s", rec.Code, rec.Body.String())
	}
	fresh := rec.Result().Cookies()[0]
	check := func(c *http.Cookie) error {
		r := httptest.NewRequest(http.MethodGet, hardeningOrigin+"/auth/session", nil)
		r.AddCookie(c)
		_, _, err := e.svc.AuthenticateSession(r)
		return err
	}
	if fresh.Value == e.cookie.Value {
		t.Fatal("session identifier did not change on login")
	}
	if err := check(e.cookie); err == nil {
		t.Fatal("pre-login session cookie still authenticates after login (session fixation)")
	}
	if err := check(planted); err == nil {
		t.Fatal("attacker-chosen cookie value authenticates")
	}
	if err := check(fresh); err != nil {
		t.Fatalf("new session cookie rejected: %v", err)
	}
}

func TestLoginIsDiscoverableAndReauthIsBoundToSession(t *testing.T) {
	e := newOwnerEnv(t, nil)

	// Unauthenticated login/begin must not reveal credential IDs.
	_, lb := e.loginBegin("203.0.113.10:1", nil)
	if n := len(lb.Options.Response.AllowedCredentials); n != 0 {
		t.Fatalf("login/begin leaked %d credential descriptors to an unauthenticated caller", n)
	}

	// Reauth needs a session and yields a "fresh" mark only for that session.
	sess, _, err := e.svc.AuthenticateSession(func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(e.cookie)
		return r
	}())
	if err != nil {
		t.Fatal(err)
	}
	if e.svc.FreshPasskeyAuth(sess.ID, 0) {
		t.Fatal("bootstrap-only session must not count as freshly passkey-authenticated")
	}
	if rec := e.post("/auth/passkey/reauth/begin", nil, nil, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("reauth/begin without session: %d, want 401", rec.Code)
	}
	reauth := func(cookie *http.Cookie, a *testkit.SoftPasskey, ceremony *loginBegin) *httptest.ResponseRecorder {
		var cb loginBegin
		if ceremony == nil {
			rec := e.post("/auth/passkey/reauth/begin", nil, e.cookie, "", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("reauth/begin: %d %s", rec.Code, rec.Body.String())
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &cb)
			if len(cb.Options.Response.AllowedCredentials) == 0 {
				t.Fatal("reauth/begin for an authenticated session should name the owner's credentials")
			}
		} else {
			cb = *ceremony
		}
		return e.post("/auth/passkey/reauth/finish?ceremonyId="+cb.CeremonyID, e.assertion(a, cb.Options.Response.Challenge), cookie, "", nil)
	}

	// WebAuthn negatives: wrong origin, wrong RP ID, user verification cleared.
	wrongOrigin := e.passkey.WithOrigin("https://evil.example")
	wrongRP := e.passkey.WithRPID("evil.example")
	noUV := e.passkey.WithOrigin(hardeningOrigin)
	noUV.NoUserVerification = true
	for name, a := range map[string]*testkit.SoftPasskey{"wrong origin": wrongOrigin, "wrong RP ID": wrongRP, "UV cleared": noUV} {
		if rec := reauth(e.cookie, a, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("reauth with %s: %d %s, want 401", name, rec.Code, rec.Body.String())
		}
		if e.svc.FreshPasskeyAuth(sess.ID, 0) {
			t.Fatalf("%s must not mark the session fresh", name)
		}
		_, lb := e.loginBegin("203.0.113.11:1", nil)
		if rec := e.loginFinish(lb, e.assertion(a, lb.Options.Response.Challenge), nil, "203.0.113.11:1"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("login with %s: %d, want 401", name, rec.Code)
		}
	}

	// A reauth ceremony cannot be finished by another session.
	other := e.bootstrap()
	rec := e.post("/auth/passkey/reauth/begin", nil, e.cookie, "", nil)
	var cb loginBegin
	_ = json.Unmarshal(rec.Body.Bytes(), &cb)
	if rec := reauth(other, e.passkey, &cb); rec.Code != http.StatusUnauthorized {
		t.Fatalf("reauth ceremony finished by a different session: %d, want 401", rec.Code)
	}

	// Success marks only this session, and the mark ages out.
	if rec := reauth(e.cookie, e.passkey, nil); rec.Code != http.StatusOK {
		t.Fatalf("reauth: %d %s", rec.Code, rec.Body.String())
	}
	if !e.svc.FreshPasskeyAuth(sess.ID, 0) {
		t.Fatal("successful reauth did not mark the session fresh")
	}
	*e.now = e.now.Add(authn.DefaultFreshAuthMaxAge + time.Second)
	if e.svc.FreshPasskeyAuth(sess.ID, 0) {
		t.Fatal("freshness must expire after DefaultFreshAuthMaxAge")
	}
}

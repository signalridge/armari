package oauthclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(f *fakeAS) Config {
	return Config{HTTPClient: &http.Client{Timeout: 10 * time.Second}, ResourceURL: f.resourceURL(), ClientName: "armari", SameOrigin: true}
}

func begin(t *testing.T, f *fakeAS, saved *Credential) *Flow {
	t.Helper()
	fl, err := Begin(context.Background(), testConfig(f), saved)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	t.Cleanup(fl.Cancel)
	return fl
}

func wait(t *testing.T, fl *Flow) (Credential, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return fl.Wait(ctx)
}

func listenerClosed(t *testing.T, redirect string) bool {
	t.Helper()
	u, _ := url.Parse(redirect)
	c, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err == nil {
		_ = c.Close()
		return false
	}
	return true
}

func TestBegin_AuthorizationCodeFlow(t *testing.T) {
	f := newFakeAS(t)
	fl := begin(t, f, nil)

	u, err := url.Parse(fl.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	redirect := q.Get("redirect_uri")
	if !strings.HasPrefix(redirect, "http://127.0.0.1:") || !strings.HasSuffix(redirect, "/callback") {
		t.Fatalf("redirect %q is not a 127.0.0.1 loopback callback", redirect)
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("resource") != f.resourceURL() || q.Get("state") == "" {
		t.Fatalf("authorization URL lacks PKCE/resource/state: %s", fl.AuthURL)
	}
	if sc := q.Get("scope"); !strings.Contains(sc, "offline_access") || !strings.Contains(sc, "email") {
		t.Fatalf("scope %q", sc)
	}
	f.mu.Lock()
	reg := f.registrations[0]
	f.mu.Unlock()
	if reg["token_endpoint_auth_method"] != "none" || reg["redirect_uris"].([]any)[0] != redirect {
		t.Fatalf("registration %v does not register the exact redirect URI as a public client", reg)
	}

	if resp := browse(t, fl.AuthURL); resp.StatusCode != 200 {
		t.Fatalf("callback page status %d", resp.StatusCode)
	}
	cred, err := wait(t, fl)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if cred.AccessToken != "access-1" || cred.RefreshToken != "refresh-1" || cred.ClientID != "client-1" ||
		cred.Issuer != f.srv.URL+"/auth" || cred.RedirectURI != redirect || cred.TokenEndpoint == "" || cred.RevocationEndpoint == "" {
		t.Fatalf("credential %+v", cred)
	}
	if cred.Expiry.IsZero() {
		t.Fatal("expiry not recorded")
	}
	if !listenerClosed(t, redirect) {
		t.Fatal("loopback listener still open after the callback")
	}
	if again, err2 := wait(t, fl); err2 != nil || again.AccessToken != cred.AccessToken {
		t.Fatalf("second Wait must return the first outcome, got %+v %v", again, err2)
	}
}

func TestBegin_ReusesRegisteredClientWhenPortFree(t *testing.T) {
	f := newFakeAS(t)
	fl := begin(t, f, nil)
	browse(t, fl.AuthURL)
	saved, err := wait(t, fl)
	if err != nil {
		t.Fatal(err)
	}
	fl2 := begin(t, f, &saved)
	f.mu.Lock()
	n := len(f.registrations)
	f.mu.Unlock()
	if n != 1 {
		t.Fatalf("expected the saved client to be reused, got %d registrations", n)
	}
	if q := mustQuery(t, fl2.AuthURL); q.Get("redirect_uri") != saved.RedirectURI || q.Get("client_id") != saved.ClientID {
		t.Fatalf("reused flow must keep the registered redirect and client: %s", fl2.AuthURL)
	}
}

func TestBegin_PortInUseRegistersAgain(t *testing.T) {
	f := newFakeAS(t)
	fl := begin(t, f, nil)
	browse(t, fl.AuthURL)
	saved, err := wait(t, fl)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(saved.RedirectURI)
	hog, err := net.Listen("tcp4", u.Host)
	if err != nil {
		t.Skipf("port got reused by something else: %v", err)
	}
	defer hog.Close()
	fl2 := begin(t, f, &saved)
	redirect := mustQuery(t, fl2.AuthURL).Get("redirect_uri")
	if redirect == saved.RedirectURI {
		t.Fatal("must pick another port when the saved one is busy")
	}
	f.mu.Lock()
	n := len(f.registrations)
	f.mu.Unlock()
	if n != 2 {
		t.Fatalf("a new port needs a new registration, got %d", n)
	}
	browse(t, fl2.AuthURL)
	if _, err := wait(t, fl2); err != nil {
		t.Fatalf("flow on the new port: %v", err)
	}
}

func TestWait_CallbackErrors(t *testing.T) {
	tests := []struct {
		name string
		set  func(*fakeAS)
		want error
	}{
		{"state mismatch", func(f *fakeAS) { f.badState = true }, ErrCallback},
		{"iss mismatch", func(f *fakeAS) { f.issOverride = "https://evil.example/auth" }, ErrCallback},
		{"iss missing although advertised", func(f *fakeAS) { f.issOverride = "-" }, ErrCallback},
		{"user denies", func(f *fakeAS) { f.deny = true }, ErrCancelled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAS(t)
			tc.set(f)
			fl := begin(t, f, nil)
			redirect := mustQuery(t, fl.AuthURL).Get("redirect_uri")
			browse(t, fl.AuthURL)
			_, err := wait(t, fl)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			f.mu.Lock()
			calls := f.tokenCalls
			f.mu.Unlock()
			if calls != 0 {
				t.Fatalf("token endpoint must not be called after a bad callback, got %d", calls)
			}
			if !listenerClosed(t, redirect) {
				t.Fatal("listener still open")
			}
		})
	}
}

func TestCallback_OnlyFirstRequestCounts(t *testing.T) {
	f := newFakeAS(t)
	fl := begin(t, f, nil)
	redirect := mustQuery(t, fl.AuthURL).Get("redirect_uri")
	r1, err := http.Get(redirect + "?state=wrong&code=x")
	if err != nil {
		t.Fatal(err)
	}
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad callback status %d", r1.StatusCode)
	}
	r2, err := http.Get(redirect + "?state=" + mustQuery(t, fl.AuthURL).Get("state") + "&code=y")
	if err == nil {
		_ = r2.Body.Close()
		if r2.StatusCode == http.StatusOK {
			t.Fatal("a second callback must not be accepted")
		}
	}
	if _, err := wait(t, fl); !errors.Is(err, ErrCallback) {
		t.Fatalf("got %v", err)
	}
}

func TestCallback_RejectsOtherPathsAndMethods(t *testing.T) {
	f := newFakeAS(t)
	fl := begin(t, f, nil)
	redirect := mustQuery(t, fl.AuthURL).Get("redirect_uri")
	base := strings.TrimSuffix(redirect, "/callback")
	r, err := http.Get(base + "/other")
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("other path status %d", r.StatusCode)
	}
	r, err = http.Post(redirect, "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status %d", r.StatusCode)
	}
	// Neither request consumed the flow.
	browse(t, fl.AuthURL)
	if _, err := wait(t, fl); err != nil {
		t.Fatalf("flow should still complete: %v", err)
	}
}

func TestWait_TimeoutClosesListener(t *testing.T) {
	f := newFakeAS(t)
	cfg := testConfig(f)
	cfg.FlowTimeout = 50 * time.Millisecond
	fl, err := Begin(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	redirect := mustQuery(t, fl.AuthURL).Get("redirect_uri")
	if _, err := wait(t, fl); !errors.Is(err, ErrExpired) {
		t.Fatalf("got %v", err)
	}
	if !listenerClosed(t, redirect) {
		t.Fatal("listener still open after the timeout")
	}
}

func TestWait_ContextCancelAndCancel(t *testing.T) {
	f := newFakeAS(t)
	fl := begin(t, f, nil)
	redirect := mustQuery(t, fl.AuthURL).Get("redirect_uri")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fl.Wait(ctx); !errors.Is(err, ErrCancelled) {
		t.Fatalf("got %v", err)
	}
	if !listenerClosed(t, redirect) {
		t.Fatal("listener still open")
	}
	fl2 := begin(t, f, nil)
	redirect2 := mustQuery(t, fl2.AuthURL).Get("redirect_uri")
	fl2.Cancel()
	if _, err := wait(t, fl2); !errors.Is(err, ErrExpired) {
		t.Fatalf("got %v", err)
	}
	if !listenerClosed(t, redirect2) {
		t.Fatal("listener still open")
	}
}

func TestWait_TokenErrorLeaksNothing(t *testing.T) {
	f := newFakeAS(t)
	f.tokenSecret = "TOPSECRET-VALUE"
	fl := begin(t, f, nil)
	// Make the code invalid by tampering with the issued challenge.
	browse(t, fl.AuthURL)
	f.mu.Lock()
	for k, v := range f.codes {
		v.challenge = "x"
		f.codes[k] = v
	}
	f.mu.Unlock()
	_, err := wait(t, fl)
	var te *TokenError
	if !errors.As(err, &te) || te.Code != "invalid_grant" {
		t.Fatalf("got %v", err)
	}
	for _, leak := range []string{"TOPSECRET-VALUE", "code-"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
}

func TestDiscover_Rejections(t *testing.T) {
	t.Run("authorization server on another origin", func(t *testing.T) {
		f := newFakeAS(t)
		f.prmServers = []string{"http://localhost:1/auth"}
		_, err := Discover(context.Background(), testConfig(f))
		if !errors.Is(err, ErrCrossOrigin) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no S256", func(t *testing.T) {
		f := newFakeAS(t)
		f.noS256 = true
		_, err := Discover(context.Background(), testConfig(f))
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("metadata is read", func(t *testing.T) {
		f := newFakeAS(t)
		md, err := Discover(context.Background(), testConfig(f))
		if err != nil {
			t.Fatal(err)
		}
		if md.Issuer != f.srv.URL+"/auth" || !md.IssParameterSupported || md.RegistrationEndpoint == "" || md.RevocationEndpoint == "" {
			t.Fatalf("metadata %+v", md)
		}
	})
}

type memStore struct {
	mu      sync.Mutex
	cred    Credential
	ok      bool
	saves   int
	saveErr error
}

func (m *memStore) load(context.Context) (Credential, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cred, m.ok, nil
}

func (m *memStore) save(_ context.Context, c Credential) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.saveErr != nil {
		return m.saveErr
	}
	m.cred, m.ok = c, true
	m.saves++
	return nil
}

func expiredCred(f *fakeAS) Credential {
	return Credential{
		Issuer: f.srv.URL + "/auth", ClientID: "client-1", TokenEndpoint: f.srv.URL + "/auth/oauth2/token",
		RevocationEndpoint: f.srv.URL + "/auth/oauth2/revoke",
		AccessToken:        "old-access", RefreshToken: "refresh-1", Expiry: time.Now().Add(-time.Hour),
	}
}

func TestSource_RefreshesOnceUnderConcurrency(t *testing.T) {
	f := newFakeAS(t)
	f.rotate = true
	st := &memStore{cred: expiredCred(f), ok: true}
	src := NewSource(testConfig(f), st.load, st.save)

	var wg sync.WaitGroup
	var bad atomic.Int32
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, err := src.AccessToken(context.Background())
			if err != nil || tok != "access-r1" {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatal("every caller must get the refreshed token")
	}
	f.mu.Lock()
	calls := f.refreshCalls
	f.mu.Unlock()
	if calls != 1 {
		t.Fatalf("refresh token spent %d times, want 1", calls)
	}
	if st.cred.RefreshToken != "refresh-r1" || st.cred.ClientID != "client-1" {
		t.Fatalf("rotated token not stored: %+v", st.cred)
	}
	// A valid token is returned without another request.
	if tok, err := src.AccessToken(context.Background()); err != nil || tok != "access-r1" {
		t.Fatalf("%q %v", tok, err)
	}
}

func TestSource_KeepsRefreshTokenWhenNotRotated(t *testing.T) {
	f := newFakeAS(t)
	st := &memStore{cred: expiredCred(f), ok: true}
	if _, err := NewSource(testConfig(f), st.load, st.save).AccessToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.cred.RefreshToken != "refresh-1" {
		t.Fatalf("refresh token lost: %+v", st.cred)
	}
}

func TestSource_InvalidGrantNeedsReconnect(t *testing.T) {
	f := newFakeAS(t)
	f.invalidGrant = true
	f.tokenSecret = "TOPSECRET-VALUE"
	st := &memStore{cred: expiredCred(f), ok: true}
	_, err := NewSource(testConfig(f), st.load, st.save).AccessToken(context.Background())
	if !errors.Is(err, ErrNeedsReconnect) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("leak: %v", err)
	}
	if st.cred.HasTokens() || st.cred.ClientID != "client-1" {
		t.Fatalf("tokens must be cleared and the client kept: %+v", st.cred)
	}
	// Later calls do not hit the server again.
	if _, err := NewSource(testConfig(f), st.load, st.save).AccessToken(context.Background()); !errors.Is(err, ErrNeedsReconnect) {
		t.Fatalf("got %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refreshCalls != 1 {
		t.Fatalf("refresh calls %d", f.refreshCalls)
	}
}

func TestSource_NoRefreshTokenOrNoCredential(t *testing.T) {
	f := newFakeAS(t)
	none := &memStore{}
	if _, err := NewSource(testConfig(f), none.load, none.save).AccessToken(context.Background()); !errors.Is(err, ErrNeedsReconnect) {
		t.Fatalf("got %v", err)
	}
	c := expiredCred(f)
	c.RefreshToken = ""
	st := &memStore{cred: c, ok: true}
	if _, err := NewSource(testConfig(f), st.load, st.save).AccessToken(context.Background()); !errors.Is(err, ErrNeedsReconnect) {
		t.Fatalf("got %v", err)
	}
}

func TestSource_SaveFailureNeedsReconnect(t *testing.T) {
	f := newFakeAS(t)
	f.rotate = true
	st := &memStore{cred: expiredCred(f), ok: true, saveErr: errors.New("keychain locked")}
	if _, err := NewSource(testConfig(f), st.load, st.save).AccessToken(context.Background()); !errors.Is(err, ErrNeedsReconnect) {
		t.Fatalf("got %v", err)
	}
}

func TestRevoke(t *testing.T) {
	f := newFakeAS(t)
	c := expiredCred(f)
	if !Revoke(context.Background(), testConfig(f), c) {
		t.Fatal("revocation should succeed")
	}
	f.mu.Lock()
	got := strings.Join(f.revoked, ",")
	f.revokeStatus = http.StatusUnauthorized
	f.mu.Unlock()
	if got != "refresh_token,access_token" {
		t.Fatalf("revoked %q", got)
	}
	if Revoke(context.Background(), testConfig(f), c) {
		t.Fatal("a rejected revocation must be reported as not revoked")
	}
	if Revoke(context.Background(), testConfig(f), Credential{ClientID: "x"}) {
		t.Fatal("nothing to revoke")
	}
}

func TestCredentialEncodeRoundTrip(t *testing.T) {
	c := Credential{Issuer: "i", ClientID: "c", AccessToken: "a", Expiry: time.UnixMilli(1700000000000).UTC()}
	got, err := ParseCredential(c.Encode())
	if err != nil || got.ClientID != "c" || !got.Expiry.Equal(c.Expiry) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := ParseCredential("{broken"); err == nil || strings.Contains(err.Error(), "broken") {
		t.Fatalf("parse error %v", err)
	}
	if !(Credential{RefreshToken: "r"}).Usable(time.Now()) || (Credential{ClientID: "c"}).Usable(time.Now()) {
		t.Fatal("Usable")
	}
}

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func TestBegin_ListenFailureIsAnError(t *testing.T) {
	f := newFakeAS(t)
	orig := listen
	listen = func(string, string) (net.Listener, error) { return nil, errors.New("too many open files") }
	defer func() { listen = orig }()
	fl, err := Begin(context.Background(), testConfig(f), nil)
	if err == nil || fl != nil {
		t.Fatalf("want an error and no flow, got %v %v", fl, err)
	}
}

func TestSource_InvalidClientDropsRegistration(t *testing.T) {
	f := newFakeAS(t)
	f.invalidClient = true
	st := &memStore{cred: expiredCred(f), ok: true}
	_, err := NewSource(testConfig(f), st.load, st.save).AccessToken(context.Background())
	if !errors.Is(err, ErrNeedsReconnect) {
		t.Fatalf("got %v", err)
	}
	if st.cred.ClientID != "" || st.cred.HasTokens() {
		t.Fatalf("registration and tokens must be dropped: %+v", st.cred)
	}
	f.invalidClient = false
	before := len(f.registrations)
	fl := begin(t, f, &st.cred)
	if len(f.registrations) != before+1 {
		t.Fatal("the next Begin must register a new client")
	}
	_ = fl
}

package wire_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/oauthclient"
	"github.com/signalridge/armari/internal/platform/secret"
)

// axServer is a fake alphaXiv: protected resource, authorization server and
// token/revocation endpoints on one origin, as the real service.
type axServer struct {
	srv *httptest.Server

	mu          sync.Mutex
	hits        int
	challenge   string
	redirect    string
	revokeCode  int
	rejectToken bool
	otherAS     string
}

func newAXServer(t *testing.T) *axServer {
	t.Helper()
	f := &axServer{revokeCode: 200}
	mux := http.NewServeMux()
	hit := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.hits++
			f.mu.Unlock()
			h(w, r)
		}
	}
	js := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp/v1", hit(func(w http.ResponseWriter, _ *http.Request) {
		as := f.srv.URL + "/auth"
		f.mu.Lock()
		if f.otherAS != "" {
			as = f.otherAS
		}
		f.mu.Unlock()
		js(w, 200, map[string]any{"resource": f.srv.URL + "/mcp/v1", "authorization_servers": []string{as}, "scopes_supported": []string{"email", "profile"}})
	}))
	mux.HandleFunc("/.well-known/oauth-authorization-server/auth", hit(func(w http.ResponseWriter, _ *http.Request) {
		b := f.srv.URL + "/auth/oauth2/"
		js(w, 200, map[string]any{
			"issuer": f.srv.URL + "/auth", "authorization_endpoint": b + "authorize", "token_endpoint": b + "token",
			"registration_endpoint": b + "register", "revocation_endpoint": b + "revoke",
			"scopes_supported":                               []string{"openid", "profile", "email", "offline_access"},
			"code_challenge_methods_supported":               []string{"S256"},
			"authorization_response_iss_parameter_supported": true,
		})
	}))
	mux.HandleFunc("/auth/oauth2/register", hit(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		m["client_id"] = "ax-client"
		f.mu.Lock()
		f.redirect = m["redirect_uris"].([]any)[0].(string)
		f.mu.Unlock()
		js(w, 201, m)
	}))
	mux.HandleFunc("/auth/oauth2/authorize", hit(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.challenge = q.Get("code_challenge")
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {"the-code"}, "state": {q.Get("state")}, "iss": {f.srv.URL + "/auth"}}.Encode(), http.StatusFound)
	}))
	mux.HandleFunc("/auth/oauth2/token", hit(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.rejectToken {
			js(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		if r.Form.Get("grant_type") == "authorization_code" {
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge || r.Form.Get("code") != "the-code" {
				js(w, 400, map[string]any{"error": "invalid_grant"})
				return
			}
		}
		js(w, 200, map[string]any{"access_token": "ax-access", "refresh_token": "ax-refresh", "token_type": "Bearer", "expires_in": 3600})
	}))
	mux.HandleFunc("/auth/oauth2/revoke", hit(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		code := f.revokeCode
		f.mu.Unlock()
		w.WriteHeader(code)
	}))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *axServer) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

func newAuthContainer(t *testing.T, store *secret.Store, ax *axServer, mode device.NetworkMode) (*wire.Container, context.Context) {
	t.Helper()
	ctx := testContext(t)
	dev, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dev.Close() })
	dataDir, libDir := t.TempDir(), t.TempDir()
	b, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{Name: "Test Lib", DBPath: filepath.Join(dataDir, "armari.db"), AttachmentDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir: dataDir, LibraryDir: libDir, Secrets: store, Config: cfgMgr, Device: dev, LibraryID: b.ID,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	c.AlphaXivResourceURL = ax.srv.URL + "/mcp/v1"
	setTestNetworkMode(t, ctx, c, mode)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	return c, ctx
}

func memStore() *secret.Store { return secret.NewStore(secret.NewMemoryBackend()) }

func connect(t *testing.T, ctx context.Context, a ops.AlphaXivAuth) ops.AlphaXivWait {
	t.Helper()
	b, err := a.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	go func() {
		if resp, err := http.Get(b.AuthURL); err == nil {
			_ = resp.Body.Close()
		}
	}()
	w, err := a.Wait(ctx, b.FlowID)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return w
}

func TestAlphaXivAuth_ConnectUseAndDisconnect(t *testing.T) {
	ax := newAXServer(t)
	store := memStore()
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, ax.srv.URL)
	a := c.NewAlphaXivAuth()

	if st := a.Status(ctx); st.Auth != ops.DiscoverAuthNotConnected || !st.CanConnect {
		t.Fatalf("initial status %+v", st)
	}
	if w := connect(t, ctx, a); w.State != ops.DiscoverAuthStateConnected {
		t.Fatalf("wait %+v", w)
	}
	if st := a.Status(ctx); st.Auth != ops.DiscoverAuthConnected || st.Method != "oauth" || st.HasAPIKey || !st.HasOAuth {
		t.Fatalf("connected status %+v", st)
	}
	tok, err := c.AlphaXivBearer(ctx)
	if err != nil || tok != "ax-access" {
		t.Fatalf("bearer %q %v", tok, err)
	}

	// An API key wins over the OAuth token.
	if err := store.Set(ctx, secret.SlotAlphaXivAPIKey, "pasted-key"); err != nil {
		t.Fatal(err)
	}
	if tok, _ := c.AlphaXivBearer(ctx); tok != "pasted-key" {
		t.Fatalf("api key must win, got %q", tok)
	}
	if st := a.Status(ctx); st.Method != "api_key" || !st.HasAPIKey || !st.HasOAuth {
		t.Fatalf("status with key %+v", st)
	}

	d, err := a.Disconnect(ctx)
	if err != nil || !d.Revoked || !d.APIKeyKept {
		t.Fatalf("disconnect %+v %v", d, err)
	}
	if _, err := store.Get(ctx, secret.SlotAlphaXivOAuth); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("oauth slot must be deleted: %v", err)
	}
	if got, _ := store.Get(ctx, secret.SlotAlphaXivAPIKey); got != "pasted-key" {
		t.Fatal("disconnect must keep the pasted API key")
	}
}

func TestAlphaXivAuth_RevocationFailureStillDisconnects(t *testing.T) {
	ax := newAXServer(t)
	ax.revokeCode = 401
	store := memStore()
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, ax.srv.URL)
	a := c.NewAlphaXivAuth()
	connect(t, ctx, a)
	d, err := a.Disconnect(ctx)
	if err != nil || d.Revoked {
		t.Fatalf("a rejected revocation must report revoked=false without an error: %+v %v", d, err)
	}
	if st := a.Status(ctx); st.Auth != ops.DiscoverAuthNotConnected {
		t.Fatalf("status %+v", st)
	}
}

func TestAlphaXivAuth_PrivacyBlocksEverything(t *testing.T) {
	for _, mode := range []device.NetworkMode{device.NetworkOffline, device.NetworkNoUpstream, device.NetworkIdentifiersOnly} {
		t.Run(string(mode), func(t *testing.T) {
			ax := newAXServer(t)
			c, ctx := newAuthContainer(t, memStore(), ax, mode)
			approveTestOutbound(t, ctx, c, device.PurposeDiscover, ax.srv.URL)
			a := c.NewAlphaXivAuth()
			_, err := a.Begin(ctx)
			if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
				t.Fatalf("Begin err = %v", err)
			}
			// A stored credential is deleted without any request.
			if err := c.Secrets.Set(ctx, secret.SlotAlphaXivOAuth, (oauthclient.Credential{
				Issuer: ax.srv.URL + "/auth", ClientID: "ax-client", AccessToken: "a", RefreshToken: "r",
				RevocationEndpoint: ax.srv.URL + "/auth/oauth2/revoke", Expiry: time.Now().Add(time.Hour),
			}).Encode()); err != nil {
				t.Fatal(err)
			}
			d, err := a.Disconnect(ctx)
			if err != nil || d.Revoked {
				t.Fatalf("disconnect %+v %v", d, err)
			}
			if n := ax.requests(); n != 0 {
				t.Fatalf("%d requests reached alphaXiv in %s mode", n, mode)
			}
		})
	}
}

func TestAlphaXivAuth_NeedsApprovalFirst(t *testing.T) {
	ax := newAXServer(t)
	c, ctx := newAuthContainer(t, memStore(), ax, device.NetworkIdentifiersAndTitle)
	_, err := c.NewAlphaXivAuth().Begin(ctx)
	e, ok := errs.As(err)
	if !ok || e.Code != errs.CodePolicyDenied || !strings.Contains(e.Message, "approval") {
		t.Fatalf("err = %v", err)
	}
	if ax.requests() != 0 {
		t.Fatal("no request without approval")
	}
}

func TestAlphaXivAuth_AuthorizationServerOnAnotherOriginIsRefused(t *testing.T) {
	ax := newAXServer(t)
	ax.otherAS = "http://localhost:1/auth"
	c, ctx := newAuthContainer(t, memStore(), ax, device.NetworkIdentifiersAndTitle)
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, ax.srv.URL)
	_, err := c.NewAlphaXivAuth().Begin(ctx)
	if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("err = %v", err)
	}
}

func TestAlphaXivAuth_ReadOnlyBackendOnlyTakesAnAPIKey(t *testing.T) {
	ax := newAXServer(t)
	env := map[string]string{"ARMARI_SECRET_ALPHAXIV_API_KEY": "env-key"}
	store := secret.NewStore(secret.NewReadOnlyChainBackend(secret.NewEnvBackend(func(k string) string { return env[k] })))
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, ax.srv.URL)
	a := c.NewAlphaXivAuth()
	if st := a.Status(ctx); st.CanConnect || st.Auth != ops.DiscoverAuthConnected || st.Method != "api_key" {
		t.Fatalf("status %+v", st)
	}
	if _, err := a.Begin(ctx); err == nil {
		t.Fatal("OAuth connect must be refused on a read-only secret backend")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnsupported {
		t.Fatalf("err = %v", err)
	}
	if tok, err := c.AlphaXivBearer(ctx); err != nil || tok != "env-key" {
		t.Fatalf("bearer %q %v", tok, err)
	}
}

func TestAlphaXivAuth_ReadOnlyBackendWithoutKeyNeedsReconnect(t *testing.T) {
	ax := newAXServer(t)
	store := secret.NewStore(secret.NewReadOnlyChainBackend(secret.NewEnvBackend(func(string) string { return "" })))
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	if _, err := c.AlphaXivBearer(ctx); !errors.Is(err, oauthclient.ErrNeedsReconnect) {
		t.Fatalf("err = %v", err)
	}
}

func TestAlphaXivAuth_RefreshNeedsApproval(t *testing.T) {
	ax := newAXServer(t)
	store := memStore()
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	if err := store.Set(ctx, secret.SlotAlphaXivOAuth, (oauthclient.Credential{
		Issuer: ax.srv.URL + "/auth", ClientID: "ax-client", TokenEndpoint: ax.srv.URL + "/auth/oauth2/token",
		AccessToken: "old", RefreshToken: "r", Expiry: time.Now().Add(-time.Hour),
	}).Encode()); err != nil {
		t.Fatal(err)
	}
	_, err := c.AlphaXivBearer(ctx)
	if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("err = %v", err)
	}
	if ax.requests() != 0 {
		t.Fatal("no refresh request without approval")
	}
}

func TestAlphaXivAuth_RejectedRefreshNeedsReconnect(t *testing.T) {
	ax := newAXServer(t)
	ax.rejectToken = true
	store := memStore()
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, ax.srv.URL)
	if err := store.Set(ctx, secret.SlotAlphaXivOAuth, (oauthclient.Credential{
		Issuer: ax.srv.URL + "/auth", ClientID: "ax-client", TokenEndpoint: ax.srv.URL + "/auth/oauth2/token",
		AccessToken: "old", RefreshToken: "r", Expiry: time.Now().Add(-time.Hour),
	}).Encode()); err != nil {
		t.Fatal(err)
	}
	a := c.NewAlphaXivAuth()
	if st := a.Status(ctx); st.Auth != ops.DiscoverAuthConnected {
		t.Fatalf("a refresh token keeps the account connected until it is rejected: %+v", st)
	}
	if _, err := c.AlphaXivBearer(ctx); !errors.Is(err, oauthclient.ErrNeedsReconnect) {
		t.Fatalf("err = %v", err)
	}
	if st := a.Status(ctx); st.Auth != ops.DiscoverAuthExpired || st.Method != "oauth" {
		t.Fatalf("status after rejection %+v", st)
	}
	raw, _ := store.Get(ctx, secret.SlotAlphaXivOAuth)
	if strings.Contains(raw, `"old"`) || !strings.Contains(raw, "ax-client") {
		t.Fatal("tokens must be cleared and the client id kept")
	}
}

func TestAlphaXivAuth_UnknownFlowIsNotFound(t *testing.T) {
	ax := newAXServer(t)
	c, ctx := newAuthContainer(t, memStore(), ax, device.NetworkIdentifiersAndTitle)
	a := c.NewAlphaXivAuth()
	if _, err := a.Wait(ctx, "nope"); err == nil {
		t.Fatal("unknown flow must fail")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("err = %v", err)
	}
}

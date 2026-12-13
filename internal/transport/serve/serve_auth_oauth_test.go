package serve_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/httpapi"
	"github.com/signalridge/armari/internal/transport/mcp/mcptest"
	"github.com/signalridge/armari/internal/transport/serve"
)

type serveRoundTripFunc func(*http.Request) (*http.Response, error)

func (f serveRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitDaemonReady(t *testing.T, rtDir string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if c, _, derr := daemon.Discover(context.Background(), rtDir); derr == nil {
			if _, rerr := c.Ready(context.Background()); rerr == nil {
				_ = c.Close()
				return
			}
			_ = c.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("daemon in %s did not become ready in time", rtDir)
}

func openTestLibraryRouter(t *testing.T, ctx context.Context, dataDir, libDir string, headless bool) *resident.Host {
	t.Helper()
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatal(err)
	}
	libRouter, err := resident.NewHost(ctx, dataDir, libDir, "1.0.0", resident.HostOptions{
		CfgMgr:   cfgMgr,
		SecStore: secStore,
		Headless: headless,
	})
	if err != nil {
		t.Fatal(err)
	}
	return libRouter
}

func generateTestRemoteTLS(t *testing.T, dnsName string) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	_ = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	keyDER, _ := x509.MarshalECPrivateKey(priv)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certPath, keyPath, pool
}

func TestMainRunServeRealAuthPATAndOAuthEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testkit.SeedLibrary(ctx, db, libDir, testkit.LibraryConfig{NumPapers: 1}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	dev, err := device.Open(ctx, dataDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	libB, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   testkit.LibraryUUIDAt(t, dataDir),
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkNoUpstream,
	})
	if err != nil {
		_ = dev.Close()
		t.Fatal(err)
	}
	const redirectURI = "http://127.0.0.1/oauth-cb"
	if _, err := dev.UpsertOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:                "oauth-e2e-cli",
		Kind:                    device.OAuthClientPreregistered,
		Name:                    "OAuth E2E Client",
		RedirectURIs:            []string{redirectURI},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		Scopes:                  []string{device.ScopeRead, device.ScopeContent},
	}); err != nil {
		_ = dev.Close()
		t.Fatal(err)
	}
	_ = dev.Close()

	certPath, keyPath, pool := generateTestRemoteTLS(t, "armari.example.com")
	remoteAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[remote]
enabled = true
listen = "`+remoteAddr+`"
public_url = "https://armari.example.com"
tls_cert = "`+filepath.ToSlash(certPath)+`"
tls_key = "`+filepath.ToSlash(keyPath)+`"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve.Run(serveCtx, reg, &cli.GlobalFlags{
			DataDir:    dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{DrainLinger: -1})
	}()
	waitDaemonReady(t, dataDir)

	hc := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "armari.example.com"},
			DialContext: func(dCtx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dCtx, network, remoteAddr)
			},
		},
	}

	// Issue a real PAT and bootstrap link over the daemon UDS (real auth ops).
	dc, _, err := daemon.Discover(ctx, dataDir)
	if err != nil {
		t.Fatalf("daemon.Discover: %v", err)
	}
	defer dc.Close()
	ownerCaller := daemon.Caller{Transport: string(op.TransportCLI), Subject: "owner"}

	patPayload, _ := json.Marshal(map[string]any{
		"requestId": "pat-e2e-1",
		"libraryId": libB.ID,
		"label":     "serve-e2e-pat",
		"scopes":    []string{device.ScopeRead, device.ScopeContent},
	})
	patRaw, err := dc.Invoke(ctx, ownerCaller, "token.create", patPayload)
	if err != nil {
		t.Fatalf("token.create: %v", err)
	}
	var patOut struct {
		Plaintext string `json:"plaintext"`
	}
	if err := json.Unmarshal(patRaw, &patOut); err != nil || !strings.HasPrefix(patOut.Plaintext, device.PATPrefix) {
		t.Fatalf("unexpected token.create response: %s (err=%v)", patRaw, err)
	}

	// 1. Real PAT authenticates POST /api/v1/ops/app.get (headless=true, strips local paths) and MCP /mcp.
	reqPAT, _ := http.NewRequest(http.MethodPost, "https://armari.example.com/api/v1/ops/app.get", bytes.NewReader([]byte(`{}`)))
	reqPAT.Header.Set("Authorization", "Bearer "+patOut.Plaintext)
	respPAT, err := hc.Do(reqPAT)
	if err != nil {
		t.Fatalf("remote PAT app.get failed: %v", err)
	}
	bodyPAT, _ := io.ReadAll(respPAT.Body)
	_ = respPAT.Body.Close()
	if respPAT.StatusCode != http.StatusOK || strings.Contains(string(bodyPAT), dataDir) || !strings.Contains(string(bodyPAT), `"headless":true`) {
		t.Fatalf("remote PAT app.get status=%d body=%s", respPAT.StatusCode, bodyPAT)
	}

	mcpClientPAT := mcp.NewClient(&mcp.Implementation{Name: "e2e-pat-mcp", Version: "1.0.0"}, nil)
	hcMCPPAT := &http.Client{
		Transport: serveRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.Header.Set("Authorization", "Bearer "+patOut.Plaintext)
			return hc.Transport.RoundTrip(r2)
		}),
	}
	sessPAT, err := mcpClientPAT.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   "https://armari.example.com/mcp",
		HTTPClient: hcMCPPAT,
	}, nil)
	if err != nil {
		t.Fatalf("MCP PAT connect: %v", err)
	}
	resPAT, err := sessPAT.CallTool(ctx, &mcp.CallToolParams{Name: "get_app_info", Arguments: map[string]any{}})
	_ = sessPAT.Close()
	patJSON, ok := mcptest.ExtractResultJSON(resPAT)
	if err != nil || resPAT.IsError || !ok || !strings.Contains(string(patJSON), `"headless":true`) {
		t.Fatalf("MCP PAT get_app_info failed: res=%+v err=%v", resPAT, err)
	}

	// 2. Real OAuth 2.1 Authorization Code + PKCE S256 flow against live `armari serve`.
	reqUnauthMCP, _ := http.NewRequest(http.MethodPost, "https://armari.example.com/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	respUnauthMCP, err := hc.Do(reqUnauthMCP)
	if err != nil {
		t.Fatal(err)
	}
	_ = respUnauthMCP.Body.Close()
	if respUnauthMCP.StatusCode != http.StatusUnauthorized || !strings.Contains(respUnauthMCP.Header.Get("WWW-Authenticate"), "oauth-protected-resource/mcp") {
		t.Fatalf("expected 401 WWW-Authenticate resource_metadata for /mcp, got status=%d hdr=%q", respUnauthMCP.StatusCode, respUnauthMCP.Header.Get("WWW-Authenticate"))
	}

	metaResp, err := hc.Get("https://armari.example.com/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatal(err)
	}
	_ = metaResp.Body.Close()
	if metaResp.StatusCode != http.StatusOK {
		t.Fatalf("OAuth metadata status=%d, want 200", metaResp.StatusCode)
	}

	// Establish owner session via `passkey.bootstrap` over UDS -> POST /auth/bootstrap.
	bootRaw, err := dc.Invoke(ctx, ownerCaller, "passkey.bootstrap", []byte(`{"requestId":"boot-e2e-1","label":"e2e"}`))
	if err != nil {
		t.Fatalf("passkey.bootstrap: %v", err)
	}
	var bootOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(bootRaw, &bootOut); err != nil || bootOut.Token == "" {
		t.Fatalf("unexpected passkey.bootstrap output: %s (%v)", bootRaw, err)
	}
	reqBoot, _ := http.NewRequest(http.MethodPost, "https://armari.example.com/auth/bootstrap", strings.NewReader(url.Values{"token": {bootOut.Token}}.Encode()))
	reqBoot.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBoot.Header.Set("Origin", "https://armari.example.com")
	reqBoot.Header.Set("Sec-Fetch-Site", "same-origin")
	respBoot, err := hc.Do(reqBoot)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBoot.Body.Close()
	if respBoot.StatusCode != http.StatusOK || len(respBoot.Cookies()) == 0 {
		t.Fatalf("POST /auth/bootstrap status=%d cookies=%v", respBoot.StatusCode, respBoot.Cookies())
	}
	sessCookie := respBoot.Cookies()[0]

	codeVerifier := "armari-e2e-pkce-verifier-0123456789abcdef0123456789abcdef"
	sum := sha256.Sum256([]byte(codeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authQ := url.Values{
		"client_id":             {"oauth-e2e-cli"},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"scope":                 {"armari:read armari:content offline_access"},
		"resource":              {"https://armari.example.com/mcp"},
		"state":                 {"e2e-state-1"},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
	}
	reqAuthGet, _ := http.NewRequest(http.MethodGet, "https://armari.example.com/oauth/authorize?"+authQ.Encode(), nil)
	reqAuthGet.AddCookie(sessCookie)
	respAuthGet, err := hc.Do(reqAuthGet)
	if err != nil {
		t.Fatal(err)
	}
	consentHTML, _ := io.ReadAll(respAuthGet.Body)
	_ = respAuthGet.Body.Close()
	mConsent := regexp.MustCompile(`name="consent_token"\s+value="([^"]+)"`).FindSubmatch(consentHTML)
	if respAuthGet.StatusCode != http.StatusOK || len(mConsent) != 2 {
		t.Fatalf("GET /oauth/authorize status=%d html=%s", respAuthGet.StatusCode, consentHTML)
	}

	reqConsent, _ := http.NewRequest(http.MethodPost, "https://armari.example.com/oauth/authorize", strings.NewReader(url.Values{
		"consent_token": {string(mConsent[1])},
		"decision":      {"approve"},
	}.Encode()))
	reqConsent.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqConsent.Header.Set("Origin", "https://armari.example.com")
	reqConsent.Header.Set("Sec-Fetch-Site", "same-origin")
	reqConsent.AddCookie(sessCookie)
	respConsent, err := hc.Do(reqConsent)
	if err != nil {
		t.Fatal(err)
	}
	navHTML, _ := io.ReadAll(respConsent.Body)
	_ = respConsent.Body.Close()
	// The approval is answered with a 200 navigation page (a 302 would be blocked
	// by the consent page's form-action CSP in Chromium/WebKit).
	if respConsent.StatusCode != http.StatusOK {
		t.Fatalf("POST /oauth/authorize status=%d, want 200", respConsent.StatusCode)
	}
	mNav := regexp.MustCompile(`<meta http-equiv="refresh" content="0;url=([^"]+)"`).FindSubmatch(navHTML)
	if len(mNav) != 2 {
		t.Fatalf("navigation page has no meta refresh: %s", navHTML)
	}
	redirURL, err := url.Parse(html.UnescapeString(string(mNav[1])))
	if err != nil || redirURL.Query().Get("code") == "" || redirURL.Query().Get("iss") != "https://armari.example.com" {
		t.Fatalf("unexpected OAuth redirect: %q (err=%v)", mNav[1], err)
	}

	reqTok, _ := http.NewRequest(http.MethodPost, "https://armari.example.com/oauth/token", strings.NewReader(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {redirURL.Query().Get("code")},
		"redirect_uri":  {redirectURI},
		"client_id":     {"oauth-e2e-cli"},
		"code_verifier": {codeVerifier},
		"resource":      {"https://armari.example.com/mcp"},
	}.Encode()))
	reqTok.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	respTok, err := hc.Do(reqTok)
	if err != nil {
		t.Fatal(err)
	}
	tokBody, _ := io.ReadAll(respTok.Body)
	_ = respTok.Body.Close()
	var tokOut struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if respTok.StatusCode != http.StatusOK || json.Unmarshal(tokBody, &tokOut) != nil || !strings.HasPrefix(tokOut.AccessToken, device.OAuthAccessPrefix) || !strings.HasPrefix(tokOut.RefreshToken, device.OAuthRefreshPrefix) {
		t.Fatalf("POST /oauth/token status=%d body=%s", respTok.StatusCode, tokBody)
	}

	// Use the OAuth access token with the real MCP SDK StreamableClientTransport against live serve!
	mcpClientOAuth := mcp.NewClient(&mcp.Implementation{Name: "e2e-oauth-mcp", Version: "1.0.0"}, nil)
	hcMCPOAuth := &http.Client{
		Transport: serveRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.Header.Set("Authorization", "Bearer "+tokOut.AccessToken)
			return hc.Transport.RoundTrip(r2)
		}),
	}
	sessOAuth, err := mcpClientOAuth.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   "https://armari.example.com/mcp",
		HTTPClient: hcMCPOAuth,
	}, nil)
	if err != nil {
		t.Fatalf("MCP OAuth connect: %v", err)
	}
	resOAuth, err := sessOAuth.CallTool(ctx, &mcp.CallToolParams{Name: "get_app_info", Arguments: map[string]any{}})
	_ = sessOAuth.Close()
	oauthJSON, ok := mcptest.ExtractResultJSON(resOAuth)
	if err != nil || resOAuth.IsError || !ok || !strings.Contains(string(oauthJSON), `"headless":true`) {
		t.Fatalf("MCP OAuth get_app_info failed: res=%+v err=%v", resOAuth, err)
	}

	cancelServe()
	if err := <-errCh; err != nil {
		t.Fatalf("runServe shutdown error: %v", err)
	}
}

func TestMultiLibraryRemoteOpsRoutingAndNamedLibraryWithoutDefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	defaultDBDir := filepath.Join(dataDir, "libs", "default")
	defaultLibDir := filepath.Join(tmp, "att-default")
	labDBDir := filepath.Join(dataDir, "libs", "lab")
	labLibDir := filepath.Join(tmp, "att-lab")

	seedOne := func(dbDir, attDir, title string) {
		db, err := store.Open(ctx, dbDir, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := testkit.SeedLibrary(ctx, db, attDir, testkit.LibraryConfig{NumPapers: 1}); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if _, err := db.Writer().Exec(`UPDATE papers SET title = ?`, title); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()
	}
	seedOne(defaultDBDir, defaultLibDir, "SECRET-OFFLINE-DEFAULT-PAPER")
	seedOne(labDBDir, labLibDir, "ALLOWED-LAB-PAPER")

	dev, err := device.Open(ctx, dataDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	bDef, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   testkit.LibraryUUIDAt(t, defaultDBDir),
		DBPath:        filepath.Join(defaultDBDir, "armari.db"),
		AttachmentDir: defaultLibDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dev.UpdateLibraryNetworkMode(ctx, bDef.ID, device.NetworkOffline); err != nil {
		t.Fatal(err)
	}
	bLab, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "lab",
		LibraryUUID:   testkit.LibraryUUIDAt(t, labDBDir),
		DBPath:        filepath.Join(labDBDir, "armari.db"),
		AttachmentDir: labLibDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dev.UpdateLibraryNetworkMode(ctx, bLab.ID, device.NetworkNoUpstream); err != nil {
		t.Fatal(err)
	}
	patLab, err := dev.IssuePAT(ctx, device.IssuePATInput{LibraryID: bLab.ID, Label: "lab", Scopes: []string{device.ScopeRead}})
	if err != nil {
		t.Fatal(err)
	}
	patDefault, err := dev.IssuePAT(ctx, device.IssuePATInput{LibraryID: bDef.ID, Label: "default", Scopes: []string{device.ScopeRead}})
	if err != nil {
		t.Fatal(err)
	}
	_ = dev.Close()

	remoteAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[remote]
enabled = true
listen = "`+remoteAddr+`"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve.Run(serveCtx, reg, &cli.GlobalFlags{
			DataDir:    dataDir,
			LibraryDir: labLibDir,
			ConfigPath: cfgPath,
		}, serve.Options{DrainLinger: -1})
	}()
	waitDaemonReady(t, dataDir)

	postRemoteOp := func(token, path, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, "http://"+remoteAddr+path, strings.NewReader(body))
		req.Host = "armari.example.com"
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// Token bound to lab sees ONLY lab's papers (never offline default's).
	code, body := postRemoteOp(patLab.Plaintext, "/api/v1/ops/paper.list", `{}`)
	if code != http.StatusOK || !strings.Contains(body, "ALLOWED-LAB-PAPER") || strings.Contains(body, "SECRET-OFFLINE-DEFAULT-PAPER") {
		t.Fatalf("lab token paper.list status=%d body=%s", code, body)
	}
	// Cross-library selector override is rejected.
	if mismatchCode, _ := postRemoteOp(patLab.Plaintext, "/api/v1/ops/paper.list?library="+bDef.ID, `{}`); mismatchCode != http.StatusForbidden {
		t.Fatalf("library mismatch status=%d, want 403", mismatchCode)
	}
	// Offline default library token is rejected fail-closed.
	if defCode, _ := postRemoteOp(patDefault.Plaintext, "/api/v1/ops/paper.list", `{}`); defCode != http.StatusForbidden {
		t.Fatalf("offline default token status=%d, want 403", defCode)
	}

	cancelServe()
	if err := <-errCh; err != nil {
		t.Fatalf("runServe error: %v", err)
	}

	// Also verify named-only device.db (no "default" binding) serves paper.list cleanly.
	tmp2 := t.TempDir()
	dataDir2 := filepath.Join(tmp2, "data")
	resDBDir := filepath.Join(dataDir2, "libs", "research")
	resLibDir := filepath.Join(tmp2, "att-res")
	seedOne(resDBDir, resLibDir, "NAMED-RESEARCH-ONLY")
	dev2, err := device.Open(ctx, dataDir2, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	bRes, err := dev2.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "research",
		LibraryUUID:   testkit.LibraryUUIDAt(t, resDBDir),
		DBPath:        filepath.Join(resDBDir, "armari.db"),
		AttachmentDir: resLibDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dev2.UpdateLibraryNetworkMode(ctx, bRes.ID, device.NetworkNoUpstream); err != nil {
		t.Fatal(err)
	}
	patRes, err := dev2.IssuePAT(ctx, device.IssuePATInput{LibraryID: bRes.ID, Label: "research", Scopes: []string{device.ScopeRead}})
	if err != nil {
		t.Fatal(err)
	}
	_ = dev2.Close()

	remoteAddr2 := reserveLoopbackAddr(t)
	cfgPath2 := filepath.Join(tmp2, "config.toml")
	if err := os.WriteFile(cfgPath2, []byte(`
config_version = 1
[remote]
enabled = true
listen = "`+remoteAddr2+`"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	serveCtx2, cancelServe2 := context.WithCancel(ctx)
	defer cancelServe2()
	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- serve.Run(serveCtx2, reg, &cli.GlobalFlags{
			DataDir:    dataDir2,
			LibraryDir: resLibDir,
			ConfigPath: cfgPath2,
		}, serve.Options{DrainLinger: -1})
	}()
	waitDaemonReady(t, dataDir2)

	reqRes, _ := http.NewRequest(http.MethodPost, "http://"+remoteAddr2+"/api/v1/ops/paper.list", strings.NewReader(`{}`))
	reqRes.Host = "armari.example.com"
	reqRes.Header.Set("Authorization", "Bearer "+patRes.Plaintext)
	respRes, err := http.DefaultClient.Do(reqRes)
	if err != nil {
		t.Fatal(err)
	}
	resBody, _ := io.ReadAll(respRes.Body)
	_ = respRes.Body.Close()
	if respRes.StatusCode != http.StatusOK || !strings.Contains(string(resBody), "NAMED-RESEARCH-ONLY") {
		t.Fatalf("named-only library paper.list status=%d body=%s", respRes.StatusCode, resBody)
	}
	cancelServe2()
	if err := <-errCh2; err != nil {
		t.Fatalf("named-only runServe error: %v", err)
	}
}

func TestRemoteListenerOfflineToOnlineTransitionAndCoreOpsAvailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testkit.SeedLibrary(ctx, db, libDir, testkit.LibraryConfig{NumPapers: 1}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	dev, err := device.Open(ctx, dataDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	bDef, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   testkit.LibraryUUIDAt(t, dataDir),
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		_ = dev.Close()
		t.Fatal(err)
	}
	pat, err := dev.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: bDef.ID,
		Label:     "transition-pat",
		Scopes:    []string{device.ScopeRead, device.ScopeContent},
	})
	if err != nil {
		_ = dev.Close()
		t.Fatal(err)
	}
	_ = dev.Close()

	remoteAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[remote]
enabled = true
listen = "`+remoteAddr+`"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve.Run(serveCtx, reg, &cli.GlobalFlags{
			DataDir:    dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{DrainLinger: -1})
	}()
	waitDaemonReady(t, dataDir)

	// Starting in offline mode must NOT leak an unaccepted listening TCP socket.
	if conn, derr := net.DialTimeout("tcp", remoteAddr, 200*time.Millisecond); derr == nil {
		_ = conn.Close()
		t.Fatalf("remote socket %s should not be listening while all libraries are offline", remoteAddr)
	}

	dc, _, err := daemon.Discover(ctx, dataDir)
	if err != nil {
		t.Fatalf("daemon.Discover: %v", err)
	}
	defer dc.Close()
	ownerCaller := daemon.Caller{Transport: string(op.TransportCLI), Subject: "owner"}
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"setting.list", `{}`},
		{"secret.list", `{}`},
		{"paper.search", `{"query":"Paper"}`},
		{"job.list", `{}`},
		{"citation.export", `{"scope":{"all":true}}`},
		{"extraction-schema.list", `{}`},
		{"locale.get", `{}`},
		{"privacy.get", `{}`},
		{"paper.counts", `{}`},
		{"paper.list", `{}`},
	} {
		if out, ierr := dc.Invoke(ctx, ownerCaller, tc.name, []byte(tc.in)); ierr != nil {
			t.Fatalf("core op %s failed: %v (out=%s)", tc.name, ierr, out)
		}
	}

	// Switching default library -> no_upstream via privacy.set must start remote listener live.
	if _, serr := dc.Invoke(ctx, ownerCaller, "privacy.set", []byte(`{"libraryNetworkMode":"no_upstream"}`)); serr != nil {
		t.Fatalf("privacy.set to no_upstream: %v", serr)
	}

	deadline := time.Now().Add(3 * time.Second)
	var onlineOK bool
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodPost, "http://"+remoteAddr+"/api/v1/ops/app.get", bytes.NewReader([]byte(`{}`)))
		req.Host = "armari.example.com"
		req.Header.Set("Authorization", "Bearer "+pat.Plaintext)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				onlineOK = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !onlineOK {
		t.Fatalf("expected remote listener %s to open after offline -> no_upstream transition", remoteAddr)
	}

	// Switching back -> offline must close the remote listener again.
	if _, serr := dc.Invoke(ctx, ownerCaller, "privacy.set", []byte(`{"libraryNetworkMode":"offline"}`)); serr != nil {
		t.Fatalf("privacy.set back to offline: %v", serr)
	}
	closeDeadline := time.Now().Add(3 * time.Second)
	var closedAfterOffline bool
	for time.Now().Before(closeDeadline) {
		conn, derr := net.DialTimeout("tcp", remoteAddr, 100*time.Millisecond)
		if derr != nil {
			closedAfterOffline = true
			break
		}
		_ = conn.Close()
		time.Sleep(25 * time.Millisecond)
	}
	if !closedAfterOffline {
		t.Fatalf("expected remote listener %s to close after switching back to offline", remoteAddr)
	}

	cancelServe()
	if err := <-errCh; err != nil {
		t.Fatalf("runServe shutdown error: %v", err)
	}
}

func TestRemoteListenOverrideDoesNotBypassDisabledOrRevokedConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	dev, err := device.Open(ctx, dataDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   testkit.LibraryUUIDAt(t, dataDir),
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkNoUpstream,
	}); err != nil {
		_ = dev.Close()
		t.Fatal(err)
	}
	_ = dev.Close()

	// 3a. With remote.enabled = false, --remote-listen override must NOT start RemoteServer.
	overrideAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmp, "config.toml")
	_ = os.WriteFile(cfgPath, []byte(`
config_version = 1
[remote]
enabled = false
listen = "`+overrideAddr+`"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600)

	reg, _ := ops.ContractRegistry()
	serveCtx, cancelServe := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve.Run(serveCtx, reg, &cli.GlobalFlags{
			DataDir:    dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{
			RemoteListen: overrideAddr,
			DrainLinger:  -1,
		})
	}()
	waitDaemonReady(t, dataDir)
	if conn, derr := net.DialTimeout("tcp", overrideAddr, 200*time.Millisecond); derr == nil {
		_ = conn.Close()
		cancelServe()
		<-errCh
		t.Fatalf("remote socket %s opened despite remote.enabled = false", overrideAddr)
	}
	cancelServe()
	<-errCh

	// 3b. When active via remote.enabled=true + --remote-listen, setting enabled=false or invalid trusted_proxies closes it immediately.
	activeAddr := reserveLoopbackAddr(t)
	_ = os.WriteFile(cfgPath, []byte(`
config_version = 1
[remote]
enabled = true
listen = "127.0.0.1:18443"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600)

	serveCtx2, cancelServe2 := context.WithCancel(ctx)
	defer cancelServe2()
	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- serve.Run(serveCtx2, reg, &cli.GlobalFlags{
			DataDir:    dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{
			RemoteListen: activeAddr,
			DrainLinger:  -1,
		})
	}()
	waitDaemonReady(t, dataDir)

	// Confirm activeAddr is listening.
	conn, derr := net.DialTimeout("tcp", activeAddr, 2*time.Second)
	if derr != nil {
		t.Fatalf("expected active remote listener on %s: %v", activeAddr, derr)
	}
	_ = conn.Close()

	// Inject wildcard trusted_proxies security error via config.toml reload; RemoteAllowed flips false and closes socket.
	_ = os.WriteFile(cfgPath, []byte(`
config_version = 1
[remote]
enabled = true
listen = "127.0.0.1:18443"
public_url = "https://armari.example.com"
trusted_proxies = ["0.0.0.0/0"]
`), 0o600)

	closeDeadline := time.Now().Add(4 * time.Second)
	var closedAfterRevocation bool
	for time.Now().Before(closeDeadline) {
		c, dialErr := net.DialTimeout("tcp", activeAddr, 100*time.Millisecond)
		if dialErr != nil {
			closedAfterRevocation = true
			break
		}
		_ = c.Close()
		time.Sleep(40 * time.Millisecond)
	}
	if !closedAfterRevocation {
		t.Fatalf("expected remote listener %s to shut down on security revocation reload", activeAddr)
	}
	cancelServe2()
	<-errCh2
}

func TestHTTPPDFResolverViaLibraryRouter(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := testkit.SeedLibrary(ctx, db, libDir, testkit.LibraryConfig{
		NumPapers:           2,
		AttachmentsPerPaper: 1,
		PrivateEvery:        2,
	})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	att1 := seeded.Papers[0].Attachments[0]
	attPriv := seeded.Papers[1].Attachments[0]
	linkedPath := filepath.Join(t.TempDir(), "host-linked-leak.pdf")
	linkedBytes := []byte("%PDF-1.7\nlinked-outside\n")
	if err := os.WriteFile(linkedPath, linkedBytes, 0o600); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	linkedSum := sha256.Sum256(linkedBytes)
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('att-linked-1', ?, 'supplement', 'linked', ?, 'application/pdf', ?, ?, 100, 'ok', 100)`,
		seeded.Papers[0].Paper.ID, linkedPath, hex.EncodeToString(linkedSum[:]), int64(len(linkedBytes)),
	); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	libRouter := openTestLibraryRouter(t, ctx, dataDir, libDir, false)
	defer libRouter.CloseAll()

	var allowPriv bool
	hs, err := httpapi.NewServer(httpapi.Config{
		Registry:         libRouter.DefaultRegistry(),
		Addr:             "127.0.0.1:0",
		Token:            "test-pdf-tok",
		DisableHostCheck: true,
		SSEKeepAlive:     -1,
		PDFConfig:        pdfserve.Config{DataDir: dataDir},
		PDFResolver:      libRouter,
		DownloadResolver: libRouter,
		CallerBuilder: func(_ *http.Request) (op.Caller, error) {
			return op.Caller{
				Transport:    op.TransportHTTP,
				AllowPrivate: allowPriv,
				Scopes:       map[op.AuthScope]bool{op.ScopeRead: true, op.ScopeContent: true},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("httpapi.NewServer: %v", err)
	}
	hs.Start()
	defer func() { _ = hs.Close(context.Background()) }()

	// Public PDF serves 206 Partial Content via Range header.
	req, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/attachments/"+att1.ID+"/pdf", nil)
	req.Header.Set("Authorization", "Bearer test-pdf-tok")
	req.Header.Set("Range", "bytes=0-4")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(bodyBytes) != "%PDF-" {
		t.Fatalf("public PDF GET = %d %q, want 206 %%PDF-", resp.StatusCode, string(bodyBytes))
	}

	// Private PDF returns 404 unless Caller.AllowPrivate is true.
	reqPriv, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/attachments/"+attPriv.ID+"/pdf", nil)
	reqPriv.Header.Set("Authorization", "Bearer test-pdf-tok")
	reqPriv.Header.Set("Range", "bytes=0-4")
	respPriv, err := http.DefaultClient.Do(reqPriv)
	if err != nil {
		t.Fatal(err)
	}
	_ = respPriv.Body.Close()
	if respPriv.StatusCode != http.StatusNotFound {
		t.Fatalf("private PDF without AllowPrivate status = %d, want 404", respPriv.StatusCode)
	}

	allowPriv = true
	respPrivOK, err := http.DefaultClient.Do(reqPriv)
	if err != nil {
		t.Fatal(err)
	}
	_ = respPrivOK.Body.Close()
	if respPrivOK.StatusCode != http.StatusPartialContent {
		t.Fatalf("private PDF with AllowPrivate status = %d, want 206", respPrivOK.StatusCode)
	}

	// Fallback fonts manifest is served behind Bearer auth.
	reqFont, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/fonts/manifest", nil)
	reqFont.Header.Set("Authorization", "Bearer test-pdf-tok")
	respFont, err := http.DefaultClient.Do(reqFont)
	if err != nil {
		t.Fatal(err)
	}
	_ = respFont.Body.Close()
	if respFont.StatusCode != http.StatusOK {
		t.Fatalf("fonts manifest status = %d, want 200", respFont.StatusCode)
	}

	// Authorized attachment download serves verified full file with Content-Disposition,
	// and hides private attachments when AllowPrivate=false.
	allowPriv = false
	reqDlPub, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/attachments/"+att1.ID+"/download", nil)
	reqDlPub.Header.Set("Authorization", "Bearer test-pdf-tok")
	respDlPub, err := http.DefaultClient.Do(reqDlPub)
	if err != nil {
		t.Fatal(err)
	}
	dlBytes, _ := io.ReadAll(respDlPub.Body)
	_ = respDlPub.Body.Close()
	if respDlPub.StatusCode != http.StatusOK || !bytes.HasPrefix(dlBytes, []byte("%PDF-")) {
		t.Fatalf("public download = %d prefix=%q", respDlPub.StatusCode, string(dlBytes[:min(5, len(dlBytes))]))
	}
	if !strings.Contains(respDlPub.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("missing attachment Content-Disposition: %q", respDlPub.Header.Get("Content-Disposition"))
	}

	reqDlPriv, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/attachments/"+attPriv.ID+"/download", nil)
	reqDlPriv.Header.Set("Authorization", "Bearer test-pdf-tok")
	respDlPriv, err := http.DefaultClient.Do(reqDlPriv)
	if err != nil {
		t.Fatal(err)
	}
	_ = respDlPriv.Body.Close()
	if respDlPriv.StatusCode != http.StatusNotFound {
		t.Fatalf("private download without AllowPrivate = %d, want 404", respDlPriv.StatusCode)
	}

	// Non-managed (linked) attachment download must be rejected with 409 Conflict (#1).
	reqDlLinked, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/attachments/att-linked-1/download", nil)
	reqDlLinked.Header.Set("Authorization", "Bearer test-pdf-tok")
	respDlLinked, err := http.DefaultClient.Do(reqDlLinked)
	if err != nil {
		t.Fatal(err)
	}
	linkedBody, _ := io.ReadAll(respDlLinked.Body)
	_ = respDlLinked.Body.Close()
	if respDlLinked.StatusCode != http.StatusConflict {
		t.Fatalf("linked attachment download = %d body=%s, want 409", respDlLinked.StatusCode, string(linkedBody))
	}
	if strings.Contains(respDlLinked.Header.Get("Content-Disposition"), "host-linked-leak") {
		t.Fatalf("linked download leaked host filename: %q", respDlLinked.Header.Get("Content-Disposition"))
	}
}

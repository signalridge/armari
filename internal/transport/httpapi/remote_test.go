package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/httpapi"
)

type realTestRemoteAuth struct {
	devStore   *device.Store
	libA       device.LibraryBinding
	libB       device.LibraryBinding
	tokenMgr   *authn.TokenManager
	ownerAuth  *authn.OwnerAuthService
	revHub     *authn.RevocationHub
	rateLimit  *authn.RateLimiter
	sessionCoo *http.Cookie
}

func newRealTestRemoteAuth(t *testing.T, publicURL string, withSession bool) *realTestRemoteAuth {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	dev, err := device.Open(ctx, tmp, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = dev.Close() })

	libA, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   "0195d000-0000-7000-8000-000000000001",
		DBPath:        filepath.Join(tmp, "lib-a", "armari.db"),
		AttachmentDir: filepath.Join(tmp, "att-a"),
		NetworkMode:   device.NetworkNoUpstream,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary libA: %v", err)
	}
	libB, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "lab",
		LibraryUUID:   "0195d000-0000-7000-8000-000000000002",
		DBPath:        filepath.Join(tmp, "lib-b", "armari.db"),
		AttachmentDir: filepath.Join(tmp, "att-b"),
		NetworkMode:   device.NetworkNoUpstream,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary libB: %v", err)
	}

	revHub := authn.NewRevocationHub()
	rl := authn.NewRateLimiter(authn.RateLimitConfig{})
	tm, err := authn.NewTokenManager(authn.TokenManagerConfig{
		Device:      dev,
		Policy:      authn.RemoteScopePolicy{},
		RateLimiter: rl,
		Revocations: revHub,
	})
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	ownerAuth, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:      dev,
		PublicURL:   publicURL,
		RateLimiter: rl,
		Revocations: revHub,
	})
	if err != nil {
		t.Fatalf("NewOwnerAuthService: %v", err)
	}

	var sessCookie *http.Cookie
	if withSession {
		boot, berr := dev.IssueBootstrapLink(ctx, "test-owner", 15*time.Minute, false)
		if berr != nil {
			t.Fatalf("IssueBootstrapLink: %v", berr)
		}
		form := url.Values{"token": {boot.Token}}.Encode()
		req := httptest.NewRequest(http.MethodPost, publicURL+"/auth/bootstrap", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", publicURL)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		ownerAuth.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(rec.Result().Cookies()) == 0 {
			t.Fatalf("bootstrap session status=%d cookies=%v body=%s", rec.Code, rec.Result().Cookies(), rec.Body.String())
		}
		sessCookie = rec.Result().Cookies()[0]
	}

	return &realTestRemoteAuth{
		devStore:   dev,
		libA:       libA,
		libB:       libB,
		tokenMgr:   tm,
		ownerAuth:  ownerAuth,
		revHub:     revHub,
		rateLimit:  rl,
		sessionCoo: sessCookie,
	}
}

func (a *realTestRemoteAuth) issuePAT(t *testing.T, libID, label string, scopes ...string) string {
	t.Helper()
	issued, err := a.devStore.IssuePAT(context.Background(), device.IssuePATInput{
		LibraryID: libID,
		Label:     label,
		Scopes:    scopes,
	})
	if err != nil {
		t.Fatalf("IssuePAT(%s): %v", label, err)
	}
	return issued.Plaintext
}

type fakePDFResolver struct {
	seeded *testkit.SeededLibrary
	extra  map[string]struct {
		path        string
		contentType string
		private     bool
	}
}

func (f *fakePDFResolver) ResolvePDF(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error) {
	if extra, ok := f.extra[attachmentID]; ok {
		if extra.private && !caller.CanSeePrivate() {
			return pdfserve.ResolvedAttachment{}, os.ErrNotExist
		}
		return pdfserve.ResolvedAttachment{
			Path:        extra.path,
			ContentType: extra.contentType,
			LinkMode:    "linked",
		}, nil
	}

	var linkMode, relPath, contentType string
	var isPrivate int
	var deletedAt *int64
	if err := f.seeded.DB.Reader().QueryRowContext(ctx, `
		SELECT a.link_mode, a.path, a.content_type, p.private, p.deleted_at
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.id = ?
	`, attachmentID).Scan(&linkMode, &relPath, &contentType, &isPrivate, &deletedAt); err != nil {
		return pdfserve.ResolvedAttachment{}, os.ErrNotExist
	}
	if (isPrivate != 0 && !caller.CanSeePrivate()) || (deletedAt != nil && !caller.CanSeeTrash()) {
		return pdfserve.ResolvedAttachment{}, os.ErrNotExist
	}
	absPath := relPath
	out := pdfserve.ResolvedAttachment{
		Path:        absPath,
		ContentType: contentType,
		LinkMode:    linkMode,
	}
	if linkMode == "managed" {
		absPath = filepath.Join(f.seeded.LibraryDir, filepath.FromSlash(relPath))
		out.Path = absPath
		out.RootDir = f.seeded.LibraryDir
		out.RelPath = relPath
	}
	return out, nil
}

func generateSelfSignedCertFiles(t *testing.T, dnsName string) (certPath, keyPath string, pool *x509.CertPool) {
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
	certOut := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyOut := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certOut, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyOut, 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certPath, keyPath, pool
}

func TestRemoteServerRequiresTLSOrTrustedProxies(t *testing.T) {
	reg := op.NewRegistry()
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", false)

	if _, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:      "0.0.0.0:0",
			PublicURL: "https://armari.example.com",
		},
		API: httpapi.Config{
			Registry: reg,
			Remote: &httpapi.RemoteConfig{
				LibraryID: stack.libA.ID,
				PublicURL: "https://armari.example.com",
				Tokens:    stack.tokenMgr,
			},
		},
	}); err == nil {
		t.Fatal("expected NewRemoteServer to reject non-loopback without TLS or trustedProxies")
	}

	if _, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:      "127.0.0.1:0",
			PublicURL: "http://armari.example.com",
		},
		API: httpapi.Config{
			Registry: reg,
			Remote: &httpapi.RemoteConfig{
				LibraryID: stack.libA.ID,
				PublicURL: "http://armari.example.com",
				Tokens:    stack.tokenMgr,
			},
		},
	}); err == nil {
		t.Fatal("expected NewRemoteServer to reject http:// publicUrl without TLS test flag")
	}

	if _, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:           "127.0.0.1:0",
			PublicURL:      "https://armari.example.com/prefix",
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		},
		API: httpapi.Config{
			Registry: reg,
			Remote: &httpapi.RemoteConfig{
				LibraryID: stack.libA.ID,
				PublicURL: "https://armari.example.com/prefix",
				Tokens:    stack.tokenMgr,
			},
		},
	}); err == nil {
		t.Fatal("expected NewRemoteServer to reject publicUrl with path prefix")
	}

	if _, err := authn.ParseTrustedProxies([]string{"0.0.0.0/0"}); err == nil {
		t.Fatal("expected ParseTrustedProxies to reject wildcard /0")
	}
	if _, err := authn.ParseTrustedProxies([]string{"0.0.0.0"}); err == nil {
		t.Fatal("expected ParseTrustedProxies to reject unspecified address")
	}
}

func TestRemoteServerTLSAndWebUISessionCSRFAndAttachments(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	var pubAttID, pubRelPath, privAttID string
	for _, a := range seeded.Papers[0].Attachments {
		if a.Role == "main" {
			pubAttID = a.ID
		}
	}
	for _, a := range seeded.Papers[1].Attachments {
		if a.Role == "main" {
			privAttID = a.ID
		}
	}
	if pubAttID == "" || privAttID == "" {
		t.Fatalf("missing attachments in VisibilityFixture: pub=%q priv=%q", pubAttID, privAttID)
	}
	if err := seeded.DB.Reader().QueryRow(`SELECT path FROM attachments WHERE id = ?`, pubAttID).Scan(&pubRelPath); err != nil {
		t.Fatal(err)
	}

	pubPath := filepath.Join(seeded.LibraryDir, filepath.FromSlash(pubRelPath))
	pdfBytes := []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n")
	if err := os.WriteFile(pubPath, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	htmlPath := filepath.Join(t.TempDir(), "evil.html")
	if err := os.WriteFile(htmlPath, []byte("<html><script>alert(1)</script></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{Papers: seeded.Library, DB: seeded.DB, LibraryDir: seeded.LibraryDir},
	}); err != nil {
		t.Fatal(err)
	}

	bus := event.NewBus(event.Options{})
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", true)
	patReadOnly := stack.issuePAT(t, stack.libA.ID, "read-only", device.ScopeRead)
	patContent := stack.issuePAT(t, stack.libA.ID, "content-a", device.ScopeRead, device.ScopeContent)
	patLibB := stack.issuePAT(t, stack.libB.ID, "content-b", device.ScopeRead, device.ScopeContent)

	certPath, keyPath, certPool := generateSelfSignedCertFiles(t, "armari.example.com")
	webFS := fstest.MapFS{
		"index.html":        {Data: []byte(`<!doctype html><html><head><script type="module" src="/ui/assets/app-123.js"></script></head><body>armari</body></html>`)},
		"assets/app-123.js": {Data: []byte(`console.log("ok");`)},
	}

	var mcpCalled int
	srv, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:        "127.0.0.1:0",
			PublicURL:   "https://armari.example.com",
			TLSCertFile: certPath,
			TLSKeyFile:  keyPath,
		},
		API: httpapi.Config{
			Registry: reg,
			Bus:      bus,
			PDFResolver: &fakePDFResolver{
				seeded: seeded,
				extra: map[string]struct {
					path        string
					contentType string
					private     bool
				}{
					"att-html": {path: htmlPath, contentType: "text/html"},
				},
			},
			MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := httpapi.CallerFromRequest(r)
				if err != nil || c.ClientID == "" || c.Transport != op.TransportMCPHTTP {
					t.Errorf("expected remote MCPHTTP caller in request context, got err=%v caller=%+v", err, c)
				}
				mcpCalled++
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"mcp":true}`))
			}),
			SSEKeepAlive: -1,
			Remote: &httpapi.RemoteConfig{
				LibraryID:    stack.libA.ID,
				MultiLibrary: true,
				PublicURL:    "https://armari.example.com",
				Tokens:       stack.tokenMgr,
				OwnerAuth:    stack.ownerAuth,
				WebUIFS:      webFS,
				WebUIEnabled: true,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRemoteServer: %v", err)
	}
	srv.Start()
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	baseURL := "https://armari.example.com"
	pubOrigin := "https://armari.example.com"

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    certPool,
				ServerName: "armari.example.com",
			},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srv.Addr())
			},
		},
	}

	// 1. Wrong Host header (or X-Forwarded-Host spoof) -> 403.
	reqBadHost, _ := http.NewRequest(http.MethodGet, "https://evil.example/api/v1/ops", nil)
	reqBadHost.Header.Set("Authorization", "Bearer "+patContent)
	reqBadHost.Header.Set("X-Forwarded-Host", "armari.example.com")
	respBadHost, err := client.Do(reqBadHost)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBadHost.Body.Close()
	if respBadHost.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong Host status=%d, want 403", respBadHost.StatusCode)
	}

	// 2. Unauthenticated -> 401 with resource_metadata challenge.
	req401, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/ops", nil)
	resp401, err := client.Do(req401)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp401.Body.Close()
	wwwAuth := resp401.Header.Get("WWW-Authenticate")
	if resp401.StatusCode != http.StatusUnauthorized || !strings.Contains(wwwAuth, `resource_metadata="https://armari.example.com/.well-known/oauth-protected-resource"`) {
		t.Fatalf("expected 401 with resource_metadata, got status=%d www-auth=%q", resp401.StatusCode, wwwAuth)
	}

	// 3. Local-only op on remote -> 403 policyDenied WITHOUT WWW-Authenticate.
	reqLocalOnly, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/ops/setting.list", strings.NewReader(`{}`))
	reqLocalOnly.Header.Set("Authorization", "Bearer "+patContent)
	respLocalOnly, err := client.Do(reqLocalOnly)
	if err != nil {
		t.Fatal(err)
	}
	_ = respLocalOnly.Body.Close()
	if respLocalOnly.StatusCode != http.StatusForbidden || respLocalOnly.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("localOnly op on remote status=%d www-auth=%q", respLocalOnly.StatusCode, respLocalOnly.Header.Get("WWW-Authenticate"))
	}

	// 4. Remote paper.get hides private paper and never exposes local paths.
	reqPriv, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/ops/paper.get", strings.NewReader(`{"selector":{"id":"`+privPaper.ID+`"}}`))
	reqPriv.Header.Set("Authorization", "Bearer "+patContent)
	respPriv, err := client.Do(reqPriv)
	if err != nil {
		t.Fatal(err)
	}
	_ = respPriv.Body.Close()
	if respPriv.StatusCode != http.StatusNotFound {
		t.Fatalf("private paper on remote status=%d, want 404", respPriv.StatusCode)
	}

	reqPub, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/ops/paper.get", strings.NewReader(`{"selector":{"id":"`+pubPaper.ID+`"}}`))
	reqPub.Header.Set("Authorization", "Bearer "+patContent)
	respPub, err := client.Do(reqPub)
	if err != nil {
		t.Fatal(err)
	}
	pubBody, _ := io.ReadAll(respPub.Body)
	_ = respPub.Body.Close()
	if respPub.StatusCode != http.StatusOK || strings.Contains(string(pubBody), seeded.LibraryDir) {
		t.Fatalf("public paper on remote status=%d body=%s", respPub.StatusCode, pubBody)
	}

	// 5. Attachment PDF: read-only scope -> 403 insufficientScope with challenge; content scope -> 206 Range.
	reqAttNoScope, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/attachments/"+pubAttID+"/pdf", nil)
	reqAttNoScope.Header.Set("Authorization", "Bearer "+patReadOnly)
	respAttNoScope, err := client.Do(reqAttNoScope)
	if err != nil {
		t.Fatal(err)
	}
	_ = respAttNoScope.Body.Close()
	if respAttNoScope.StatusCode != http.StatusForbidden || !strings.Contains(respAttNoScope.Header.Get("WWW-Authenticate"), "insufficient_scope") {
		t.Fatalf("attachment without content scope status=%d www-auth=%q", respAttNoScope.StatusCode, respAttNoScope.Header.Get("WWW-Authenticate"))
	}

	reqAttRange, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/attachments/"+pubAttID+"/pdf", nil)
	reqAttRange.Header.Set("Authorization", "Bearer "+patContent)
	reqAttRange.Header.Set("Range", "bytes=0-7")
	respAttRange, err := client.Do(reqAttRange)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(respAttRange.Body)
	_ = respAttRange.Body.Close()
	if respAttRange.StatusCode != http.StatusPartialContent || string(rangeBody) != "%PDF-1.4" {
		t.Fatalf("attachment range status=%d body=%q headers=%v", respAttRange.StatusCode, rangeBody, respAttRange.Header)
	}
	if respAttRange.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	// Private attachment -> 404; non-PDF HTML attachment -> 404.
	reqAttPriv, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/attachments/"+privAttID+"/pdf", nil)
	reqAttPriv.Header.Set("Authorization", "Bearer "+patContent)
	respAttPriv, err := client.Do(reqAttPriv)
	if err != nil {
		t.Fatal(err)
	}
	_ = respAttPriv.Body.Close()
	if respAttPriv.StatusCode != http.StatusNotFound {
		t.Fatalf("private attachment status=%d, want 404", respAttPriv.StatusCode)
	}

	reqAttHTML, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/attachments/att-html/pdf", nil)
	reqAttHTML.Header.Set("Authorization", "Bearer "+patContent)
	respAttHTML, err := client.Do(reqAttHTML)
	if err != nil {
		t.Fatal(err)
	}
	_ = respAttHTML.Body.Close()
	if respAttHTML.StatusCode != http.StatusNotFound {
		t.Fatalf("HTML attachment status=%d, want 404", respAttHTML.StatusCode)
	}

	// Fallback font manifest is also exposed behind remote auth for EmbedPDF reader.
	reqFonts, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/fonts/manifest", nil)
	reqFonts.Header.Set("Authorization", "Bearer "+patReadOnly)
	respFonts, err := client.Do(reqFonts)
	if err != nil {
		t.Fatal(err)
	}
	_ = respFonts.Body.Close()
	if respFonts.StatusCode != http.StatusOK {
		t.Fatalf("remote /api/v1/fonts/manifest status=%d, want 200", respFonts.StatusCode)
	}

	// 6. Web UI cookie NEVER authorizes /mcp; Bearer on /mcp succeeds with TransportMCPHTTP.
	reqMCPCookie, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(`{}`))
	reqMCPCookie.AddCookie(stack.sessionCoo)
	respMCPCookie, err := client.Do(reqMCPCookie)
	if err != nil {
		t.Fatal(err)
	}
	_ = respMCPCookie.Body.Close()
	if respMCPCookie.StatusCode != http.StatusUnauthorized || mcpCalled != 0 {
		t.Fatalf("UI cookie must NOT authorize /mcp: status=%d mcpCalled=%d", respMCPCookie.StatusCode, mcpCalled)
	}

	reqMCPBearer, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqMCPBearer.Header.Set("Authorization", "Bearer "+patContent)
	respMCPBearer, err := client.Do(reqMCPBearer)
	if err != nil {
		t.Fatal(err)
	}
	_ = respMCPBearer.Body.Close()
	if respMCPBearer.StatusCode != http.StatusOK || mcpCalled != 1 {
		t.Fatalf("Bearer on /mcp status=%d mcpCalled=%d", respMCPBearer.StatusCode, mcpCalled)
	}

	// Web UI serves index.html with CSP & /ui/assets/; SPA route works; missing asset 404.
	reqUI, _ := http.NewRequest(http.MethodGet, baseURL+"/ui/", nil)
	reqUI.AddCookie(stack.sessionCoo)
	respUI, err := client.Do(reqUI)
	if err != nil {
		t.Fatal(err)
	}
	uiHTML, _ := io.ReadAll(respUI.Body)
	_ = respUI.Body.Close()
	if respUI.StatusCode != http.StatusOK || !strings.Contains(string(uiHTML), `src="/ui/assets/app-123.js"`) {
		t.Fatalf("/ui/ status=%d html=%s", respUI.StatusCode, uiHTML)
	}
	if csp := respUI.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("unexpected CSP: %q", csp)
	}

	reqUIAsset, _ := http.NewRequest(http.MethodGet, baseURL+"/ui/assets/app-123.js", nil)
	respUIAsset, err := client.Do(reqUIAsset)
	if err != nil {
		t.Fatal(err)
	}
	_ = respUIAsset.Body.Close()
	if respUIAsset.StatusCode != http.StatusOK {
		t.Fatalf("/ui/assets/app-123.js status=%d, want 200", respUIAsset.StatusCode)
	}

	reqUISPA, _ := http.NewRequest(http.MethodGet, baseURL+"/ui/papers/"+pubPaper.ID, nil)
	respUISPA, err := client.Do(reqUISPA)
	if err != nil {
		t.Fatal(err)
	}
	_ = respUISPA.Body.Close()
	if respUISPA.StatusCode != http.StatusOK {
		t.Fatalf("SPA fallback status=%d, want 200", respUISPA.StatusCode)
	}

	reqUIMissing, _ := http.NewRequest(http.MethodGet, baseURL+"/ui/assets/missing.js", nil)
	respUIMissing, err := client.Do(reqUIMissing)
	if err != nil {
		t.Fatal(err)
	}
	_ = respUIMissing.Body.Close()
	if respUIMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("missing static asset status=%d, want 404", respUIMissing.StatusCode)
	}

	// 7. CSRF protection on cookie-authenticated POST and sensitive GETs.
	for _, tc := range []struct {
		method string
		path   string
		origin string
		sfs    string
		want   int
	}{
		{http.MethodPost, "/api/v1/ops/paper.list", "https://evil.example", "", http.StatusForbidden},
		{http.MethodPost, "/api/v1/ops/paper.list", "null", "", http.StatusForbidden},
		{http.MethodPost, "/api/v1/ops/paper.list", "", "cross-site", http.StatusForbidden},
		{http.MethodGet, "/api/v1/events", "", "cross-site", http.StatusForbidden},
		{http.MethodGet, "/api/v1/attachments/" + pubAttID + "/pdf", "", "cross-site", http.StatusForbidden},
		{http.MethodPost, "/api/v1/ops/paper.list", pubOrigin, "same-origin", http.StatusOK},
	} {
		req, _ := http.NewRequest(tc.method, baseURL+tc.path, strings.NewReader(`{}`))
		req.AddCookie(stack.sessionCoo)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.sfs != "" {
			req.Header.Set("Sec-Fetch-Site", tc.sfs)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("CSRF %s %s (origin=%q sfs=%q) status=%d, want %d", tc.method, tc.path, tc.origin, tc.sfs, resp.StatusCode, tc.want)
		}
	}

	// 8. Per-library offline isolation: setting libA offline + CancelLibrary cancels its SSE and rejects new requests, while libB stays live.
	sseReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+patContent)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(sseResp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read initial SSE line: %v", err)
	}
	sseClosed := make(chan struct{})
	go func() {
		var tmp [256]byte
		for {
			if _, rerr := br.Read(tmp[:]); rerr != nil {
				close(sseClosed)
				return
			}
		}
	}()

	if err := stack.devStore.UpdateLibraryNetworkMode(context.Background(), stack.libA.ID, device.NetworkOffline); err != nil {
		t.Fatal(err)
	}
	stack.revHub.CancelLibrary(stack.libA.ID)
	select {
	case <-sseClosed:
	case <-time.After(time.Second):
		t.Fatal("expected SSE stream for libA to close immediately when set offline")
	}
	_ = sseResp.Body.Close()

	reqLibA, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/ops/paper.list", strings.NewReader(`{}`))
	reqLibA.Header.Set("Authorization", "Bearer "+patContent)
	respLibA, err := client.Do(reqLibA)
	if err != nil {
		t.Fatal(err)
	}
	_ = respLibA.Body.Close()
	if respLibA.StatusCode != http.StatusForbidden || respLibA.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("offline libA status=%d www-auth=%q, want 403 policyDenied", respLibA.StatusCode, respLibA.Header.Get("WWW-Authenticate"))
	}

	reqLibB, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/ops/paper.list", strings.NewReader(`{}`))
	reqLibB.Header.Set("Authorization", "Bearer "+patLibB)
	respLibB, err := client.Do(reqLibB)
	if err != nil {
		t.Fatal(err)
	}
	_ = respLibB.Body.Close()
	if respLibB.StatusCode != http.StatusOK {
		t.Fatalf("published libB status=%d, want 200", respLibB.StatusCode)
	}
}

func TestRemoteHandlerTrustedProxyPeerCheck(t *testing.T) {
	reg := op.NewRegistry()
	if err := op.Register(reg, op.Spec{
		Name:     "health.ping",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.Off(op.ReasonProtocolOnly), Desktop: op.On(), HTTP: op.On()},
		Effect:   op.EffectRead,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"ok": true}, nil
	}); err != nil {
		t.Fatal(err)
	}

	stack := newRealTestRemoteAuth(t, "https://armari.tailnet.ts.net", false)
	pat := stack.issuePAT(t, stack.libA.ID, "proxy-pat", device.ScopeRead)

	h, err := httpapi.NewHandler(httpapi.Config{
		Registry: reg,
		Remote: &httpapi.RemoteConfig{
			LibraryID:      stack.libA.ID,
			PublicURL:      "https://armari.tailnet.ts.net",
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			Tokens:         stack.tokenMgr,
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	// Peer in trustedProxies + matching Host -> 200.
	reqOK := httptest.NewRequest(http.MethodPost, "http://armari.tailnet.ts.net/api/v1/ops/health.ping", bytes.NewReader([]byte(`{}`)))
	reqOK.RemoteAddr = "127.0.0.1:54321"
	reqOK.Host = "armari.tailnet.ts.net"
	reqOK.Header.Set("Authorization", "Bearer "+pat)
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("trusted proxy peer status=%d body=%s", recOK.Code, recOK.Body.String())
	}

	// Untrusted peer IP even with X-Forwarded-For spoof -> 403.
	reqBadPeer := httptest.NewRequest(http.MethodPost, "http://armari.tailnet.ts.net/api/v1/ops/health.ping", bytes.NewReader([]byte(`{}`)))
	reqBadPeer.RemoteAddr = "203.0.113.10:54321"
	reqBadPeer.Host = "armari.tailnet.ts.net"
	reqBadPeer.Header.Set("X-Forwarded-For", "127.0.0.1")
	reqBadPeer.Header.Set("Authorization", "Bearer "+pat)
	recBadPeer := httptest.NewRecorder()
	h.ServeHTTP(recBadPeer, reqBadPeer)
	if recBadPeer.Code != http.StatusForbidden {
		t.Fatalf("untrusted peer status=%d, want 403", recBadPeer.Code)
	}
}

func TestRemotePerimeterPortBypassAndAuthHeaderFallback(t *testing.T) {
	reg := op.NewRegistry()
	if err := op.Register(reg, op.Spec{
		Name:     "health.ping",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.Off(op.ReasonProtocolOnly), Desktop: op.On(), HTTP: op.On()},
		Effect:   op.EffectRead,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"ok": true}, nil
	}); err != nil {
		t.Fatal(err)
	}

	stack := newRealTestRemoteAuth(t, "https://armari.example.com", true)

	h, err := httpapi.NewHandler(httpapi.Config{
		Registry: reg,
		Remote: &httpapi.RemoteConfig{
			LibraryID:      stack.libA.ID,
			PublicURL:      "https://armari.example.com",
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			Tokens:         stack.tokenMgr,
			OwnerAuth:      stack.ownerAuth,
			WebUIEnabled:   true,
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	// When WebUIEnabled=true and WebUIFS==nil, /ui/ must return 503 CodeUnavailable cleanly.
	reqNoBundle := httptest.NewRequest(http.MethodGet, "https://armari.example.com/ui/", nil)
	reqNoBundle.RemoteAddr = "127.0.0.1:50000"
	reqNoBundle.Host = "armari.example.com"
	recNoBundle := httptest.NewRecorder()
	h.ServeHTTP(recNoBundle, reqNoBundle)
	if recNoBundle.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /ui/ without WebUIFS status=%d, want 503", recNoBundle.Code)
	}

	// Cross-origin port on port-less public_url must NEVER pass.
	for _, tc := range []struct {
		name   string
		host   string
		origin string
		want   int
	}{
		{"bad port host+origin", "armari.example.com:9999", "https://armari.example.com:9999", http.StatusForbidden},
		{"non-numeric port host", "armari.example.com:evilport", "", http.StatusForbidden},
		{"valid canonical origin", "armari.example.com", "https://armari.example.com", http.StatusOK},
		{"bad port origin against canonical host", "armari.example.com", "https://armari.example.com:9999", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, "https://armari.example.com/api/v1/ops/health.ping", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		req.AddCookie(stack.sessionCoo)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s: status=%d, want %d (body=%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Non-Bearer Authorization headers must fail 401 and never fall back to session cookies.
	for _, hdr := range []string{"Basic dXNlcjpwYXNz", "DPoP abc.def.ghi", "Bearer ", "Bearer"} {
		req := httptest.NewRequest(http.MethodPost, "https://armari.example.com/api/v1/ops/health.ping", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = "armari.example.com"
		req.Header.Set("Authorization", hdr)
		req.AddCookie(stack.sessionCoo)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("Authorization %q fell back or didn't fail 401: status=%d", hdr, rec.Code)
		}
	}
}

func TestRealWebUIBundleWasmAndWorkerURLsResolve(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "node_modules")); err != nil {
		t.Skip("node_modules not present; skipping live Vite bundle test")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not installed; skipping live Vite bundle test")
	}

	distDir := filepath.Join(t.TempDir(), "dist")
	cmd := exec.Command(bunPath, "x", "vite", "build", "--base=/ui/", "--outDir", distDir, "--emptyOutDir=true")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("vite build --base=/ui/ failed: %v\n%s", err, out)
	}
	_ = os.Remove(filepath.Join(distDir, "reader-dev.html"))
	if matches, _ := filepath.Glob(filepath.Join(distDir, "assets", "reader-dev-*.js")); len(matches) > 0 {
		for _, m := range matches {
			_ = os.Remove(m)
		}
	}

	reg := op.NewRegistry()
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", true)
	h, err := httpapi.NewHandler(httpapi.Config{
		Registry: reg,
		Remote: &httpapi.RemoteConfig{
			LibraryID:      stack.libA.ID,
			PublicURL:      "https://armari.example.com",
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			Tokens:         stack.tokenMgr,
			OwnerAuth:      stack.ownerAuth,
			WebUIFS:        os.DirFS(distDir),
			WebUIEnabled:   true,
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	fetch := func(path string) (int, string, []byte) {
		req := httptest.NewRequest(http.MethodGet, "https://armari.example.com"+path, nil)
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = "armari.example.com"
		req.AddCookie(stack.sessionCoo)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes()
	}

	code, _, idxBytes := fetch("/ui/")
	if code != http.StatusOK {
		t.Fatalf("GET /ui/ status=%d, want 200", code)
	}
	reAsset := regexp.MustCompile(`(/ui)?/assets/[A-Za-z0-9_.\-]+`)
	seen := map[string]bool{}
	var queue []string
	queue = append(queue, reAsset.FindAllString(string(idxBytes), -1)...)

	var checkedWasm, checkedWorker bool
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		if seen[u] {
			continue
		}
		seen[u] = true
		if !strings.HasPrefix(u, "/ui/assets/") {
			t.Fatalf("found non-/ui/ relative asset reference %q in built Web UI", u)
		}
		st, ct, body := fetch(u)
		if st != http.StatusOK {
			t.Fatalf("GET %s returned status %d, want 200", u, st)
		}
		if strings.HasSuffix(u, ".wasm") {
			if !strings.Contains(ct, "application/wasm") {
				t.Fatalf("GET %s Content-Type=%q, want application/wasm", u, ct)
			}
			checkedWasm = true
		}
		if strings.Contains(u, "embedpdf-worker-") && strings.HasSuffix(u, ".js") {
			checkedWorker = true
		}
		if strings.HasSuffix(u, ".js") {
			queue = append(queue, reAsset.FindAllString(string(body), -1)...)
		}
	}
	if !checkedWasm || !checkedWorker {
		t.Fatalf("did not verify built pdfium.wasm (%v) and embedpdf-worker (%v)", checkedWasm, checkedWorker)
	}

	if stDev, _, _ := fetch("/ui/reader-dev.html"); stDev != http.StatusNotFound {
		t.Fatalf("GET /ui/reader-dev.html status=%d, want 404", stDev)
	}
}

func TestDrainUnderLoadRejectsAllNewRequestsAndCancelsExpiredInFlight(t *testing.T) {
	reg := op.NewRegistry()
	inFlightStarted := make(chan struct{})
	inFlightCancelled := make(chan struct{})
	releaseInFlight := make(chan struct{})

	if err := op.Register(reg, op.Spec{
		Name:     "slow.op",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.Off(op.ReasonProtocolOnly), Desktop: op.On(), HTTP: op.On()},
		Effect:   op.EffectRead,
	}, func(ctx context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		close(inFlightStarted)
		select {
		case <-ctx.Done():
			close(inFlightCancelled)
			return nil, ctx.Err()
		case <-releaseInFlight:
			return map[string]bool{"ok": true}, nil
		}
	}); err != nil {
		t.Fatal(err)
	}

	var draining atomic.Bool
	bus := event.NewBus(event.Options{})
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", true)
	pat := stack.issuePAT(t, stack.libA.ID, "drain-pat", device.ScopeRead, device.ScopeContent)
	proxyPrefix := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

	// Unstarted Close() must close bound listener immediately without hanging future dials.
	unstartedSrv, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:           "127.0.0.1:0",
			PublicURL:      "https://armari.example.com",
			TrustedProxies: proxyPrefix,
		},
		API: httpapi.Config{
			Registry: reg,
			Bus:      bus,
			Remote: &httpapi.RemoteConfig{
				LibraryID:      stack.libA.ID,
				PublicURL:      "https://armari.example.com",
				TrustedProxies: proxyPrefix,
				Tokens:         stack.tokenMgr,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	unstartedAddr := unstartedSrv.Addr()
	if err := unstartedSrv.Close(context.Background()); err != nil {
		t.Fatalf("unstarted RemoteServer.Close: %v", err)
	}
	if conn, derr := net.DialTimeout("tcp", unstartedAddr, 200*time.Millisecond); derr == nil {
		_ = conn.Close()
		t.Fatalf("expected unstarted closed RemoteServer port %s to refuse connections", unstartedAddr)
	}

	var authHandlerCalled atomic.Bool
	srv, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:           "127.0.0.1:0",
			PublicURL:      "https://armari.example.com",
			TrustedProxies: proxyPrefix,
		},
		API: httpapi.Config{
			Registry: reg,
			Bus:      bus,
			MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}),
			ReadyCheck: func(context.Context) error {
				if draining.Load() {
					return errs.New(errs.CodeUnavailable, "draining")
				}
				return nil
			},
			Admit: func(ctx context.Context) (context.Context, func(), bool) {
				if draining.Load() {
					return ctx, nil, false
				}
				return ctx, func() {}, true
			},
			SSEKeepAlive: -1,
			Remote: &httpapi.RemoteConfig{
				LibraryID:      stack.libA.ID,
				PublicURL:      "https://armari.example.com",
				TrustedProxies: proxyPrefix,
				Tokens:         stack.tokenMgr,
				OwnerAuth:      stack.ownerAuth,
				WebUIFS:        fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}},
				WebUIEnabled:   true,
				PublicMux: func(mux *http.ServeMux) {
					mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, _ *http.Request) {
						authHandlerCalled.Store(true)
						w.WriteHeader(http.StatusOK)
					})
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer close(releaseInFlight)

	hc := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srv.Addr())
			},
		},
	}

	// Start slow op that will exceed DrainTimeout.
	slowDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://armari.example.com/api/v1/ops/slow.op", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Authorization", "Bearer "+pat)
		resp, err := hc.Do(req)
		if err != nil {
			slowDone <- -1
			return
		}
		_ = resp.Body.Close()
		slowDone <- resp.StatusCode
	}()
	<-inFlightStarted

	// Flip draining + CloseSSE: probes remain reachable (/healthz 200, /readyz 503),
	// whereas ALL other routes reject immediately with 503.
	draining.Store(true)
	srv.CloseSSE()

	for _, tc := range []struct {
		method string
		path   string
		cookie bool
		want   int
	}{
		{http.MethodGet, "/healthz", false, http.StatusOK},
		{http.MethodGet, "/readyz", false, http.StatusServiceUnavailable},
		{http.MethodGet, "/api/v1/ops", false, http.StatusServiceUnavailable},
		{http.MethodGet, "/api/v1/events", false, http.StatusServiceUnavailable},
		{http.MethodGet, "/api/v1/fonts/manifest", false, http.StatusServiceUnavailable},
		{http.MethodGet, "/api/v1/attachments/att-1/pdf", false, http.StatusServiceUnavailable},
		{http.MethodGet, "/ui/", true, http.StatusServiceUnavailable},
		{http.MethodPost, "/mcp", false, http.StatusServiceUnavailable},
		{http.MethodPost, "/oauth/token", false, http.StatusServiceUnavailable},
	} {
		req, _ := http.NewRequest(tc.method, "http://armari.example.com"+tc.path, nil)
		if tc.cookie {
			req.AddCookie(stack.sessionCoo)
		} else {
			req.Header.Set("Authorization", "Bearer "+pat)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("%s %s during drain error: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("%s %s during drain status=%d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	if authHandlerCalled.Load() {
		t.Fatal("PublicMux handler was called during drain")
	}

	closeCtx, cancelClose := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelClose()
	_ = srv.Close(closeCtx)

	select {
	case <-inFlightCancelled:
	case <-time.After(time.Second):
		t.Fatal("expected expired in-flight HTTP handler r.Context() to be cancelled after Close deadline")
	}
	<-slowDone
}

func TestOwnerSessionLibrarySelectorMultiLibrary(t *testing.T) {
	reg := op.NewRegistry()
	if err := op.Register(reg, op.Spec{
		Name:     "whoami.lib",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.Off(op.ReasonProtocolOnly), Desktop: op.On(), HTTP: op.On()},
		Effect:   op.EffectRead,
	}, func(_ context.Context, caller op.Caller, _ struct{}) (map[string]string, error) {
		return map[string]string{"libraryId": caller.LibraryID}, nil
	}); err != nil {
		t.Fatal(err)
	}

	stack := newRealTestRemoteAuth(t, "https://armari.example.com", true)
	libC, err := stack.devStore.RegisterLibrary(context.Background(), device.RegisterLibraryInput{
		Name:          "offline-lib",
		LibraryUUID:   "0195d000-0000-7000-8000-000000000003",
		DBPath:        filepath.Join(t.TempDir(), "armari.db"),
		AttachmentDir: t.TempDir(),
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatal(err)
	}
	patA := stack.issuePAT(t, stack.libA.ID, "pat-a", device.ScopeRead)

	hMulti, err := httpapi.NewHandler(httpapi.Config{
		Registry: reg,
		Remote: &httpapi.RemoteConfig{
			LibraryID:      stack.libA.ID,
			MultiLibrary:   true,
			PublicURL:      "https://armari.example.com",
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			Tokens:         stack.tokenMgr,
			OwnerAuth:      stack.ownerAuth,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hSingle, err := httpapi.NewHandler(httpapi.Config{
		Registry: reg,
		Remote: &httpapi.RemoteConfig{
			LibraryID:      stack.libA.ID,
			MultiLibrary:   false,
			PublicURL:      "https://armari.example.com",
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			Tokens:         stack.tokenMgr,
			OwnerAuth:      stack.ownerAuth,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	doCookie := func(h http.Handler, path, headerLib string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "https://armari.example.com"+path, bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = "armari.example.com"
		req.Header.Set("Origin", "https://armari.example.com")
		req.AddCookie(stack.sessionCoo)
		if headerLib != "" {
			req.Header.Set("X-Armari-Library", headerLib)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. Default without selector resolves to libA.
	if code, body := doCookie(hMulti, "/api/v1/ops/whoami.lib", ""); code != http.StatusOK || !strings.Contains(body, stack.libA.ID) {
		t.Fatalf("default session lib failed: code=%d body=%s", code, body)
	}
	// 2. Query selector by name resolves to libB.
	if code, body := doCookie(hMulti, "/api/v1/ops/whoami.lib?library=lab", ""); code != http.StatusOK || !strings.Contains(body, stack.libB.ID) {
		t.Fatalf("query selector libB failed: code=%d body=%s", code, body)
	}
	// 3. Header selector by ID resolves to libB.
	if code, body := doCookie(hMulti, "/api/v1/ops/whoami.lib", stack.libB.ID); code != http.StatusOK || !strings.Contains(body, stack.libB.ID) {
		t.Fatalf("header selector libB failed: code=%d body=%s", code, body)
	}
	// 4. Conflicting query and header -> 400.
	if code, _ := doCookie(hMulti, "/api/v1/ops/whoami.lib?library=default", "lab"); code != http.StatusBadRequest {
		t.Fatalf("conflicting selectors status=%d, want 400", code)
	}
	// 5. Offline library -> 403 policyDenied.
	if code, body := doCookie(hMulti, "/api/v1/ops/whoami.lib?library="+libC.ID, ""); code != http.StatusForbidden || !strings.Contains(body, "policyDenied") {
		t.Fatalf("offline library selector status=%d body=%s, want 403 policyDenied", code, body)
	}
	// 6. Unknown library -> 404 notFound.
	if code, body := doCookie(hMulti, "/api/v1/ops/whoami.lib?library=does-not-exist", ""); code != http.StatusNotFound || !strings.Contains(body, "notFound") {
		t.Fatalf("unknown library selector status=%d body=%s, want 404 notFound", code, body)
	}
	// 7. Single-library remote server rejects cross-library selector even for owner session.
	if code, _ := doCookie(hSingle, "/api/v1/ops/whoami.lib?library=lab", ""); code != http.StatusForbidden {
		t.Fatalf("single-library cross-selector status=%d, want 403", code)
	}
	// 8. PAT still cannot override library via query or header.
	reqPAT := httptest.NewRequest(http.MethodPost, "https://armari.example.com/api/v1/ops/whoami.lib?library=lab", bytes.NewReader([]byte(`{}`)))
	reqPAT.RemoteAddr = "127.0.0.1:50000"
	reqPAT.Host = "armari.example.com"
	reqPAT.Header.Set("Authorization", "Bearer "+patA)
	recPAT := httptest.NewRecorder()
	hMulti.ServeHTTP(recPAT, reqPAT)
	if recPAT.Code != http.StatusForbidden {
		t.Fatalf("PAT selector override status=%d, want 403", recPAT.Code)
	}
}

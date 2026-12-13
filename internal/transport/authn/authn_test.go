package authn_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"golang.org/x/time/rate"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/authn"
)

func openTestDevice(t *testing.T, clock *time.Time) (*device.Store, device.LibraryBinding) {
	t.Helper()
	dir := t.TempDir()
	st, err := device.Open(context.Background(), dir, device.Options{
		Now: func() time.Time { return *clock },
	})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	lib, err := st.RegisterLibrary(context.Background(), device.RegisterLibraryInput{
		Name:          "primary",
		LibraryUUID:   "01950000-0000-7000-8000-000000000101",
		DBPath:        filepath.Join(dir, "lib.sqlite"),
		AttachmentDir: filepath.Join(dir, "files"),
		NetworkMode:   device.NetworkNoUpstream,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	return st, lib
}

func TestValidateRemoteListenConfig(t *testing.T) {
	// 1. Non-loopback bind without TLS or TrustedProxies MUST fail (§22.1, §22.7).
	_, err := authn.ValidateRemoteListenConfig(authn.RemoteListenConfig{
		Addr:      "0.0.0.0:8443",
		PublicURL: "https://armari.example.com",
	})
	if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("non-loopback plaintext: got err=%v, want CodePolicyDenied", err)
	}

	// 2. Path prefix in PublicURL MUST fail (M-R-04).
	proxies, err := authn.ParseTrustedProxies([]string{"100.64.1.0/24", "127.0.0.1"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	_, err = authn.ValidateRemoteListenConfig(authn.RemoteListenConfig{
		Addr:           "0.0.0.0:8443",
		PublicURL:      "https://armari.example.com/armari",
		TrustedProxies: proxies,
	})
	if e, ok := errs.As(err); !ok || e.Code != errs.CodeInvalidArgument {
		t.Fatalf("path prefix PublicURL: got err=%v, want CodeInvalidArgument", err)
	}

	// 3. Valid trusted-proxy root-path config passes.
	validated, err := authn.ValidateRemoteListenConfig(authn.RemoteListenConfig{
		Addr:           "0.0.0.0:8443",
		PublicURL:      "https://armari.example.com/",
		TrustedProxies: proxies,
	})
	if err != nil {
		t.Fatalf("ValidateRemoteListenConfig valid: %v", err)
	}
	if validated.PublicURL != "https://armari.example.com" || validated.AllowedHost != "armari.example.com" || len(validated.TrustedProxies) != 2 {
		t.Fatalf("unexpected validated config: %+v", validated)
	}
}

func TestPATDerivedTokensMultiHopRevocationAndValidTokenSurvivesFailedAuthFlood(t *testing.T) {
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	st, lib := openTestDevice(t, &now)
	ctx := context.Background()

	rl := authn.NewRateLimiter(authn.RateLimitConfig{
		AuthFailureRate:       rate.Limit(1.0 / 60.0),
		AuthFailureBurst:      3,
		MaxConcurrentPerToken: 2,
		Now:                   func() time.Time { return now },
	})
	hub := authn.NewRevocationHub()
	tm, err := authn.NewTokenManager(authn.TokenManagerConfig{
		Device:      st,
		RateLimiter: rl,
		Revocations: hub,
	})
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	// Create PAT T0 with armari:read + armari:content and tool allowlist via canonical device.IssuePAT.
	pat, err := st.IssuePAT(ctx, device.IssuePATInput{
		LibraryID:     lib.ID,
		Label:         "laptop",
		Scopes:        []string{device.ScopeRead, device.ScopeContent},
		ToolAllowlist: []string{"get_paper", "list_notes"},
	})
	if err != nil {
		t.Fatalf("IssuePAT: %v", err)
	}
	if !strings.HasPrefix(pat.Plaintext, device.PATPrefix) {
		t.Fatalf("PAT missing armp_ prefix: %q", pat.Plaintext)
	}

	// Multi-hop derived chain T0 -> T1 -> T2.
	t1, err := st.IssueDerivedPAT(ctx, device.IssueDerivedPATInput{
		ParentPlaintext: pat.Plaintext,
		Scopes:          []string{device.ScopeRead},
		ToolAllowlist:   []string{"get_paper"},
		TTL:             10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("IssueDerivedPAT T1: %v", err)
	}
	t2, err := st.IssueDerivedPAT(ctx, device.IssueDerivedPATInput{
		ParentTokenID: t1.Record.ID,
		Scopes:        []string{device.ScopeRead},
		ToolAllowlist: []string{"get_paper"},
		TTL:           5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("IssueDerivedPAT T2: %v", err)
	}

	// Authenticate T2 -> remote Caller has LocalityRemote, no private, no paths, narrow scopes & tool whitelist.
	res1, err := tm.AuthenticateBearer(ctx, "Bearer "+t2.Plaintext, lib.ID, "https://armari.example.com/mcp", op.TransportMCPHTTP, "203.0.113.10:1234")
	if err != nil {
		t.Fatalf("AuthenticateBearer T2: %v", err)
	}
	if !res1.Caller.IsRemote() || res1.Caller.CanSeePrivate() || res1.Caller.CanExposePaths() {
		t.Fatalf("remote caller privacy invariants broken: %+v", res1.Caller)
	}
	if !res1.Caller.HasScope(op.ScopeRead) || res1.Caller.HasScope(op.ScopeContent) {
		t.Fatalf("unexpected derived caller scopes: %+v", res1.Caller.Scopes)
	}
	if !res1.Caller.AllowsMCPTool("get_paper") || res1.Caller.AllowsMCPTool("list_notes") {
		t.Fatalf("unexpected derived caller tool whitelist: %+v", res1.Caller.MCPToolWhitelist)
	}

	// Per-token concurrency limit (max 2): 2nd succeeds, 3rd returns CodeRateLimited with retryAfter.
	res2, err := tm.AuthenticateBearer(ctx, "Bearer "+t2.Plaintext, lib.ID, "https://armari.example.com/mcp", op.TransportMCPHTTP, "203.0.113.10:1234")
	if err != nil {
		t.Fatalf("AuthenticateBearer 2nd slot: %v", err)
	}
	_, err3 := tm.AuthenticateBearer(ctx, "Bearer "+t2.Plaintext, lib.ID, "https://armari.example.com/mcp", op.TransportMCPHTTP, "203.0.113.10:1234")
	if e, ok := errs.As(err3); !ok || e.Code != errs.CodeRateLimited {
		t.Fatalf("3rd concurrent slot: got %v, want CodeRateLimited", err3)
	}

	// Revoking root T0 immediately cancels active grandchild T2 context and marks T2 revoked in SQLite!
	if err := tm.RevokeToken(ctx, pat.Record.ID, "compromised"); err != nil {
		t.Fatalf("RevokeToken parent: %v", err)
	}
	select {
	case <-res1.Context.Done():
	case <-time.After(time.Second):
		t.Fatal("active grandchild T2 context was not canceled when root PAT T0 was revoked")
	}
	res1.Release()
	res2.Release()

	activeTokens, err := st.ListTokens(ctx, lib.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(activeTokens) != 0 {
		t.Fatalf("expected 0 active tokens after root PAT revocation, got %+v", activeTokens)
	}

	// Regression: flood of bad tokens from a shared reverse-proxy/NAT IP
	// triggers 429 on further bad tokens, yet NEVER blocks a valid PAT or missing-header 401 discovery!
	pat2, err := st.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: lib.ID,
		Scopes:    []string{device.ScopeRead},
	})
	if err != nil {
		t.Fatalf("IssuePAT 2: %v", err)
	}
	const sharedProxyAddr = "198.51.100.77:9999"
	for i := 0; i < 3; i++ {
		_, err := tm.AuthenticateBearer(ctx, "Bearer local-mcp-http-token-xyz", lib.ID, "https://armari.example.com/mcp", op.TransportMCPHTTP, sharedProxyAddr)
		if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnauthenticated {
			t.Fatalf("attempt %d: got %v, want CodeUnauthenticated", i+1, err)
		}
	}
	// 4th bad attempt -> 429 rateLimited.
	_, err = tm.AuthenticateBearer(ctx, "Bearer armp_bogus_invalid_token_value", lib.ID, "https://armari.example.com/mcp", op.TransportMCPHTTP, sharedProxyAddr)
	if e, ok := errs.As(err); !ok || e.Code != errs.CodeRateLimited {
		t.Fatalf("4th failed auth from same IP: got %v, want CodeRateLimited", err)
	}
	// Missing Authorization header still returns 401 (never 429) for OAuth discovery!
	_, err = tm.AuthenticateBearer(ctx, "", lib.ID, "https://armari.example.com/mcp", op.TransportMCPHTTP, sharedProxyAddr)
	if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnauthenticated {
		t.Fatalf("missing auth after IP flood: got %v, want CodeUnauthenticated", err)
	}
	// Valid PAT from the SAME shared proxy IP STILL succeeds!
	validRes, err := tm.AuthenticateBearer(ctx, "Bearer "+pat2.Plaintext, lib.ID, "https://armari.example.com/api/v1", op.TransportHTTP, sharedProxyAddr)
	if err != nil {
		t.Fatalf("valid PAT blocked by bad-token flood from same proxy IP: %v", err)
	}
	validRes.Release()

	// Verify audit logs recorded auth failures with sourceAddr and zero plaintext tokens.
	failedTrue := true
	audits, err := st.QueryAuditLogs(ctx, device.AuditFilter{AuthFailed: &failedTrue, Limit: 20})
	if err != nil {
		t.Fatalf("QueryAuditLogs: %v", err)
	}
	if len(audits) < 4 {
		t.Fatalf("expected >= 4 auth failure audit entries, got %d", len(audits))
	}
	for _, a := range audits {
		if a.SourceAddr != "198.51.100.77" {
			t.Fatalf("unexpected audit SourceAddr %q", a.SourceAddr)
		}
		if strings.Contains(a.Subject, "local-mcp-http-token") || strings.Contains(a.OutcomeCode, "local-mcp-http-token") {
			t.Fatalf("audit entry leaked plaintext credential: %+v", a)
		}
	}

	// Per-library offline check (M-R-13): valid PAT returns CodePolicyDenied when library switches to offline.
	if err := st.UpdateLibraryNetworkMode(ctx, lib.ID, device.NetworkOffline); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode offline: %v", err)
	}
	_, err = tm.AuthenticateBearer(ctx, "Bearer "+pat2.Plaintext, lib.ID, "https://armari.example.com/api/v1", op.TransportHTTP, "203.0.113.20:1111")
	if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("offline library auth: got %v, want CodePolicyDenied", err)
	}
}

func TestPasskeyOwnerEnrollmentLoginCloneDetectionOwnerRotationCeremonyIsolationAndCSRF(t *testing.T) {
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	st, _ := openTestDevice(t, &now)
	ctx := context.Background()

	rl := authn.NewRateLimiter(authn.RateLimitConfig{
		Now: func() time.Time { return now },
	})
	const origin = "https://armari.example.com"
	svc, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:              st,
		PublicURL:           origin,
		OwnerCredentialHash: device.HashToken("initial-owner-credential"),
		RateLimiter:         rl,
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOwnerAuthService: %v", err)
	}
	handler := svc.Handler()

	// 1. CSRF defense (M-R-25): Origin: null, cross-origin POST, and cross-site sensitive GET rejected.
	reqNullOrigin := httptest.NewRequest(http.MethodPost, origin+"/auth/logout", nil)
	reqNullOrigin.Header.Set("Origin", "null")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, reqNullOrigin)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Origin: null POST: status=%d, want 403", rec.Code)
	}

	reqCrossSiteRead := httptest.NewRequest(http.MethodGet, origin+"/auth/session", nil)
	reqCrossSiteRead.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, reqCrossSiteRead)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site sensitive GET: status=%d, want 403", rec.Code)
	}

	// GET /auth/bootstrap sets Referrer-Policy: no-referrer.
	bootPageRec := httptest.NewRecorder()
	handler.ServeHTTP(bootPageRec, httptest.NewRequest(http.MethodGet, origin+"/auth/bootstrap?token=x", nil))
	if bootPageRec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("GET /auth/bootstrap missing Referrer-Policy: no-referrer, got %q", bootPageRec.Header().Get("Referrer-Policy"))
	}

	// 2. Locally-issued one-time bootstrap link creates initial owner session cookie
	// using single form-POST format.
	boot, err := st.IssueBootstrapLink(ctx, "first-laptop", 15*time.Minute, false)
	if err != nil {
		t.Fatalf("IssueBootstrapLink: %v", err)
	}
	// Also mint a second unused bootstrap link BEFORE rotation to verify it is invalidated!
	bootPreRotate, err := st.IssueBootstrapLink(ctx, "pre-rotate", 15*time.Minute, false)
	if err != nil {
		t.Fatalf("IssueBootstrapLink pre-rotate: %v", err)
	}

	postBootstrap := func(tok string) *httptest.ResponseRecorder {
		form := url.Values{"token": {tok}}.Encode()
		req := httptest.NewRequest(http.MethodPost, origin+"/auth/bootstrap", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		r := httptest.NewRecorder()
		handler.ServeHTTP(r, req)
		return r
	}

	rec = postBootstrap(boot.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /auth/bootstrap: status=%d body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != svc.SessionCookieName() {
		t.Fatalf("expected session cookie, got %+v", cookies)
	}
	sessionCookie := cookies[0]
	if !sessionCookie.HttpOnly || !sessionCookie.Secure || sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie security flags not strict: %+v", sessionCookie)
	}

	// Bootstrap link cannot be redeemed twice!
	if rec2 := postBootstrap(boot.Token); rec2.Code != http.StatusUnauthorized {
		t.Fatalf("2nd bootstrap redeem: status=%d, want 401", rec2.Code)
	}

	// 3. Enroll a real ES256 WebAuthn passkey; verify that an unauthenticated
	// login/begin flood is rate-limited and NEVER evicts an active registration ceremony).
	regBeginReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/register/begin", nil)
	regBeginReq.Header.Set("Origin", origin)
	regBeginReq.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, regBeginReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("register/begin: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var regBeginOut struct {
		CeremonyID string                      `json:"ceremonyId"`
		Options    protocol.CredentialCreation `json:"options"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &regBeginOut); err != nil {
		t.Fatalf("decode register/begin: %v", err)
	}
	if regBeginOut.Options.Response.AuthenticatorSelection.UserVerification != protocol.VerificationRequired {
		t.Fatalf("expected UserVerification=required, got %q", regBeginOut.Options.Response.AuthenticatorSelection.UserVerification)
	}

	// Register passkey completes cleanly.
	auth := testkit.NewSoftPasskey(t, "armari.example.com", origin)
	attJSON := auth.CreateAttestationJSON(t, regBeginOut.Options.Response.Challenge)
	regFinishReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/register/finish?ceremonyId="+regBeginOut.CeremonyID+"&label=YubiKey", bytes.NewReader(attJSON))
	regFinishReq.Header.Set("Content-Type", "application/json")
	regFinishReq.Header.Set("Origin", origin)
	regFinishReq.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, regFinishReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("register/finish: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Start a 2nd registration ceremony, then flood login/begin from multiple IPs ->
	// login/begin rate-limits per IP AND never evicts the authenticated registration ceremony!
	regBegin2 := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/register/begin", nil)
	regBegin2.Header.Set("Origin", origin)
	regBegin2.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, regBegin2)
	var regBeginOut2 struct {
		CeremonyID string                      `json:"ceremonyId"`
		Options    protocol.CredentialCreation `json:"options"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regBeginOut2)

	gotRateLimited := false
	for i := 0; i < 15; i++ {
		lbReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/begin", nil)
		lbReq.RemoteAddr = "198.51.100.50:1234"
		lbRec := httptest.NewRecorder()
		handler.ServeHTTP(lbRec, lbReq)
		if lbRec.Code == http.StatusTooManyRequests {
			gotRateLimited = true
			break
		}
	}
	if !gotRateLimited {
		t.Fatal("expected POST /auth/passkey/login/begin flood to trigger 429 rate limit")
	}

	// Registration ceremony 2 is still intact despite login/begin flood!
	auth2 := testkit.NewSoftPasskey(t, "armari.example.com", origin)
	att2JSON := auth2.CreateAttestationJSON(t, regBeginOut2.Options.Response.Challenge)
	regFinish2 := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/register/finish?ceremonyId="+regBeginOut2.CeremonyID+"&label=BackupKey", bytes.NewReader(att2JSON))
	regFinish2.Header.Set("Content-Type", "application/json")
	regFinish2.Header.Set("Origin", origin)
	regFinish2.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, regFinish2)
	if rec.Code != http.StatusOK {
		t.Fatalf("register/finish 2 after login/begin flood: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Logout revokes session cookie.
	logoutReq := httptest.NewRequest(http.MethodPost, origin+"/auth/logout", nil)
	logoutReq.Header.Set("Origin", origin)
	logoutReq.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, logoutReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout: status=%d", rec.Code)
	}
	if _, _, err := svc.AuthenticateSession(logoutReq); err == nil {
		t.Fatal("expected logged-out session cookie to fail AuthenticateSession")
	}

	// 5. Passkey login ceremony verifies real ECDSA signature and issues rotated session cookie.
	loginBeginReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/begin", nil)
	loginBeginReq.Header.Set("Origin", origin)
	loginBeginReq.RemoteAddr = "203.0.113.5:4321"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, loginBeginReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("login/begin: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var loginBeginOut struct {
		CeremonyID string                       `json:"ceremonyId"`
		Options    protocol.CredentialAssertion `json:"options"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginBeginOut); err != nil {
		t.Fatalf("decode login/begin: %v", err)
	}

	assertJSON := auth.CreateAssertionJSON(t, loginBeginOut.Options.Response.Challenge, 5)
	loginFinishReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/finish?ceremonyId="+loginBeginOut.CeremonyID, bytes.NewReader(assertJSON))
	loginFinishReq.Header.Set("Content-Type", "application/json")
	loginFinishReq.Header.Set("Origin", origin)
	loginFinishReq.RemoteAddr = "203.0.113.5:4321"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, loginFinishReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("login/finish: status=%d body=%s", rec.Code, rec.Body.String())
	}
	loginCookie := rec.Result().Cookies()[0]
	if loginCookie.Value == sessionCookie.Value {
		t.Fatal("expected session cookie value to rotate on login")
	}

	// 6. Cloned authenticator (signCount regressed from 5 to 3) MUST be rejected!
	rec = httptest.NewRecorder()
	cloneBeginReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/begin", nil)
	cloneBeginReq.RemoteAddr = "203.0.113.5:4321"
	handler.ServeHTTP(rec, cloneBeginReq)
	var cloneBegin struct {
		CeremonyID string                       `json:"ceremonyId"`
		Options    protocol.CredentialAssertion `json:"options"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &cloneBegin)
	cloneAssert := auth.CreateAssertionJSON(t, cloneBegin.Options.Response.Challenge, 3)
	cloneReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/finish?ceremonyId="+cloneBegin.CeremonyID, bytes.NewReader(cloneAssert))
	cloneReq.Header.Set("Content-Type", "application/json")
	cloneReq.RemoteAddr = "203.0.113.5:4321"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, cloneReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cloned signCount login: status=%d, want 401", rec.Code)
	}

	// 7. Rotate owner credential -> ALL passkeys, ALL sessions, AND pre-existing unused bootstrap links immediately invalidated!
	if _, err := svc.RotateOwnerCredential(ctx, "new-owner-credential-2"); err != nil {
		t.Fatalf("RotateOwnerCredential: %v", err)
	}
	checkReq := httptest.NewRequest(http.MethodGet, origin+"/auth/session", nil)
	checkReq.AddCookie(loginCookie)
	if _, _, err := svc.AuthenticateSession(checkReq); err == nil {
		t.Fatal("expected session invalidated after RotateOwnerCredential")
	}
	if recPreBoot := postBootstrap(bootPreRotate.Token); recPreBoot.Code != http.StatusUnauthorized {
		t.Fatalf("pre-rotation unused bootstrap link after RotateOwnerCredential: status=%d, want 401", recPreBoot.Code)
	}
	rec = httptest.NewRecorder()
	postRotBegin := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/begin", nil)
	postRotBegin.RemoteAddr = "203.0.113.5:4321"
	handler.ServeHTTP(rec, postRotBegin)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("login/begin after owner credential rotation: status=%d, want 404 (no active passkeys)", rec.Code)
	}

	// 8. Corrupt credential_json fails closed instead of silently skipping.
	curHash, _ := st.OwnerCredentialHash(ctx)
	if _, err := st.StorePasskey(ctx, device.StorePasskeyInput{
		CredentialID:   "corrupt-pk",
		OwnerCredHash:  curHash,
		Label:          "bad",
		CredentialJSON: []byte(`{"id": 12345}`), // valid JSON, invalid webauthn.Credential
	}); err != nil {
		t.Fatalf("StorePasskey corrupt: %v", err)
	}
	if _, _, err := svc.BeginLogin(ctx, ""); err == nil {
		t.Fatal("expected BeginLogin to fail closed on corrupt passkey credential JSON")
	}
}

// TestIntermediateAncestorRevocationPasskeyFloodAndRestartRotation verifies:
//   - Revoking intermediate T1 in a 4-hop chain T0 -> T1 -> T2 -> T3 cancels T3's live RevocationHub context
//   - Valid passkey login/finish succeeds even after the per-IP failed-auth bucket is drained
//   - GET /auth/login and GET /auth/auth.js are served with CSP/XFO/Referrer-Policy and sanitize open-redirect next
//   - NewOwnerAuthService honors rotated OwnerCredentialHash on restart, invalidating prior passkeys, sessions, and bootstrap links
func TestIntermediateAncestorRevocationPasskeyFloodAndRestartRotation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	st, lib := openTestDevice(t, &now)

	hub := authn.NewRevocationHub()
	rl := authn.NewRateLimiter(authn.RateLimitConfig{
		AuthFailureRate:       rate.Limit(1.0 / 60.0),
		AuthFailureBurst:      2,
		MaxConcurrentPerToken: 8,
		Now:                   func() time.Time { return now },
	})
	tm, err := authn.NewTokenManager(authn.TokenManagerConfig{
		Device:      st,
		RateLimiter: rl,
		Revocations: hub,
	})
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	// 4c: Build 4-hop chain T0 -> T1 -> T2 -> T3 and revoke intermediate T1.
	t0, err := st.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: lib.ID,
		Label:     "T0",
		Scopes:    []string{device.ScopeRead},
		TTL:       24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT T0: %v", err)
	}
	t1, err := st.IssueDerivedPAT(ctx, device.IssueDerivedPATInput{
		ParentTokenID: t0.Record.ID,
		Label:         "T1",
		TTL:           12 * time.Hour,
	})
	if err != nil {
		t.Fatalf("IssueDerivedPAT T1: %v", err)
	}
	t2, err := st.IssueDerivedPAT(ctx, device.IssueDerivedPATInput{
		ParentTokenID: t1.Record.ID,
		Label:         "T2",
		TTL:           6 * time.Hour,
	})
	if err != nil {
		t.Fatalf("IssueDerivedPAT T2: %v", err)
	}
	t3, err := st.IssueDerivedPAT(ctx, device.IssueDerivedPATInput{
		ParentTokenID: t2.Record.ID,
		Label:         "T3",
		TTL:           2 * time.Hour,
	})
	if err != nil {
		t.Fatalf("IssueDerivedPAT T3: %v", err)
	}

	authT3, err := tm.AuthenticateBearer(ctx, "Bearer "+t3.Plaintext, lib.ID, "https://armari.example.com/api/v1", op.TransportHTTP, "203.0.113.50:1234")
	if err != nil {
		t.Fatalf("AuthenticateBearer T3: %v", err)
	}
	defer authT3.Release()

	if err := tm.RevokeToken(ctx, t1.Record.ID, "intermediate-revoked"); err != nil {
		t.Fatalf("RevokeToken T1: %v", err)
	}
	select {
	case <-authT3.Context.Done():
	default:
		t.Fatal("revoking intermediate T1 did not immediately cancel T3's live RevocationHub context")
	}

	// 4a & 3 & 4b: OwnerAuthService login page, flood survival on login/finish, and restart credential rotation.
	const origin = "https://armari.example.com"
	credHash1 := device.HashToken("owner-cred-v1")
	svc1, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:              st,
		PublicURL:           origin,
		OwnerCredentialHash: credHash1,
		RateLimiter:         rl,
		Revocations:         hub,
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOwnerAuthService v1: %v", err)
	}
	h1 := svc1.Handler()

	// 4a: GET /auth/login returns 200 HTML referencing /auth/auth.js, and sanitizes open redirects.
	loginRec := httptest.NewRecorder()
	h1.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, origin+"/auth/login?next=/oauth/authorize%3Fclient_id%3Dx", nil))
	if loginRec.Code != http.StatusOK || !strings.Contains(loginRec.Body.String(), `/auth/auth.js`) ||
		!strings.Contains(loginRec.Body.String(), `data-next="/oauth/authorize?client_id=x"`) ||
		loginRec.Header().Get("X-Frame-Options") != "DENY" ||
		!strings.Contains(loginRec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("GET /auth/login: status=%d hdr=%v body=%s", loginRec.Code, loginRec.Header(), loginRec.Body.String())
	}
	evilRec := httptest.NewRecorder()
	h1.ServeHTTP(evilRec, httptest.NewRequest(http.MethodGet, origin+"/auth/login?next=//evil.example/steal", nil))
	if evilRec.Code != http.StatusOK || !strings.Contains(evilRec.Body.String(), `data-next="/"`) {
		t.Fatalf("GET /auth/login open-redirect next not sanitized: body=%s", evilRec.Body.String())
	}
	jsRec := httptest.NewRecorder()
	h1.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, origin+"/auth/auth.js", nil))
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("GET /auth/auth.js: status=%d ct=%q", jsRec.Code, jsRec.Header().Get("Content-Type"))
	}

	// The login page styles itself from a same-origin stylesheet (inline styles are blocked by the CSP).
	cssRec := httptest.NewRecorder()
	h1.ServeHTTP(cssRec, httptest.NewRequest(http.MethodGet, origin+"/auth/auth.css", nil))
	if cssRec.Code != http.StatusOK || !strings.Contains(cssRec.Header().Get("Content-Type"), "text/css") ||
		!strings.Contains(cssRec.Body.String(), "prefers-color-scheme:dark") ||
		!strings.Contains(cssRec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("GET /auth/auth.css: status=%d hdr=%v", cssRec.Code, cssRec.Header())
	}
	if !strings.Contains(loginRec.Body.String(), `href="/auth/auth.css"`) || strings.Contains(loginRec.Body.String(), "style=") {
		t.Fatalf("login page must link /auth/auth.css and carry no inline style: %s", loginRec.Body.String())
	}

	// Enroll a passkey via bootstrap link.
	boot1, err := st.IssueBootstrapLink(ctx, "enroll-1", 15*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	bootReq := httptest.NewRequest(http.MethodPost, origin+"/auth/bootstrap", strings.NewReader(url.Values{"token": {boot1.Token}}.Encode()))
	bootReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bootReq.Header.Set("Origin", origin)
	bootReq.Header.Set("Sec-Fetch-Site", "same-origin")
	bootRec := httptest.NewRecorder()
	h1.ServeHTTP(bootRec, bootReq)
	if bootRec.Code != http.StatusOK || len(bootRec.Result().Cookies()) == 0 {
		t.Fatalf("bootstrap v1 failed: status=%d", bootRec.Code)
	}
	sessCookie := bootRec.Result().Cookies()[0]

	regBeginReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/register/begin", nil)
	regBeginReq.Header.Set("Origin", origin)
	regBeginReq.AddCookie(sessCookie)
	regBeginRec := httptest.NewRecorder()
	h1.ServeHTTP(regBeginRec, regBeginReq)
	var regBeginOut struct {
		CeremonyID string                      `json:"ceremonyId"`
		Options    protocol.CredentialCreation `json:"options"`
	}
	_ = json.Unmarshal(regBeginRec.Body.Bytes(), &regBeginOut)

	softAuth := testkit.NewSoftPasskey(t, "armari.example.com", origin)
	attJSON := softAuth.CreateAttestationJSON(t, regBeginOut.Options.Response.Challenge)
	regFinReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/register/finish?ceremonyId="+regBeginOut.CeremonyID, bytes.NewReader(attJSON))
	regFinReq.Header.Set("Content-Type", "application/json")
	regFinReq.Header.Set("Origin", origin)
	regFinReq.AddCookie(sessCookie)
	regFinRec := httptest.NewRecorder()
	h1.ServeHTTP(regFinRec, regFinReq)
	if regFinRec.Code != http.StatusOK {
		t.Fatalf("register/finish failed: status=%d body=%s", regFinRec.Code, regFinRec.Body.String())
	}

	// 3: Drain the shared proxy IP failed-auth bucket via bogus Bearer attempts, then verify valid passkey login STILL succeeds!
	const proxyIP = "198.51.100.77:5555"
	for i := 0; i < 6; i++ {
		_, _ = tm.AuthenticateBearer(ctx, "Bearer armp_bogus_flood", lib.ID, origin+"/api/v1", op.TransportHTTP, proxyIP)
	}
	lbReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/begin", nil)
	lbReq.RemoteAddr = proxyIP
	lbRec := httptest.NewRecorder()
	h1.ServeHTTP(lbRec, lbReq)
	if lbRec.Code != http.StatusOK {
		t.Fatalf("login/begin behind flooded proxy: status=%d", lbRec.Code)
	}
	var lbOut struct {
		CeremonyID string                       `json:"ceremonyId"`
		Options    protocol.CredentialAssertion `json:"options"`
	}
	_ = json.Unmarshal(lbRec.Body.Bytes(), &lbOut)
	assertJSON := softAuth.CreateAssertionJSON(t, lbOut.Options.Response.Challenge, 2)
	lfReq := httptest.NewRequest(http.MethodPost, origin+"/auth/passkey/login/finish?ceremonyId="+lbOut.CeremonyID, bytes.NewReader(assertJSON))
	lfReq.Header.Set("Content-Type", "application/json")
	lfReq.RemoteAddr = proxyIP
	lfRec := httptest.NewRecorder()
	h1.ServeHTTP(lfRec, lfReq)
	if lfRec.Code != http.StatusOK || len(lfRec.Result().Cookies()) == 0 {
		t.Fatalf("valid passkey login/finish behind flooded proxy: status=%d body=%s, want 200", lfRec.Code, lfRec.Body.String())
	}
	activeCookie := lfRec.Result().Cookies()[0]

	// Also mint an unused bootstrap link before simulated daemon restart.
	bootBeforeRestart, err := st.IssueBootstrapLink(ctx, "pre-restart", 15*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}

	// 4b: Simulate daemon restart with rotated OwnerCredentialHash -> invalidates passkey, active session, AND unused bootstrap link!
	credHash2 := device.HashToken("owner-cred-v2-restarted")
	svc2, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:              st,
		PublicURL:           origin,
		OwnerCredentialHash: credHash2,
		RateLimiter:         rl,
		Revocations:         hub,
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOwnerAuthService v2: %v", err)
	}
	checkSessReq := httptest.NewRequest(http.MethodGet, origin+"/auth/session", nil)
	checkSessReq.AddCookie(activeCookie)
	if _, _, err := svc2.AuthenticateSession(checkSessReq); err == nil {
		t.Fatal("expected active session to be invalidated after restart with rotated OwnerCredentialHash")
	}
	if pks, err := st.ListPasskeys(ctx, false); err != nil || len(pks) != 0 {
		t.Fatalf("expected 0 active passkeys after restart with rotated OwnerCredentialHash, got %d err=%v", len(pks), err)
	}
	if _, err := st.ConsumeBootstrapLink(ctx, device.HashToken(bootBeforeRestart.Token)); err == nil {
		t.Fatal("expected pre-restart unused bootstrap link to be invalidated after OwnerCredentialHash rotation")
	}
}

// A logout whose session revocation cannot be persisted must not report success.
func TestLogoutReportsStorageFailure(t *testing.T) {
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	st, _ := openTestDevice(t, &now)
	const origin = "https://armari.example.com"
	svc, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
		Device:              st,
		PublicURL:           origin,
		OwnerCredentialHash: device.HashToken("initial-owner-credential"),
		RateLimiter:         authn.NewRateLimiter(authn.RateLimitConfig{Now: func() time.Time { return now }}),
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOwnerAuthService: %v", err)
	}
	handler := svc.Handler()
	if err := st.Close(); err != nil {
		t.Fatalf("close device store: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, origin+"/auth/logout", nil)
	req.Header.Set("Origin", origin)
	req.AddCookie(&http.Cookie{Name: authn.HostSessionCookieName, Value: "some-session"})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("logout with failing storage: status=%d, want 500: %s", rec.Code, rec.Body.String())
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == authn.HostSessionCookieName && c.MaxAge < 0 && c.Value == "" {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("session cookie not cleared on failed logout: %v", rec.Result().Header["Set-Cookie"])
	}
}

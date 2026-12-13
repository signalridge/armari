package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/httpapi"
)

// TestSection22_7_PATScopesPrivacyIsolationCIMDDCRAndAudit verifies:
//   - Standalone PAT evidence (read-only vs content scope, Range attachment, tool allowlist)
//   - Cross-surface isolation (PAT rejected on local httpapi; local token rejected on remote; UI cookie rejected on /mcp)
//   - Offline library returns 403 policyDenied WITHOUT WWW-Authenticate
//   - no_upstream blocks CIMD outbound HTTP requests; online allows CIMD
//   - DCR disabled by default (403 policyDenied), works when enabled
//   - PKCE downgrade / code replay defense
//   - Privacy-safe audit logs contain zero queries, titles, body text, paper IDs, local paths, or plaintext tokens
func TestSection22_7_PATScopesPrivacyIsolationCIMDDCRAndAudit(t *testing.T) {
	ctx := context.Background()

	// Mock CIMD metadata server to assert zero outbound calls in no_upstream mode
	// and valid CIMD resolution when online.
	var cimdHits atomic.Int32
	var cimdSrv *httptest.Server
	cimdSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cimdHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  cimdSrv.URL + "/client.json",
			"client_name":                "CIMD Test Client",
			"redirect_uris":              []string{"http://127.0.0.1:45555/cb"},
			"token_endpoint_auth_method": "none",
		})
	}))
	defer cimdSrv.Close()

	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, cimdSrv.Client())
	pubPaper := stack.seeded.Papers[0]
	privPaper := stack.seeded.Papers[1]
	pubAtt := pubPaper.Attachments[0]
	privAtt := privPaper.Attachments[0]

	// 1. Create armari:read-only PAT with MCP tool allowlist restricting to get_paper only.
	patRO, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID:     stack.libA.ID,
		Label:         "ro-pat",
		Scopes:        []string{device.ScopeRead},
		ToolAllowlist: []string{"get_paper"},
		TTL:           30 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT ro: %v", err)
	}
	patContent, err := stack.devStore.IssuePAT(ctx, device.IssuePATInput{
		LibraryID: stack.libA.ID,
		Label:     "content-pat",
		Scopes:    []string{device.ScopeRead, device.ScopeContent},
		TTL:       30 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("IssuePAT content: %v", err)
	}

	// 2. armari:read PAT can invoke paper.get (public), is denied note.list (403 insufficientScope with WWW-Authenticate),
	// and is denied attachment content bytes (403 insufficientScope with WWW-Authenticate).
	postOp := func(token, opName, payload string) (*http.Response, string) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/api/v1/ops/"+opName, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := stack.client.Do(req)
		if err != nil {
			t.Fatalf("POST /api/v1/ops/%s: %v", opName, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(b)
	}

	respPaper, bodyPaper := postOp(patRO.Plaintext, "paper.get", `{"selector":{"id":"`+pubPaper.Paper.ID+`"}}`)
	if respPaper.StatusCode != http.StatusOK || !strings.Contains(bodyPaper, pubPaper.Paper.ID) {
		t.Fatalf("PAT paper.get public: status=%d body=%s", respPaper.StatusCode, bodyPaper)
	}
	if strings.Contains(bodyPaper, stack.seeded.LibraryDir) {
		t.Fatalf("PAT paper.get leaked local path: %s", bodyPaper)
	}

	respNotesRO, _ := postOp(patRO.Plaintext, "note.list", `{"selector":{"id":"`+pubPaper.Paper.ID+`"}}`)
	if respNotesRO.StatusCode != http.StatusForbidden || !strings.Contains(respNotesRO.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`) {
		t.Fatalf("PAT read-only note.list: status=%d www=%q, want 403 insufficient_scope", respNotesRO.StatusCode, respNotesRO.Header.Get("WWW-Authenticate"))
	}

	reqAttRO, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.publicURL+"/api/v1/attachments/"+pubAtt.ID+"/pdf", nil)
	reqAttRO.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
	respAttRO, err := stack.client.Do(reqAttRO)
	if err != nil {
		t.Fatal(err)
	}
	_ = respAttRO.Body.Close()
	if respAttRO.StatusCode != http.StatusForbidden || !strings.Contains(respAttRO.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`) {
		t.Fatalf("PAT read-only attachment pdf: status=%d www=%q, want 403 insufficient_scope", respAttRO.StatusCode, respAttRO.Header.Get("WWW-Authenticate"))
	}

	// 3. armari:content PAT succeeds on public attachment with Range (206 Partial Content) + CSP/nosniff,
	// and gets 404 on private paper's attachment!
	reqAttRange, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.publicURL+"/api/v1/attachments/"+pubAtt.ID+"/pdf", nil)
	reqAttRange.Header.Set("Authorization", "Bearer "+patContent.Plaintext)
	reqAttRange.Header.Set("Range", "bytes=0-3")
	respAttRange, err := stack.client.Do(reqAttRange)
	if err != nil {
		t.Fatal(err)
	}
	rangeBytes, _ := io.ReadAll(respAttRange.Body)
	_ = respAttRange.Body.Close()
	if respAttRange.StatusCode != http.StatusPartialContent || len(rangeBytes) != 4 {
		t.Fatalf("PAT content Range: status=%d len=%d, want 206 len=4", respAttRange.StatusCode, len(rangeBytes))
	}
	if respAttRange.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(respAttRange.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("attachment pdf missing nosniff/CSP sandbox: %v", respAttRange.Header)
	}

	reqPrivAtt, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.publicURL+"/api/v1/attachments/"+privAtt.ID+"/pdf", nil)
	reqPrivAtt.Header.Set("Authorization", "Bearer "+patContent.Plaintext)
	respPrivAtt, err := stack.client.Do(reqPrivAtt)
	if err != nil {
		t.Fatal(err)
	}
	_ = respPrivAtt.Body.Close()
	if respPrivAtt.StatusCode != http.StatusNotFound {
		t.Fatalf("private attachment pdf: status=%d, want 404", respPrivAtt.StatusCode)
	}

	// 4. Cross-surface isolation (M-R-15, M-R-25):
	// 4a. Owner Web UI session cookie MUST NOT authenticate /mcp!
	mcpCookieReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpCookieReq.Header.Set("Content-Type", "application/json")
	mcpCookieReq.AddCookie(stack.cookie)
	respMCPCookie, err := stack.client.Do(mcpCookieReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = respMCPCookie.Body.Close()
	if respMCPCookie.StatusCode != http.StatusUnauthorized {
		t.Fatalf("UI session cookie on /mcp: status=%d, want 401", respMCPCookie.StatusCode)
	}

	// 4b. PAT MUST be rejected on a local loopback httpapi server!
	localHandler, err := httpapi.NewHandler(httpapi.Config{
		Registry:         stack.reg,
		Token:            "local-owner-secret",
		MCPToken:         "local-mcp-secret",
		DisableHostCheck: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	localReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/ops", nil)
	localReq.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
	localRec := httptest.NewRecorder()
	localHandler.ServeHTTP(localRec, localReq)
	if localRec.Code != http.StatusUnauthorized {
		t.Fatalf("PAT on local httpapi: status=%d, want 401", localRec.Code)
	}

	// 5. DCR is disabled by default (403 policyDenied, NO WWW-Authenticate, M-R-20 & M-I-25).
	dcrResp, err := stack.client.Post(stack.publicURL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["http://127.0.0.1:9999/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = dcrResp.Body.Close()
	if dcrResp.StatusCode != http.StatusForbidden || dcrResp.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("disabled DCR: status=%d www=%q, want 403 without WWW-Authenticate", dcrResp.StatusCode, dcrResp.Header.Get("WWW-Authenticate"))
	}

	// 6. no_upstream mode strictly blocks CIMD outbound HTTP fetches (M-R-13, M-R-20).
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-ABCDEFGHIJKLMNO"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	cimdClientID := cimdSrv.URL + "/client.json"
	cimdAuthURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {cimdClientID},
		"redirect_uri":          {"http://127.0.0.1:45555/cb"},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/mcp"},
	}.Encode()
	cimdReqNoUp, _ := http.NewRequestWithContext(ctx, http.MethodGet, cimdAuthURL, nil)
	cimdReqNoUp.AddCookie(stack.cookie)
	cimdRespNoUp, err := stack.client.Do(cimdReqNoUp)
	if err != nil {
		t.Fatal(err)
	}
	_ = cimdRespNoUp.Body.Close()
	if cimdRespNoUp.StatusCode != http.StatusBadRequest || cimdHits.Load() != 0 {
		t.Fatalf("no_upstream CIMD: status=%d hits=%d, want 400 and 0 outbound hits", cimdRespNoUp.StatusCode, cimdHits.Load())
	}

	// Switch library to identifiers_only -> CIMD now fetches metadata and authorizes!
	if err := stack.devStore.UpdateLibraryNetworkMode(ctx, stack.libA.ID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatal(err)
	}
	cimdRes, err := stack.approveConsent(ctx, cimdAuthURL)
	if err != nil {
		t.Fatalf("online CIMD approveConsent: %v", err)
	}
	if cimdRes.Code == "" || cimdHits.Load() != 1 {
		t.Fatalf("expected CIMD auth code and 1 fetch hit, got code=%q hits=%d", cimdRes.Code, cimdHits.Load())
	}

	// 7. PKCE plain downgrade rejected!
	plainPKCEURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {cimdClientID},
		"redirect_uri":          {"http://127.0.0.1:45555/cb"},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {verifier},
		"code_challenge_method": {"plain"},
		"resource":              {stack.publicURL + "/mcp"},
	}.Encode()
	noFollow := &http.Client{
		Transport:     stack.client.Transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	plainReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, plainPKCEURL, nil)
	plainReq.AddCookie(stack.cookie)
	plainResp, err := noFollow.Do(plainReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusFound || !strings.Contains(plainResp.Header.Get("Location"), "error=invalid_request") {
		t.Fatalf("PKCE plain downgrade: status=%d loc=%q, want 302 error=invalid_request", plainResp.StatusCode, plainResp.Header.Get("Location"))
	}

	// 8. Offline library returns 403 policyDenied WITHOUT WWW-Authenticate (M-I-25, M-R-13)!
	if err := stack.devStore.UpdateLibraryNetworkMode(ctx, stack.libA.ID, device.NetworkOffline); err != nil {
		t.Fatal(err)
	}
	respOff, _ := postOp(patRO.Plaintext, "paper.get", `{"selector":{"id":"`+pubPaper.Paper.ID+`"}}`)
	if respOff.StatusCode != http.StatusForbidden || respOff.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("offline library request: status=%d www=%q, want 403 without WWW-Authenticate", respOff.StatusCode, respOff.Header.Get("WWW-Authenticate"))
	}

	// 9. NewRemoteServer rejects non-loopback address without TLS or TrustedProxies (§22.7).
	_, err = httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:      "0.0.0.0:8443",
			PublicURL: "https://armari.example.com",
		},
		API: httpapi.Config{Registry: stack.reg},
	})
	if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("NewRemoteServer non-loopback plaintext: got err=%v, want CodePolicyDenied", err)
	}

	// 10. Audit log privacy verification (M-R-24): zero queries, titles, body text,
	// paper IDs, local paths, or plaintext tokens in device.db audit_logs!
	audits, err := stack.devStore.QueryAuditLogs(ctx, device.AuditFilter{Limit: 200})
	if err != nil {
		t.Fatalf("QueryAuditLogs: %v", err)
	}
	if len(audits) == 0 {
		t.Fatal("expected non-empty audit logs")
	}
	rawAuditJSON, _ := json.Marshal(audits)
	auditStr := string(rawAuditJSON)
	for _, forbidden := range []string{
		patRO.Plaintext,
		patContent.Plaintext,
		pubPaper.Paper.ID,
		privPaper.Paper.ID,
		pubPaper.Paper.Title,
		privPaper.Paper.Title,
		stack.seeded.LibraryDir,
	} {
		if forbidden != "" && strings.Contains(auditStr, forbidden) {
			t.Fatalf("audit logs leaked sensitive value %q: %s", forbidden, auditStr)
		}
	}

	// 11. Explicit DCR succeeds when EnableDCR=true.
	dcrStack := newRemoteTestStack(t, device.NetworkNoUpstream, true, nil)
	regResp, err := dcrStack.client.Post(
		dcrStack.publicURL+"/oauth/register",
		"application/json",
		strings.NewReader(`{"client_name":"Dynamic MCP","redirect_uris":["http://127.0.0.1:46666/cb"]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	var regOut struct {
		ClientID     string   `json:"client_id"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&regOut)
	_ = regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated || regOut.ClientID == "" || !slices.Contains(regOut.RedirectURIs, "http://127.0.0.1:46666/cb") {
		t.Fatalf("enabled DCR failed: status=%d out=%+v", regResp.StatusCode, regOut)
	}

	// 12. PAT MCP tool allowlist enforces tools/list and tools/call on /mcp (M-R-08).
	if err := stack.devStore.UpdateLibraryNetworkMode(ctx, stack.libA.ID, device.NetworkNoUpstream); err != nil {
		t.Fatal(err)
	}
	listToolsBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	listReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/mcp", strings.NewReader(listToolsBody))
	listReq.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set("Accept", "application/json, text/event-stream")
	listReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	listReq.Header.Set("Mcp-Method", "tools/list")
	listToolsResp, err := stack.client.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	listToolsOut, _ := io.ReadAll(listToolsResp.Body)
	_ = listToolsResp.Body.Close()
	if listToolsResp.StatusCode != http.StatusOK || !strings.Contains(string(listToolsOut), `"get_paper"`) || strings.Contains(string(listToolsOut), `"list_papers"`) {
		t.Fatalf("PAT tool allowlist tools/list: status=%d body=%s", listToolsResp.StatusCode, string(listToolsOut))
	}

	// Calling disallowed tool list_papers with patRO must be rejected (403 forbidden without challenge).
	disallowedCallBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_papers","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	disallowedReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.publicURL+"/mcp", strings.NewReader(disallowedCallBody))
	disallowedReq.Header.Set("Authorization", "Bearer "+patRO.Plaintext)
	disallowedReq.Header.Set("Content-Type", "application/json")
	disallowedReq.Header.Set("Accept", "application/json, text/event-stream")
	disallowedReq.Header.Set("MCP-Protocol-Version", "2026-07-28")
	disallowedReq.Header.Set("Mcp-Method", "tools/call")
	disallowedReq.Header.Set("Mcp-Name", "list_papers")
	disallowedResp, err := stack.client.Do(disallowedReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = disallowedResp.Body.Close()
	if disallowedResp.StatusCode != http.StatusForbidden || disallowedResp.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("PAT disallowed tool call: status=%d www=%q, want 403 without WWW-Authenticate", disallowedResp.StatusCode, disallowedResp.Header.Get("WWW-Authenticate"))
	}

	// 13. OAuth security invariants:
	//   - Mismatched redirect_uri returns 400 directly (no open redirect).
	//   - Confidential client secret check rejects wrong secret (401 invalid_client).
	//   - Authorization code replay revokes the entire grant family (RFC 6749 §10.5).
	const confClientID = "conf-client-1"
	const confSecret = "top-secret-client-cred"
	const confRedirect = "http://127.0.0.1:47777/cb"
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, confClientID, "Confidential Client", []string{confRedirect}, confSecret); err != nil {
		t.Fatalf("RegisterPreregisteredClient conf: %v", err)
	}

	badRedirReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.publicURL+"/oauth/authorize?"+url.Values{
		"response_type":         {"code"},
		"client_id":             {confClientID},
		"redirect_uri":          {"https://evil.example.com/steal"},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/mcp"},
	}.Encode(), nil)
	badRedirReq.AddCookie(stack.cookie)
	badRedirResp, err := noFollow.Do(badRedirReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badRedirResp.Body.Close()
	if badRedirResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatched redirect_uri: status=%d, want 400 (must not redirect)", badRedirResp.StatusCode)
	}

	goodConfAuthURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {confClientID},
		"redirect_uri":          {confRedirect},
		"scope":                 {device.ScopeRead},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/api/v1"},
	}.Encode()
	confAuthRes, err := stack.approveConsent(ctx, goodConfAuthURL)
	if err != nil {
		t.Fatalf("approveConsent conf: %v", err)
	}

	// Wrong client secret rejected with 401 invalid_client (without consuming code).
	wrongSecResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {confClientID},
		"client_secret": {"wrong-secret"},
		"code":          {confAuthRes.Code},
		"redirect_uri":  {confRedirect},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = wrongSecResp.Body.Close()
	if wrongSecResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong client_secret: status=%d, want 401", wrongSecResp.StatusCode)
	}

	// Valid exchange yields access token.
	okConfResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {confClientID},
		"client_secret": {confSecret},
		"code":          {confAuthRes.Code},
		"redirect_uri":  {confRedirect},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var confTok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(okConfResp.Body).Decode(&confTok)
	_ = okConfResp.Body.Close()
	if okConfResp.StatusCode != http.StatusOK || confTok.AccessToken == "" {
		t.Fatalf("valid confidential exchange failed: status=%d", okConfResp.StatusCode)
	}
	// Access token works before replay.
	okCheck, _ := postOp(confTok.AccessToken, "paper.get", `{"selector":{"id":"`+pubPaper.Paper.ID+`"}}`)
	if okCheck.StatusCode != http.StatusOK {
		t.Fatalf("conf access token before code replay: status=%d, want 200", okCheck.StatusCode)
	}
	// Replaying the authorization code fails with 400 AND revokes confTok.AccessToken!
	replayResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {confClientID},
		"client_secret": {confSecret},
		"code":          {confAuthRes.Code},
		"redirect_uri":  {confRedirect},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/api/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed auth code: status=%d, want 400", replayResp.StatusCode)
	}
	revokedCheck, _ := postOp(confTok.AccessToken, "paper.get", `{"selector":{"id":"`+pubPaper.Paper.ID+`"}}`)
	if revokedCheck.StatusCode != http.StatusUnauthorized {
		t.Fatalf("conf access token after auth code replay: status=%d, want 401 (family revoked)", revokedCheck.StatusCode)
	}
}

func TestPerClientRegisteredScopesEnforced(t *testing.T) {
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const clientID = "read-only-prereg"
	const redirectURI = "http://127.0.0.1:45555/callback"
	if _, err := stack.devStore.CreateOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:                clientID,
		Kind:                    device.OAuthClientPreregistered,
		Name:                    "Read-Only Client",
		RedirectURIs:            []string{redirectURI},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		Scopes:                  []string{device.ScopeRead},
	}); err != nil {
		t.Fatalf("CreateOAuthClient: %v", err)
	}

	verifier := "review-pkce-verifier-0123456789abcdef0123456789abcdef"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	noFollow := &http.Client{
		Transport: stack.client.Transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Requesting a scope not registered for this client (armari:content) fails at /oauth/authorize with invalid_scope.
	badAuthURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {device.ScopeRead + " " + device.ScopeContent},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/mcp"},
		"state":                 {"st-bad-scope"},
	}.Encode()
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, badAuthURL, nil)
	badReq.AddCookie(stack.cookie)
	badResp, err := noFollow.Do(badReq)
	if err != nil {
		t.Fatalf("GET /oauth/authorize bad scope: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusFound || !strings.Contains(badResp.Header.Get("Location"), "error=invalid_scope") {
		t.Fatalf("expected invalid_scope redirect, got status=%d location=%q", badResp.StatusCode, badResp.Header.Get("Location"))
	}

	// 2. Requesting permitted scope (armari:read offline_access) issues code & tokens restricted to armari:read.
	goodAuthURL := stack.publicURL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {device.ScopeRead + " offline_access"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {stack.publicURL + "/mcp"},
		"state":                 {"st-good-scope"},
	}.Encode()
	authRes, err := stack.approveConsent(ctx, goodAuthURL)
	if err != nil {
		t.Fatalf("approveConsent good scope: %v", err)
	}

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {authRes.Code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {stack.publicURL + "/mcp"},
	}
	tokResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", tokForm)
	if err != nil {
		t.Fatalf("POST /oauth/token: %v", err)
	}
	var tokPayload map[string]any
	_ = json.NewDecoder(tokResp.Body).Decode(&tokPayload)
	_ = tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /oauth/token status=%d body=%v", tokResp.StatusCode, tokPayload)
	}
	if scopeStr, _ := tokPayload["scope"].(string); strings.Contains(scopeStr, device.ScopeContent) || !strings.Contains(scopeStr, device.ScopeRead) {
		t.Fatalf("unexpected issued scope %q", scopeStr)
	}

	// 3. Refreshing with disallowed armari:content fails with invalid_scope.
	refreshPlain, _ := tokPayload["refresh_token"].(string)
	badRefResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {refreshPlain},
		"scope":         {device.ScopeContent},
	})
	if err != nil {
		t.Fatalf("POST refresh bad scope: %v", err)
	}
	var badRefBody map[string]any
	_ = json.NewDecoder(badRefResp.Body).Decode(&badRefBody)
	_ = badRefResp.Body.Close()
	if badRefResp.StatusCode != http.StatusBadRequest || badRefBody["error"] != "invalid_scope" {
		t.Fatalf("expected invalid_scope on refresh, got status=%d body=%v", badRefResp.StatusCode, badRefBody)
	}

	// 4. Refreshing without scope parameter succeeds and preserves registered intersection only.
	goodRefResp, err := stack.client.PostForm(stack.publicURL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {refreshPlain},
	})
	if err != nil {
		t.Fatalf("POST refresh good: %v", err)
	}
	var goodRefBody map[string]any
	_ = json.NewDecoder(goodRefResp.Body).Decode(&goodRefBody)
	_ = goodRefResp.Body.Close()
	if goodRefResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid refresh, got %d body=%v", goodRefResp.StatusCode, goodRefBody)
	}
	if s, _ := goodRefBody["scope"].(string); strings.Contains(s, device.ScopeContent) || !strings.Contains(s, device.ScopeRead) {
		t.Fatalf("refreshed token scope=%q leaked unpermitted scope", s)
	}
}

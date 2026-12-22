package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/authn"
)

// RemoteConfig enables remote mode on httpapi (§22.1–22.6).
// When non-nil on Config.Remote, local static tokens are disabled, loopback Host
// validation is replaced by exact AllowedHosts matching, and all required fields
// (Tokens, LibraryID unless MultiLibrary is true, and AllowedHosts or PublicURL)
// are validated fail-closed at NewHandler construction time.
type RemoteConfig struct {
	// LibraryID is the device library binding ID served by Registry (required
	// unless MultiLibrary is true). Passed directly to TokenManager.AuthenticateBearer
	// so cross-library tokens fail closed before touching Registry, concurrency
	// slots, or last_used_at.
	LibraryID string

	// MultiLibrary permits multi-library daemon hosts (`armari serve`) to accept
	// PAT/OAuth Bearer tokens for any bound, non-offline library via
	// TokenManager.AuthenticateAnyBoundBearer (enforcing unique library_uuid).
	MultiLibrary bool

	// PublicURL is the canonical root URL advertised in RFC 9728 metadata links,
	// used for RFC 8707 resource matching, and used to derive the allowed browser
	// Origin and default AllowedHosts. Defaults to OwnerAuth.PublicOrigin() when
	// empty. Never derived from X-Forwarded-* headers.
	PublicURL string

	// AllowedHosts lists exact Host header values accepted (M-R-02).
	// Defaults to host(PublicURL) when empty; NewHandler fails closed if still empty
	// unless Config.DisableHostCheck is true.
	AllowedHosts []string

	// TrustedProxies lists peer IP/CIDR prefixes permitted when TLS is terminated
	// upstream by a trusted reverse proxy (M-R-03).
	TrustedProxies []netip.Prefix

	// Tokens verifies remote PAT (armp_) and OAuth access (armoa_) Bearer tokens
	// and supplies the authoritative RemoteScopePolicy (required).
	Tokens *authn.TokenManager

	// OwnerAuth optionally authenticates same-origin Web UI session cookies
	// (armari_session + CSRF) on non-/mcp /api/v1/* routes (M-R-25).
	// Session cookies are NEVER accepted on /mcp.
	OwnerAuth *authn.OwnerAuthService

	// PublicMux optionally registers unauthenticated / session-authenticated routes
	// (e.g. /.well-known/*, /oauth/*, /auth/*) under the remote Host/proxy checks.
	PublicMux func(mux *http.ServeMux)

	// WebUIFS supplies the embedded `--base=/ui/` frontend filesystem when
	// WebUIEnabled is true (served strictly on remote listeners at /ui/).
	WebUIFS fs.FS

	// WebUIEnabled enables mounting /ui and /ui/* on remote listeners.
	// When WebUIEnabled is true and WebUIFS is nil, /ui/ returns 503 CodeUnavailable.
	WebUIEnabled bool

	// MCPToolToggles optionally supplies live per-tool toggles for remote /mcp
	// pre-dispatch scope/policy gating.
	MCPToolToggles func() map[string]bool
}

type authRoute string

const (
	authRouteAPI        authRoute = "api"
	authRouteMCP        authRoute = "mcp"
	authRouteEvents     authRoute = "events"
	authRouteAttachment authRoute = "attachment"
)

type authResult struct {
	Caller       op.Caller
	TokenID      string
	OwnerSession bool
	Context      context.Context
	Release      func()
}

type authContextKey struct{}

// CallerFromRequest extracts the authenticated op.Caller attached to r by the
// httpapi authentication middleware, if present.
func CallerFromRequest(r *http.Request) (op.Caller, error) {
	if r == nil {
		return op.Caller{}, errs.New(errs.CodeUnauthenticated, "missing request")
	}
	res, ok := r.Context().Value(authContextKey{}).(authResult)
	if !ok {
		return op.Caller{}, errs.New(errs.CodeUnauthenticated, "request is not authenticated")
	}
	return res.Caller, nil
}

func authResultFromContext(ctx context.Context) (authResult, bool) {
	if ctx == nil {
		return authResult{}, false
	}
	res, ok := ctx.Value(authContextKey{}).(authResult)
	return res, ok
}

// RemoteServerConfig configures NewRemoteServer, enforcing §22.1 TLS/trusted-proxy
// and root-path rules before binding the network socket (M-R-02, M-R-03, M-R-04).
type RemoteServerConfig struct {
	Listen authn.RemoteListenConfig
	API    Config
}

// NewRemoteServer validates cfg.Listen (rejecting non-loopback plaintext bindings
// and path prefixes), binds the remote listener (with TLS when configured), and
// returns a ready-to-Start *Server.
func NewRemoteServer(cfg RemoteServerConfig) (*Server, error) {
	validated, err := authn.ValidateRemoteListenConfig(cfg.Listen)
	if err != nil {
		return nil, err
	}
	if cfg.API.Remote == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "httpapi: API.Remote config is required for NewRemoteServer")
	}
	apiCfg := cfg.API
	rc := *cfg.API.Remote
	rc.AllowedHosts = []string{validated.AllowedHost}
	if !validated.UseTLS && len(validated.TrustedProxies) > 0 {
		rc.TrustedProxies = validated.TrustedProxies
	}
	if strings.TrimSpace(rc.PublicURL) == "" {
		rc.PublicURL = validated.PublicURL
	}
	apiCfg.Addr = validated.Addr
	apiCfg.Remote = &rc

	sseStopCh := make(chan struct{})
	handler, err := newHandlerWithSSEStop(apiCfg, sseStopCh)
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", validated.Addr)
	if err != nil {
		return nil, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("listen remote HTTP endpoint %s: %v", validated.Addr, err), err)
	}
	if validated.UseTLS {
		cert, err := tls.LoadX509KeyPair(cfg.Listen.TLSCertFile, cfg.Listen.TLSKeyFile)
		if err != nil {
			_ = ln.Close()
			return nil, errs.Wrap(errs.CodeInvalidArgument, "load remote TLS certificate", err)
		}
		tlsCfg := &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}
		ln = tls.NewListener(ln, tlsCfg)
	}

	return newBoundServer(apiCfg, ln, sseStopCh, handler), nil
}

func routeForRequest(r *http.Request) authRoute {
	switch {
	case r.URL.Path == "/mcp":
		return authRouteMCP
	case r.URL.Path == "/api/v1/events":
		return authRouteEvents
	case strings.HasPrefix(r.URL.Path, "/api/v1/attachments/"):
		return authRouteAttachment
	default:
		return authRouteAPI
	}
}

// authenticateRemote verifies either a same-origin Web UI session cookie (on
// non-/mcp routes when Authorization is absent, OwnerAuth is configured, AND the
// armari_session cookie is present) or a remote PAT/OAuth Bearer token via Remote.Tokens.
// Unauthenticated requests without a session cookie fall through to Bearer auth so
// cross-origin AllowedOrigins clients receive 401 + WWW-Authenticate (M-I-25).
func (h *apiHandler) authenticateRemote(r *http.Request, route authRoute) (authResult, error) {
	rc := h.cfg.Remote
	hasBearer := strings.TrimSpace(r.Header.Get("Authorization")) != ""
	var (
		res authn.AuthResult
		err error
	)
	if route != authRouteMCP && !hasBearer && rc.OwnerAuth != nil && hasOwnerSessionCookie(r, rc.OwnerAuth.SessionCookieName()) {
		sessionRes, sessErr := h.authenticateOwnerSessionCookie(r)
		if sessErr != nil {
			return authResult{}, sessErr
		}
		sessionRes.Caller.Transport = op.TransportHTTP
		if strings.TrimSpace(sessionRes.Caller.LibraryID) == "" {
			return authResult{}, errs.New(errs.CodeUnauthenticated, "missing bound library on remote session")
		}
		return sessionRes, nil
	}

	transport := op.TransportHTTP
	expectedResource := rc.PublicURL
	switch route {
	case authRouteMCP:
		transport = op.TransportMCPHTTP
		expectedResource = rc.PublicURL + "/mcp"
	case authRouteAPI, authRouteEvents, authRouteAttachment:
		expectedResource = rc.PublicURL + "/api/v1"
	}

	if rc.MultiLibrary {
		res, err = rc.Tokens.AuthenticateAnyBoundBearer(
			r.Context(),
			r.Header.Get("Authorization"),
			expectedResource,
			transport,
			authn.ClientIP(r, rc.TrustedProxies),
		)
	} else {
		res, err = rc.Tokens.AuthenticateBearer(
			r.Context(),
			r.Header.Get("Authorization"),
			rc.LibraryID,
			expectedResource,
			transport,
			authn.ClientIP(r, rc.TrustedProxies),
		)
	}
	if err != nil {
		return authResult{}, err
	}
	res.Caller.Transport = transport
	if strings.TrimSpace(res.Caller.LibraryID) == "" {
		if res.Release != nil {
			res.Release()
		}
		return authResult{}, errs.New(errs.CodeUnauthenticated, "missing bound library on remote token")
	}
	return authResult{
		Caller:  res.Caller,
		TokenID: res.Token.ID,
		Context: res.Context,
		Release: res.Release,
	}, nil
}

// remoteHostAndProxyCheck enforces exact Host allowlisting (failing closed when
// AllowedHosts is empty unless DisableHostCheck is set) and TrustedProxies peer
// IP verification (M-R-02, M-R-03).
func (h *apiHandler) remoteHostAndProxyCheck(r *http.Request) *errs.Error {
	rc := h.cfg.Remote
	if !h.cfg.DisableHostCheck {
		if len(rc.AllowedHosts) == 0 {
			return errs.New(errs.CodePolicyDenied, "remote Host allowlist is not configured")
		}
		got := strings.ToLower(strings.TrimSpace(r.Host))
		matched := false
		for _, allowed := range rc.AllowedHosts {
			if strings.EqualFold(got, strings.TrimSpace(allowed)) {
				matched = true
				break
			}
		}
		if !matched {
			return errs.New(errs.CodePolicyDenied, "Host header is not in remote allowlist")
		}
	}
	if len(rc.TrustedProxies) > 0 {
		peer := authn.PeerIP(r)
		addr, err := netip.ParseAddr(peer)
		if err != nil || !prefixMatch(rc.TrustedProxies, addr) {
			return errs.New(errs.CodePolicyDenied, "remote peer is not in trustedProxies")
		}
	}
	return nil
}

func hasOwnerSessionCookie(r *http.Request, name string) bool {
	if r == nil {
		return false
	}
	c, err := r.Cookie(name)
	return err == nil && strings.TrimSpace(c.Value) != ""
}

func prefixMatch(prefixes []netip.Prefix, addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (h *apiHandler) resourceMetadataURLFor(r *http.Request) string {
	if h.cfg.Remote == nil || h.cfg.Remote.PublicURL == "" {
		return ""
	}
	base := h.cfg.Remote.PublicURL
	if r != nil && r.URL.Path == "/mcp" {
		return base + "/.well-known/oauth-protected-resource/mcp"
	}
	return base + "/.well-known/oauth-protected-resource"
}

// authenticateOwnerSessionCookie authenticates same-origin Web UI requests to
// non-/mcp /api/v1/* routes using the HttpOnly armari_session cookie plus strict
// CSRF checks (http.NewCrossOriginProtection + Sec-Fetch-Site + Origin; M-R-25).
func (h *apiHandler) authenticateOwnerSessionCookie(r *http.Request) (authResult, error) {
	rc := h.cfg.Remote
	if err := rc.OwnerAuth.CheckCSRF(r, true); err != nil {
		return authResult{}, err
	}
	sess, sessHash, err := rc.OwnerAuth.AuthenticateSession(r)
	if err != nil {
		return authResult{}, err
	}
	reqLib, merr := extractRequestedLibrary(r)
	if merr != nil {
		return authResult{}, merr
	}
	libID := strings.TrimSpace(rc.LibraryID)
	if dev := rc.OwnerAuth.Device(); dev != nil {
		libs, lerr := dev.ListLibraries(r.Context())
		if lerr != nil {
			return authResult{}, errs.New(errs.CodePolicyDenied, "bound library is not available for remote access")
		}
		var chosen device.LibraryBinding
		if reqLib != "" {
			if !rc.MultiLibrary {
				for _, b := range libs {
					if b.ID == libID || b.Name == libID {
						chosen = b
						break
					}
				}
				if chosen.ID == "" || (reqLib != chosen.ID && reqLib != chosen.Name) {
					return authResult{}, errs.New(errs.CodeForbidden, "library selector override is not allowed")
				}
			} else {
				for _, b := range libs {
					if b.ID == reqLib || b.Name == reqLib {
						chosen = b
						break
					}
				}
				if chosen.ID == "" {
					return authResult{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q is not bound on this device", reqLib))
				}
			}
		} else if libID != "" {
			for _, b := range libs {
				if b.ID == libID || b.Name == libID {
					chosen = b
					break
				}
			}
		} else if rc.MultiLibrary {
			var online []device.LibraryBinding
			for _, b := range libs {
				if b.Name == "default" && b.NetworkMode != device.NetworkOffline {
					chosen = b
					break
				}
				if b.NetworkMode != device.NetworkOffline {
					online = append(online, b)
				}
			}
			if chosen.ID == "" && len(online) == 1 {
				chosen = online[0]
			}
		}
		if chosen.ID == "" || chosen.NetworkMode == device.NetworkOffline {
			return authResult{}, errs.New(errs.CodePolicyDenied, "remote access is disabled while library network mode is offline")
		}
		libID = chosen.ID
	} else if reqLib != "" && reqLib != libID {
		if !rc.MultiLibrary {
			return authResult{}, errs.New(errs.CodeForbidden, "library selector override is not allowed")
		}
		libID = reqLib
	}
	if libID == "" {
		return authResult{}, errs.New(errs.CodePolicyDenied, "bound library is not configured for remote session")
	}
	derivedCtx, untrack := rc.OwnerAuth.Revocations().Track(r.Context(), authn.TrackBinding{
		LibraryID:   libID,
		PasskeyID:   sess.PasskeyID,
		SessionHash: sessHash,
	})
	allowedScopes := rc.Tokens.Policy().EffectiveScopes(rc.Tokens.Policy().AllowedScopes())
	return authResult{
		Caller: op.Caller{
			Transport:    op.TransportHTTP,
			Locality:     op.LocalityRemote,
			LibraryID:    libID,
			Principal:    "owner-session:" + sess.ID,
			ClientID:     "web-ui",
			Scopes:       allowedScopes,
			Host:         op.HostCapabilities{Paths: false, ReadLocalFiles: false, Dialogs: false},
			AllowPrivate: false,
			AllowTrash:   false,
		},
		TokenID:      sess.ID,
		OwnerSession: true,
		Context:      derivedCtx,
		Release:      untrack,
	}, nil
}

// writeOpError writes an *errs.Error response with strict M-I-25
// 401/403 WWW-Authenticate challenge semantics and 429 Retry-After headers.
func (h *apiHandler) writeOpError(w http.ResponseWriter, r *http.Request, err error) {
	e := errs.FromError(err)
	status, challenge := errs.HTTPStatus(e)
	if e.Code == errs.CodeRateLimited {
		secs := 1
		if v, ok := e.Details["retryAfter"].(int); ok && v > 0 {
			secs = v
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	if challenge {
		var params []string
		if e.Code == errs.CodeInsufficientScope {
			params = append(params, `error="insufficient_scope"`)
			if reqScope, ok := e.Details["requiredScope"].(string); ok && reqScope != "" {
				params = append(params, fmt.Sprintf("scope=%q", reqScope))
			}
		}
		if metaURL := h.resourceMetadataURLFor(r); metaURL != "" {
			params = append(params, fmt.Sprintf("resource_metadata=%q", metaURL))
		}
		if len(params) > 0 {
			w.Header().Set("WWW-Authenticate", "Bearer "+strings.Join(params, ", "))
		} else {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
	}
	writeCamelJSON(w, status, map[string]any{
		"error": e,
	})
}

func (h *apiHandler) wrapRemoteMCP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		authRes, hasAuth := authResultFromContext(r.Context())
		auditOpName := "mcp"

		if reqLib, merr := extractRequestedLibrary(r); merr != nil {
			e := errs.FromError(merr)
			if hasAuth {
				h.recordAudit(r.Context(), authRes, auditOpName, string(e.Code), time.Since(start), "")
			}
			h.writeOpError(w, r, e)
			return
		} else if reqLib != "" && hasAuth && authRes.Caller.IsRemote() {
			forbErr := errs.New(errs.CodeForbidden, "library selector override is not allowed for remote callers")
			h.recordAudit(r.Context(), authRes, auditOpName, string(forbErr.Code), time.Since(start), "")
			h.writeOpError(w, r, forbErr)
			return
		}

		// Enforce fixed request size limit on /mcp (M-R-26) and parse the JSON-RPC
		// body as the single source of truth (never trusting spoofable headers).
		if r.Method == http.MethodPost && r.Body != nil {
			body, err := io.ReadAll(io.LimitReader(r.Body, h.cfg.MaxBodyBytes+1))
			if err != nil {
				h.writeOpError(w, r, errs.Wrap(errs.CodeInvalidArgument, "read MCP request body", err))
				return
			}
			if int64(len(body)) > h.cfg.MaxBodyBytes {
				h.writeOpError(w, r, errs.New(errs.CodeRateLimited, "request body exceeds size limit").WithDetail("retryAfter", 1))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))

			toolNames, primaryMethod, parseErr := extractMCPJSONRPCToolCalls(body)
			if parseErr != nil {
				e := errs.FromError(parseErr)
				if hasAuth {
					h.recordAudit(r.Context(), authRes, "mcp.invalid", string(e.Code), time.Since(start), "")
				}
				h.writeOpError(w, r, e)
				return
			}
			if len(toolNames) > 0 {
				auditOpName = "mcp." + toolNames[0]
			} else if primaryMethod != "" {
				auditOpName = "mcp." + primaryMethod
			}

			// Pre-dispatch MCP scope & policy gate across single or batched calls so
			// remote OAuth clients receive HTTP 403 + WWW-Authenticate insufficient_scope
			// for step-up authorization (§22.7) and 403 policyDenied (without challenge)
			// for policy blocks (M-I-25).
			if hasAuth && authRes.Caller.IsRemote() {
				for _, toolName := range toolNames {
					if gateErr := h.checkRemoteMCPToolGate(toolName, authRes.Caller); gateErr != nil {
						h.recordAudit(r.Context(), authRes, "mcp."+toolName, string(errs.FromError(gateErr).Code), time.Since(start), "")
						h.writeOpError(w, r, gateErr)
						return
					}
				}
			}
		}

		// Buffer up to MaxResponseBytes+1 before committing headers so oversized
		// responses cleanly return 429 + Retry-After instead of truncated 200 OK.
		if h.cfg.MaxResponseBytes > 0 {
			bufW := newBufferedResponseWriter(h.cfg.MaxResponseBytes)
			next.ServeHTTP(bufW, r)
			if bufW.exceeded {
				sizeErr := errs.New(errs.CodeRateLimited, "response exceeds server size limit").WithDetail("retryAfter", 1)
				if hasAuth {
					h.recordAudit(r.Context(), authRes, auditOpName, string(sizeErr.Code), time.Since(start), "")
				}
				h.writeOpError(w, r, sizeErr)
				return
			}
			bufW.flushTo(w)
			if hasAuth {
				outcome := "ok"
				if bufW.status >= 400 {
					outcome = strconv.Itoa(bufW.status)
				}
				h.recordAudit(r.Context(), authRes, auditOpName, outcome, time.Since(start), "")
			}
			return
		}

		recW := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recW, r)
		if hasAuth {
			outcome := "ok"
			if recW.status >= 400 {
				outcome = strconv.Itoa(recW.status)
			}
			h.recordAudit(r.Context(), authRes, auditOpName, outcome, time.Since(start), "")
		}
	})
}

// extractMCPJSONRPCToolCalls strictly parses a single JSON-RPC object or non-empty
// JSON-RPC batch array using encoding/json/v2 (rejecting invalid syntax, trailing
// data, and duplicate object member names at any nesting depth) so parser
// differentials with encoding/json v1 can never bypass the MCP tool gate.
func extractMCPJSONRPCToolCalls(body []byte) (toolNames []string, primaryMethod string, err error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, "", errs.New(errs.CodeInvalidArgument, "MCP JSON-RPC request body is required")
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return nil, "", errs.New(errs.CodeInvalidArgument, "MCP JSON-RPC request body must be a JSON object or batch array")
	}
	// Validate the entire JSON payload strictly with encoding/json/v2 so duplicate
	// keys at any depth (top-level, params, arguments, or batch elements) fail closed.
	var strictCheck any
	if err := json.Unmarshal(trimmed, &strictCheck); err != nil {
		return nil, "", errs.Wrap(errs.CodeInvalidArgument, "invalid MCP JSON-RPC request body", err)
	}

	type rpcMsg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if trimmed[0] == '[' {
		var batch []rpcMsg
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return nil, "", errs.Wrap(errs.CodeInvalidArgument, "invalid MCP JSON-RPC batch body", err)
		}
		if len(batch) == 0 {
			return nil, "", errs.New(errs.CodeInvalidArgument, "empty MCP JSON-RPC batch array")
		}
		for _, m := range batch {
			if primaryMethod == "" && m.Method != "" {
				primaryMethod = strings.TrimSpace(m.Method)
			}
			if m.Method == "tools/call" {
				if name := strings.TrimSpace(m.Params.Name); name != "" {
					toolNames = append(toolNames, name)
				}
			}
		}
		return toolNames, primaryMethod, nil
	}
	var single rpcMsg
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return nil, "", errs.Wrap(errs.CodeInvalidArgument, "invalid MCP JSON-RPC request body", err)
	}
	primaryMethod = strings.TrimSpace(single.Method)
	if single.Method == "tools/call" {
		if name := strings.TrimSpace(single.Params.Name); name != "" {
			toolNames = append(toolNames, name)
		}
	}
	return toolNames, primaryMethod, nil
}

func (h *apiHandler) checkRemoteMCPToolGate(toolName string, caller op.Caller) error {
	var target *op.Operation
	for _, entry := range h.cfg.Registry.List() {
		if entry.Spec.MCPTool == toolName {
			target = entry
			break
		}
	}
	if target == nil {
		return nil
	}
	var toggles map[string]bool
	if h.cfg.Remote != nil && h.cfg.Remote.MCPToolToggles != nil {
		toggles = h.cfg.Remote.MCPToolToggles()
	}
	if err := op.CheckMCPToolPolicy(target.Spec, toggles, caller); err != nil {
		return err
	}
	return h.checkRemoteScopes(target.Spec, caller)
}

// checkRemoteScopes enforces M-I-25 consistently across /api/v1/ops/* and /mcp:
//   - scopes disabled by server remote policy -> 403 policyDenied (NO WWW-Authenticate)
//   - scopes permitted by server policy but missing from caller -> 403 insufficientScope (WITH WWW-Authenticate)
func (h *apiHandler) checkRemoteScopes(spec op.Spec, caller op.Caller) error {
	needed := op.EffectiveScopes(spec)
	var missing []string
	for _, sc := range needed {
		if !h.isRemoteScopeAllowed(string(sc)) {
			return errs.New(errs.CodePolicyDenied, fmt.Sprintf("scope %q is disabled on remote surface", sc))
		}
		if !caller.HasScope(sc) {
			missing = append(missing, string(sc))
		}
	}
	if len(missing) > 0 {
		allReq := make([]string, 0, len(needed))
		for _, sc := range needed {
			allReq = append(allReq, string(sc))
		}
		return errs.New(errs.CodeInsufficientScope, fmt.Sprintf("missing required scope %q", strings.Join(missing, " "))).
			WithDetail("requiredScope", strings.Join(allReq, " "))
	}
	return nil
}

func (h *apiHandler) isRemoteScopeAllowed(scope string) bool {
	if h.cfg.Remote != nil && h.cfg.Remote.Tokens != nil {
		return h.cfg.Remote.Tokens.Policy().AllowsScope(scope)
	}
	return scope == string(op.ScopeRead) || scope == string(op.ScopeContent)
}

func (h *apiHandler) recordAudit(ctx context.Context, authRes authResult, opName, outcomeCode string, dur time.Duration, reqID string) {
	if h.cfg.AuditRecorder == nil {
		return
	}
	h.cfg.AuditRecorder(ctx, authn.AuditEvent{
		LibraryID:   authRes.Caller.LibraryID,
		Subject:     authRes.Caller.Principal,
		TokenID:     authRes.TokenID,
		ClientID:    authRes.Caller.ClientID,
		OpName:      opName,
		OutcomeCode: outcomeCode,
		Duration:    dur,
		RequestID:   reqID,
	})
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(p []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(p)
}

func (w *statusCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// bufferedResponseWriter buffers a response up to maxBytes before writing headers
// to the underlying ResponseWriter so oversized responses cleanly return 429.
type bufferedResponseWriter struct {
	header   http.Header
	buf      bytes.Buffer
	status   int
	maxBytes int64
	exceeded bool
}

func newBufferedResponseWriter(maxBytes int64) *bufferedResponseWriter {
	return &bufferedResponseWriter{
		header:   make(http.Header),
		status:   http.StatusOK,
		maxBytes: maxBytes,
	}
}

func (w *bufferedResponseWriter) Header() http.Header {
	return w.header
}

func (w *bufferedResponseWriter) WriteHeader(code int) {
	w.status = code
}

func (w *bufferedResponseWriter) Write(p []byte) (int, error) {
	if w.exceeded {
		return 0, io.ErrShortWrite
	}
	if w.maxBytes > 0 && int64(w.buf.Len())+int64(len(p)) > w.maxBytes {
		w.exceeded = true
		return 0, io.ErrShortWrite
	}
	return w.buf.Write(p)
}

func (w *bufferedResponseWriter) Flush() {}

func (w *bufferedResponseWriter) flushTo(dst http.ResponseWriter) {
	dstHdr := dst.Header()
	for k, vals := range w.header {
		cp := make([]string, len(vals))
		copy(cp, vals)
		dstHdr[k] = cp
	}
	dst.WriteHeader(w.status)
	_, _ = dst.Write(w.buf.Bytes())
}

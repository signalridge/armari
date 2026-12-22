package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/netutil"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/sysfonts"
	"github.com/signalridge/armari/internal/transport/authn"
)

// PDFResolver resolves an attachment ID for an authenticated HTTP caller to a
// validated PDF target for Range serving (spec.md §7.1, M-H-09).
type PDFResolver interface {
	ResolvePDF(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error)
}

// DownloadResolver resolves an attachment ID for an authenticated HTTP caller
// to a hash-verified attachment target for authorized download (M-P-20).
type DownloadResolver interface {
	ResolveDownload(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.DownloadAttachment, error)
}

const (
	defaultMaxBodyBytes  int64 = 16 << 20 // 16 MiB
	defaultSSEKeepAlive        = 15 * time.Second
	defaultSSERingBuffer       = 64
)

// Config configures the local or remote HTTP API and SSE server.
type Config struct {
	// Registry supplies registered operations metadata and fallback invocation. Required.
	Registry *op.Registry

	// OpInvoker optionally overrides operation dispatch (e.g. for multi-library
	// routing inside the resident daemon). Defaults to Registry.Invoke.
	OpInvoker func(ctx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error)

	// Bus supplies in-process domain generation notifications for SSE /api/v1/events.
	// Optional; when nil, /api/v1/events returns CodeUnavailable.
	Bus *event.Bus

	// Addr is the listen address for NewServer (e.g. "127.0.0.1:43115" or "127.0.0.1:0").
	Addr string

	// Token is a static Bearer token used when TokenProvider is nil.
	// An empty effective token rejects all authenticated requests (401).
	Token string

	// TokenProvider dynamically resolves the active Bearer token (e.g. from config
	// mcp.http_token + secret store) on each request so rotations take effect live.
	TokenProvider func(ctx context.Context) (string, error)

	// MCPToken and MCPTokenProvider authenticate ONLY the local /mcp endpoint.
	// Credentials that match MCPToken (and not Owner Token) are denied access to
	// /api/v1/ops and /api/v1/events with 403 forbidden (spec.md §11.2, §22.1).
	MCPToken         string
	MCPTokenProvider func(ctx context.Context) (string, error)

	// AllowedOrigins lists static browser Origin values permitted alongside
	// non-browser local clients (which omit Origin).
	AllowedOrigins []string

	// AllowedOriginsProvider dynamically returns permitted browser origins.
	AllowedOriginsProvider func() []string

	// DisableHostCheck skips loopback Host validation (only for in-memory/httptest tests).
	DisableHostCheck bool

	// CallerBuilder constructs the op.Caller for an authenticated HTTP request.
	// Defaults to a local owner HTTP caller with all local scopes and host paths.
	CallerBuilder func(r *http.Request) (op.Caller, error)

	// ReadyCheck evaluates /readyz readiness. When nil, /readyz reports ready=true.
	ReadyCheck func(ctx context.Context) error

	// Admit optionally hooks into daemon activity accounting, drain rejection,
	// and shutdown context cancellation across all non-probe routes.
	Admit func(ctx context.Context) (reqCtx context.Context, done func(), ok bool)

	// MCPHandler optionally serves Streamable HTTP MCP at /mcp behind the same
	// Host, Origin, and Bearer token middleware.
	MCPHandler http.Handler

	// PDFResolver resolves attachment IDs for Range-enabled GET/HEAD at
	// /api/v1/attachments/{id}/pdf. When nil, PDF attachment downloads return 404.
	PDFResolver PDFResolver

	// DownloadResolver resolves attachment IDs for hash-verified authorized
	// GET/HEAD downloads at /api/v1/attachments/{id}/download.
	DownloadResolver DownloadResolver

	// AnnotatedPDFExporter optionally serves annotated PDF copies at
	// /api/v1/attachments/{id}/annotated-pdf. When nil, DownloadResolver is
	// checked for pdfserve.AnnotatedPDFExporter support.
	AnnotatedPDFExporter pdfserve.AnnotatedPDFExporter

	// PDFConfig configures DataDir containment and optional JSONL tracing for
	// /api/v1/attachments/{id}/pdf and /download.
	PDFConfig pdfserve.Config

	// FontHandler optionally serves fallback system fonts at /api/v1/fonts/*.
	// When nil, defaults to sysfonts.NewHandler(sysfonts.Config{}).
	FontHandler http.Handler

	// MaxBodyBytes caps request body bytes for op invocations (default 16 MiB).
	MaxBodyBytes int64

	// MaxResponseBytes optionally caps response payload bytes on op invocations
	// and /mcp calls (M-R-26). 0 disables the response cap.
	MaxResponseBytes int64

	// SSEKeepAlive sets the SSE comment keepalive interval (default 15s; <0 disables).
	SSEKeepAlive time.Duration

	// Remote switches the handler from local loopback mode to remote mode (§22.1–22.6).
	// When non-nil, local static tokens are disabled and all required remote settings
	// (Tokens, LibraryID unless MultiLibrary, and AllowedHosts or PublicURL) are
	// validated fail-closed during NewHandler construction.
	Remote *RemoteConfig

	// AuditRecorder records privacy-safe operational audit entries (M-R-24).
	AuditRecorder func(ctx context.Context, ev authn.AuditEvent)

	// Logger receives server diagnostics.
	Logger *slog.Logger
}

// NewConfigTokenProvider returns a TokenProvider that resolves mcp.http_token
// from cfgMgr using resolver on every check so token rotations apply live.
// When mcp.http_token is unset in config.toml, it falls back to the default
// secret store slot (secret.SlotMCPHTTPToken), matching resolveServiceSecret.
func NewConfigTokenProvider(cfgMgr *config.Manager, resolver config.SecretResolver) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if cfgMgr == nil {
			return "", nil
		}
		snap := cfgMgr.Snapshot()
		if snap.Config.MCP.HTTPToken.IsZero() {
			if resolver == nil {
				return "", nil
			}
			tok, err := config.ResolveSecret(ctx, resolver, config.SecretRef{Store: secret.SlotMCPHTTPToken})
			if err != nil {
				if errors.Is(err, secret.ErrNotFound) {
					return "", nil
				}
				return "", err
			}
			return strings.TrimSpace(tok), nil
		}
		if resolver == nil {
			return "", errs.New(errs.CodeUnavailable, "secret resolver is not configured")
		}
		tok, err := config.ResolveSecret(ctx, resolver, snap.Config.MCP.HTTPToken)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(tok), nil
	}
}

// NewConfigOriginsProvider returns an AllowedOriginsProvider reading mcp.allowed_origins.
func NewConfigOriginsProvider(cfgMgr *config.Manager) func() []string {
	return func() []string {
		if cfgMgr == nil {
			return nil
		}
		return cfgMgr.Snapshot().Config.MCP.AllowedOrigins
	}
}

// Server serves armari's HTTP API, SSE event stream, and optional /mcp (and in
// remote mode, OAuth/WebAuthn/WebUI) endpoints over a bound TCP/TLS listener.
type Server struct {
	cfg        Config
	handler    http.Handler
	listener   net.Listener
	httpServer *http.Server
	cancelBase context.CancelFunc
	sseStopCh  chan struct{}
	sseOnce    sync.Once

	mu      sync.Mutex
	started bool
	closed  bool
}

func newBoundServer(cfg Config, ln net.Listener, sseStopCh chan struct{}, handler http.Handler) *Server {
	baseCtx, cancelBase := context.WithCancel(context.Background())
	var errorLog *log.Logger
	if cfg.Logger != nil {
		errorLog = slog.NewLogLogger(cfg.Logger.Handler(), slog.LevelError)
	}
	return &Server{
		cfg:        cfg,
		handler:    handler,
		listener:   ln,
		cancelBase: cancelBase,
		sseStopCh:  sseStopCh,
		httpServer: &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			BaseContext: func(net.Listener) context.Context {
				return baseCtx
			},
			ErrorLog: errorLog,
		},
	}
}

// NewHandler constructs an http.Handler for the HTTP API without binding a socket.
func NewHandler(cfg Config) (http.Handler, error) {
	return newHandlerWithSSEStop(cfg, nil)
}

func newHandlerWithSSEStop(cfg Config, sseStopCh <-chan struct{}) (http.Handler, error) {
	if cfg.Registry == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "httpapi: op registry is required")
	}
	if cfg.OpInvoker == nil {
		cfg.OpInvoker = cfg.Registry.Invoke
	}
	if cfg.Remote != nil {
		rc := *cfg.Remote
		rc.LibraryID = strings.TrimSpace(rc.LibraryID)
		rc.PublicURL = strings.TrimRight(strings.TrimSpace(rc.PublicURL), "/")
		if rc.Tokens == nil {
			return nil, errs.New(errs.CodeInvalidArgument, "httpapi: remote token manager is required")
		}
		if !rc.MultiLibrary && rc.LibraryID == "" {
			return nil, errs.New(errs.CodeInvalidArgument, "httpapi: remote library ID is required")
		}
		if rc.PublicURL == "" && rc.OwnerAuth != nil {
			rc.PublicURL = rc.OwnerAuth.PublicOrigin()
		}
		if normOrigin, ok := normalizeCORSOrigin(rc.PublicURL); ok {
			cfg.AllowedOrigins = append(append([]string(nil), cfg.AllowedOrigins...), normOrigin)
			if len(rc.AllowedHosts) == 0 {
				if u, err := url.Parse(normOrigin); err == nil && u.Host != "" {
					rc.AllowedHosts = []string{u.Host}
				}
			}
		}
		if !cfg.DisableHostCheck && len(rc.AllowedHosts) == 0 {
			return nil, errs.New(errs.CodeInvalidArgument, "httpapi: remote AllowedHosts or PublicURL is required")
		}
		if cfg.MaxBodyBytes <= 0 {
			cfg.MaxBodyBytes = authn.DefaultMaxRequestBytes
		}
		if cfg.MaxResponseBytes <= 0 {
			cfg.MaxResponseBytes = authn.DefaultMaxResponseBytes
		}
		cfg.Remote = &rc
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxBodyBytes
	}
	if cfg.SSEKeepAlive == 0 {
		cfg.SSEKeepAlive = defaultSSEKeepAlive
	}
	if cfg.FontHandler == nil {
		cfg.FontHandler = sysfonts.NewHandler(sysfonts.Config{})
	}
	h := &apiHandler{cfg: cfg, sseStopCh: sseStopCh}
	return h.routes(), nil
}

// NewServer binds cfg.Addr (which must be a loopback address) and prepares the HTTP server.
func NewServer(cfg Config) (*Server, error) {
	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(config.DefaultMCPHTTPPort))
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("httpapi: invalid listen addr %q: %w", addr, err)
	}
	if !netutil.IsLoopbackHost(host) {
		return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("httpapi: local listen host %q must be loopback", host))
	}

	sseStopCh := make(chan struct{})
	handler, err := newHandlerWithSSEStop(cfg, sseStopCh)
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("listen HTTP endpoint %s: %v", addr, err), err)
	}

	return newBoundServer(cfg, ln, sseStopCh, handler), nil
}

// Start begins serving HTTP requests in a background goroutine.
func (s *Server) Start() {
	s.mu.Lock()
	if s.started || s.closed {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()

	go func() {
		err := s.httpServer.Serve(s.listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && s.cfg.Logger != nil {
			s.cfg.Logger.Error("httpapi server stopped", "err", err)
		}
	}()
}

// CloseSSE terminates any active SSE /api/v1/events subscriptions without
// waiting for Close, allowing /readyz 503 linger during daemon drain.
func (s *Server) CloseSSE() {
	if s == nil || s.sseStopCh == nil {
		return
	}
	s.sseOnce.Do(func() {
		close(s.sseStopCh)
	})
}

// Close gracefully shuts down the HTTP server after closing open SSE streams,
// closing an unstarted listener cleanly and cancelling base contexts if ctx expires.
func (s *Server) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.CloseSSE()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	wasStarted := s.started
	s.mu.Unlock()

	if !wasStarted {
		if s.cancelBase != nil {
			s.cancelBase()
		}
		if s.listener != nil {
			return s.listener.Close()
		}
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	err := s.httpServer.Shutdown(ctx)
	if err != nil && s.cancelBase != nil {
		s.cancelBase()
		_ = s.httpServer.Close()
	} else if s.cancelBase != nil {
		s.cancelBase()
	}
	return err
}

// Addr returns the bound TCP address.
func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// URL returns the base HTTP URL for this server.
func (s *Server) URL() string {
	return "http://" + s.Addr()
}

// Handler returns the HTTP handler used by Server.
func (s *Server) Handler() http.Handler {
	return s.handler
}

type apiHandler struct {
	cfg       Config
	sseStopCh <-chan struct{}
}

func (h *apiHandler) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.handleHealthz)
	mux.HandleFunc("GET /readyz", h.handleReadyz)

	protected := http.NewServeMux()
	protected.HandleFunc("GET /api/v1/ops", h.handleListOps)
	protected.HandleFunc("POST /api/v1/ops/{name}", h.handleInvokeOp)
	protected.HandleFunc("GET /api/v1/events", h.handleEvents)
	protected.Handle("GET /api/v1/fonts/{path...}", http.StripPrefix("/api/v1/fonts", h.cfg.FontHandler))
	protected.Handle("HEAD /api/v1/fonts/{path...}", http.StripPrefix("/api/v1/fonts", h.cfg.FontHandler))
	protected.HandleFunc("GET /api/v1/attachments/{id}/pdf", h.handleAttachmentPDF)
	protected.HandleFunc("HEAD /api/v1/attachments/{id}/pdf", h.handleAttachmentPDF)
	protected.HandleFunc("GET /api/v1/attachments/{id}/download", h.handleAttachmentDownload)
	protected.HandleFunc("HEAD /api/v1/attachments/{id}/download", h.handleAttachmentDownload)
	protected.HandleFunc("GET /api/v1/attachments/{id}/annotated-pdf", h.handleAttachmentAnnotatedPDF)
	protected.HandleFunc("HEAD /api/v1/attachments/{id}/annotated-pdf", h.handleAttachmentAnnotatedPDF)
	if h.cfg.MCPHandler != nil {
		protected.Handle("/mcp", h.wrapRemoteMCP(h.cfg.MCPHandler))
	}

	if h.cfg.Remote != nil {
		remoteRoot := http.NewServeMux()
		if h.cfg.Remote.PublicMux != nil {
			h.cfg.Remote.PublicMux(remoteRoot)
		}
		if h.cfg.Remote.WebUIEnabled {
			webUIHandler := h.newWebUIHandler(h.cfg.Remote.WebUIFS)
			remoteRoot.HandleFunc("GET /ui", h.handleWebUIRedirect)
			remoteRoot.Handle("GET /ui/", webUIHandler)
			remoteRoot.Handle("HEAD /ui/", webUIHandler)
		}
		remoteRoot.Handle("/", h.authMiddleware(protected))
		admittedRemote := h.wrapAdmit(remoteRoot)
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := h.remoteHostAndProxyCheck(r); err != nil {
				h.writeOpError(w, r, err)
				return
			}
			admittedRemote.ServeHTTP(w, r)
		}))
		return mux
	}

	mux.Handle("/", h.wrapAdmit(h.authMiddleware(protected)))
	return mux
}

func (h *apiHandler) wrapAdmit(next http.Handler) http.Handler {
	if h.cfg.Admit == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCtx, done, ok := h.cfg.Admit(r.Context())
		if !ok {
			h.writeOpError(w, r, errs.New(errs.CodeUnavailable, "daemon is shutting down"))
			return
		}
		if done != nil {
			defer done()
		}
		if reqCtx != nil && reqCtx != r.Context() {
			r = r.WithContext(reqCtx)
		}
		next.ServeHTTP(w, r)
	})
}

func (h *apiHandler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeCamelJSON(w, http.StatusOK, map[string]any{
		"alive":  true,
		"status": "ok",
	})
}

func (h *apiHandler) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if h.cfg.ReadyCheck != nil {
		if err := h.cfg.ReadyCheck(r.Context()); err != nil {
			writeCamelJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ready":  false,
				"reason": err.Error(),
			})
			return
		}
	}
	writeCamelJSON(w, http.StatusOK, map[string]any{
		"ready": true,
	})
}

type opListEntry struct {
	Name                    string             `json:"name"`
	Description             string             `json:"description,omitzero"`
	Effect                  op.Effect          `json:"effect"`
	Destructive             bool               `json:"destructive,omitzero"`
	DryRun                  bool               `json:"dryRun,omitzero"`
	LongRunning             bool               `json:"longRunning,omitzero"`
	RequiresDesktopRevision bool               `json:"requiresDesktopRevision,omitzero"`
	InputSchema             *jsonschema.Schema `json:"inputSchema"`
	OutputSchema            *jsonschema.Schema `json:"outputSchema"`
}

func (h *apiHandler) handleListOps(w http.ResponseWriter, r *http.Request) {
	caller, err := h.buildCaller(r)
	if err != nil {
		h.writeOpError(w, r, errs.FromError(err))
		return
	}
	ops := h.cfg.Registry.List()
	available := make([]opListEntry, 0, len(ops))
	for _, entry := range ops {
		if !isHTTPAllowedForCaller(entry.Spec, caller) {
			continue
		}
		available = append(available, opListEntry{
			Name:                    entry.Spec.Name,
			Description:             entry.Spec.Description,
			Effect:                  entry.Spec.Effect,
			Destructive:             entry.Spec.Destructive,
			DryRun:                  entry.Spec.DryRun,
			LongRunning:             entry.Spec.LongRunning,
			RequiresDesktopRevision: entry.Spec.RequiresDesktopRevision,
			InputSchema:             entry.InputSchema(),
			OutputSchema:            entry.OutputSchema(),
		})
	}
	writeCamelJSON(w, http.StatusOK, map[string]any{
		"operations": available,
	})
}

func isHTTPAllowedForCaller(spec op.Spec, caller op.Caller) bool {
	switch spec.Surfaces.HTTP.Mode {
	case op.SurfaceOff:
		return false
	case op.SurfaceLocalOnly:
		if caller.IsRemote() {
			return false
		}
	case op.SurfaceOn:
	default:
		return false
	}
	if len(caller.Scopes) > 0 || caller.IsRemote() || caller.Transport == op.TransportHTTP {
		for _, s := range op.EffectiveScopes(spec) {
			if !caller.HasScope(s) {
				return false
			}
		}
	}
	return true
}

func (h *apiHandler) resolveRequestCaller(r *http.Request) (op.Caller, error) {
	caller, err := h.buildCaller(r)
	if err != nil {
		return op.Caller{}, errs.FromError(err)
	}
	if caller.IsRemote() && strings.TrimSpace(caller.LibraryID) == "" {
		return op.Caller{}, errs.New(errs.CodeUnauthenticated, "missing bound library for remote caller")
	}
	reqLib, merr := extractRequestedLibrary(r)
	if merr != nil {
		return op.Caller{}, merr
	}
	if reqLib != "" {
		if authRes, ok := authResultFromContext(r.Context()); ok && authRes.OwnerSession {
			// authenticateOwnerSessionCookie already validated reqLib against
			// online library bindings and resolved caller.LibraryID.
			return caller, nil
		}
		if caller.IsRemote() {
			return op.Caller{}, errs.New(errs.CodeForbidden, "library selector override is not allowed for remote callers")
		}
		caller.LibraryID = reqLib
	}
	return caller, nil
}

func (h *apiHandler) handleInvokeOp(w http.ResponseWriter, r *http.Request) {
	opName := strings.TrimSpace(r.PathValue("name"))
	if opName == "" || strings.Contains(opName, "/") {
		h.writeOpError(w, r, errs.New(errs.CodeInvalidArgument, "invalid operation name"))
		return
	}

	caller, err := h.resolveRequestCaller(r)
	if err != nil {
		h.writeOpError(w, r, errs.FromError(err))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, h.cfg.MaxBodyBytes+1))
	if err != nil {
		h.writeOpError(w, r, errs.Wrap(errs.CodeInvalidArgument, "read request body", err))
		return
	}
	if int64(len(body)) > h.cfg.MaxBodyBytes {
		if h.cfg.Remote != nil {
			h.writeOpError(w, r, errs.New(errs.CodeRateLimited, "request body exceeds size limit").WithDetail("retryAfter", 1))
			return
		}
		h.writeOpError(w, r, errs.New(errs.CodeInvalidArgument, "request body exceeds size limit"))
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	} else if !jsontext.Value(body).IsValid() {
		h.writeOpError(w, r, errs.New(errs.CodeInvalidArgument, "request body must be valid JSON"))
		return
	}

	idemKey, err := extractIdempotencyKey(r)
	if err != nil {
		h.writeOpError(w, r, err)
		return
	}
	if idemKey != "" {
		if entry, ok := h.cfg.Registry.Get(opName); ok && entry.InputSchema() != nil && entry.InputSchema().Properties != nil {
			if _, hasReqID := entry.InputSchema().Properties["requestId"]; hasReqID {
				body, err = applyIdempotencyKeyHeader(body, idemKey)
				if err != nil {
					h.writeOpError(w, r, err)
					return
				}
			}
		}
	}

	start := time.Now()
	authRes, hasAuth := authResultFromContext(r.Context())

	// Enforce M-I-25 consistently on remote /api/v1/ops/*: scopes disabled by server
	// remote policy return 403 policyDenied WITHOUT WWW-Authenticate.
	if caller.IsRemote() {
		if entry, ok := h.cfg.Registry.Get(opName); ok {
			if entry.Spec.Surfaces.HTTP.Mode == op.SurfaceOn {
				if scopeErr := h.checkRemoteScopes(entry.Spec, caller); scopeErr != nil {
					e := errs.FromError(scopeErr)
					if hasAuth {
						h.recordAudit(r.Context(), authRes, opName, string(e.Code), time.Since(start), idemKey)
					}
					h.writeOpError(w, r, e)
					return
				}
			}
		}
	}

	res, err := h.cfg.OpInvoker(r.Context(), caller, opName, body)
	if err != nil {
		e := errs.FromError(err)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, opName, string(e.Code), time.Since(start), e.RequestID)
		}
		h.writeOpError(w, r, e)
		return
	}

	status := http.StatusOK
	if res.Accepted {
		status = http.StatusAccepted
	}
	payload := res.JSON
	if len(payload) == 0 {
		payload = []byte("{}")
	}

	if res.Attachment != nil && len(res.Attachment.Data) > 0 {
		mimeType := strings.TrimSpace(res.Attachment.MIME)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		if wantsJSONAttachment(r.Header.Get("Accept")) {
			jsonOut, merr := mergeAttachmentIntoJSON(payload, mimeType, res.Attachment.Data)
			if merr != nil {
				h.writeOpError(w, r, errs.Wrap(errs.CodeInternal, "encode binary attachment JSON", merr))
				return
			}
			if h.cfg.MaxResponseBytes > 0 && int64(len(jsonOut)) > h.cfg.MaxResponseBytes {
				sizeErr := errs.New(errs.CodeRateLimited, "response payload exceeds remote size limit").WithDetail("retryAfter", 1)
				if hasAuth {
					h.recordAudit(r.Context(), authRes, opName, string(sizeErr.Code), time.Since(start), idemKey)
				}
				h.writeOpError(w, r, sizeErr)
				return
			}
			if hasAuth {
				h.recordAudit(r.Context(), authRes, opName, "ok", time.Since(start), idemKey)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(jsonOut)
			return
		}
		if h.cfg.MaxResponseBytes > 0 && int64(len(res.Attachment.Data)) > h.cfg.MaxResponseBytes {
			sizeErr := errs.New(errs.CodeRateLimited, "response payload exceeds remote size limit").WithDetail("retryAfter", 1)
			if hasAuth {
				h.recordAudit(r.Context(), authRes, opName, string(sizeErr.Code), time.Since(start), idemKey)
			}
			h.writeOpError(w, r, sizeErr)
			return
		}
		if hasAuth {
			h.recordAudit(r.Context(), authRes, opName, "ok", time.Since(start), idemKey)
		}
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("X-Armari-Meta-Json", base64.StdEncoding.EncodeToString(payload))
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		_, _ = w.Write(res.Attachment.Data)
		return
	}

	if h.cfg.MaxResponseBytes > 0 && int64(len(payload)) > h.cfg.MaxResponseBytes {
		sizeErr := errs.New(errs.CodeRateLimited, "response payload exceeds remote size limit").WithDetail("retryAfter", 1)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, opName, string(sizeErr.Code), time.Since(start), idemKey)
		}
		h.writeOpError(w, r, sizeErr)
		return
	}
	if hasAuth {
		h.recordAudit(r.Context(), authRes, opName, "ok", time.Since(start), idemKey)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func wantsJSONAttachment(accept string) bool {
	accept = strings.TrimSpace(accept)
	if accept == "" {
		return false
	}
	jsonQ := -1.0
	imgQ := -1.0
	anyQ := -1.0
	for _, part := range strings.Split(accept, ",") {
		segs := strings.Split(part, ";")
		media := strings.ToLower(strings.TrimSpace(segs[0]))
		if media == "" {
			continue
		}
		q := 1.0
		for _, param := range segs[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) != 2 || !strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				continue
			}
			v, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64)
			if err != nil || v < 0 || v > 1 {
				q = 0
			} else {
				q = v
			}
			break
		}
		if q <= 0 {
			continue
		}
		switch media {
		case "application/json":
			if q > jsonQ {
				jsonQ = q
			}
		case "image/png", "image/*":
			if q > imgQ {
				imgQ = q
			}
		case "*/*":
			if q > anyQ {
				anyQ = q
			}
		}
	}
	if jsonQ <= 0 {
		return false
	}
	if imgQ >= jsonQ {
		return false
	}
	// Specific application/json wins over lower-or-equal */* wildcard (RFC 9110).
	if anyQ > jsonQ {
		return false
	}
	return true
}

func mergeAttachmentIntoJSON(metaJSON []byte, mimeType string, data []byte) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(metaJSON, &obj); err != nil || obj == nil {
		obj = make(map[string]any)
	}
	obj["mime"] = mimeType
	obj["dataBase64"] = base64.StdEncoding.EncodeToString(data)
	return json.Marshal(obj)
}

func extractRequestedLibrary(r *http.Request) (string, error) {
	qLib := strings.TrimSpace(r.URL.Query().Get("library"))
	hLib := strings.TrimSpace(r.Header.Get("X-Armari-Library"))
	if qLib != "" && hLib != "" && qLib != hLib {
		return "", errs.New(errs.CodeInvalidArgument, "conflicting library query parameter and X-Armari-Library header")
	}
	if qLib != "" {
		return qLib, nil
	}
	return hLib, nil
}

func extractIdempotencyKey(r *http.Request) (string, error) {
	primary := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	fallback := strings.TrimSpace(r.Header.Get("X-Idempotency-Key"))
	if primary != "" && fallback != "" && primary != fallback {
		return "", errs.New(errs.CodeInvalidArgument, "conflicting Idempotency-Key and X-Idempotency-Key headers").
			WithCommitState(errs.CommitNotCommitted)
	}
	if primary != "" {
		return primary, nil
	}
	return fallback, nil
}

func applyIdempotencyKeyHeader(raw []byte, key string) ([]byte, error) {
	val := jsontext.Value(raw)
	if val.Kind() != '{' {
		return nil, errs.New(errs.CodeInvalidArgument, "request body must be a JSON object").
			WithCommitState(errs.CommitNotCommitted)
	}
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid JSON input", err).
			WithCommitState(errs.CommitNotCommitted)
	}
	if obj == nil {
		obj = map[string]jsontext.Value{}
	}
	if existing, ok := obj["requestId"]; ok && existing.Kind() != 'n' {
		var s string
		if err := json.Unmarshal(existing, &s); err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, "requestId must be a string", err).
				WithCommitState(errs.CommitNotCommitted)
		}
		s = strings.TrimSpace(s)
		if s != "" {
			if s != key {
				return nil, errs.New(errs.CodeInvalidArgument, "Idempotency-Key header conflicts with requestId in body").
					WithCommitState(errs.CommitNotCommitted)
			}
			return raw, nil
		}
	}
	encodedKey, err := op.Marshal(key)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "encode idempotency key", err)
	}
	obj["requestId"] = jsontext.Value(encodedKey)
	out, err := op.Marshal(obj)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "encode request with idempotency key", err)
	}
	return out, nil
}

func (h *apiHandler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Bus == nil {
		h.writeOpError(w, r, errs.New(errs.CodeUnavailable, "event stream is not configured"))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		h.writeOpError(w, r, errs.New(errs.CodeInternal, "streaming is not supported by response writer"))
		return
	}

	caller, err := h.buildCaller(r)
	if err != nil {
		h.writeOpError(w, r, errs.FromError(err))
		return
	}
	if !caller.HasScope(op.ScopeRead) {
		h.writeOpError(w, r, errs.New(errs.CodeInsufficientScope, "event stream requires read scope"))
		return
	}
	scrubIDs := caller.IsRemote()
	// A remote token is bound to one library: events tagged with another
	// library never reach it, and the library tag itself is never exposed.
	// A remote caller never receives an event caused by private items (M-R-09):
	// the bus marks those Private at publish time, while the IDs needed to tell
	// are still there, so dropping them here holds even though remote events
	// are ID-stripped.
	//
	// The bus-wide seq and generation counters also count private and
	// other-library events, so gaps in them would reveal how many hidden events
	// happened. A remote stream therefore gets its own random epoch and a
	// contiguous seq/generation that count only what it was actually sent.
	// Because that cursor means nothing on another connection, a remote caller
	// can never resume with Last-Event-ID or afterEpoch/afterSeq: every
	// connection starts with a snapshot carrying a fresh epoch, and the client
	// treats an epoch change as a resync (a full reload, so no update is lost).
	var visibleGen event.Generation
	var streamEpoch, streamSeq uint64
	if scrubIDs {
		epoch, err := newStreamEpoch()
		if err != nil {
			h.writeOpError(w, r, errs.Wrap(errs.CodeInternal, "allocate event stream epoch", err))
			return
		}
		streamEpoch = epoch
	}
	prepare := func(env event.Envelope) (event.Envelope, bool) {
		if !scrubIDs {
			return env, true
		}
		if env.Private || (env.LibraryID != "" && env.LibraryID != caller.LibraryID) {
			return env, false
		}
		env.IDs = nil
		env.LibraryID = ""
		switch env.Domain {
		case event.DomainPaper:
			visibleGen.Paper++
		case event.DomainJob:
			visibleGen.Job++
		case event.DomainConfig:
			visibleGen.Config++
		}
		env.Generation = visibleGen
		streamSeq++
		env.Epoch = streamEpoch
		env.Seq = streamSeq
		return env, true
	}

	// Subscribe before reading Snapshot/Since so no intermediate event is lost.
	sub := h.cfg.Bus.Subscribe(defaultSSERingBuffer)
	defer sub.Close()

	var afterEpoch, afterSeq uint64
	var hasCursor bool
	// No cross-connection resume for remote callers (see above): the cursor is
	// not even parsed, so a stale or garbled one just yields a fresh snapshot.
	if !scrubIDs {
		afterEpoch, afterSeq, hasCursor, err = parseEventCursor(r)
		if err != nil {
			h.writeOpError(w, r, err)
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	var highEpoch, highSeq uint64
	if hasCursor {
		since := h.cfg.Bus.Since(afterEpoch, afterSeq)
		highEpoch = since.Snapshot.Epoch
		highSeq = since.Snapshot.Seq
		if since.Gap {
			if err := writeSSEEvent(w, formatEventID(since.Snapshot.Epoch, since.Snapshot.Seq), "resync", map[string]any{
				"gap":      true,
				"snapshot": since.Snapshot,
			}); err != nil {
				return
			}
		} else {
			for _, env := range since.Events {
				if err := writeSSEEvent(w, formatEventID(env.Epoch, env.Seq), string(env.Domain), env); err != nil {
					return
				}
			}
		}
	} else {
		snap := h.cfg.Bus.Snapshot()
		highEpoch = snap.Epoch
		highSeq = snap.Seq
		if scrubIDs {
			snap = event.Snapshot{Epoch: streamEpoch}
		}
		if err := writeSSEEvent(w, formatEventID(snap.Epoch, snap.Seq), "snapshot", snap); err != nil {
			return
		}
	}
	flusher.Flush()

	var keepAliveC <-chan time.Time
	var ticker *time.Ticker
	if h.cfg.SSEKeepAlive > 0 {
		ticker = time.NewTicker(h.cfg.SSEKeepAlive)
		defer ticker.Stop()
		keepAliveC = ticker.C
	}

	var bareResyncSent bool
	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.sseStopCh:
			return
		case env, ok := <-sub.C():
			if !ok {
				return
			}
			if env.Epoch == highEpoch && env.Seq <= highSeq {
				continue
			}
			highEpoch = env.Epoch
			highSeq = env.Seq
			overflowed := env.Resync
			var visible bool
			if env, visible = prepare(env); !visible {
				// An overflow marks the newest envelope and may have evicted
				// older ones, so a hidden envelope can carry the only signal
				// that visible updates were lost. Pass on a bare resync (no
				// seq, no counters) rather than swallowing it.
				// One per run of hidden overflow envelopes: every later one is
				// flagged too, and the client reloads on each resync.
				if overflowed && !bareResyncSent {
					bareResyncSent = true
					if err := writeSSEEvent(w, "", "resync", map[string]any{"gap": true}); err != nil {
						return
					}
					flusher.Flush()
				}
				continue
			}
			bareResyncSent = false
			if err := writeSSEEvent(w, formatEventID(env.Epoch, env.Seq), string(env.Domain), env); err != nil {
				return
			}
			flusher.Flush()
		case <-keepAliveC:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func parseEventCursor(r *http.Request) (epoch, seq uint64, ok bool, err error) {
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		epStr, sqStr, found := strings.Cut(raw, ":")
		if !found {
			return 0, 0, false, errs.New(errs.CodeInvalidArgument, "invalid Last-Event-ID format")
		}
		ep, e1 := strconv.ParseUint(strings.TrimSpace(epStr), 10, 64)
		sq, e2 := strconv.ParseUint(strings.TrimSpace(sqStr), 10, 64)
		if e1 != nil || e2 != nil {
			return 0, 0, false, errs.New(errs.CodeInvalidArgument, "invalid Last-Event-ID numbers")
		}
		return ep, sq, true, nil
	}
	q := r.URL.Query()
	epRaw := strings.TrimSpace(q.Get("afterEpoch"))
	sqRaw := strings.TrimSpace(q.Get("afterSeq"))
	if epRaw == "" && sqRaw == "" {
		return 0, 0, false, nil
	}
	ep, e1 := strconv.ParseUint(epRaw, 10, 64)
	sq, e2 := strconv.ParseUint(sqRaw, 10, 64)
	if e1 != nil || e2 != nil {
		return 0, 0, false, errs.New(errs.CodeInvalidArgument, "invalid afterEpoch or afterSeq query parameter")
	}
	return ep, sq, true, nil
}

// newStreamEpoch returns a random non-zero epoch for one remote event stream.
// It stays below 2^53 so the browser client (JSON numbers are doubles) compares
// epochs exactly.
func newStreamEpoch() (uint64, error) {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, err
		}
		if v := binary.BigEndian.Uint64(b[:]) & (1<<53 - 1); v != 0 {
			return v, nil
		}
	}
}

func formatEventID(epoch, seq uint64) string {
	return strconv.FormatUint(epoch, 10) + ":" + strconv.FormatUint(seq, 10)
}

func writeSSEEvent(w io.Writer, id, eventName string, data any) error {
	payload, err := op.Marshal(data)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err := fmt.Fprintf(w, "id: %s\n", id); err != nil {
			return err
		}
	}
	if eventName != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", eventName); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return err
	}
	return nil
}

func writeCamelJSON(w http.ResponseWriter, status int, v any) {
	b, err := op.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"code":"internal","message":"encode response","retryable":false}}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

package discover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/netutil"
)

// mcpClientVersion is the version reported to MCP servers. It carries no user
// identity: the client info is only "armari" plus a version.
const mcpClientVersion = "0.1"

// callMCPTool performs one allow-listed tools/call against the source's remote
// Streamable HTTP MCP endpoint in a short-lived session: connect, call the one
// tool, close. The source name's tool allow-list is the caller's tool argument,
// hard-coded by each provider; tools/list is never called.
//
// Every HTTP request of the session goes through the source's privacy-wrapped
// client and carries privacy.RequestMeta in its context, so network mode,
// approvals' fail-closed behaviour, rate limiting, 429 cooldown and the privacy
// audit record apply exactly as for the plain HTTP sources. It returns the tool
// result payload as JSON (structured content, else the JSON text content).
func (c *sourceClient) callMCPTool(ctx context.Context, tool string, kind privacy.RequestKind, querySummary string, args map[string]any) (json.RawMessage, error) {
	res, err := c.callMCP(ctx, tool, kind, querySummary, args)
	if err != nil {
		return nil, err
	}
	payload, ok := mcpResultJSON(res)
	if !ok {
		return nil, mcpShapeError(c.name)
	}
	return payload, nil
}

// mcpShapeError reports a tool result that has no readable payload.
func mcpShapeError(source string) error {
	return &ProviderError{
		Source:  source,
		Status:  model.ProviderStatusError,
		Class:   model.ErrPermanent,
		Message: "unexpected MCP tool result shape",
		Err:     errors.New("mcp tool result has no readable payload"),
	}
}

// callMCP is callMCPTool without payload decoding: it returns the tool result
// of a successful (isError=false) call, for sources whose results are text.
func (c *sourceClient) callMCP(ctx context.Context, tool string, kind privacy.RequestKind, querySummary string, args map[string]any) (*mcp.CallToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	endpointURL, err := c.acquire(ctx, c.baseURL, kind, querySummary)
	if err != nil {
		return nil, err
	}
	ctx = privacy.WithRequestMeta(ctx, privacy.RequestMeta{Kind: kind, Source: c.name, Purpose: privacy.PurposeDiscover})

	rec := &mcpHTTPRecord{}
	// Resolve the token once per search (the secret store may be a keychain);
	// every request of the session reuses it.
	token := ""
	if c.bearer != nil {
		var err error
		if token, err = c.bearer(ctx); err != nil {
			rec.noteBearer(err)
			return nil, c.mcpError(ctx, rec, fmt.Errorf("mcp bearer token: %w", err), querySummary, c.secrets)
		}
	}
	secrets := c.secrets
	if trimmedTok := strings.TrimSpace(token); trimmedTok != "" {
		secrets = append(append([]string(nil), c.secrets...), trimmedTok)
	}
	httpClient := &http.Client{
		Transport: &mcpRoundTripper{base: c.client.Transport, endpoint: endpointURL, token: token, rec: rec},
		// No client timeout: the provider's context deadline bounds the whole
		// session, so a shared shorter HTTP timeout cannot cut the call early.
		CheckRedirect: c.client.CheckRedirect,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "armari", Version: mcpClientVersion}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             c.baseURL,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		return nil, c.mcpError(ctx, rec, err, querySummary, secrets)
	}
	// The DELETE sent on close is best effort; a denial or failure is ignored.
	defer func() { _ = session.Close() }()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, c.mcpError(ctx, rec, err, querySummary, secrets)
	}
	c.resetCooldown()
	if res.IsError {
		return nil, c.mcpToolError(mcpResultText(res), querySummary, secrets)
	}
	return res, nil
}

// mcpError classifies a transport or protocol failure of an MCP call.
func (c *sourceClient) mcpError(ctx context.Context, rec *mcpHTTPRecord, err error, querySummary string, secrets []string) error {
	// A bearer provider that failed because the user must act (not connected,
	// sign-in expired, no approval) is reported as needs_user, never as transient.
	if be := rec.bearerFailure(); be != nil && errors.Is(be, ErrNeedsUser) {
		safe := sanitizeTransportError(be, nil, secrets, querySummary)
		return &ProviderError{Source: c.name, Status: model.ProviderStatusError, Class: model.ErrNeedsUser, Message: safe.Error(), Err: safe}
	}
	status, retryAfter := rec.failure()
	switch {
	case status == http.StatusTooManyRequests:
		_, pe := c.noteRateLimited(ctx, nil, retryAfter, "HTTP 429")
		return pe
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusPaymentRequired:
		class := model.ErrPermanent
		if c.bearer != nil {
			class = model.ErrNeedsUser
			if status == http.StatusUnauthorized && c.onAuthRejected != nil {
				// The server rejected the token we sent: let the owner mark it unusable.
				c.onAuthRejected(ctx)
			}
		}
		return &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   class,
			Code:    status,
			Message: fmt.Sprintf("HTTP %d from MCP endpoint", status),
		}
	case status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooEarly:
		return &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   model.ErrTransient,
			Code:    status,
			Message: fmt.Sprintf("HTTP %d from MCP endpoint", status),
		}
	}
	if errors.Is(err, privacy.ErrDenied) {
		safe := sanitizeTransportError(err, nil, secrets, querySummary)
		return &ProviderError{Source: c.name, Status: model.ProviderStatusError, Class: model.ErrNeedsUser, Message: safe.Error(), Err: safe}
	}
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   model.ErrTransient,
			Message: "request timed out or was cancelled",
			Err:     context.DeadlineExceeded,
		}
	}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "MCP server rejected the call (upstream interface may have changed)",
			Err:     errors.New(redactSensitiveText(rpcErr.Message, secrets, querySummary)),
		}
	}
	safe := sanitizeTransportError(err, nil, secrets, querySummary)
	return &ProviderError{
		Source:  c.name,
		Status:  model.ProviderStatusError,
		Class:   model.ErrTransient,
		Code:    status,
		Message: safe.Error(),
		Err:     safe,
	}
}

// mcpToolError maps a tool result with isError=true: quota or limit wording
// needs the user, anything else is treated as transient.
func (c *sourceClient) mcpToolError(text, querySummary string, secrets []string) error {
	msg := redactSensitiveText(strings.TrimSpace(text), secrets, querySummary)
	if len(msg) > maxErrorSnippetBytes {
		msg = msg[:maxErrorSnippetBytes]
	}
	class := model.ErrTransient
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "quota") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "rate_limit") || strings.Contains(lower, "too many requests") {
		class = model.ErrNeedsUser
	}
	return &ProviderError{
		Source:  c.name,
		Status:  model.ProviderStatusError,
		Class:   class,
		Message: msg,
	}
}

// mcpResultJSON returns the JSON payload of a tool result: structured content
// when present, otherwise the first text content when it is valid JSON.
func mcpResultJSON(res *mcp.CallToolResult) (json.RawMessage, bool) {
	if res == nil {
		return nil, false
	}
	if res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			return b, true
		}
	}
	if text := mcpResultText(res); json.Valid([]byte(text)) {
		return json.RawMessage(text), true
	}
	return nil, false
}

func mcpResultText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

// mcpHTTPRecord remembers the first HTTP failure seen during one MCP call so
// the SDK's generic errors can be classified by status.
type mcpHTTPRecord struct {
	mu         sync.Mutex
	status     int
	retryAfter string
	bearerErr  error
}

func (r *mcpHTTPRecord) noteBearer(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bearerErr == nil {
		r.bearerErr = err
	}
}

func (r *mcpHTTPRecord) bearerFailure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bearerErr
}

func (r *mcpHTTPRecord) note(resp *http.Response) {
	if resp.StatusCode < 400 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == 0 {
		r.status = resp.StatusCode
		r.retryAfter = resp.Header.Get("Retry-After")
	}
}

func (r *mcpHTTPRecord) failure() (int, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status, parseRetryAfter(r.retryAfter)
}

// mcpRoundTripper adds the user agent and optional bearer token (only for the
// endpoint's own origin so cross-origin redirects never receive the token),
// records HTTP failures, and caps every response body at maxResponseBytes.
type mcpRoundTripper struct {
	base     http.RoundTripper
	mu       sync.Mutex
	endpoint *url.URL
	token    string
	rec      *mcpHTTPRecord
}

func (t *mcpRoundTripper) originURL(reqURL *url.URL) *url.URL {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.endpoint == nil && reqURL != nil {
		cp := *reqURL
		t.endpoint = &cp
	}
	return t.endpoint
}

func (t *mcpRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("User-Agent", defaultUserAgent)
	if t.token != "" {
		if netutil.SameOrigin(t.originURL(req.URL), req.URL) {
			req.Header.Set("Authorization", "Bearer "+t.token)
		} else {
			req.Header.Del("Authorization")
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	t.rec.note(resp)
	resp.Body = &cappedBody{r: io.LimitReader(resp.Body, maxResponseBytes), c: resp.Body}
	return resp, nil
}

type cappedBody struct {
	r io.Reader
	c io.Closer
}

func (b *cappedBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *cappedBody) Close() error               { return b.c.Close() }

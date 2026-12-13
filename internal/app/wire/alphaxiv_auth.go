package wire

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/oauthclient"
	"github.com/signalridge/armari/internal/platform/secret"
)

// alphaXivResourceURL is the alphaXiv MCP endpoint, the OAuth protected
// resource. Its authorization server shares the origin, so one "discover"
// approval of that origin covers the MCP calls and every OAuth request.
const alphaXivResourceURL = "https://api.alphaxiv.org/mcp/v1"

// alphaXivRequestMeta labels every OAuth request like a keyword discovery
// search, so offline, no_upstream and identifiers_only modes send nothing.
var alphaXivRequestMeta = privacy.RequestMeta{Kind: privacy.KindScrapeTitle, Source: "alphaxiv", Purpose: privacy.PurposeDiscover}

// alphaXivAuth is the alphaXiv account connection of one library container:
// the table of running authorization flows and the token source. The tokens
// live in secret.SlotAlphaXivOAuth; nothing here is logged or returned.
type alphaXivAuth struct {
	c *Container

	mu    sync.Mutex
	flows map[string]*oauthclient.Flow
	src   *oauthclient.Source
}

// NewAlphaXivAuth returns the container's alphaXiv account connection for the
// discover-auth.* ops. It is created once per container.
func (c *Container) NewAlphaXivAuth() ops.AlphaXivAuth { return c.alphaXiv() }

func (c *Container) alphaXiv() *alphaXivAuth {
	c.alphaxivOnce.Do(func() {
		a := &alphaXivAuth{c: c, flows: map[string]*oauthclient.Flow{}}
		a.src = oauthclient.NewSource(a.config(), a.load, a.save)
		c.alphaxivAuth = a
	})
	return c.alphaxivAuth
}

// AlphaXivBearer returns the Bearer token for alphaXiv requests: the pasted API
// key when there is one, else the OAuth access token (refreshed when needed).
// It never opens a browser. When the OAuth credential is missing, expired or
// rejected it returns an error that matches oauthclient.ErrNeedsReconnect.
func (c *Container) AlphaXivBearer(ctx context.Context) (string, error) {
	if key := c.resolveDiscoverSecret(ctx, secret.SlotAlphaXivAPIKey); key != "" {
		return key, nil
	}
	a := c.alphaXiv()
	if a.c.Secrets == nil || a.readOnlyBackend() {
		// A read-only store cannot hold an OAuth credential: only an API key works.
		return "", fmt.Errorf("alphaXiv sign-in is not available on this secret store: %w", oauthclient.ErrNeedsReconnect)
	}
	// Honour the network mode and the outbound approval before any refresh request.
	if err := a.precheck(ctx); err != nil {
		return "", err
	}
	return a.src.AccessToken(a.metaCtx(ctx))
}

func (a *alphaXivAuth) resourceURL() string {
	if u := strings.TrimSpace(a.c.AlphaXivResourceURL); u != "" {
		return u
	}
	return alphaXivResourceURL
}

func (a *alphaXivAuth) metaCtx(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return privacy.WithRequestMeta(ctx, alphaXivRequestMeta)
}

// config builds the OAuth client config. Its HTTP client enforces the privacy
// policy on every hop, including redirects.
func (a *alphaXivAuth) config() oauthclient.Config {
	// A nil checker denies every request (fail closed).
	var checker privacy.Checker
	if a.c.Privacy != nil {
		checker = a.c.Privacy
	}
	hc := privacy.WrapClient(&http.Client{Transport: a.c.httpTransport, Timeout: 30 * time.Second}, checker)
	return oauthclient.Config{
		HTTPClient:  hc,
		ResourceURL: a.resourceURL(),
		ClientName:  "armari",
		SameOrigin:  true,
	}
}

func (a *alphaXivAuth) readOnlyBackend() bool {
	return a.c.Secrets != nil && a.c.Secrets.BackendName() == "headless_readonly"
}

func (a *alphaXivAuth) load(ctx context.Context) (oauthclient.Credential, bool, error) {
	raw, err := a.c.Secrets.Get(ctx, secret.SlotAlphaXivOAuth)
	if errors.Is(err, secret.ErrNotFound) {
		return oauthclient.Credential{}, false, nil
	}
	if err != nil {
		return oauthclient.Credential{}, false, err
	}
	cred, err := oauthclient.ParseCredential(raw)
	if err != nil {
		return oauthclient.Credential{}, false, nil // unreadable counts as not connected
	}
	return cred, true, nil
}

func (a *alphaXivAuth) save(ctx context.Context, c oauthclient.Credential) error {
	return a.c.Secrets.Set(ctx, secret.SlotAlphaXivOAuth, c.Encode())
}

// Status implements ops.AlphaXivAuth. It reads the secret slots only.
func (a *alphaXivAuth) Status(ctx context.Context) ops.AlphaXivStatus {
	st := ops.AlphaXivStatus{Auth: ops.DiscoverAuthNotConnected, CanConnect: !a.readOnlyBackend()}
	if a.c.Secrets == nil {
		st.CanConnect = false
		return st
	}
	// Presence only: the token itself is read below only when no API key wins.
	if os, err := a.c.Secrets.Status(ctx, secret.SlotAlphaXivOAuth); err == nil && os.Status == secret.StatusConfigured {
		st.HasOAuth = true
	}
	if ks, err := a.c.Secrets.Status(ctx, secret.SlotAlphaXivAPIKey); err == nil && ks.Status == secret.StatusConfigured {
		st.HasAPIKey = true
		st.Auth, st.Method = ops.DiscoverAuthConnected, "api_key"
		return st
	}
	if !st.HasOAuth {
		return st
	}
	cred, ok, err := a.load(ctx)
	switch {
	case err != nil || !ok:
		return st
	case cred.Usable(time.Now()):
		st.Auth, st.Method = ops.DiscoverAuthConnected, "oauth"
	default:
		st.Auth, st.Method = ops.DiscoverAuthExpired, "oauth"
	}
	return st
}

// precheck applies the privacy mode and the per-library outbound approval for
// the alphaXiv origin. Both fail closed.
func (a *alphaXivAuth) precheck(ctx context.Context) error {
	if a.c.Privacy == nil || a.c.Device == nil || strings.TrimSpace(a.c.LibraryID) == "" || a.c.Secrets == nil {
		return errs.New(errs.CodeUnavailable, "account connection is not configured")
	}
	u, err := url.Parse(a.resourceURL())
	if err != nil {
		return errs.New(errs.CodeInternal, "invalid alphaXiv endpoint")
	}
	if err := a.c.Privacy.CheckContext(ctx, alphaXivRequestMeta, u); err != nil {
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	}
	approved, err := a.c.Device.IsOutboundApproved(ctx, a.c.LibraryID, device.PurposeDiscover, a.resourceURL())
	if err != nil {
		return errs.Wrap(errs.CodeUnavailable, "check outbound approval", err)
	}
	if !approved {
		return errs.New(errs.CodePolicyDenied, "outbound approval required (discover) for "+u.Scheme+"://"+u.Host)
	}
	return nil
}

// Begin implements ops.AlphaXivAuth. It starts the loopback flow; starting a
// new flow cancels the previous one.
func (a *alphaXivAuth) Begin(ctx context.Context) (ops.AlphaXivBegin, error) {
	if a.readOnlyBackend() {
		return ops.AlphaXivBegin{}, errs.New(errs.CodeUnsupported, "OAuth connection needs a writable secret store; paste an alphaXiv API key instead")
	}
	if err := a.precheck(ctx); err != nil {
		return ops.AlphaXivBegin{}, err
	}
	saved, ok, _ := a.load(ctx)
	var savedPtr *oauthclient.Credential
	if ok {
		savedPtr = &saved
	}
	flow, err := oauthclient.Begin(a.metaCtx(ctx), a.config(), savedPtr)
	if err != nil {
		switch {
		case errors.Is(err, oauthclient.ErrCrossOrigin):
			return ops.AlphaXivBegin{}, errs.Wrap(errs.CodePolicyDenied, "the authorization server is on an origin that has no approval", err)
		case errors.Is(err, oauthclient.ErrUnsupported):
			return ops.AlphaXivBegin{}, errs.Wrap(errs.CodeUnsupported, "alphaXiv does not support this sign-in method", err)
		case errors.Is(err, privacy.ErrDenied):
			return ops.AlphaXivBegin{}, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
		return ops.AlphaXivBegin{}, errs.Wrap(errs.CodeUnavailable, "could not start the alphaXiv sign-in", err)
	}
	var idb [16]byte
	_, _ = rand.Read(idb[:])
	id := hex.EncodeToString(idb[:])
	a.mu.Lock()
	old := a.flows
	a.flows = map[string]*oauthclient.Flow{id: flow}
	a.mu.Unlock()
	for _, f := range old {
		f.Cancel()
	}
	return ops.AlphaXivBegin{FlowID: id, AuthURL: flow.AuthURL, ExpiresAt: flow.ExpiresAt}, nil
}

// Wait implements ops.AlphaXivAuth. It blocks until the flow ends and stores
// the credential on success.
func (a *alphaXivAuth) Wait(ctx context.Context, flowID string) (ops.AlphaXivWait, error) {
	a.mu.Lock()
	flow := a.flows[flowID]
	a.mu.Unlock()
	if flow == nil {
		return ops.AlphaXivWait{}, errs.New(errs.CodeNotFound, "unknown or finished sign-in flow")
	}
	cred, err := flow.Wait(a.metaCtx(ctx))
	a.mu.Lock()
	if a.flows[flowID] == flow {
		delete(a.flows, flowID)
	}
	a.mu.Unlock()
	if err != nil {
		var te *oauthclient.TokenError
		switch {
		case errors.Is(err, oauthclient.ErrCancelled):
			return ops.AlphaXivWait{State: ops.DiscoverAuthStateCancelled}, nil
		case errors.Is(err, oauthclient.ErrExpired):
			return ops.AlphaXivWait{State: ops.DiscoverAuthStateExpired}, nil
		case errors.Is(err, oauthclient.ErrCallback):
			return ops.AlphaXivWait{State: ops.DiscoverAuthStateError, Reason: "invalid_response"}, nil
		case errors.As(err, &te):
			return ops.AlphaXivWait{State: ops.DiscoverAuthStateError, Reason: "token_exchange"}, nil
		}
		return ops.AlphaXivWait{State: ops.DiscoverAuthStateError, Reason: "failed"}, nil
	}
	if err := a.save(ctx, cred); err != nil {
		return ops.AlphaXivWait{State: ops.DiscoverAuthStateError, Reason: "store_failed"}, nil
	}
	return ops.AlphaXivWait{State: ops.DiscoverAuthStateConnected}, nil
}

// Disconnect implements ops.AlphaXivAuth. Revocation is best effort and only
// attempted when the privacy mode and approval allow outbound requests; the
// local credential is deleted either way.
func (a *alphaXivAuth) Disconnect(ctx context.Context) (ops.AlphaXivDisconnect, error) {
	if a.c.Secrets == nil {
		return ops.AlphaXivDisconnect{}, errs.New(errs.CodeUnavailable, "account connection is not configured")
	}
	a.mu.Lock()
	old := a.flows
	a.flows = map[string]*oauthclient.Flow{}
	a.mu.Unlock()
	for _, f := range old {
		f.Cancel()
	}

	cred, ok, err := a.load(ctx)
	if err != nil {
		return ops.AlphaXivDisconnect{}, errs.Wrap(errs.CodeUnavailable, "read stored alphaXiv credential", err)
	}
	revoked := true // nothing stored means nothing left to revoke
	if ok && cred.HasTokens() {
		revoked = false
		if a.precheck(ctx) == nil {
			rctx, cancel := context.WithTimeout(a.metaCtx(ctx), 15*time.Second)
			revoked = oauthclient.Revoke(rctx, a.config(), cred)
			cancel()
		}
	}
	if err := a.c.Secrets.Delete(ctx, secret.SlotAlphaXivOAuth); err != nil {
		if errors.Is(err, secret.ErrReadOnly) {
			return ops.AlphaXivDisconnect{}, errs.Wrap(errs.CodePolicyDenied, "the secret store is read-only", err)
		}
		return ops.AlphaXivDisconnect{}, errs.Wrap(errs.CodeUnavailable, "delete stored alphaXiv credential", err)
	}
	keep := false
	if ks, err := a.c.Secrets.Status(ctx, secret.SlotAlphaXivAPIKey); err == nil && ks.Status == secret.StatusConfigured {
		keep = true
	}
	return ops.AlphaXivDisconnect{Revoked: revoked, APIKeyKept: keep}, nil
}

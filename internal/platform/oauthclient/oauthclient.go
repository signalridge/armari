// Package oauthclient is a small OAuth 2.1 client for native desktop apps:
// authorization code + PKCE (S256) with a short-lived loopback redirect on
// 127.0.0.1, RFC 9728/8414 metadata discovery, RFC 7591 dynamic client
// registration of the exact redirect URI, RFC 9207 issuer check, RFC 8707
// resource indicator, token refresh under a lock, and best-effort revocation.
//
// The package knows no service, imports no domain package and persists nothing:
// the caller injects the HTTP client (already wrapped by the privacy layer) and
// stores the Credential it returns. A flow only starts when the caller asks for
// it; refreshing never opens a browser. Tokens and authorization codes never
// appear in returned errors.
package oauthclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/signalridge/armari/internal/platform/netutil"
	"golang.org/x/oauth2"
)

// DefaultFlowTimeout bounds how long a loopback listener waits for the browser.
const DefaultFlowTimeout = 5 * time.Minute

// expirySkew refreshes an access token this long before it expires.
const expirySkew = 60 * time.Second

// Sentinel errors. Callers map them to user-facing states.
var (
	// ErrCancelled means the user denied access or the flow was cancelled.
	ErrCancelled = errors.New("oauthclient: authorization cancelled")
	// ErrExpired means the browser never came back before the flow timed out.
	ErrExpired = errors.New("oauthclient: authorization timed out")
	// ErrCallback means the redirect was malformed, or its state or iss did not match.
	ErrCallback = errors.New("oauthclient: invalid authorization response")
	// ErrNeedsReconnect means stored credentials are unusable and the user must connect again.
	ErrNeedsReconnect = errors.New("oauthclient: reconnect required")
	// ErrCrossOrigin means the authorization server is on another origin than the resource.
	ErrCrossOrigin = errors.New("oauthclient: authorization server is on a different origin")
	// ErrUnsupported means the server metadata lacks what a native client needs.
	ErrUnsupported = errors.New("oauthclient: authorization server does not support this client")
)

// Config configures one client for one protected resource.
type Config struct {
	// HTTPClient performs every outbound request. The caller wraps it (privacy
	// checks, timeouts). Nil means http.DefaultClient.
	HTTPClient *http.Client
	// ResourceURL is the protected resource (the MCP endpoint), sent as the RFC 8707 resource.
	ResourceURL string
	// ClientName is the display name registered with the server.
	ClientName string
	// Scopes overrides the scope selection. Empty means the resource's scopes plus
	// openid and offline_access when the server lists them.
	Scopes []string
	// SameOrigin requires the authorization server and its token, registration
	// and revocation endpoints to share the resource's origin, so one outbound
	// approval covers all of them.
	SameOrigin bool
	// FlowTimeout bounds one authorization flow (default DefaultFlowTimeout).
	FlowTimeout time.Duration
	// Now is the clock (default time.Now).
	Now func() time.Time
}

func (c Config) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Metadata is the part of the resource and authorization server metadata the
// client uses.
type Metadata struct {
	Resource              string
	Issuer                string
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string
	RevocationEndpoint    string
	Scopes                []string // the resource's scopes (else the server's)
	ServerScopes          []string // every scope the authorization server lists
	IssParameterSupported bool
}

// Credential is what the caller persists: the dynamically registered client and
// the current tokens. It is serialized to JSON by Encode.
type Credential struct {
	Issuer             string    `json:"issuer"`
	ClientID           string    `json:"client_id"`
	RedirectURI        string    `json:"redirect_uri,omitempty"`
	TokenEndpoint      string    `json:"token_endpoint,omitempty"`
	RevocationEndpoint string    `json:"revocation_endpoint,omitempty"`
	AccessToken        string    `json:"access_token,omitempty"`
	RefreshToken       string    `json:"refresh_token,omitempty"`
	TokenType          string    `json:"token_type,omitempty"`
	Expiry             time.Time `json:"expiry,omitzero"`
	Scope              string    `json:"scope,omitempty"`
}

// ParseCredential decodes a stored credential.
func ParseCredential(raw string) (Credential, error) {
	var c Credential
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Credential{}, errors.New("oauthclient: stored credential is not valid JSON")
	}
	return c, nil
}

// Encode serializes the credential for storage.
func (c Credential) Encode() string {
	b, _ := json.Marshal(c)
	return string(b)
}

// HasTokens reports whether any token is stored.
func (c Credential) HasTokens() bool { return c.AccessToken != "" || c.RefreshToken != "" }

// Usable reports whether the credential can produce an access token without
// the user: a live access token or a refresh token.
func (c Credential) Usable(now time.Time) bool {
	return c.accessValid(now) || c.RefreshToken != ""
}

func (c Credential) accessValid(now time.Time) bool {
	if c.AccessToken == "" {
		return false
	}
	return c.Expiry.IsZero() || now.Add(expirySkew).Before(c.Expiry)
}

// withoutTokens keeps the registered client and drops every token.
func (c Credential) withoutTokens() Credential {
	return Credential{
		Issuer: c.Issuer, ClientID: c.ClientID, RedirectURI: c.RedirectURI,
		TokenEndpoint: c.TokenEndpoint, RevocationEndpoint: c.RevocationEndpoint,
	}
}

func (c Credential) withToken(tok *oauth2.Token) Credential {
	c.AccessToken = tok.AccessToken
	c.RefreshToken = tok.RefreshToken
	c.TokenType = tok.TokenType
	c.Expiry = tok.Expiry
	if s, ok := tok.Extra("scope").(string); ok && s != "" {
		c.Scope = s
	}
	return c
}

// Discover reads the protected resource metadata (RFC 9728) and then the
// authorization server metadata (RFC 8414), and checks what a public native
// client needs: PKCE S256 and a token endpoint.
func Discover(ctx context.Context, cfg Config) (*Metadata, error) {
	res, err := url.Parse(cfg.ResourceURL)
	if err != nil || res.Host == "" {
		return nil, errors.New("oauthclient: invalid resource URL")
	}
	hc := cfg.client()
	prm, err := oauthex.GetProtectedResourceMetadata(ctx, wellKnown(res, "oauth-protected-resource"), cfg.ResourceURL, hc)
	if err != nil {
		return nil, fmt.Errorf("oauthclient: read resource metadata: %w", err)
	}
	if len(prm.AuthorizationServers) == 0 {
		return nil, fmt.Errorf("%w: resource lists no authorization server", ErrUnsupported)
	}
	issuer := prm.AuthorizationServers[0]
	iu, err := url.Parse(issuer)
	if err != nil || iu.Host == "" {
		return nil, errors.New("oauthclient: invalid authorization server URL")
	}
	if cfg.SameOrigin && !netutil.SameOrigin(res, iu) {
		return nil, ErrCrossOrigin
	}
	asm, err := oauthex.GetAuthServerMeta(ctx, wellKnown(iu, "oauth-authorization-server"), issuer, hc)
	if err != nil {
		return nil, fmt.Errorf("oauthclient: read authorization server metadata: %w", err)
	}
	if asm == nil {
		return nil, fmt.Errorf("%w: no authorization server metadata", ErrUnsupported)
	}
	if !slices.Contains(asm.CodeChallengeMethodsSupported, "S256") {
		return nil, fmt.Errorf("%w: PKCE S256 is not supported", ErrUnsupported)
	}
	if asm.TokenEndpoint == "" || asm.AuthorizationEndpoint == "" {
		return nil, fmt.Errorf("%w: missing endpoints", ErrUnsupported)
	}
	if cfg.SameOrigin {
		for _, ep := range []string{asm.TokenEndpoint, asm.RegistrationEndpoint, asm.RevocationEndpoint} {
			if ep == "" {
				continue
			}
			eu, err := url.Parse(ep)
			if err != nil || !netutil.SameOrigin(res, eu) {
				return nil, ErrCrossOrigin
			}
		}
	}
	scopes := prm.ScopesSupported
	if len(scopes) == 0 {
		scopes = asm.ScopesSupported
	}
	return &Metadata{
		Resource:              prm.Resource,
		Issuer:                asm.Issuer,
		AuthorizationEndpoint: asm.AuthorizationEndpoint,
		TokenEndpoint:         asm.TokenEndpoint,
		RegistrationEndpoint:  asm.RegistrationEndpoint,
		RevocationEndpoint:    asm.RevocationEndpoint,
		Scopes:                slices.Clone(scopes),
		ServerScopes:          slices.Clone(asm.ScopesSupported),
		IssParameterSupported: asm.AuthorizationResponseIssParameterSupported,
	}, nil
}

// requestedScopes picks the scopes to request: the configured override, else
// the resource's scopes plus openid and offline_access when the server lists them.
func requestedScopes(cfg Config, md *Metadata) []string {
	if len(cfg.Scopes) > 0 {
		return slices.Clone(cfg.Scopes)
	}
	out := slices.Clone(md.Scopes)
	for _, extra := range []string{"openid", "offline_access"} {
		if slices.Contains(md.ServerScopes, extra) && !slices.Contains(out, extra) {
			out = append(out, extra)
		}
	}
	return out
}

func wellKnown(u *url.URL, suffix string) string {
	path := strings.TrimSuffix(u.Path, "/")
	return u.Scheme + "://" + u.Host + "/.well-known/" + suffix + path
}

// Flow is one in-progress authorization. Create it with Begin, send the user to
// AuthURL, and call Wait once. The loopback listener closes after the first
// callback, on timeout, or on Cancel.
type Flow struct {
	// AuthURL is the address to open in the browser. It carries no secret.
	AuthURL string
	// ExpiresAt is when the loopback listener stops waiting.
	ExpiresAt time.Time

	cfg      Config
	md       *Metadata
	oc       *oauth2.Config
	verifier string
	state    string
	cred     Credential

	srv *http.Server
	ln  net.Listener
	cb  chan callbackResult

	claim sync.Once
	stop  sync.Once
	end   chan struct{} // closed by Cancel or timeout
	timer *time.Timer

	waitMu sync.Mutex
	done   bool
	result Credential
	err    error
}

type callbackResult struct {
	code string
	err  error
}

// Begin discovers the server, binds 127.0.0.1 on an ephemeral port (reusing
// the previously registered port when it is still free), registers a public
// client with that exact redirect URI unless saved still matches, and starts
// the loopback listener. saved may be nil.
func Begin(ctx context.Context, cfg Config, saved *Credential) (*Flow, error) {
	md, err := Discover(ctx, cfg)
	if err != nil {
		return nil, err
	}
	ln, reused, err := listenLoopback(saved, md)
	if err != nil {
		return nil, err
	}
	redirect := "http://" + ln.Addr().String() + "/callback"
	cred := Credential{Issuer: md.Issuer, TokenEndpoint: md.TokenEndpoint, RevocationEndpoint: md.RevocationEndpoint}
	scopes := requestedScopes(cfg, md)
	if reused {
		cred.ClientID, cred.RedirectURI = saved.ClientID, saved.RedirectURI
	} else {
		if md.RegistrationEndpoint == "" {
			_ = ln.Close()
			return nil, fmt.Errorf("%w: dynamic client registration is not offered", ErrUnsupported)
		}
		reg, err := oauthex.RegisterClient(ctx, md.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
			RedirectURIs:            []string{redirect},
			TokenEndpointAuthMethod: "none",
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			ClientName:              cfg.ClientName,
			Scope:                   strings.Join(scopes, " "),
		}, cfg.client())
		if err != nil {
			_ = ln.Close()
			return nil, fmt.Errorf("oauthclient: register client: %w", err)
		}
		cred.ClientID, cred.RedirectURI = reg.ClientID, redirect
	}

	f := &Flow{
		cfg: cfg, md: md, cred: cred,
		verifier: oauth2.GenerateVerifier(),
		state:    randomString(),
		cb:       make(chan callbackResult, 1),
		end:      make(chan struct{}),
	}
	f.oc = &oauth2.Config{
		ClientID:    cred.ClientID,
		Endpoint:    oauth2.Endpoint{AuthURL: md.AuthorizationEndpoint, TokenURL: md.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams},
		RedirectURL: redirect,
		Scopes:      scopes,
	}
	f.AuthURL = f.oc.AuthCodeURL(f.state, oauth2.S256ChallengeOption(f.verifier),
		oauth2.SetAuthURLParam("resource", md.Resource))

	timeout := cfg.FlowTimeout
	if timeout <= 0 {
		timeout = DefaultFlowTimeout
	}
	f.ExpiresAt = cfg.now().Add(timeout)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", f.handleCallback)
	f.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	f.ln = ln
	go func() { _ = f.srv.Serve(ln) }()
	f.timer = time.AfterFunc(timeout, f.expire)
	return f, nil
}

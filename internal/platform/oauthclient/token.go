package oauthclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"golang.org/x/oauth2"
)

// Source hands out access tokens for one stored credential. Concurrent callers
// share one refresh: the mutex serializes only the refresh itself (a single
// token request bounded by the HTTP client), and every caller re-reads the
// stored credential after getting the lock, so a rotated refresh token is
// never spent twice.
type Source struct {
	cfg Config
	// Load returns the stored credential; ok is false when none exists.
	Load func(ctx context.Context) (cred Credential, ok bool, err error)
	// Save persists a credential. A failure to save a rotated refresh token is
	// reported as ErrNeedsReconnect, because the old token is already spent.
	Save func(ctx context.Context, c Credential) error

	mu sync.Mutex
}

// NewSource returns a Source over the given store.
func NewSource(cfg Config, load func(context.Context) (Credential, bool, error), save func(context.Context, Credential) error) *Source {
	return &Source{cfg: cfg, Load: load, Save: save}
}

// AccessToken returns a valid access token, refreshing it when it is expired or
// about to expire. It never opens a browser. When the credential is gone, has no
// usable token, or the server rejects the refresh token, it returns
// ErrNeedsReconnect (and clears the stored tokens in the rejected case).
func (s *Source) AccessToken(ctx context.Context) (string, error) {
	cred, ok, err := s.Load(ctx)
	if err != nil {
		return "", err
	}
	if !ok || !cred.HasTokens() {
		return "", ErrNeedsReconnect
	}
	if cred.accessValid(s.cfg.now()) {
		return cred.AccessToken, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cred, ok, err = s.Load(ctx)
	if err != nil {
		return "", err
	}
	if !ok || !cred.HasTokens() {
		return "", ErrNeedsReconnect
	}
	if cred.accessValid(s.cfg.now()) {
		return cred.AccessToken, nil // another caller refreshed while we waited
	}
	if cred.RefreshToken == "" || cred.TokenEndpoint == "" || cred.ClientID == "" {
		return "", ErrNeedsReconnect
	}
	oc := &oauth2.Config{
		ClientID: cred.ClientID,
		Endpoint: oauth2.Endpoint{TokenURL: cred.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams},
	}
	hctx := context.WithValue(ctx, oauth2.HTTPClient, s.cfg.client())
	tok, err := oc.TokenSource(hctx, &oauth2.Token{RefreshToken: cred.RefreshToken}).Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			switch re.ErrorCode {
			case "invalid_grant":
				_ = s.Save(ctx, cred.withoutTokens())
				return "", ErrNeedsReconnect
			case "invalid_client", "unauthorized_client":
				// The server no longer knows this client: drop the registration
				// so the next Connect registers again.
				_ = s.Save(ctx, Credential{})
				return "", ErrNeedsReconnect
			}
		}
		return "", tokenError("token refresh", err)
	}
	next := cred.withToken(tok)
	if next.RefreshToken == "" {
		next.RefreshToken = cred.RefreshToken // server did not rotate
	}
	if err := s.Save(ctx, next); err != nil {
		return "", ErrNeedsReconnect
	}
	return next.AccessToken, nil
}

// Reject marks the stored access and refresh tokens unusable (the server
// answered 401 to them) while keeping the client registration, so the status
// becomes "reconnect" instead of claiming a working sign-in. It is best effort.
func (s *Source) Reject(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cred, ok, err := s.Load(ctx); err == nil && ok && cred.HasTokens() {
		_ = s.Save(ctx, cred.withoutTokens())
	}
}

// Revoke asks the server to revoke the refresh and access tokens (RFC 7009).
// It is best effort: it reports whether every attempted revocation succeeded
// and never returns the server's response.
func Revoke(ctx context.Context, cfg Config, cred Credential) bool {
	if cred.RevocationEndpoint == "" || cred.ClientID == "" || !cred.HasTokens() {
		return false
	}
	ok := true
	for _, t := range []struct{ hint, token string }{
		{"refresh_token", cred.RefreshToken},
		{"access_token", cred.AccessToken},
	} {
		if t.token == "" {
			continue
		}
		form := url.Values{"token": {t.token}, "token_type_hint": {t.hint}, "client_id": {cred.ClientID}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cred.RevocationEndpoint, strings.NewReader(form.Encode()))
		if err != nil {
			ok = false
			continue
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := cfg.client().Do(req)
		if err != nil {
			ok = false
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			ok = false
		}
	}
	return ok
}

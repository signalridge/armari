package oauthclient

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"golang.org/x/oauth2"
)

// Static callback pages: no script, and no request parameter is echoed back.
const (
	pageConnected = "<!doctype html><meta charset=utf-8><title>armari</title><p>已连接，可关闭此页。<br>Connected. You can close this page."
	pageFailed    = "<!doctype html><meta charset=utf-8><title>armari</title><p>连接未完成，请回到 armari 重试。<br>Not connected. Return to armari and try again."
)

// listenLoopback binds 127.0.0.1. It prefers the port of the saved
// registration when that registration is for the same issuer and the port is
// free, so the registered client can be reused; otherwise it takes an
// ephemeral port. reused reports whether saved's registration still applies.
func listenLoopback(saved *Credential, md *Metadata) (ln net.Listener, reused bool, err error) {
	if saved != nil && saved.ClientID != "" && saved.Issuer == md.Issuer && saved.RedirectURI != "" {
		if u, err := url.Parse(saved.RedirectURI); err == nil && u.Hostname() == "127.0.0.1" {
			if port, err := strconv.Atoi(u.Port()); err == nil && port > 0 {
				if l, err := listen("tcp4", net.JoinHostPort("127.0.0.1", u.Port())); err == nil {
					return l, true, nil
				}
			}
		}
	}
	l, err := listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, false, fmt.Errorf("oauthclient: listen on loopback: %w", err)
	}
	return l, false, nil
}

// listen is net.Listen; tests replace it to simulate bind failures.
var listen = net.Listen

func randomString() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// handleCallback accepts exactly one GET /callback. The first request decides
// the outcome, whatever it carries; any later request is refused.
func (f *Flow) handleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	first := false
	f.claim.Do(func() { first = true })
	if !first {
		http.Error(w, "already handled", http.StatusGone)
		return
	}
	res := f.check(r.URL.Query())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Connection", "close")
	if res.err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(pageFailed))
	} else {
		_, _ = w.Write([]byte(pageConnected))
	}
	f.cb <- res
}

// check validates the redirect parameters: error, state, iss (RFC 9207), code.
func (f *Flow) check(q url.Values) callbackResult {
	if e := q.Get("error"); e != "" {
		if e == "access_denied" {
			return callbackResult{err: ErrCancelled}
		}
		return callbackResult{err: fmt.Errorf("%w: authorization server returned %s", ErrCallback, safeToken(e))}
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.state)) != 1 {
		return callbackResult{err: fmt.Errorf("%w: state mismatch", ErrCallback)}
	}
	if iss := q.Get("iss"); iss != "" {
		if iss != f.md.Issuer {
			return callbackResult{err: fmt.Errorf("%w: issuer mismatch", ErrCallback)}
		}
	} else if f.md.IssParameterSupported {
		return callbackResult{err: fmt.Errorf("%w: issuer missing", ErrCallback)}
	}
	code := q.Get("code")
	if code == "" {
		return callbackResult{err: fmt.Errorf("%w: no authorization code", ErrCallback)}
	}
	return callbackResult{code: code}
}

// safeToken keeps an OAuth error code short and printable.
func safeToken(s string) string {
	if len(s) > 40 {
		s = s[:40]
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return "error"
		}
	}
	return s
}

// Wait blocks until the browser returns, the flow times out, ctx is done or
// Cancel is called, then closes the listener and, on success, exchanges the
// code for tokens. It returns the credential to persist. Calling Wait again
// returns the first outcome.
func (f *Flow) Wait(ctx context.Context) (Credential, error) {
	f.waitMu.Lock()
	defer f.waitMu.Unlock()
	if f.done {
		return f.result, f.err
	}
	var cb callbackResult
	select {
	case cb = <-f.cb:
	case <-f.end:
		cb.err = ErrExpired
	case <-ctx.Done():
		cb.err = ErrCancelled
	}
	f.close()
	f.done = true
	if cb.err != nil {
		f.err = cb.err
		return Credential{}, f.err
	}
	f.result, f.err = f.exchange(ctx, cb.code)
	return f.result, f.err
}

func (f *Flow) exchange(ctx context.Context, code string) (Credential, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, f.cfg.client())
	tok, err := f.oc.Exchange(ctx, code,
		oauth2.VerifierOption(f.verifier),
		oauth2.SetAuthURLParam("resource", f.md.Resource))
	if err != nil {
		return Credential{}, tokenError("token exchange", err)
	}
	return f.cred.withToken(tok), nil
}

// Cancel stops the flow and closes the listener. A pending Wait returns ErrExpired
// (the flow timer calls Cancel, so timeout and cancellation look the same).
func (f *Flow) Cancel() {
	f.stop.Do(func() { close(f.end) })
	f.close()
}

func (f *Flow) close() {
	f.timer.Stop()
	f.shutdown()
}

// expire is the flow timer: it ends the wait and closes the listener.
func (f *Flow) expire() {
	f.stop.Do(func() { close(f.end) })
	f.shutdown()
}

func (f *Flow) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.srv.Shutdown(ctx); err != nil {
		_ = f.srv.Close()
	}
	// Shutdown misses a listener that Serve has not registered yet (a flow
	// cancelled right after Begin); closing it twice is harmless.
	_ = f.ln.Close()
}

// tokenError turns an oauth2 failure into an error that carries no response
// body, token or description, only the RFC 6749 error code and HTTP status.
func tokenError(what string, err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		status := 0
		if re.Response != nil {
			status = re.Response.StatusCode
		}
		return &TokenError{What: what, Code: safeToken(re.ErrorCode), Status: status}
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		// Keep only the cause class, never the URL (it may carry parameters).
		return fmt.Errorf("oauthclient: %s: %w", what, ue.Err)
	}
	return fmt.Errorf("oauthclient: %s failed", what)
}

// TokenError is a failed token-endpoint call.
type TokenError struct {
	What   string
	Code   string // RFC 6749 error code, may be empty
	Status int    // HTTP status, 0 when none
}

// Error implements error without any server-provided free text.
func (e *TokenError) Error() string {
	return fmt.Sprintf("oauthclient: %s: %s (HTTP %d)", e.What, e.Code, e.Status)
}

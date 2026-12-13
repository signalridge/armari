// Package aihttp provides the shared outbound HTTP client and endpoint
// validation used by AI domain adapters (embed, llm, rerank). Every hop
// enforces loopback/HTTPS rules, the privacy gate, per-provider rate limiting,
// Retry-After cooldowns, redirect validation, and redacted logging.
package aihttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/logging"
	"github.com/signalridge/armari/internal/platform/netutil"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

// DefaultTimeout is applied by NewClient when ClientConfig.Timeout <= 0.
const DefaultTimeout = 60 * time.Second

var (
	// ErrNonLoopbackEndpoint is returned when a non-loopback URL is used without AllowNonLoopback.
	ErrNonLoopbackEndpoint = errors.New("aihttp: non-loopback endpoint requires explicit permission")
	// ErrInvalidEndpoint is returned when an endpoint URL is malformed or uses a disallowed scheme.
	ErrInvalidEndpoint = errors.New("aihttp: invalid endpoint URL")
)

// RateLimiter enforces per-provider concurrency limits and 429 cooldown pauses.
type RateLimiter interface {
	Acquire(ctx context.Context, provider string) (release func(), err error)
	Pause(provider string, retryAfter time.Duration)
}

// ValidateEndpoint parses rawURL, checks that its scheme is http or https
// (case-insensitively), and enforces the loopback restriction and HTTPS
// requirement on non-loopback hosts.
func ValidateEndpoint(rawURL string, allowNonLoopback bool) (*url.URL, error) {
	return ValidateEndpointWithErrors(rawURL, allowNonLoopback, ErrInvalidEndpoint, ErrNonLoopbackEndpoint)
}

// ValidateEndpointWithErrors behaves like ValidateEndpoint while wrapping the
// returned error with caller-supplied sentinel errors alongside aihttp's
// sentinels so domain packages preserve their own errors.Is contracts.
func ValidateEndpointWithErrors(rawURL string, allowNonLoopback bool, invalidErr, nonLoopbackErr error) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, wrapEndpointError(invalidErr, ErrInvalidEndpoint, "empty URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, wrapEndpointError(invalidErr, ErrInvalidEndpoint, err.Error())
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, wrapEndpointError(invalidErr, ErrInvalidEndpoint, fmt.Sprintf("unsupported scheme %q", u.Scheme))
	}
	host := u.Hostname()
	if host == "" {
		return nil, wrapEndpointError(invalidErr, ErrInvalidEndpoint, "missing host")
	}
	if !netutil.IsLoopbackHost(host) {
		if !allowNonLoopback {
			return nil, wrapEndpointError(nonLoopbackErr, ErrNonLoopbackEndpoint, fmt.Sprintf("host %q is not loopback", host))
		}
		if scheme != "https" {
			return nil, wrapEndpointError(invalidErr, ErrInvalidEndpoint, fmt.Sprintf("non-loopback host %q requires https", host))
		}
	}
	return u, nil
}

func wrapEndpointError(callerSentinel, baseSentinel error, detail string) error {
	if callerSentinel == nil || callerSentinel == baseSentinel {
		return fmt.Errorf("%w: %s", baseSentinel, detail)
	}
	return fmt.Errorf("%w: %w: %s", callerSentinel, baseSentinel, detail)
}

// ClientConfig configures the policy-enforcing *http.Client constructed by NewClient.
type ClientConfig struct {
	Provider         string
	PrivacyKind      privacy.RequestKind
	Privacy          privacy.Checker
	AllowNonLoopback bool
	RateLimiter      RateLimiter
	Logger           *slog.Logger
	// LogPrefix optionally prefixes structured log messages (for example "embed"
	// or "rerank"). Defaults to "ai".
	LogPrefix     string
	BaseTransport http.RoundTripper
	Timeout       time.Duration
	// InvalidEndpointErr and NonLoopbackEndpointErr optionally wrap endpoint
	// validation failures with caller-specific sentinel errors.
	InvalidEndpointErr     error
	NonLoopbackEndpointErr error
	// OnAttempt optionally receives per-hop outcome telemetry for metrics or tests.
	OnAttempt func(req *http.Request, status int, dur time.Duration, err error)
}

// NewClient constructs an *http.Client whose RoundTripper and CheckRedirect
// enforce endpoint validation, privacy policy, rate limiting, and redacted
// logging on every hop.
func NewClient(cfg ClientConfig) *http.Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	base := cfg.BaseTransport
	if base == nil {
		base = http.DefaultTransport
	}
	prefix := strings.TrimSpace(cfg.LogPrefix)
	if prefix == "" {
		prefix = "ai"
	}
	provider := strings.TrimSpace(cfg.Provider)
	invalidErr := cfg.InvalidEndpointErr
	if invalidErr == nil {
		invalidErr = ErrInvalidEndpoint
	}
	nonLoopbackErr := cfg.NonLoopbackEndpointErr
	if nonLoopbackErr == nil {
		nonLoopbackErr = ErrNonLoopbackEndpoint
	}

	rt := &policyTransport{
		base:             base,
		provider:         provider,
		privacyKind:      cfg.PrivacyKind,
		privacy:          cfg.Privacy,
		allowNonLoopback: cfg.AllowNonLoopback,
		rateLimiter:      cfg.RateLimiter,
		logger:           cfg.Logger,
		logPrefix:        prefix,
		invalidErr:       invalidErr,
		nonLoopbackErr:   nonLoopbackErr,
		onAttempt:        cfg.OnAttempt,
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req == nil || req.URL == nil {
				return wrapEndpointError(invalidErr, ErrInvalidEndpoint, "missing redirect URL")
			}
			if _, err := ValidateEndpointWithErrors(req.URL.String(), cfg.AllowNonLoopback, invalidErr, nonLoopbackErr); err != nil {
				return fmt.Errorf("redirect blocked: %w", err)
			}
			if err := privacy.CheckRedirect(req, via, cfg.Privacy, cfg.PrivacyKind, provider); err != nil {
				return fmt.Errorf("redirect blocked: %w", err)
			}
			return nil
		},
	}
}

type policyTransport struct {
	base             http.RoundTripper
	provider         string
	privacyKind      privacy.RequestKind
	privacy          privacy.Checker
	allowNonLoopback bool
	rateLimiter      RateLimiter
	logger           *slog.Logger
	logPrefix        string
	invalidErr       error
	nonLoopbackErr   error
	onAttempt        func(req *http.Request, status int, dur time.Duration, err error)
}

func (t *policyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, wrapEndpointError(t.invalidErr, ErrInvalidEndpoint, "missing request URL")
	}

	if _, err := ValidateEndpointWithErrors(req.URL.String(), t.allowNonLoopback, t.invalidErr, t.nonLoopbackErr); err != nil {
		t.recordAttempt(req, 0, 0, err)
		return nil, err
	}

	if t.privacy != nil {
		ctx := req.Context()
		meta, ok := privacy.RequestMetaFromContext(ctx)
		if !ok {
			meta = privacy.RequestMeta{
				Kind:   t.privacyKind,
				Source: t.provider,
			}
		} else {
			if meta.Kind == "" {
				meta.Kind = t.privacyKind
			}
			if meta.Source == "" {
				meta.Source = t.provider
			}
		}
		var checkErr error
		if cc, ok := t.privacy.(privacy.ContextChecker); ok {
			checkErr = cc.CheckContext(ctx, meta, req.URL)
		} else {
			checkErr = t.privacy.Check(meta, req.URL)
		}
		if checkErr != nil {
			t.recordAttempt(req, 0, 0, checkErr)
			return nil, checkErr
		}
		if !ok {
			req = req.Clone(privacy.WithRequestMeta(ctx, meta))
		}
	}

	var release func()
	if t.rateLimiter != nil && t.provider != "" {
		rel, err := t.rateLimiter.Acquire(req.Context(), t.provider)
		if err != nil {
			t.recordAttempt(req, 0, 0, err)
			return nil, err
		}
		release = rel
	}

	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	dur := time.Since(start)
	if err != nil {
		if release != nil {
			release()
		}
		t.recordAttempt(req, 0, dur, err)
		return nil, err
	}

	if resp.StatusCode == http.StatusTooManyRequests && t.rateLimiter != nil && t.provider != "" {
		t.rateLimiter.Pause(t.provider, retryafter.Parse(resp.Header.Get("Retry-After"), time.Now()))
	}

	t.recordAttempt(req, resp.StatusCode, dur, nil)

	if release != nil {
		if resp.Body == nil || resp.Body == http.NoBody {
			release()
		} else {
			resp.Body = &releaseOnCloseBody{ReadCloser: resp.Body, release: release}
		}
	}
	return resp, nil
}

func (t *policyTransport) recordAttempt(req *http.Request, status int, dur time.Duration, err error) {
	if t.onAttempt != nil {
		t.onAttempt(req, status, dur, err)
	}
	t.logAttempt(req, status, dur, err)
}

func (t *policyTransport) logAttempt(req *http.Request, status int, dur time.Duration, err error) {
	if t.logger == nil {
		return
	}
	var reqURL *url.URL
	var method string
	ctx := context.Background()
	if req != nil {
		reqURL = req.URL
		method = req.Method
		ctx = req.Context()
	}
	attrs := []slog.Attr{
		slog.String("provider", t.provider),
		slog.String("kind", string(t.privacyKind)),
		slog.String("method", method),
		slog.String("url", SanitizeURLForLog(reqURL)),
		slog.Int64("duration_ms", dur.Milliseconds()),
	}
	if status > 0 {
		attrs = append(attrs, slog.Int("status", status))
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", logging.RedactString(err.Error())))
		t.logger.LogAttrs(ctx, slog.LevelWarn, t.logPrefix+" outbound request failed", attrs...)
		return
	}
	level := slog.LevelDebug
	if status >= 400 {
		level = slog.LevelWarn
	}
	t.logger.LogAttrs(ctx, level, t.logPrefix+" outbound request completed", attrs...)
}

// SanitizeURLForLog removes userinfo, query parameters, and fragments so API
// keys or signed tokens never appear in logs even if a plain slog.Logger is used.
func SanitizeURLForLog(u *url.URL) string {
	if u == nil {
		return ""
	}
	clean := url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path,
	}
	return logging.RedactString(clean.String())
}

type releaseOnCloseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

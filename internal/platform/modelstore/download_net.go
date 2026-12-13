package modelstore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// DefaultHuggingFaceBaseURL is the canonical HTTPS host for pinned HF file downloads.
	DefaultHuggingFaceBaseURL = "https://huggingface.co"

	maxDownloadRedirects   = 5
	responseHeaderDeadline = 30 * time.Second
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix   = netip.MustParsePrefix("0.0.0.0/8")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	reservedV4      = netip.MustParsePrefix("240.0.0.0/4")
)

// ValidateDownloadURL checks that rawURL is permitted for model downloads.
// Production mode requires HTTPS, no userinfo or fragment, default port (empty or 443),
// no private/loopback IP literals, and an allowlisted Hugging Face host.
func ValidateDownloadURL(rawURL string, allowCustomBase bool) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid url %q: %v", ErrDownloadUnavailable, rawURL, err)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: url userinfo is forbidden", ErrDownloadUnavailable)
	}
	if parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: url fragment is forbidden", ErrDownloadUnavailable)
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return nil, fmt.Errorf("%w: missing host in %q", ErrDownloadUnavailable, rawURL)
	}

	if allowCustomBase && (host == "127.0.0.1" || host == "::1" || host == "localhost") {
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return nil, fmt.Errorf("%w: unsupported test scheme %q", ErrDownloadUnavailable, parsed.Scheme)
		}
		return parsed, nil
	}

	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("%w: model downloads require https, got %q", ErrDownloadUnavailable, parsed.Scheme)
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return nil, fmt.Errorf("%w: non-standard port %q is forbidden for model downloads", ErrDownloadUnavailable, port)
	}
	if ip, err := netip.ParseAddr(host); err == nil && isDisallowedIP(ip) {
		return nil, fmt.Errorf("%w: blocked non-public address %s", ErrDownloadUnavailable, ip)
	}
	if !isAllowedDownloadHost(host) {
		return nil, fmt.Errorf("%w: disallowed model host %q", ErrDownloadUnavailable, host)
	}
	return parsed, nil
}

func isAllowedDownloadHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	switch host {
	case "huggingface.co", "hf.co", "cdn-lfs.huggingface.co", "cdn-lfs-us-1.huggingface.co", "cas-bridge.xethub.hf.co":
		return true
	}
	if strings.HasSuffix(host, ".hf.co") || strings.HasSuffix(host, ".huggingface.co") || strings.HasSuffix(host, ".xethub.hf.co") {
		return true
	}
	return false
}

func isDisallowedIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		if thisNetPrefix.Contains(addr) ||
			cgnatPrefix.Contains(addr) ||
			benchmarkPrefix.Contains(addr) ||
			reservedV4.Contains(addr) {
			return true
		}
	}
	return false
}

func hasProxyEnv() bool {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

// NewHardenedTransport returns an *http.Transport suitable for wrapping by privacy.WrapClient
// that enforces non-public IP blocking on every dial and sets a header timeout without
// imposing a short overall body deadline on multi-hundred-MB downloads.
func NewHardenedTransport(base *http.Transport, allowLocalhost bool) *http.Transport {
	var tr *http.Transport
	if base != nil {
		tr = base.Clone()
	} else {
		tr = http.DefaultTransport.(*http.Transport).Clone()
	}
	if tr.ResponseHeaderTimeout == 0 {
		tr.ResponseHeaderTimeout = responseHeaderDeadline
	}
	if !allowLocalhost && !hasProxyEnv() {
		tr.DialContext = hardenedDialContext(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
	}
	return tr
}

func hardenedDialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if isDisallowedIP(ip) {
				return nil, fmt.Errorf("%w: blocked non-public address %s", ErrDownloadUnavailable, ip)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if isDisallowedIP(ip) {
				return nil, fmt.Errorf("%w: host %s resolved to disallowed IP %s", ErrDownloadUnavailable, host, ip)
			}
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("%w: no addresses for %s", ErrProviderUnavailable, host)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
	}
}

type ssrfGuardRoundTripper struct {
	base           http.RoundTripper
	allowLocalhost bool
}

func (g *ssrfGuardRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("%w: missing request URL", ErrDownloadUnavailable)
	}
	if req.URL.User != nil {
		return nil, fmt.Errorf("%w: url userinfo is forbidden", ErrDownloadUnavailable)
	}
	if req.URL.Fragment != "" {
		return nil, fmt.Errorf("%w: url fragment is forbidden", ErrDownloadUnavailable)
	}
	host := strings.ToLower(req.URL.Hostname())
	isTestLocal := g.allowLocalhost && (host == "127.0.0.1" || host == "::1" || host == "localhost")
	if !isTestLocal {
		if req.URL.Scheme != "https" {
			return nil, fmt.Errorf("%w: model downloads require https, got %q", ErrDownloadUnavailable, req.URL.Scheme)
		}
		if port := req.URL.Port(); port != "" && port != "443" {
			return nil, fmt.Errorf("%w: non-standard port %q is forbidden", ErrDownloadUnavailable, port)
		}
		if ip, err := netip.ParseAddr(host); err == nil && isDisallowedIP(ip) {
			return nil, fmt.Errorf("%w: blocked non-public address %s", ErrDownloadUnavailable, ip)
		}
	}
	return g.base.RoundTrip(req)
}

// NewDownloadHTTPClient constructs a hardened HTTP client preserving baseClient's
// outer RoundTripper (e.g. privacy.WrapClient) while enforcing SSRF IP checks,
// DialContext public-IP pinning when baseClient has no custom Transport (or wraps
// an *http.Transport), and strict single-hop CDN redirect rules.
func NewDownloadHTTPClient(baseClient *http.Client, allowLocalhost bool) *http.Client {
	var baseRT http.RoundTripper
	switch {
	case baseClient == nil || baseClient.Transport == nil:
		baseRT = NewHardenedTransport(nil, allowLocalhost)
	default:
		if httpTr, ok := baseClient.Transport.(*http.Transport); ok {
			baseRT = NewHardenedTransport(httpTr, allowLocalhost)
		} else {
			baseRT = baseClient.Transport
		}
	}

	client := &http.Client{
		Transport: &ssrfGuardRoundTripper{
			base:           baseRT,
			allowLocalhost: allowLocalhost,
		},
	}
	if baseClient != nil && baseClient.Timeout > 0 {
		client.Timeout = baseClient.Timeout
	}

	var prevCheckRedirect func(*http.Request, []*http.Request) error
	if baseClient != nil {
		prevCheckRedirect = baseClient.CheckRedirect
	}

	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxDownloadRedirects {
			return fmt.Errorf("%w: too many redirects", ErrProviderUnavailable)
		}
		if prevCheckRedirect != nil {
			if err := prevCheckRedirect(req, via); err != nil {
				return err
			}
		}
		if req.URL == nil {
			return fmt.Errorf("%w: missing redirect URL", ErrDownloadUnavailable)
		}
		if req.URL.User != nil || req.URL.Fragment != "" {
			return fmt.Errorf("%w: unsafe redirect URL userinfo/fragment", ErrDownloadUnavailable)
		}
		host := strings.ToLower(req.URL.Hostname())
		if allowLocalhost && (host == "127.0.0.1" || host == "::1" || host == "localhost") {
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w: unsafe redirect scheme %q", ErrDownloadUnavailable, req.URL.Scheme)
			}
			return nil
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("%w: redirect downgraded scheme to %q", ErrDownloadUnavailable, req.URL.Scheme)
		}
		if port := req.URL.Port(); port != "" && port != "443" {
			return fmt.Errorf("%w: redirect to non-standard port %q forbidden", ErrDownloadUnavailable, port)
		}
		if ip, err := netip.ParseAddr(host); err == nil && isDisallowedIP(ip) {
			return fmt.Errorf("%w: redirect to non-public address %s forbidden", ErrDownloadUnavailable, ip)
		}
		if !isAllowedDownloadHost(host) {
			// Permit at most a single redirect hop from an allowlisted Hugging Face host
			// to a CDN URL; multi-hop off-host chains are always rejected.
			if len(via) == 1 && isAllowedDownloadHost(via[0].URL.Hostname()) {
				return nil
			}
			return fmt.Errorf("%w: disallowed redirect host %q", ErrDownloadUnavailable, host)
		}
		return nil
	}
	return client
}

func buildHuggingFaceFileURL(baseURL, canonicalID, revision, relPath string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultHuggingFaceBaseURL
	}
	if !IsSafeCacheRelativePath(relPath) {
		return "", formatVerificationErr("unsafe file path %q", relPath)
	}
	u := fmt.Sprintf("%s/%s/resolve/%s/%s", base, canonicalID, url.PathEscape(revision), relPath)
	return u, nil
}

// isNetworkTransportError reports whether err represents a genuine network/socket/DNS/TLS
// failure rather than a policy/privacy/validation block wrapped inside *url.Error.
func isNetworkTransportError(err error) bool {
	if err == nil || errors.Is(err, ErrDownloadUnavailable) {
		return false
	}
	target := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		target = urlErr.Err
	}
	if errors.Is(target, ErrDownloadUnavailable) {
		return false
	}
	if errors.Is(target, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	// Only treat inner errors as net.Error after unwrapping outer *url.Error so
	// arbitrary non-network errors (e.g. privacy.DeniedError) do not match net.Error via url.Error.
	if errors.As(target, &netErr) {
		return true
	}
	return false
}

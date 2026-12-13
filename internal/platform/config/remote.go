package config

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/platform/netutil"
)

// RemoteSettings configures the optional remote listener, TLS or trusted proxy
// termination, public root URL, and same-origin Web UI bundle serving
// (spec.md §22.1, §22.6, M-C-30, M-R-02..04).
type RemoteSettings struct {
	Enabled        bool     `toml:"enabled" sensitive:"false" reload:"restart"`
	Listen         string   `toml:"listen" sensitive:"false" reload:"restart"`
	PublicURL      string   `toml:"public_url" sensitive:"false" reload:"restart"`
	TLSCert        string   `toml:"tls_cert" sensitive:"false" reload:"restart"`
	TLSKey         string   `toml:"tls_key" sensitive:"false" reload:"restart"`
	TrustedProxies []string `toml:"trusted_proxies,omitempty" sensitive:"false" reload:"restart"`
	WebUIEnabled   bool     `toml:"web_ui_enabled" sensitive:"false" reload:"restart"`
	// AllowDynamicRegistration publishes OAuth Dynamic Client Registration
	// (RFC 7591, POST /oauth/register) on the remote listener. Off by default;
	// registered clients are always unverified.
	AllowDynamicRegistration bool `toml:"allow_dynamic_registration" sensitive:"false" reload:"restart"`
}

// Validate checks remote listener, TLS/trusted-proxy, and root-path public URL rules.
func (r RemoteSettings) Validate() error {
	listen := strings.TrimSpace(r.Listen)
	pubURL := strings.TrimSpace(r.PublicURL)
	cert := strings.TrimSpace(r.TLSCert)
	key := strings.TrimSpace(r.TLSKey)

	if containsControlChars(listen) {
		return fmt.Errorf("%w: remote.listen contains control characters", ErrInvalidValue)
	}
	if containsControlChars(pubURL) {
		return fmt.Errorf("%w: remote.public_url contains control characters", ErrInvalidValue)
	}
	if containsControlChars(cert) || containsControlChars(key) {
		return fmt.Errorf("%w: remote TLS path contains control characters", ErrInvalidValue)
	}
	if (cert == "") != (key == "") {
		return fmt.Errorf("%w: remote.tls_cert and remote.tls_key must both be set together", ErrInvalidValue)
	}

	if listen != "" {
		if err := validateRemoteListenAddr(listen); err != nil {
			return err
		}
	}
	if pubURL != "" {
		if err := validateRemotePublicURL(pubURL); err != nil {
			return err
		}
	}
	for _, rawProxy := range r.TrustedProxies {
		p := strings.TrimSpace(rawProxy)
		if p == "" || containsControlChars(p) {
			return fmt.Errorf("%w: invalid remote.trusted_proxies entry %q", ErrInvalidValue, rawProxy)
		}
		if _, err := ParseTrustedProxy(p); err != nil {
			return fmt.Errorf("%w: remote.trusted_proxies %q: %v", ErrInvalidValue, rawProxy, err)
		}
	}

	if r.Enabled {
		if listen == "" {
			return fmt.Errorf("%w: remote.listen is required when remote.enabled = true (no default port)", ErrInvalidValue)
		}
		if pubURL == "" {
			return fmt.Errorf("%w: remote.public_url is required when remote.enabled = true", ErrInvalidValue)
		}
		hasTLS := cert != "" && key != ""
		if !hasTLS && len(r.TrustedProxies) == 0 {
			return fmt.Errorf("%w: remote.enabled requires TLS (remote.tls_cert + remote.tls_key) or remote.trusted_proxies (plaintext remote serving is forbidden)", ErrInvalidValue)
		}
	}
	return nil
}

// ParseTrustedProxy parses an IP address (converted to a single-host /32 or /128
// prefix) or CIDR prefix for remote.trusted_proxies, rejecting wildcard (/0) and
// unspecified prefixes.
func ParseTrustedProxy(raw string) (netip.Prefix, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Prefix{}, fmt.Errorf("empty trusted proxy entry")
	}
	var p netip.Prefix
	if strings.Contains(s, "/") {
		parsed, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		p = netip.PrefixFrom(parsed.Addr().Unmap(), parsed.Bits())
		if parsed.Addr().Is4In6() {
			// Preserve the narrower IPv4 mask bit count relative to IPv4 bitlen.
			p = netip.PrefixFrom(parsed.Addr().Unmap(), parsed.Bits()-96)
		}
		p = p.Masked()
	} else {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		addr = addr.Unmap()
		p = netip.PrefixFrom(addr, addr.BitLen())
	}
	if !p.IsValid() || p.Bits() == 0 || p.Addr().IsUnspecified() {
		return netip.Prefix{}, fmt.Errorf("wildcard or unspecified trusted proxy %q is forbidden", s)
	}
	return p, nil
}

func validateRemoteListenAddr(listen string) error {
	host, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("%w: remote.listen %q must be host:port: %v", ErrInvalidValue, listen, err)
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("%w: remote.listen %q must specify a bind host", ErrInvalidValue, listen)
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("%w: remote.listen port %q must be in [1, 65535]", ErrInvalidValue, portStr)
	}
	return nil
}

func validateRemotePublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: remote.public_url is not a valid URL: %v", ErrInvalidValue, err)
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%w: remote.public_url missing host", ErrInvalidValue)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !netutil.IsLoopbackHost(u.Hostname()) {
			return fmt.Errorf("%w: remote.public_url %q must use https for non-loopback hosts", ErrInvalidValue, raw)
		}
	default:
		return fmt.Errorf("%w: remote.public_url unsupported scheme %q (want https)", ErrInvalidValue, u.Scheme)
	}
	if err := rejectURLCredentials("remote.public_url", u); err != nil {
		return err
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: remote.public_url must not include query or fragment", ErrInvalidValue)
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("%w: remote.public_url %q must use root path only (path prefixes are not supported in v1)", ErrInvalidValue, raw)
	}
	return validatePortString(u.Port(), "remote.public_url")
}

func disableRemote(r *RemoteSettings) {
	r.Enabled = false
	r.WebUIEnabled = false
}

func loadRemoteSection(res *LoadResult, rawRemote any) {
	m, ok := rawRemote.(map[string]any)
	if !ok {
		recordSecurityFailure(res, "remote", fmt.Sprintf("remote: expected table, got %T", rawRemote))
		disableRemote(&res.Config.Remote)
		return
	}
	filtered := filterSectionBySchema(m, "", "remote")
	var wrap struct {
		Remote RemoteSettings `toml:"remote"`
	}
	wrap.Remote = res.Config.Remote
	if len(filtered) > 0 {
		if err := decodeRawSubset(map[string]any{"remote": filtered}, &wrap); err != nil {
			recordSecurityFailure(res, "remote", err.Error())
		} else if err := wrap.Remote.Validate(); err != nil {
			recordSecurityFailure(res, "remote", err.Error())
		} else if res.Capabilities.RemoteAllowed {
			res.Config.Remote = wrap.Remote
		}
	}
	if !res.Capabilities.RemoteAllowed {
		disableRemote(&res.Config.Remote)
	}
}

package authn

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/signalridge/armari/internal/platform/errs"
)

// RemoteListenConfig configures the remote HTTPS / trusted-proxy listener (M-R-02, M-R-03, M-R-04).
type RemoteListenConfig struct {
	// Addr is the explicit listen address (e.g. "0.0.0.0:8443" or "127.0.0.1:8443").
	// Remote has no default port and must be configured explicitly (M-C-30).
	Addr string

	// PublicURL is the canonical root URL advertised in OAuth metadata and
	// resource identifiers (e.g. "https://armari.example.com"). Path prefixes
	// are rejected in v1 (M-R-04). Never derived from X-Forwarded-* headers.
	PublicURL string

	// TLSCertFile and TLSKeyFile configure direct TLS termination.
	TLSCertFile string
	TLSKeyFile  string

	// TrustedProxies lists peer IP/CIDR prefixes allowed to terminate TLS
	// upstream (e.g. Tailscale serve or local reverse proxy, M-R-03).
	TrustedProxies []netip.Prefix

	// AllowInsecureLoopbackForTest permits http:// loopback PublicURL in
	// automated httptest suites only. Never set in production.
	AllowInsecureLoopbackForTest bool
}

// ValidatedRemoteConfig holds normalized values produced by ValidateRemoteListenConfig.
type ValidatedRemoteConfig struct {
	Addr           string
	PublicURL      string
	AllowedHost    string
	UseTLS         bool
	TrustedProxies []netip.Prefix
}

// ValidateRemoteListenConfig enforces §22.1 (M-R-02, M-R-03, M-R-04):
//   - Addr must be explicitly configured (no default port).
//   - Non-loopback Addr requires either TLS cert+key OR explicit TrustedProxies.
//   - PublicURL must be a root-path URL (no path prefix, query, fragment, or userinfo)
//     with https scheme (unless AllowInsecureLoopbackForTest on loopback).
func ValidateRemoteListenConfig(cfg RemoteListenConfig) (ValidatedRemoteConfig, error) {
	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		return ValidatedRemoteConfig{}, errs.New(errs.CodeInvalidArgument, "remote listen address must be explicitly configured")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || strings.TrimSpace(port) == "" {
		return ValidatedRemoteConfig{}, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid remote listen address %q", addr), err)
	}

	cert := strings.TrimSpace(cfg.TLSCertFile)
	key := strings.TrimSpace(cfg.TLSKeyFile)
	if (cert == "") != (key == "") {
		return ValidatedRemoteConfig{}, errs.New(errs.CodeInvalidArgument, "both tlsCertFile and tlsKeyFile must be configured together")
	}
	useTLS := cert != "" && key != ""
	hasProxies := len(cfg.TrustedProxies) > 0

	if !isLoopbackBindHost(host) && !useTLS && !hasProxies {
		return ValidatedRemoteConfig{}, errs.New(errs.CodePolicyDenied, "binding a non-loopback remote address requires TLS certificates or explicit trustedProxies")
	}

	pubRaw := strings.TrimSpace(cfg.PublicURL)
	if pubRaw == "" {
		return ValidatedRemoteConfig{}, errs.New(errs.CodeInvalidArgument, "remote publicUrl is required")
	}
	u, err := url.Parse(pubRaw)
	if err != nil || u.Host == "" {
		return ValidatedRemoteConfig{}, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid remote publicUrl %q", pubRaw), err)
	}
	if u.User != nil {
		return ValidatedRemoteConfig{}, errs.New(errs.CodeInvalidArgument, "remote publicUrl must not include userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" || strings.Contains(pubRaw, "#") {
		return ValidatedRemoteConfig{}, errs.New(errs.CodeInvalidArgument, "remote publicUrl must not include query or fragment")
	}
	if u.Path != "" && u.Path != "/" {
		return ValidatedRemoteConfig{}, errs.New(errs.CodeInvalidArgument, "remote publicUrl path prefixes are not supported in v1; deploy at root path")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !cfg.AllowInsecureLoopbackForTest || !isLoopbackBindHost(u.Hostname()) {
			return ValidatedRemoteConfig{}, errs.New(errs.CodePolicyDenied, "remote publicUrl must use https")
		}
	default:
		return ValidatedRemoteConfig{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported remote publicUrl scheme %q", u.Scheme))
	}

	normPublic := scheme + "://" + strings.ToLower(u.Host)
	proxies := append([]netip.Prefix(nil), cfg.TrustedProxies...)
	return ValidatedRemoteConfig{
		Addr:           addr,
		PublicURL:      normPublic,
		AllowedHost:    strings.ToLower(u.Host),
		UseTLS:         useTLS,
		TrustedProxies: proxies,
	}, nil
}

// ParseTrustedProxies parses IP addresses (converted to /32 or /128) and CIDR
// prefixes into netip.Prefix slices.
func ParseTrustedProxies(raw []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "/") {
			p, err := netip.ParsePrefix(trimmed)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", trimmed, err)
			}
			if p.Bits() == 0 {
				return nil, fmt.Errorf("wildcard trusted proxy CIDR %q is not allowed", trimmed)
			}
			// Wide ranges are accepted for the listener peer check; forwarded
			// headers are trusted only from narrow ones (NarrowForwardedProxies).
			if p.Addr().Is4In6() {
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
				if !p.IsValid() {
					return nil, fmt.Errorf("invalid trusted proxy CIDR %q", trimmed)
				}
			}
			out = append(out, p.Masked())
			continue
		}
		ip, err := netip.ParseAddr(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy IP %q: %w", trimmed, err)
		}
		if ip.IsUnspecified() {
			return nil, fmt.Errorf("unspecified trusted proxy IP %q is not allowed", trimmed)
		}
		ip = ip.Unmap()
		bits := 32
		if ip.Is6() {
			bits = 128
		}
		out = append(out, netip.PrefixFrom(ip, bits))
	}
	return out, nil
}

// minTrustedProxyBits is the widest prefix whose X-Forwarded-For is believed: a
// /8 would let any LAN host pose as the proxy and spoof client addresses.
func minTrustedProxyBits(a netip.Addr) int {
	if a.Is4() || a.Is4In6() {
		return 24
	}
	return 64
}

func isLoopbackBindHost(host string) bool {
	h := strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(host, "]"), "["))
	if strings.EqualFold(h, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.IsLoopback()
}

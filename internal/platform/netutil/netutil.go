// Package netutil provides canonical loopback host checks and URL origin
// normalization shared across platform, domain, and transport layers.
package netutil

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

// IsLoopbackHost reports whether host (without port) refers to a loopback
// hostname or IP address. It trims whitespace, accepts bracketed IPv6 literals,
// ignores a single trailing DNS root dot, matches "localhost" and
// "*.localhost" case-insensitively, and checks IP literals via netip.ParseAddr.
func IsLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if !(strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]")) {
			return false
		}
		inner := host[1 : len(host)-1]
		if inner == "" {
			return false
		}
		addr, err := netip.ParseAddr(inner)
		return err == nil && addr.Unmap().IsLoopback()
	}

	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return false
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || (strings.HasSuffix(lower, ".localhost") && !strings.HasPrefix(lower, ".")) {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

// DefaultPort returns the default TCP port for http ("80") or https ("443"),
// or "" for other schemes.
func DefaultPort(scheme string) string {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// FormatHostPort formats a normalized host (without surrounding brackets) and
// optional port, bracketing IPv6 literals.
func FormatHostPort(host, port string) string {
	formatted := host
	if strings.Contains(host, ":") {
		formatted = "[" + host + "]"
	}
	if port != "" {
		return formatted + ":" + port
	}
	return formatted
}

// NormalizeApprovalOrigin canonicalizes u into "scheme://host:port" using a
// lowercased scheme and host, an explicit default port (80 for http, 443 for
// https), bracketed IPv6 literals, and no trailing DNS dot. It rejects nil
// URLs, embedded userinfo credentials, non-http/https schemes, and empty hosts.
func NormalizeApprovalOrigin(u *url.URL) (string, error) {
	if u == nil {
		return "", errors.New("nil URL")
	}
	if u.User != nil {
		return "", errors.New("URL must not embed credentials")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", errors.New("missing host")
	}
	port := u.Port()
	if port == "" {
		port = DefaultPort(scheme)
	}
	return scheme + "://" + FormatHostPort(host, port), nil
}

// SameOrigin reports whether a and b normalize to the same http/https origin.
func SameOrigin(a, b *url.URL) bool {
	oa, errA := NormalizeApprovalOrigin(a)
	ob, errB := NormalizeApprovalOrigin(b)
	return errA == nil && errB == nil && oa == ob
}

package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
)

// Disallowed CIMD IP prefixes beyond stdlib IsLoopback/IsPrivate/IsLinkLocal/IsUnspecified/IsMulticast:
// RFC 6598 CGNAT / Tailscale (100.64.0.0/10), RFC 1122 "this network" (0.0.0.0/8),
// RFC 2544 benchmarking (198.18.0.0/15), documentation ranges, broadcast, and reserved IPv4.
var extraDisallowedCIMDPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	// IPv6 transition ranges that embed (possibly private) IPv4 addresses.
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64 (RFC 6052)
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64 (RFC 8215)
	netip.MustParsePrefix("2002::/16"),      // 6to4 (RFC 3056)
	netip.MustParsePrefix("2001::/32"),      // Teredo (RFC 4380)
}

// newSSRFProtectedCIMDClient constructs an HTTP client whose DialContext resolves
// DNS once, fails closed on any resolution error, rejects all disallowed IP ranges
// (including Tailscale/CGNAT 100.64.0.0/10), and dials the validated IP directly
// to eliminate TOCTOU DNS rebinding.
func newSSRFProtectedCIMDClient(allowLoopback bool) *http.Client {
	dialer := &net.Dialer{Timeout: 4 * time.Second}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid CIMD dial target %q: %w", addr, err)
		}
		safeIP, err := resolveAndValidateCIMDHost(ctx, host, allowLoopback)
		if err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
	}
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects are not allowed for CIMD metadata fetch")
		},
	}
}

func resolveAndValidateCIMDHost(ctx context.Context, host string, allowLoopback bool) (netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		uip := ip.Unmap()
		if !allowLoopback && IsDisallowedCIMDIP(uip) {
			return netip.Addr{}, fmt.Errorf("CIMD host IP %s is disallowed", uip)
		}
		return uip, nil
	}
	if !allowLoopback {
		lower := strings.ToLower(strings.TrimSuffix(host, "."))
		if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
			return netip.Addr{}, fmt.Errorf("CIMD host %q is disallowed", host)
		}
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return netip.Addr{}, fmt.Errorf("CIMD DNS resolution failed for %q: %w", host, err)
	}
	var chosen netip.Addr
	for _, ipAddr := range ips {
		addr, ok := netip.AddrFromSlice(ipAddr.IP)
		if !ok {
			return netip.Addr{}, fmt.Errorf("CIMD DNS returned invalid IP for %q", host)
		}
		uip := addr.Unmap()
		if !allowLoopback && IsDisallowedCIMDIP(uip) {
			return netip.Addr{}, fmt.Errorf("CIMD host %q resolved to disallowed IP %s", host, uip)
		}
		if !chosen.IsValid() {
			chosen = uip
		}
	}
	if !chosen.IsValid() {
		return netip.Addr{}, fmt.Errorf("CIMD DNS returned no usable IP for %q", host)
	}
	return chosen, nil
}

// IsDisallowedCIMDIP reports whether ip is non-global or belongs to any private,
// loopback, link-local, CGNAT/Tailscale (100.64.0.0/10), benchmarking, or
// documentation address range.
func IsDisallowedCIMDIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	for _, p := range extraDisallowedCIMDPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) fetchAndCacheCIMD(ctx context.Context, metadataURL string) (device.OAuthClientRecord, error) {
	if err := validateCIMDURL(ctx, metadataURL, s.allowLoopCIMD); err != nil {
		return device.OAuthClientRecord{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return device.OAuthClientRecord{}, fmt.Errorf("build CIMD request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.cimdClient.Do(req)
	if err != nil {
		return device.OAuthClientRecord{}, fmt.Errorf("fetch CIMD metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return device.OAuthClientRecord{}, fmt.Errorf("CIMD metadata returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCIMDBytes+1))
	if err != nil {
		return device.OAuthClientRecord{}, fmt.Errorf("read CIMD metadata: %w", err)
	}
	if len(body) > maxCIMDBytes {
		return device.OAuthClientRecord{}, errors.New("CIMD metadata exceeds size limit")
	}

	var doc struct {
		ClientID                string   `json:"client_id"`
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return device.OAuthClientRecord{}, fmt.Errorf("parse CIMD JSON: %w", err)
	}
	if doc.ClientID != metadataURL {
		return device.OAuthClientRecord{}, errors.New("CIMD document client_id does not match URL")
	}
	if len(doc.RedirectURIs) == 0 {
		return device.OAuthClientRecord{}, errors.New("CIMD document has no redirect_uris")
	}
	for _, ruri := range doc.RedirectURIs {
		if err := device.ValidateOAuthRedirectURI(ruri); err != nil {
			return device.OAuthClientRecord{}, err
		}
	}
	authMethod := strings.TrimSpace(doc.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	if authMethod != "none" {
		return device.OAuthClientRecord{}, errors.New("CIMD clients must use public auth method 'none'")
	}

	cachedUntil := s.now().Add(DefaultCIMDCacheTTL).UnixMilli()
	return s.device.UpsertOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:                metadataURL,
		Kind:                    device.OAuthClientCIMD,
		Name:                    strings.TrimSpace(doc.ClientName),
		RedirectURIs:            doc.RedirectURIs,
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		Scopes:                  s.tokens.Policy().AllowedScopes(),
		MetadataURL:             metadataURL,
		CachedUntil:             &cachedUntil,
	})
}

func (s *Server) isCIMDBlockedByNetworkMode(ctx context.Context, libraryID string) bool {
	if libraryID == "" {
		return false
	}
	lib, err := s.device.GetLibrary(ctx, libraryID)
	if err != nil {
		return false
	}
	return lib.NetworkMode == device.NetworkNoUpstream || lib.NetworkMode == device.NetworkOffline
}

func isHTTPSClientIDURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Scheme, "https") && u.Host != "" && u.Path != "" && u.Path != "/"
}

func validateCIMDURL(ctx context.Context, raw string, allowLoopback bool) error {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.Path == "" || u.Path == "/" {
		return errors.New("CIMD client_id must be a non-root HTTPS URL")
	}
	if u.User != nil {
		return errors.New("CIMD URL must not contain userinfo")
	}
	if strings.Contains(raw, "#") {
		return errors.New("CIMD URL must not contain a fragment")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return errors.New("CIMD URL must not contain dot segments")
		}
	}
	if !allowLoopback {
		if _, err := resolveAndValidateCIMDHost(ctx, u.Hostname(), false); err != nil {
			return err
		}
	}
	return nil
}

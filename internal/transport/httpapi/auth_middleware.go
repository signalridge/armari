package httpapi

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/netutil"
	"github.com/signalridge/armari/internal/transport/authn"
)

func (h *apiHandler) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.cfg.Remote == nil && !h.cfg.DisableHostCheck && !isLoopbackHostHeader(r.Host) {
			h.writeOpError(w, r, errs.New(errs.CodeForbidden, "invalid Host header for local endpoint"))
			return
		}

		allowed := normalizeOriginSet(h.allowedOrigins())
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin != "" {
			if !isOriginAllowed(origin, allowed) {
				h.writeOpError(w, r, errs.New(errs.CodePolicyDenied, "origin is not allowed"))
				return
			}
		} else if secFetch := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); secFetch != "" {
			// Reject cross-site and sibling-subdomain (same-site) browser requests that omit Origin (M-R-25).
			if secFetch != "same-origin" && secFetch != "none" {
				h.writeOpError(w, r, errs.New(errs.CodePolicyDenied, "cross-site browser request is not allowed"))
				return
			}
		}

		if h.cfg.Remote != nil {
			res, err := h.authenticateRemote(r, routeForRequest(r))
			if err != nil {
				h.writeOpError(w, r, err)
				return
			}
			if res.Release != nil {
				defer res.Release()
			}
			ctx := res.Context
			if ctx == nil {
				ctx = r.Context()
			}
			ctx = context.WithValue(ctx, authContextKey{}, res)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		authHeader := r.Header.Get("Authorization")
		// Cross-surface isolation (M-R-15): remote PAT/OAuth tokens are rejected on local endpoints.
		if rawTok := extractBearerRaw(authHeader); authn.IsRemoteTokenFormat(rawTok) {
			h.writeOpError(w, r, errs.New(errs.CodeUnauthenticated, "remote token is not accepted on local endpoint"))
			return
		}

		ownerTok, ownerErr := h.resolveToken(r.Context())
		mcpTok, mcpErr := h.resolveMCPToken(r.Context())

		matchedOwner := ownerErr == nil && validBearerToken(authHeader, ownerTok)
		matchedMCP := mcpErr == nil && validBearerToken(authHeader, mcpTok)

		if !matchedOwner && !matchedMCP {
			if ownerErr != nil && mcpErr != nil {
				h.writeOpError(w, r, errs.Wrap(errs.CodeUnauthenticated, "failed to verify local bearer token", ownerErr))
				return
			}
			h.writeOpError(w, r, errs.New(errs.CodeUnauthenticated, "missing or invalid bearer token"))
			return
		}

		isMCPRoute := r.URL.Path == "/mcp"
		if !isMCPRoute && !matchedOwner {
			h.writeOpError(w, r, errs.New(errs.CodeForbidden, "MCP credential is not authorized for the owner HTTP API"))
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (h *apiHandler) allowedOrigins() []string {
	var out []string
	if h.cfg.AllowedOriginsProvider != nil {
		out = append(out, h.cfg.AllowedOriginsProvider()...)
	}
	out = append(out, h.cfg.AllowedOrigins...)
	return out
}

func (h *apiHandler) resolveToken(ctx context.Context) (string, error) {
	if h.cfg.TokenProvider != nil {
		tok, err := h.cfg.TokenProvider(ctx)
		return strings.TrimSpace(tok), err
	}
	return strings.TrimSpace(h.cfg.Token), nil
}

func (h *apiHandler) resolveMCPToken(ctx context.Context) (string, error) {
	if h.cfg.MCPTokenProvider != nil {
		tok, err := h.cfg.MCPTokenProvider(ctx)
		return strings.TrimSpace(tok), err
	}
	return strings.TrimSpace(h.cfg.MCPToken), nil
}

func (h *apiHandler) buildCaller(r *http.Request) (op.Caller, error) {
	if res, ok := authResultFromContext(r.Context()); ok {
		return res.Caller, nil
	}
	if h.cfg.CallerBuilder != nil {
		return h.cfg.CallerBuilder(r)
	}
	return op.Caller{
		Transport:    op.TransportHTTP,
		Locality:     op.LocalityLocal,
		LibraryID:    "",
		Principal:    "local-owner",
		ClientID:     "local-http",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: false},
		AllowPrivate: true,
		AllowTrash:   true,
	}, nil
}

func extractBearerRaw(authHeader string) string {
	const prefix = "Bearer "
	if len(authHeader) <= len(prefix) || !strings.EqualFold(authHeader[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(authHeader[len(prefix):])
}

func validBearerToken(authHeader, expected string) bool {
	if expected == "" {
		return false
	}
	const prefix = "Bearer "
	if len(authHeader) <= len(prefix) || !strings.EqualFold(authHeader[:len(prefix)], prefix) {
		return false
	}
	got := authHeader[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func isLoopbackHostHeader(hostHeader string) bool {
	raw := strings.TrimSpace(hostHeader)
	if raw == "" {
		return false
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	} else {
		host = strings.TrimPrefix(strings.TrimSuffix(raw, "]"), "[")
	}
	return netutil.IsLoopbackHost(host)
}

func normalizeOriginSet(origins []string) map[string]struct{} {
	if len(origins) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		if norm, ok := normalizeCORSOrigin(raw); ok {
			set[norm] = struct{}{}
		}
	}
	return set
}

func isOriginAllowed(origin string, allowed map[string]struct{}) bool {
	if len(allowed) == 0 {
		return false
	}
	norm, ok := normalizeCORSOrigin(origin)
	if !ok {
		return false
	}
	_, exists := allowed[norm]
	return exists
}

// normalizeCORSOrigin canonicalizes a browser Origin header or configured
// allowed origin to "scheme://host[:port]" (omitting default ports 80/443 and
// rejecting paths, queries, fragments, and embedded credentials).
func normalizeCORSOrigin(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "null") {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", false
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if def := netutil.DefaultPort(scheme); def != "" && port == def {
		port = ""
	}
	return scheme + "://" + netutil.FormatHostPort(host, port), true
}

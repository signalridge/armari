package oauth

import (
	"context"

	"github.com/signalridge/armari/internal/transport/authn"
)

// ResourceLookup supplies the remote-access check needed by ResolveOAuthResource.
type ResourceLookup interface {
	IsLibraryRemoteAllowed(ctx context.Context, librarySel string) error
}

// ResolveOAuthResource maps an RFC 8707 resource parameter to its target
// online library ID and canonical resource URI.
func ResolveOAuthResource(ctx context.Context, lookup ResourceLookup, defaultOnlineID, publicURL, rawResource string) (string, string, bool) {
	if lookup == nil {
		return "", "", false
	}
	pubNorm, ok := authn.NormalizeResourceURI(publicURL)
	if !ok {
		return "", "", false
	}
	norm, ok := authn.NormalizeResourceURI(rawResource)
	if !ok {
		return "", "", false
	}
	switch norm {
	case pubNorm, pubNorm + "/mcp", pubNorm + "/api/v1":
		if defaultOnlineID == "" {
			return "", "", false
		}
		if err := lookup.IsLibraryRemoteAllowed(ctx, defaultOnlineID); err != nil {
			return "", "", false
		}
		return defaultOnlineID, norm, true
	}
	// Only the resources a Resource Server endpoint accepts (<pub>, <pub>/mcp,
	// <pub>/api/v1) are issued; per-library audiences have no route (L2).
	return "", "", false
}

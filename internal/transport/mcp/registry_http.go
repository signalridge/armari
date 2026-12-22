package mcpserver

import (
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
)

// NewRegistryHTTPHandler builds a stateless Streamable HTTP MCP handler backed
// by rs, supporting both MCP 2025-11-25 (with initialize) and 2026-07-28 (without
// handshake) (M-R-16, spec.md §11.1).
//
// When callerFromReq is nil, requests run as a local TransportMCPHTTP caller
// with AllowPrivate=false and Host.Paths=true. Host, Origin, Bearer auth, and
// daemon activity accounting are enforced by httpapi.Server around this mount.
func NewRegistryHTTPHandler(
	rs *RegistryServer,
	callerFromReq func(*http.Request) (op.Caller, error),
	opts *mcp.StreamableHTTPOptions,
) http.Handler {
	var streamOpts mcp.StreamableHTTPOptions
	if opts != nil {
		streamOpts = *opts
	}
	streamOpts.Stateless = true
	streamOpts.PropagateRequestCancellation = true

	sdkHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		if rs == nil {
			return nil
		}
		return rs.MCP()
	}, &streamOpts)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var caller op.Caller
		if callerFromReq != nil {
			var err error
			caller, err = callerFromReq(r)
			if err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		} else {
			qLib := strings.TrimSpace(r.URL.Query().Get("library"))
			hLib := strings.TrimSpace(r.Header.Get("X-Armari-Library"))
			if qLib != "" && hLib != "" && qLib != hLib {
				e := errs.New(errs.CodeInvalidArgument, "conflicting library query parameter and X-Armari-Library header")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				if b, merr := e.MarshalJSON(); merr == nil {
					_, _ = w.Write(b)
				}
				return
			}
			libSel := hLib
			if libSel == "" {
				libSel = qLib
			}
			caller = op.Caller{
				Transport:    op.TransportMCPHTTP,
				Locality:     op.LocalityLocal,
				LibraryID:    libSel,
				Principal:    "local-mcp-http",
				ClientID:     "mcp-http",
				Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
				Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: false},
				AllowPrivate: false,
				AllowTrash:   false,
			}
		}
		sdkHandler.ServeHTTP(w, r.WithContext(WithCaller(r.Context(), caller)))
	})
}

// NewRemoteRegistryHTTPHandler builds a stateless Streamable HTTP MCP handler
// intended to be mounted behind httpapi's remote Host allowlist and remote
// Bearer/OAuth authenticator (spec.md §22.1, M-R-16). It disables the SDK's
// loopback-only Host check (replaced by httpapi's exact AllowedHosts allowlist)
// and propagates request context cancellation into in-flight tool executions.
func NewRemoteRegistryHTTPHandler(
	rs *RegistryServer,
	callerFromReq func(*http.Request) (op.Caller, error),
	opts *mcp.StreamableHTTPOptions,
) http.Handler {
	var streamOpts mcp.StreamableHTTPOptions
	if opts != nil {
		streamOpts = *opts
	}
	streamOpts.Stateless = true
	streamOpts.DisableLocalhostProtection = true
	return NewRegistryHTTPHandler(rs, callerFromReq, &streamOpts)
}

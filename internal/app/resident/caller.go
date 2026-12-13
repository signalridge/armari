package resident

import (
	"net"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
)

// ListenAddrFromConfig returns the configured loopback HTTP API + /mcp listen
// address, or "" when mcp.http_enabled is false.
func ListenAddrFromConfig(cfg config.Config) string {
	if !cfg.MCP.HTTPEnabled {
		return ""
	}
	host := strings.TrimSpace(cfg.MCP.HTTPHost)
	if host == "" {
		host = "127.0.0.1"
	}
	port := cfg.MCP.HTTPPort
	if port == 0 {
		port = config.DefaultMCPHTTPPort
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// DaemonCallerToOpCaller converts a local UDS daemon.Caller into an op.Caller
// using canonical local-owner / stdio-MCP visibility rules. MCP callers start
// without private visibility, write permission or import directories; those
// are granted per library by PrepareMCPCaller.
func DaemonCallerToOpCaller(dc daemon.Caller, defaultLibID string) op.Caller {
	t := op.Transport(dc.Transport)
	if t == "" {
		t = op.TransportCLI
	}
	scopes := make(map[op.AuthScope]bool, len(dc.Scopes))
	for _, s := range dc.Scopes {
		if s != "" {
			scopes[op.AuthScope(s)] = true
		}
	}
	if len(scopes) == 0 {
		scopes = op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline)
	}
	isOwnerCLI := t == op.TransportCLI
	// Private visibility for MCP callers comes from the target library's
	// device.db policy, applied in PrepareMCPCaller once the library is resolved.
	allowPrivate := isOwnerCLI
	libID := strings.TrimSpace(dc.LibraryID)
	if libID == "" {
		libID = strings.TrimSpace(defaultLibID)
	}
	return op.Caller{
		Transport:    t,
		Locality:     op.LocalityLocal,
		LibraryID:    libID,
		Principal:    dc.Subject,
		ClientID:     dc.ClientID,
		Scopes:       scopes,
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: false},
		AllowPrivate: allowPrivate,
		AllowTrash:   isOwnerCLI,
	}
}

package op

// Transport identifies which entry point constructed a Caller (M-A-07).
type Transport string

const (
	TransportDesktop  Transport = "desktop"
	TransportCLI      Transport = "cli"
	TransportMCPStdio Transport = "mcp_stdio"
	TransportMCPHTTP  Transport = "mcp_http"
	TransportHTTP     Transport = "http"
)

// Locality distinguishes local calls from remote network calls.
type Locality string

const (
	LocalityLocal  Locality = "local"
	LocalityRemote Locality = "remote"
)

// AuthScope represents an authorization scope (M-R-06..08).
type AuthScope string

const (
	ScopeRead    AuthScope = "armari:read"
	ScopeContent AuthScope = "armari:content"
	ScopeOnline  AuthScope = "armari:online"
	ScopeWrite   AuthScope = "armari:write"
)

// HostCapabilities describes what host-side features the caller may access (M-A-07, M-H-03).
type HostCapabilities struct {
	Paths          bool // Whether local filesystem paths may be returned in responses.
	ReadLocalFiles bool // Whether local filesystem paths from caller input may be opened.
	Dialogs        bool // Whether native OS dialogs are supported.
}

// Caller carries the authenticated caller identity, effective grants, and host
// capabilities for an operation invocation. It is constructed exclusively by
// transport layers and can never be overridden by request payloads (M-A-07).
type Caller struct {
	Transport        Transport
	Locality         Locality
	LibraryID        string
	Principal        string
	ClientID         string
	Scopes           map[AuthScope]bool
	Host             HostCapabilities
	PolicyRevision   uint64
	AllowPrivate     bool
	AllowTrash       bool
	MCPToolWhitelist map[string]bool // Optional per-token MCP tool whitelist (M-R-08).
	// MCPImportDirs lists the local import directories a local MCP caller may
	// read from, taken from the target library's device.db policy (spec.md §20).
	// Empty means every local path is denied; deps-level allowlists never apply
	// to MCP callers.
	MCPImportDirs []string
}

// IsLocalMCP reports whether the caller is a local (non-remote) MCP client,
// whose write, import and private-item permissions come from the per-library
// local MCP policy.
func (c Caller) IsLocalMCP() bool {
	return !c.IsRemote() && (c.Transport == TransportMCPStdio || c.Transport == TransportMCPHTTP)
}

// NewScopes returns a scope set containing scopes.
func NewScopes(scopes ...AuthScope) map[AuthScope]bool {
	out := make(map[AuthScope]bool, len(scopes))
	for _, s := range scopes {
		if s != "" {
			out[s] = true
		}
	}
	return out
}

// IsRemote reports whether the caller is a remote network client.
func (c Caller) IsRemote() bool {
	return c.Locality == LocalityRemote
}

// CanSeePrivate reports whether the caller may observe private papers.
// Remote callers never see private entries regardless of flags (M-R-09).
func (c Caller) CanSeePrivate() bool {
	if c.IsRemote() {
		return false
	}
	return c.AllowPrivate
}

// CanSeeTrash reports whether the caller may observe soft-deleted entries.
func (c Caller) CanSeeTrash() bool {
	if c.IsRemote() {
		return false
	}
	return c.AllowTrash
}

// CanSeeContent reports whether the caller is authorized to read user notes,
// fulltext, or attachment content bytes (§22.3).
func (c Caller) CanSeeContent() bool {
	return c.HasScope(ScopeContent)
}

// CanExposePaths reports whether responses for this caller may include local filesystem paths.
func (c Caller) CanExposePaths() bool {
	if c.IsRemote() {
		return false
	}
	return c.Host.Paths
}

// HasScope reports whether the caller holds scope.
func (c Caller) HasScope(scope AuthScope) bool {
	if len(c.Scopes) == 0 {
		return false
	}
	return c.Scopes[scope]
}

// AllowsMCPTool reports whether an MCP tool name is permitted by the caller's token whitelist.
func (c Caller) AllowsMCPTool(tool string) bool {
	if c.MCPToolWhitelist == nil {
		return true
	}
	return c.MCPToolWhitelist[tool]
}

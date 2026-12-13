package mcpserver

import "github.com/signalridge/armari/internal/app/ops"

// ClientConfigOptions parameterizes generated MCP client configuration snippets.
type ClientConfigOptions struct {
	// BinaryPath is the armari executable path (defaults to "armari").
	BinaryPath string

	// DataDir is the optional --data flag value for stdio mode.
	DataDir string

	// Library is the optional --library target library name for stdio mode (M-I-35).
	Library string

	// LibraryDir is the optional --library-dir flag value for stdio mode.
	LibraryDir string

	// RuntimeDir is the optional --runtime-dir flag value for stdio mode.
	RuntimeDir string

	// ConfigPath is the optional --config flag value for stdio mode.
	ConfigPath string

	// HTTPURL is the Streamable HTTP endpoint (defaults to "http://127.0.0.1:43115/mcp").
	HTTPURL string

	// Token is the HTTP Bearer token placeholder or active token.
	Token string
}

// ClientConfigSnippet represents one copy-pasteable configuration snippet for an MCP client.
type ClientConfigSnippet struct {
	Client    string `json:"client"`
	Transport string `json:"transport"` // stdio or http
	FilePath  string `json:"file_path,omitempty"`
	Format    string `json:"format"` // json, toml, or shell
	Content   string `json:"content"`
}

// GenerateClientConfigs produces official-format MCP client configuration snippets
// for Claude Desktop, Claude Code, OpenAI Codex, and Cursor (spec.md §11.1).
func GenerateClientConfigs(opts ClientConfigOptions) []ClientConfigSnippet {
	raw := ops.GenerateMCPClientSnippets(ops.MCPClientGenOptions{
		BinaryPath: opts.BinaryPath,
		DataDir:    opts.DataDir,
		Library:    opts.Library,
		LibraryDir: opts.LibraryDir,
		RuntimeDir: opts.RuntimeDir,
		ConfigPath: opts.ConfigPath,
		HTTPURL:    opts.HTTPURL,
		Token:      opts.Token,
	})
	out := make([]ClientConfigSnippet, 0, len(raw))
	for _, s := range raw {
		out = append(out, ClientConfigSnippet{
			Client:    s.Client,
			Transport: s.Transport,
			FilePath:  s.FilePath,
			Format:    s.Format,
			Content:   s.Content,
		})
	}
	return out
}

// GenerateClientSnippetDTOs generates MCP client configuration snippets mapped
// to ops.MCPClientSnippetDTO for injection into op registration.
func GenerateClientSnippetDTOs(opts ops.MCPClientGenOptions) []ops.MCPClientSnippetDTO {
	raw := GenerateClientConfigs(ClientConfigOptions{
		BinaryPath: opts.BinaryPath,
		DataDir:    opts.DataDir,
		Library:    opts.Library,
		LibraryDir: opts.LibraryDir,
		RuntimeDir: opts.RuntimeDir,
		ConfigPath: opts.ConfigPath,
		HTTPURL:    opts.HTTPURL,
		Token:      opts.Token,
	})
	out := make([]ops.MCPClientSnippetDTO, 0, len(raw))
	for _, s := range raw {
		out = append(out, ops.MCPClientSnippetDTO{
			Client:    s.Client,
			Transport: s.Transport,
			FilePath:  s.FilePath,
			Format:    s.Format,
			Content:   s.Content,
		})
	}
	return out
}

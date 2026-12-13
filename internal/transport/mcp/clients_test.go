package mcpserver

import (
	"strings"
	"testing"
)

func TestGenerateClientConfigs(t *testing.T) {
	snippets := GenerateClientConfigs(ClientConfigOptions{
		BinaryPath: "/usr/local/bin/armari",
		DataDir:    "/tmp/armari-data",
		Library:    "lab",
		LibraryDir: "/tmp/armari-lib",
		HTTPURL:    "http://127.0.0.1:43115/mcp",
		Token:      "tok123",
	})
	if len(snippets) < 4 {
		t.Fatalf("expected snippets for all major clients, got %d", len(snippets))
	}
	joined := ""
	for _, s := range snippets {
		joined += s.Client + "\n" + s.Content + "\n"
	}
	for _, needle := range []string{"Claude Desktop", "Claude Code", "Codex", "Cursor", "mcpServers", "mcp_servers", "${ARMARI_MCP_TOKEN}", "${env:ARMARI_MCP_TOKEN}", "ARMARI_MCP_TOKEN", "--data", "--library", "--library-dir"} {
		if !strings.Contains(joined, needle) {
			t.Fatalf("client configs missing %q", needle)
		}
	}
	if strings.Contains(joined, "tok123") {
		t.Fatalf("client configs must use ARMARI_MCP_TOKEN env var instead of embedding raw token: %s", joined)
	}
	if strings.Contains(joined, " -data ") || strings.Contains(joined, `"-data"`) {
		t.Fatalf("client configs still emit legacy -data flag: %s", joined)
	}
}

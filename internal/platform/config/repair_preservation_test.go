package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfigRepairPreservation(t *testing.T) {
	t.Run("reg1_valid_one_key_repair_preserves_other_hand_edited_keys", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'light'\nlanguage = 'en'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		// Hand-edit sets theme='dark' AND invalid language.
		hand := "[ui]\ntheme = 'dark'\nlanguage = 'bad lang'\nunknown_note = 'keep'\n"
		if err := os.WriteFile(cfgPath, []byte(hand), 0o600); err != nil {
			t.Fatal(err)
		}
		// Repair only ui.language = zh-Hans using current disk revision.
		if _, err := m.Apply(t.Context(), map[string]any{"ui.language": "zh-Hans"}, contentRevision([]byte(hand))); err != nil {
			t.Fatalf("valid one-key repair failed: %v", err)
		}
		if got, _ := m.Get("ui.theme"); got != "dark" {
			t.Fatalf("ui.theme = %v, want dark", got)
		}
		if got, _ := m.Get("ui.language"); got != "zh-Hans" {
			t.Fatalf("ui.language = %v, want zh-Hans", got)
		}
		raw, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(raw), "unknown_note = 'keep'") {
			t.Fatalf("unknown sibling lost:\n%s", string(raw))
		}
	})

	t.Run("reg2_sparse_map_writes_preserve_siblings_and_unknown_tool_not_applied", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := `[ui.keymap]
one = 'F1' # keep

[mcp.tools]
get_paper = true
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{
			ConfigPath: cfgPath,
			MCPToolDefaults: map[string]bool{
				"get_paper": true,
				"add_note":  false,
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Whole-map patch for ui.keymap must patch per entry and preserve 'one'.
		if _, err := m.Apply(t.Context(), map[string]any{
			"ui.keymap": map[string]string{"two": "F3"},
		}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply sparse ui.keymap: %v", err)
		}
		raw, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(raw), "one = 'F1' # keep") {
			t.Fatalf("sibling keymap entry erased:\n%s", string(raw))
		}
		km := m.Snapshot().Config.UI.Keymap
		if km["one"] != "F1" || km["two"] != "F3" {
			t.Fatalf("keymap = %v, want one=F1 and two=F3", km)
		}

		// Sparse mcp.tools map update must succeed.
		res, err := m.Apply(t.Context(), map[string]any{
			"mcp.tools": map[string]bool{"add_note": true},
		}, m.Snapshot().Revision)
		if err != nil {
			t.Fatalf("Apply sparse mcp.tools: %v", err)
		}
		if !res.Results["mcp.tools"].Applied {
			t.Fatalf("expected Applied=true for sparse mcp.tools: %+v", res)
		}

		// Unknown tool name must warn and report Applied=false, Reason=unknownTool without persisting ineffective entry.
		resUnk, err := m.Apply(t.Context(), map[string]any{
			"mcp.tools.typo_tool": false,
		}, m.Snapshot().Revision)
		if err != nil {
			t.Fatalf("Apply unknown tool returned error %v, want Applied=false result", err)
		}
		kr := resUnk.Results["mcp.tools.typo_tool"]
		if kr.Applied || kr.Reason != "unknownTool" {
			t.Fatalf("unknown tool result = %+v, want Applied=false Reason=unknownTool", kr)
		}
		if len(resUnk.Warnings) == 0 {
			t.Fatalf("expected warning for unknown tool")
		}
	})

	t.Run("reg3_inline_secret_rotation_preserves_key_position_and_comments", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := `[services.llm]
# before api_key
api_key = { env = 'OLD' } # inline comment
provider = "openai-compatible"
model = "gpt-4o"
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{
			"services.llm.api_key": SecretRef{Env: "NEW"},
		}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply rotate inline secret: %v", err)
		}
		rawBytes, _ := os.ReadFile(cfgPath)
		raw := string(rawBytes)
		if !(strings.Index(raw, "api_key") < strings.Index(raw, "provider") &&
			strings.Index(raw, "provider") < strings.Index(raw, "model")) {
			t.Fatalf("api_key moved after rotation:\n%s", raw)
		}
		if !strings.Contains(raw, "# before api_key") || !strings.Contains(raw, "# inline comment") {
			t.Fatalf("comments lost during rotation:\n%s", raw)
		}
	})

	t.Run("finding3_valid_revocation_applied_even_with_ordinary_field_error", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := `[ui]
language = "en"

[mcp.tools]
get_fulltext = true
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{
			ConfigPath:      cfgPath,
			MCPToolDefaults: map[string]bool{"get_fulltext": true, "add_note": false},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Hand-edit revokes get_fulltext=false alongside invalid ui.language.
		if err := os.WriteFile(cfgPath, []byte("[ui]\nlanguage = 'bad lang'\n\n[mcp.tools]\nget_fulltext = false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = m.Reload(t.Context())
		if err == nil {
			t.Fatal("expected error for ui.language")
		}
		if m.Snapshot().Config.UI.Language != "en" {
			t.Fatalf("lastGood language lost: %q", m.Snapshot().Config.UI.Language)
		}
		if m.Snapshot().Config.MCP.Tools["get_fulltext"] {
			t.Fatal("valid revocation get_fulltext=false was dropped when ordinary field failed")
		}
	})

	t.Run("finding6_reject_aws_security_token_and_generic_cred_params", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		for _, badURL := range []string{
			"https://example.invalid/path?X-Amz-Security-Token=TEST_MARKER",
			"https://example.invalid/path?X-Custom-Auth=TEST_MARKER",
			"https://example.invalid/path?my_credential=TEST_MARKER",
			"https://example.invalid/path?x-amz-signature=TEST_MARKER",
		} {
			_, err := m.Apply(t.Context(), map[string]any{"services.grobid.url": badURL}, m.Snapshot().Revision)
			if !errors.Is(err, ErrInvalidValue) {
				t.Fatalf("Apply(%q) = %v, want ErrInvalidValue", badURL, err)
			}
			if strings.Contains(err.Error(), "TEST_MARKER") {
				t.Fatalf("credential marker leaked in diagnostic: %v", err)
			}
		}
	})

	t.Run("finding7_reject_malformed_bracket_loopback_host", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{
			"mcp.http_enabled": true,
			"mcp.http_host":    "[127.0.0.1",
		}, m.Snapshot().Revision); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Apply([127.0.0.1) = %v, want ErrInvalidValue", err)
		}
	})

	t.Run("p2_watcher_immediate_restart_after_cancel", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'light'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath, Debounce: 15 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = m.Close() }()

		ctx1, cancel1 := context.WithCancel(t.Context())
		if err := m.StartWatch(ctx1); err != nil {
			t.Fatal(err)
		}
		// Immediately cancel and restart without sleeping.
		cancel1()
		if err := m.StartWatch(t.Context()); err != nil {
			t.Fatalf("immediate restart StartWatch: %v", err)
		}
		if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'dark'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, m, 2*time.Second, func() bool {
			return m.Snapshot().Config.UI.Theme == "dark"
		})
	})

	t.Run("p2_no_hardcoded_28_tool_defaults_when_registry_omitted", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[mcp.tools]\ncustom_read = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		tools := m.Snapshot().Config.MCP.Tools
		if len(tools) != 1 || !tools["custom_read"] {
			t.Fatalf("expected only explicit file tools when MCPToolDefaults omitted, got %v", tools)
		}
	})

	t.Run("p2_empty_secret_ref_rejected", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[services.llm]\napi_key = {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := openDiag(cfgPath); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Open(api_key={}) = %v, want ErrInvalidValue", err)
		}

		// Also reject empty SecretRef{} passed directly to Apply.
		cfgPath2 := filepath.Join(t.TempDir(), "config2.toml")
		m, err := Open(Options{ConfigPath: cfgPath2})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{"services.llm.api_key": SecretRef{}}, m.Snapshot().Revision); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Apply(SecretRef{}) = %v, want ErrInvalidValue", err)
		}
	})

	t.Run("p2_secrets_file_path_no_trimming", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{
			"secrets.backend":   "plaintext_file",
			"secrets.file_path": " /tmp/path",
		}, m.Snapshot().Revision); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Apply(leading space path) = %v, want ErrInvalidValue", err)
		}
	})
}

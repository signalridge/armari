package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditTOMLPreservesCommentsOrderAndUnknownKeys(t *testing.T) {
	initial := `# Top-level user comment
config_version = 1

# Keep custom section order: [logging] before [ui]
[logging]
level = "info" # keep inline comment
unknown_log_flag = true

[ui]
# Theme preference
theme = "dark" # dark at night
unknown_ui_note = "preserve me"

[custom_unknown]
alpha = 42
beta = ["one", "two"]
`
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	m, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	snap0 := m.Snapshot()
	if len(snap0.Warnings) != 3 {
		t.Fatalf("expected 3 unknown key warnings, got %+v", snap0.Warnings)
	}

	_, err = m.Apply(t.Context(), map[string]any{
		"logging.level":                "debug",
		"ui.theme":                     "light",
		"ui.language":                  "fr",
		"privacy.default_network_mode": "identifiers_only",
	}, snap0.Revision)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	editedBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	edited := string(editedBytes)

	for _, wantSubstr := range []string{
		"# Top-level user comment",
		"# Keep custom section order: [logging] before [ui]",
		`# keep inline comment`,
		"unknown_log_flag = true",
		"# Theme preference",
		`# dark at night`,
		`unknown_ui_note = "preserve me"`,
		"language = 'fr'",
		"[custom_unknown]",
		"alpha = 42",
		`beta = ["one", "two"]`,
		"[privacy]",
		"identifiers_only",
	} {
		if !strings.Contains(edited, wantSubstr) {
			t.Errorf("edited config missing %q;\ngot:\n%s", wantSubstr, edited)
		}
	}

	if !(strings.Index(edited, "[logging]") < strings.Index(edited, "[ui]") &&
		strings.Index(edited, "[ui]") < strings.Index(edited, "[custom_unknown]")) {
		t.Fatalf("section order was not preserved:\n%s", edited)
	}

	bakBytes, err := os.ReadFile(cfgPath + ".bak")
	if err != nil {
		t.Fatalf("ReadFile(.bak): %v", err)
	}
	if string(bakBytes) != initial {
		t.Fatalf(".bak mismatch:\ngot:\n%s\nwant:\n%s", string(bakBytes), initial)
	}
}

// TestTOMLEditFixtures covers all eight TOML editing fixtures,
// asserting ApplyResult, reread effective values, preserved unknown keys, and preserved comments.
func TestTOMLEditFixtures(t *testing.T) {
	t.Run("1_unset_inline_table_mcp_tool", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := "mcp = { tools = { add_note = true, get_paper = false } }\n"
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		res, err := m.Apply(t.Context(), map[string]any{"mcp.tools.add_note": nil}, m.Snapshot().Revision)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if !res.Results["mcp.tools.add_note"].Applied || res.Results["mcp.tools.add_note"].Reload != ReloadLive {
			t.Fatalf("unexpected ApplyResult: %+v", res.Results["mcp.tools.add_note"])
		}
		if got, _ := m.Get("mcp.tools.add_note"); got != false {
			t.Fatalf("effective add_note = %v, want false", got)
		}
		if got, _ := m.Get("mcp.tools.get_paper"); got != false {
			t.Fatalf("unrelated get_paper = %v, want false", got)
		}
		m2, err := Open(Options{ConfigPath: cfgPath, MustExist: true})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := m2.Get("mcp.tools.add_note"); got != false {
			t.Fatalf("reread add_note = %v, want false", got)
		}
	})

	t.Run("2_quoted_dotted_key_beside_nested_key", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := "\"ui.theme\" = 'user value' # quoted unknown\nui.theme = 'light'\n"
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		res, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if !res.Results["ui.theme"].Applied {
			t.Fatalf("expected Applied=true: %+v", res)
		}
		if got, _ := m.Get("ui.theme"); got != "dark" {
			t.Fatalf("effective ui.theme = %v, want dark", got)
		}
		raw, _ := os.ReadFile(cfgPath)
		text := string(raw)
		if !strings.Contains(text, `"ui.theme" = 'user value' # quoted unknown`) {
			t.Fatalf("quoted literal key or comment lost:\n%s", text)
		}
		m2, err := Open(Options{ConfigPath: cfgPath, MustExist: true})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := m2.Get("ui.theme"); got != "dark" {
			t.Fatalf("reread ui.theme = %v, want dark", got)
		}
	})

	t.Run("3_array_of_tables_isolation", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := "ui.theme = 'light'\n\n[[extra]]\n# keep extra comment\nui.theme = 'unknown'\n"
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if got, _ := m.Get("ui.theme"); got != "dark" {
			t.Fatalf("effective ui.theme = %v, want dark", got)
		}
		raw, _ := os.ReadFile(cfgPath)
		text := string(raw)
		if !strings.Contains(text, "[[extra]]\n# keep extra comment\nui.theme = 'unknown'") {
			t.Fatalf("[[extra]] table entry or comment was corrupted:\n%s", text)
		}
	})

	t.Run("4_unset_table_form_secret_ref", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := "[services.llm.api_key]\nenv = 'MY_KEY'\n"
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		res, err := m.Apply(t.Context(), map[string]any{"services.llm.api_key": nil}, m.Snapshot().Revision)
		if err != nil {
			t.Fatalf("Apply unset: %v", err)
		}
		if !res.Results["services.llm.api_key"].Applied {
			t.Fatalf("expected Applied=true: %+v", res)
		}
		got, _ := m.Get("services.llm.api_key")
		if ref, ok := got.(SecretRef); !ok || !ref.IsZero() {
			t.Fatalf("effective api_key = %+v, want zero", got)
		}
		m2, err := Open(Options{ConfigPath: cfgPath, MustExist: true})
		if err != nil {
			t.Fatal(err)
		}
		if got2, _ := m2.Get("services.llm.api_key"); !got2.(SecretRef).IsZero() {
			t.Fatalf("reread api_key = %+v, want zero", got2)
		}
	})

	t.Run("5_replace_existing_array", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := "[mcp]\nallowed_origins = ['http://127.0.0.1:3000'] # dev origin\n"
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"http://localhost:5173", "https://localhost:8443"}
		if _, err := m.Apply(t.Context(), map[string]any{"mcp.allowed_origins": want}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply replace array: %v", err)
		}
		m2, err := Open(Options{ConfigPath: cfgPath, MustExist: true})
		if err != nil {
			t.Fatal(err)
		}
		got := m2.Snapshot().Config.MCP.AllowedOrigins
		if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("reread allowed_origins = %v, want %v", got, want)
		}
		raw, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(raw), "# dev origin") {
			t.Fatalf("trailing comment lost:\n%s", string(raw))
		}
	})

	t.Run("6_rotate_inline_secret_ref", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := "[services.llm]\n# api key comment\napi_key = { env = 'OLD' } # inline\n"
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{
			"services.llm.api_key": SecretRef{Store: "NEW"},
		}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply rotate secret: %v", err)
		}
		m2, err := Open(Options{ConfigPath: cfgPath, MustExist: true})
		if err != nil {
			t.Fatal(err)
		}
		if got := m2.Snapshot().Config.Services.LLM.APIKey; got.Store != "NEW" || got.Env != "" {
			t.Fatalf("reread api_key = %+v, want {Store: NEW}", got)
		}
		raw, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(raw), "# api key comment") || !strings.Contains(string(raw), "# inline") {
			t.Fatalf("comments around secret ref lost:\n%s", string(raw))
		}
	})

	t.Run("7_toml_1_1_multiline_inline_table_with_comment", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := `unknown_meta = {
  # TOML 1.1 multiline inline table comment
  a = 1,
  b = 2,
}

[ui]
theme = 'light'
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatalf("Open multiline inline table: %v", err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		raw, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(raw), "# TOML 1.1 multiline inline table comment") {
			t.Fatalf("multiline inline table comment lost:\n%s", string(raw))
		}
		if got, _ := m.Get("ui.theme"); got != "dark" {
			t.Fatalf("ui.theme = %v, want dark", got)
		}
	})

	t.Run("8_unrelated_commented_array", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := `unknown_items = [
  # first item
  "alpha",
  # second item
  "beta",
]

[ui]
theme = 'light'
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		raw, _ := os.ReadFile(cfgPath)
		text := string(raw)
		if !strings.Contains(text, "# first item") || !strings.Contains(text, "# second item") {
			t.Fatalf("unrelated commented array altered:\n%s", text)
		}
	})
}

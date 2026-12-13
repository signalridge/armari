package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTOMLEditPreservation(t *testing.T) {
	t.Run("finding1_quoted_key_and_extra_array_table_and_inline_secret", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := `"ui.theme" = 'user value'
ui.theme = 'light'

[[extra]]
ui.theme = 'unknown'

[services.llm]
api_key = { env = 'OLD' }
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		res, err := m.Apply(t.Context(), map[string]any{
			"ui.theme":             "dark",
			"services.llm.api_key": SecretRef{Store: "NEW"},
		}, m.Snapshot().Revision)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if res.Results["ui.theme"].Reload != ReloadLive {
			t.Fatalf("unexpected result: %+v", res.Results["ui.theme"])
		}
		if got, _ := m.Get("ui.theme"); got != "dark" {
			t.Fatalf("effective ui.theme = %v, want dark", got)
		}
		raw, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(raw), `"ui.theme" = 'user value'`) {
			t.Fatalf("quoted literal key overwritten:\n%s", string(raw))
		}
		if !strings.Contains(string(raw), "[[extra]]\nui.theme = 'unknown'") {
			t.Fatalf("[[extra]] ui.theme overwritten:\n%s", string(raw))
		}
	})

	t.Run("finding1_unset_table_secret_ref", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		initial := "[services.llm.api_key]\nenv = 'MY_KEY'\n"
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{"services.llm.api_key": nil}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply unset: %v", err)
		}
		got, _ := m.Get("services.llm.api_key")
		if ref, ok := got.(SecretRef); !ok || !ref.IsZero() {
			t.Fatalf("expected zero SecretRef after unset, got %+v", got)
		}
	})

	t.Run("finding4_exact_case_key_and_disabled_capability", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[ui]\nTheme = 'dark'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if got := m.Snapshot().Config.UI.Theme; got != "system" {
			t.Fatalf("unknown cased key [ui].Theme leaked into effective theme %q, want system", got)
		}
	})

	t.Run("finding6_reject_token_query_url", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{
			"services.grobid.url": "https://example.invalid/path?token=TEST_MARKER",
		}, m.Snapshot().Revision); err == nil {
			t.Fatal("expected error for token query parameter in URL")
		}
	})

	t.Run("finding7_reject_non_loopback_mcp_http_host", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(t.Context(), map[string]any{
			"mcp.http_enabled": true,
			"mcp.http_host":    "0.0.0.0",
		}, m.Snapshot().Revision); err == nil {
			t.Fatal("expected error for non-loopback mcp.http_host 0.0.0.0")
		}
	})

	t.Run("p2_watcher_restart_and_pre_watch_edit", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'light'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath, Debounce: 15 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = m.Close() }()

		// Edit between Open and StartWatch.
		if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'dark'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx1, cancel1 := context.WithCancel(t.Context())
		if err := m.StartWatch(ctx1); err != nil {
			t.Fatal(err)
		}
		if got := m.Snapshot().Config.UI.Theme; got != "dark" {
			t.Fatalf("edit between Open and StartWatch missed: got %q, want dark", got)
		}
		cancel1()
		// Wait briefly for first watchLoop to exit, then restart with ctx2.
		time.Sleep(50 * time.Millisecond)
		if err := m.StartWatch(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'system'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if m.Snapshot().Config.UI.Theme == "system" {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("second StartWatch missed edit; theme=%q", m.Snapshot().Config.UI.Theme)
	})

	t.Run("p2_explicit_must_exist_disappearing", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "explicit.toml")
		if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'dark'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath, MustExist: true})
		if err != nil {
			t.Fatal(err)
		}
		prevRev := m.Snapshot().Revision
		if err := os.Remove(cfgPath); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Reload(t.Context()); err == nil {
			t.Fatal("expected error when MustExist file disappears on Reload")
		}
		if got := m.Snapshot().Config.UI.Theme; got != "dark" {
			t.Fatalf("lastGood lost on missing MustExist file: got %q", got)
		}
		if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "light"}, prevRev); err == nil {
			t.Fatal("expected error when MustExist file disappears before Apply")
		}
		if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
			t.Fatalf("MustExist file should not be recreated on Apply, stat err = %v", statErr)
		}
	})

	t.Run("p2_empty_command_and_unknown_secret_ref_key", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[services.llm]\napi_key = { command = [] }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := openDiag(cfgPath); err == nil {
			t.Fatal("expected error for api_key = { command = [] }")
		}

		if err := os.WriteFile(cfgPath, []byte("[services.llm]\napi_key = { plaintext = 'example' }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := openDiag(cfgPath); err == nil {
			t.Fatal("expected error for api_key = { plaintext = 'example' }")
		}
	})

	t.Run("p2_darwin_ignores_xdg_config_home", func(t *testing.T) {
		got, _, err := resolveConfigPathFor("darwin", "", func(k string) string {
			switch k {
			case "HOME":
				return "/Users/alice"
			case "XDG_CONFIG_HOME":
				return "/Users/alice/xdg"
			}
			return ""
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != "/Users/alice/.config/armari/config.toml" {
			t.Fatalf("darwin config path = %q, want ~/.config/armari/config.toml", got)
		}
	})
}

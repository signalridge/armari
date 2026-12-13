package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/platform/secret"
)

type stubSecretResolver struct {
	vals map[string]string
}

func (s stubSecretResolver) Resolve(_ context.Context, ref SecretRef) (string, error) {
	key := string(ref.Kind()) + ":" + ref.Env + ref.File + ref.Store
	if v, ok := s.vals[key]; ok {
		return v, nil
	}
	return "", errors.New("secret not found")
}

func TestSecretRefAndResolverInterface(t *testing.T) {
	validRefs := []SecretRef{
		{Env: "OPENAI_API_KEY"},
		{File: "/run/secrets/openai_key"},
		{Store: "llm_api_key"},
	}
	for _, ref := range validRefs {
		if err := ref.Validate(); err != nil {
			t.Errorf("valid ref %+v failed Validate(): %v", ref, err)
		}
	}

	if v, err := ResolveSecret(t.Context(), nil, SecretRef{}); err != nil || v != "" {
		t.Fatalf("ResolveSecret(empty) = (%q, %v), want (\"\", nil)", v, err)
	}

	ref := SecretRef{Env: "ARMARI_TEST_KEY"}
	resolver := stubSecretResolver{vals: map[string]string{"env:ARMARI_TEST_KEY": "sk-test-123"}}
	v, err := ResolveSecret(t.Context(), resolver, ref)
	if err != nil || v != "sk-test-123" {
		t.Fatalf("ResolveSecret = (%q, %v), want (sk-test-123, nil)", v, err)
	}

	// Real internal/platform/secret Store integration via NewSecretStoreResolver.
	t.Setenv("ARMARI_REAL_SECRET_TEST", "env-secret-val")
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatalf("secret.Open(memory): %v", err)
	}
	if err := secStore.Set(t.Context(), secret.SlotLLMAPIKey, "store-secret-val"); err != nil {
		t.Fatalf("secStore.Set: %v", err)
	}
	realResolver := NewSecretStoreResolver(secStore)
	if got, err := ResolveSecret(t.Context(), realResolver, SecretRef{Env: "ARMARI_REAL_SECRET_TEST"}); err != nil || got != "env-secret-val" {
		t.Fatalf("ResolveSecret(real env) = (%q, %v)", got, err)
	}
	if got, err := ResolveSecret(t.Context(), realResolver, SecretRef{Store: secret.SlotLLMAPIKey}); err != nil || got != "store-secret-val" {
		t.Fatalf("ResolveSecret(real store) = (%q, %v)", got, err)
	}

	cmdRef := SecretRef{Command: []string{"op", "read", "op://vault/item/key"}}
	if err := cmdRef.Validate(); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("command ref err = %v, want ErrInvalidValue", err)
	}
	if _, err := ResolveSecret(t.Context(), resolver, cmdRef); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("ResolveSecret(command) err = %v, want ErrInvalidValue", err)
	}

	multiRef := SecretRef{Env: "A", File: "/tmp/a"}
	if err := multiRef.Validate(); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("multi ref err = %v, want ErrInvalidValue", err)
	}

	// Plain string, empty command=[], and unknown subkeys must all fail on Load and Apply.
	for _, snippet := range []string{
		"[services.llm]\napi_key = \"sk-plaintext\"\n",
		"[services.llm]\napi_key = { command = [] }\n",
		"[services.llm]\napi_key = { plaintext = \"example\" }\n",
		"[services.llm]\napi_key = { env = \"\" }\n",
	} {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte(snippet), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := openDiag(cfgPath); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Open(%q) err = %v, want ErrInvalidValue", snippet, err)
		}
	}
}

func TestUnknownKeyWarningAndExactCaseDecoding(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	raw := `[ui]
them = "dark"
Theme = "dark"
theme = "light"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	snap := m.Snapshot()
	if snap.Config.UI.Theme != "light" {
		t.Fatalf("UI.Theme = %q, want light", snap.Config.UI.Theme)
	}
	if len(snap.Warnings) != 2 {
		t.Fatalf("Warnings = %+v, want 2 warnings (ui.Theme, ui.them)", snap.Warnings)
	}

	// Wrong-case [ui].Theme alone must not leak into UI.Theme.
	cfgPath2 := filepath.Join(t.TempDir(), "config2.toml")
	if err := os.WriteFile(cfgPath2, []byte("[ui]\nTheme = \"dark\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m2, err := Open(Options{ConfigPath: cfgPath2})
	if err != nil {
		t.Fatalf("Open(Theme): %v", err)
	}
	if got := m2.Snapshot().Config.UI.Theme; got != "system" {
		t.Fatalf("UI.Theme leaked from wrong case: got %q, want system", got)
	}
}

func TestSecuritySectionErrorsDisableOnlyThatCapability(t *testing.T) {
	t.Run("privacy error forces offline without breaking ui or mcp", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		raw := `[ui]
theme = "dark"

[privacy]
default_network_mode = "bogus_mode"
scrape_title = true

[mcp.tools]
import_file = true
`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		snap := m.Snapshot()
		if snap.Capabilities.PrivacyAllowed {
			t.Fatal("expected PrivacyAllowed=false")
		}
		if !snap.Capabilities.MCPWriteAllowed || !snap.Capabilities.MCPHTTPAllowed {
			t.Fatalf("unrelated capabilities should stay allowed: %+v", snap.Capabilities)
		}
		if snap.Config.Privacy.DefaultNetworkMode != NetworkOffline || snap.Config.Privacy.ScrapeTitle {
			t.Fatalf("privacy should fail closed: %+v", snap.Config.Privacy)
		}
		if snap.Config.UI.Theme != "dark" || !snap.Config.MCP.Tools["import_file"] {
			t.Fatalf("unrelated sections lost: ui=%+v tools=%+v", snap.Config.UI, snap.Config.MCP.Tools)
		}
	})

	t.Run("independent mcp tool decode preserves disabled read tool when write tool invalid", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		raw := `[ui]
theme = "dark"

[mcp.tools]
get_fulltext = false
add_note = "bad"
unknown_tool = true
`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{
			ConfigPath: cfgPath,
			MCPToolDefaults: map[string]bool{
				"search_papers": true,
				"get_fulltext":  true,
				"add_note":      false,
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		snap := m.Snapshot()
		if snap.Capabilities.MCPWriteAllowed {
			t.Fatal("expected MCPWriteAllowed=false")
		}
		if snap.Config.MCP.Tools["get_fulltext"] {
			t.Fatal("valid read tool restriction get_fulltext=false was wiped")
		}
		if snap.Config.MCP.Tools["add_note"] {
			t.Fatal("invalid write tool must be forced false")
		}
		if !snap.Config.MCP.Tools["search_papers"] {
			t.Fatal("other read tools should keep default true")
		}
		foundUnknown := false
		for _, w := range snap.Warnings {
			if w.Code == WarningUnknownKey && w.Key == "mcp.tools.unknown_tool" {
				foundUnknown = true
			}
		}
		if !foundUnknown {
			t.Fatalf("expected unknown tool warning, got %+v", snap.Warnings)
		}
	})

	t.Run("mcp http error disables only mcp http", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		raw := `[ui]
theme = "dark"

[mcp]
http_enabled = true
http_host = "0.0.0.0"
http_port = 43115

[mcp.tools]
import_file = true
`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		snap := m.Snapshot()
		if snap.Capabilities.MCPHTTPAllowed || snap.Config.MCP.HTTPEnabled {
			t.Fatalf("expected MCP HTTP disabled for non-loopback host, got cap=%+v mcp=%+v", snap.Capabilities, snap.Config.MCP)
		}
		if !snap.Capabilities.MCPWriteAllowed || !snap.Config.MCP.Tools["import_file"] {
			t.Fatalf("expected MCP write tools unaffected: cap=%+v tools=%+v", snap.Capabilities, snap.Config.MCP.Tools)
		}
	})

	t.Run("apply rejects change to capability disabled by existing unknown key", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		raw := "[privacy]\nnetwork_mdoe = \"offline\"\n"
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := Open(Options{ConfigPath: cfgPath})
		if err != nil {
			t.Fatal(err)
		}
		if m.Snapshot().Capabilities.PrivacyAllowed {
			t.Fatal("expected PrivacyAllowed=false due to network_mdoe")
		}
		// Attempting to change privacy.default_network_mode must be rejected, not report Applied=true!
		if _, err := m.Apply(t.Context(), map[string]any{
			"privacy.default_network_mode": "identifiers_only",
		}, m.Snapshot().Revision); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Apply onto disabled privacy capability = %v, want ErrInvalidValue", err)
		}
		// Unrelated valid section remains writable.
		if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision); err != nil {
			t.Fatalf("Apply onto unrelated ui section failed: %v", err)
		}
	})
}

func TestCredentialURLsLoopbackHostKeymapAndOSPaths(t *testing.T) {
	// Token query/fragment/userinfo rejected on Load & Apply without leaking credential value.
	badURLs := []string{
		"http://user:SUPER_SECRET_PASS@127.0.0.1:8070",
		"https://example.invalid/path?token=TEST_MARKER",
		"https://example.invalid/path?api_key=TEST_MARKER",
		"https://example.invalid/path#access_token=TEST_MARKER",
	}
	for _, u := range badURLs {
		cfg := DefaultConfig()
		cfg.Services.GROBID.URL = u
		err := cfg.Validate()
		if !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Validate(%q) = %v, want ErrInvalidValue", u, err)
		}
		if strings.Contains(err.Error(), "TEST_MARKER") || strings.Contains(err.Error(), "SUPER_SECRET_PASS") {
			t.Fatalf("credential leaked into error diagnostic: %v", err)
		}
	}

	// Keymap duplicate binding rejected.
	cfg := DefaultConfig()
	cfg.UI.Keymap = map[string]string{
		"paper.open":  "Cmd+O",
		"reader.open": "cmd+o",
	}
	if err := cfg.Validate(); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("duplicate keymap err = %v, want ErrInvalidValue", err)
	}

	// OS-specific path rules exercised independently.
	if err := (SecretsSettings{Backend: string(secret.BackendPlaintextFile), FilePath: `C:\armari\secrets.json`}).validateForOS("darwin"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("darwin accepted Windows path: %v", err)
	}
	if err := (SecretsSettings{Backend: string(secret.BackendPlaintextFile), FilePath: `C:\armari\secrets.json`}).validateForOS("windows"); err != nil {
		t.Fatalf("windows rejected Windows path: %v", err)
	}
	if err := (SecretsSettings{Backend: string(secret.BackendPlaintextFile), FilePath: `/var/lib/armari/secrets.json`}).validateForOS("linux"); err != nil {
		t.Fatalf("linux rejected Unix path: %v", err)
	}
	if err := (SecretsSettings{Backend: string(secret.BackendPlaintextFile), FilePath: `/var/lib/armari/secrets.json`}).validateForOS("windows"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("windows accepted Unix path: %v", err)
	}

	// Higher config_version loads on Open but is refused by Apply.
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("config_version = 99\n[ui]\ntheme = \"dark\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hm, err := Open(Options{ConfigPath: cfgPath}); err != nil {
		t.Fatalf("Open(higher config_version) = %v, want nil (M-C-19: run on known fields)", err)
	} else if snap := hm.Snapshot(); !snap.HigherVersion || snap.Config.UI.Theme != "dark" {
		t.Fatalf("higher-version snapshot = higher %v theme %q", snap.HigherVersion, snap.Config.UI.Theme)
	}

	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n[ui]\ntheme = \"light\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("config_version = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newRev := contentRevision([]byte("config_version = 2\n"))
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, newRev); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("Apply onto higher version = %v, want ErrUnsupportedVersion", err)
	}
}

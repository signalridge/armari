package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

func TestManagerOpenReadFailureNeverReturnsDefaults(t *testing.T) {
	dir := t.TempDir()

	// Explicit --config missing must fail.
	missing := filepath.Join(dir, "missing.toml")
	if _, err := Open(Options{ConfigPath: missing, MustExist: true}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open(MustExist) err = %v, want ErrNotExist", err)
	}

	// Directory at configPath causes a read error (not os.ErrNotExist), never defaults.
	dirAsFile := filepath.Join(dir, "is-a-dir")
	if err := os.MkdirAll(dirAsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Options{ConfigPath: dirAsFile}); err == nil {
		t.Fatal("expected read error when config path is a directory")
	}
}

func TestManagerApplyConflictReloadClassAndGeneration(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	snap0 := m.Snapshot()
	if snap0.FileExists || snap0.Revision != EmptyRevision || snap0.Generation != 1 {
		t.Fatalf("initial snapshot = %+v", snap0)
	}

	// Stale/empty revision must conflict without writing.
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, "wrong-revision"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("Apply(wrong rev) err = %v, want ErrRevisionConflict", err)
	}
	if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config.toml should not exist after conflict, stat err = %v", err)
	}

	// Live-only change reports RestartRequired=false and increments Generation.
	res1, err := m.Apply(t.Context(), map[string]any{
		"ui.theme":             "dark",
		"logging.level":        "debug",
		"ui.language":          "zh-Hans",
		"ui.keymap.paper.open": "Enter",
		"mcp.http_token":       SecretRef{Store: "mcp_http_token"},
	}, snap0.Revision)
	if err != nil {
		t.Fatalf("Apply live: %v", err)
	}
	if res1.RestartRequired || res1.Generation != 2 || m.Generation() != 2 {
		t.Fatalf("unexpected live result: %+v (gen=%d)", res1, m.Generation())
	}
	if res1.Results["mcp.http_token"].Reload != ReloadLive {
		t.Fatalf("mcp.http_token reload = %q, want live", res1.Results["mcp.http_token"].Reload)
	}

	// Old revision now conflicts.
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "light"}, snap0.Revision); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("Apply(stale rev) = %v, want ErrRevisionConflict", err)
	}

	// Restart-class key reports RestartRequired=true and per-key reload class.
	res2, err := m.Apply(t.Context(), map[string]any{
		"mcp.http_port": 43120,
		"ui.theme":      "light",
	}, res1.Revision)
	if err != nil {
		t.Fatalf("Apply restart: %v", err)
	}
	if !res2.RestartRequired || res2.Generation != 3 {
		t.Fatalf("expected RestartRequired=true and gen=3: %+v", res2)
	}
	if res2.Results["mcp.http_port"].Reload != ReloadRestart {
		t.Fatalf("mcp.http_port reload = %q, want restart", res2.Results["mcp.http_port"].Reload)
	}
	if res2.Results["ui.theme"].Reload != ReloadLive {
		t.Fatalf("ui.theme reload = %q, want live", res2.Results["ui.theme"].Reload)
	}

	// Unknown key passed to Apply is rejected before writing.
	if _, err = m.Apply(t.Context(), map[string]any{"ui.them": "dark"}, res2.Revision); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("Apply(unknown key) = %v, want ErrUnknownKey", err)
	}
	if m.Snapshot().Revision != res2.Revision {
		t.Fatal("revision changed after failed Apply")
	}
}

func TestManagerGetMutableValuesAreDeepCopied(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.Apply(t.Context(), map[string]any{
		"mcp.allowed_origins": []string{"http://localhost:5173"},
		"ui.keymap":           map[string]string{"paper.open": "Enter"},
		"mcp.tools.get_paper": false,
	}, m.Snapshot().Revision)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate slice and maps returned by Get; neither Snapshot nor disk may change.
	origins := m.GetSliceForTest("mcp.allowed_origins")
	origins[0] = "https://mutated.invalid"

	kmAny, _ := m.Get("ui.keymap")
	km := kmAny.(map[string]string)
	km["paper.open"] = "Backspace"

	toolsAny, _ := m.Get("mcp.tools")
	tools := toolsAny.(map[string]bool)
	tools["get_paper"] = true

	snap := m.Snapshot()
	if snap.Revision != res.Revision {
		t.Fatalf("revision changed unexpectedly")
	}
	if snap.Config.MCP.AllowedOrigins[0] != "http://localhost:5173" {
		t.Fatalf("snapshot AllowedOrigins mutated via Get: %v", snap.Config.MCP.AllowedOrigins)
	}
	if snap.Config.UI.Keymap["paper.open"] != "Enter" {
		t.Fatalf("snapshot Keymap mutated via Get: %v", snap.Config.UI.Keymap)
	}
	if snap.Config.MCP.Tools["get_paper"] {
		t.Fatalf("snapshot MCP.Tools mutated via Get: %v", snap.Config.MCP.Tools["get_paper"])
	}
}

func (m *Manager) GetSliceForTest(key string) []string {
	v, _ := m.Get(key)
	return v.([]string)
}

func TestApplyConflictWhenHandEditLandsBeforeRename(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	initial := "[ui]\ntheme = 'light'\n"
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}

	handEdit := "[ui]\ntheme = 'light'\nlanguage = 'de'\n"
	m.beforeCommitHook = func() {
		tmp, err := stageTempFile(cfgPath, []byte(handEdit), 0o600)
		if err == nil {
			_ = os.Rename(tmp, cfgPath)
		}
	}

	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("Apply during concurrent hand edit = %v, want ErrRevisionConflict", err)
	}

	diskBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(diskBytes) != handEdit {
		t.Fatalf("hand edit lost on conflict:\ngot:\n%s\nwant:\n%s", string(diskBytes), handEdit)
	}
	if _, err := os.Stat(cfgPath + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".bak should not be written on conflict, stat err = %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "config.toml" {
			t.Fatalf("unexpected leftover file %q after conflict cleanup", e.Name())
		}
	}
}

func TestManagerPublishesEventBusAndStructuredErrs(t *testing.T) {
	bus := event.NewBus(event.Options{})
	sub := bus.Subscribe(16)
	defer sub.Close()

	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.toml")
	if _, err := Open(Options{ConfigPath: missing, MustExist: true}); err == nil {
		t.Fatal("expected missing file error")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("MustExist Open err = %v (errs=%+v), want CodeNotFound", err, e)
	}

	cfgPath := filepath.Join(dir, "config.toml")
	m, err := Open(Options{
		ConfigPath: cfgPath,
		Debounce:   15 * time.Millisecond,
		EventBus:   bus,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()

	// Apply emits event.DomainConfig.
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision); err != nil {
		t.Fatal(err)
	}
	select {
	case env := <-sub.C():
		if env.Domain != event.DomainConfig || env.Generation.Config != 1 {
			t.Fatalf("unexpected event envelope: %+v", env)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for DomainConfig event from Apply")
	}

	// Conflict returns CodeRevisionConflict + CommitNotCommitted without publishing event.
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "light"}, "stale"); err == nil {
		t.Fatal("expected conflict")
	} else {
		e, ok := errs.As(err)
		if !ok || e.Code != errs.CodeRevisionConflict || e.CommitState != errs.CommitNotCommitted {
			t.Fatalf("conflict err = %+v, want CodeRevisionConflict + CommitNotCommitted", e)
		}
	}

	// Invalid value returns CodeInvalidArgument + CommitNotCommitted.
	if _, err := m.Apply(t.Context(), map[string]any{"ui.language": "bad lang"}, m.Snapshot().Revision); err == nil {
		t.Fatal("expected invalid argument")
	} else {
		e, ok := errs.As(err)
		if !ok || e.Code != errs.CodeInvalidArgument || e.CommitState != errs.CommitNotCommitted {
			t.Fatalf("invalid err = %+v, want CodeInvalidArgument + CommitNotCommitted", e)
		}
	}

	// Watch hand-edit reload also publishes event.DomainConfig.
	if err := m.StartWatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'light'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case env := <-sub.C():
		if env.Domain != event.DomainConfig || env.Generation.Config < 2 {
			t.Fatalf("unexpected watch event envelope: %+v", env)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DomainConfig event from StartWatch")
	}
}

func TestManagerApplyUpdatesDiskRevision(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'light'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	snap0 := m.Snapshot()
	if snap0.DiskRevision != snap0.Revision {
		t.Fatalf("initial DiskRevision = %q, want %q", snap0.DiskRevision, snap0.Revision)
	}

	res, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, snap0.Revision)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	snap1 := m.Snapshot()
	if snap1.DiskRevision != res.Revision {
		t.Fatalf("after Apply, Snapshot().DiskRevision = %q, want %q", snap1.DiskRevision, res.Revision)
	}
}

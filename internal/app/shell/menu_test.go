package shell

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/locales"
)

func TestBuildAppMenuHasRequiredRolesAndItems(t *testing.T) {
	menu := buildAppMenu(context.Background(), nil, nil)
	if menu == nil {
		t.Fatal("buildAppMenu returned nil")
	}

	items := menu.Items()
	var hasAppRole, hasEditRole, hasWindowRole, hasAnyQuitRole, hasFileQuit bool
	var fileSubmenu []*mygo.MenuItem
	for _, top := range items {
		switch top.Role {
		case mygo.RoleAppMenu:
			hasAppRole = true
		case mygo.RoleEditMenu:
			hasEditRole = true
		case mygo.RoleWindowMenu:
			hasWindowRole = true
		}
		isFileMenu := false
		for _, sub := range top.Submenu {
			if sub.ID == "file.import.files" {
				fileSubmenu = top.Submenu
				isFileMenu = true
			}
			if sub.Role == mygo.RoleQuit {
				hasAnyQuitRole = true
			}
		}
		if isFileMenu {
			for _, sub := range top.Submenu {
				if sub.Role == mygo.RoleQuit {
					hasFileQuit = true
				}
			}
		}
	}

	if !hasAppRole {
		t.Error("menu missing RoleAppMenu")
	}
	if !hasEditRole {
		t.Error("menu missing RoleEditMenu (copy/paste shortcuts)")
	}
	if !hasWindowRole {
		t.Error("menu missing RoleWindowMenu")
	}
	if !hasAnyQuitRole {
		t.Error("menu missing RoleQuit")
	}
	if runtime.GOOS == "darwin" {
		if hasFileQuit {
			t.Error("darwin File menu should not duplicate RoleQuit already provided by RoleAppMenu")
		}
	} else if !hasFileQuit {
		t.Error("non-darwin File menu missing RoleQuit")
	}
	// File submenu should separate quick actions from imports and settings.
	var sepCount int
	for _, item := range fileSubmenu {
		if item.Type == mygo.MenuItemSeparator {
			sepCount++
		}
	}
	if sepCount < 3 {
		t.Errorf("expected at least 3 separators in File menu, got %d", sepCount)
	}

	resolved := actions.Resolve(nil, runtime.GOOS)
	for _, b := range resolved.Ordered {
		if b.Def.MenuGroup == actions.MenuNone {
			continue
		}
		item := menu.ItemByID(b.Def.ID)
		if item == nil {
			t.Errorf("menu missing action table item ID %q", b.Def.ID)
			continue
		}
		if item.Click == nil {
			t.Errorf("menu item %q has nil Click handler", b.Def.ID)
		}
		wantAcc := resolvedMenuAccelerator(b)
		if item.Accelerator != wantAcc {
			t.Errorf("menu item %q Accelerator = %q, want %q", b.Def.ID, item.Accelerator, wantAcc)
		}
	}

	enMenu := buildAppMenuWithOverrides(context.Background(), locales.In("en"), nil, nil, nil)
	if got := enMenu.ItemByID("settings.open").Label; got != "Settings…" {
		t.Errorf("en settings menu label = %q, want Settings…", got)
	}
	zhMenu := buildAppMenuWithOverrides(context.Background(), locales.In("zh-Hans"), nil, nil, nil)
	if got := zhMenu.ItemByID("settings.open").Label; got != "设置…" {
		t.Errorf("zh-Hans settings menu label = %q, want 设置…", got)
	}
}

func TestBuildAppMenuAppliesKeymapOverridesAndSkipsDuplicateConflictAccelerators(t *testing.T) {
	overrides := map[string]string{
		"settings.open":  "Alt+Shift+,",
		"palette.toggle": "",
		"theme.cycle":    "Alt+Shift+T",
	}
	menu := buildAppMenuWithOverrides(context.Background(), locales.In("en"), nil, nil, overrides)

	if got := menu.ItemByID("settings.open").Accelerator; got != "Alt+Shift+," {
		t.Errorf("overridden settings.open Accelerator = %q, want Alt+Shift+,", got)
	}
	if got := menu.ItemByID("palette.toggle").Accelerator; got != "" {
		t.Errorf("unbound palette.toggle Accelerator = %q, want empty", got)
	}
	if got := menu.ItemByID("theme.cycle").Accelerator; got != "Alt+Shift+T" {
		t.Errorf("bound theme.cycle Accelerator = %q, want Alt+Shift+T", got)
	}

	// Conflicting accelerators must never be emitted twice into OS menus.
	conflictMenu := buildAppMenuWithOverrides(context.Background(), locales.In("en"), nil, nil, map[string]string{
		"import.open": "CmdOrCtrl+K",
	})
	if gotImport, gotPalette := conflictMenu.ItemByID("import.open").Accelerator, conflictMenu.ItemByID("palette.toggle").Accelerator; gotImport != "" && gotImport == gotPalette {
		t.Errorf("duplicate menu accelerator emitted on conflict: import.open=%q palette.toggle=%q", gotImport, gotPalette)
	}
}

func TestColdStartPreservesConfiguredMenuKeymap(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("ARMARI_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("ARMARI_LIBRARY_DIR", filepath.Join(tmp, "lib"))
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`config_version = 1
[ui.keymap]
"settings.open" = "Alt+Shift+,"
"palette.toggle" = ""
"theme.cycle" = "Alt+Shift+T"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARMARI_CONFIG", cfgPath)

	rt := NewDesktopRuntime(HostBridge{})
	rt.secrets = secret.NewStore(secret.NewMemoryBackend())
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() { _ = rt.Stop(context.Background()) }()

	menu := buildAppMenu(ctx, rt, nil)
	if got := menu.ItemByID("settings.open").Accelerator; got != "Alt+Shift+," {
		t.Errorf("cold start settings.open Accelerator = %q, want Alt+Shift+,", got)
	}
	if got := menu.ItemByID("palette.toggle").Accelerator; got != "" {
		t.Errorf("cold start palette.toggle Accelerator = %q, want empty", got)
	}
	if got := menu.ItemByID("theme.cycle").Accelerator; got != "Alt+Shift+T" {
		t.Errorf("cold start theme.cycle Accelerator = %q, want Alt+Shift+T", got)
	}
	if zItem := menu.ItemByID("file.import.zotero"); zItem == nil || zItem.Label == "" {
		t.Errorf("expected file.import.zotero in File menu, got %+v", zItem)
	}
}

// TestBuildAppMenuForLocaleUsesGivenLocale guards the language-switch bug where
// the native menu was rebuilt with the previous language: the locale listener
// is told the new language and must build the menu in exactly that one.
func TestBuildAppMenuForLocaleUsesGivenLocale(t *testing.T) {
	for _, tc := range []struct{ locale, want string }{
		{"en", "Settings…"},
		{"zh-Hans", "设置…"},
		{"de", locales.In("de").MenuSettings()},
	} {
		menu := buildAppMenuForLocale(context.Background(), tc.locale, nil, nil)
		if got := menu.ItemByID("settings.open").Label; got != tc.want {
			t.Errorf("locale %q settings label = %q, want %q", tc.locale, got, tc.want)
		}
	}
}

func TestBuildAppMenuLocalizesEditAndWindowTitles(t *testing.T) {
	for _, tc := range []struct{ locale, edit, window string }{
		{"en", "Edit", "Window"},
		{"de", "Bearbeiten", "Fenster"},
		{"ja", "編集", "ウインドウ"},
	} {
		menu := buildAppMenuForLocale(context.Background(), tc.locale, nil, nil)
		var edit, window string
		for _, top := range menu.Items() {
			switch top.Role {
			case mygo.RoleEditMenu:
				edit = top.Label
			case mygo.RoleWindowMenu:
				window = top.Label
			}
		}
		if edit != tc.edit || window != tc.window {
			t.Errorf("locale %q: edit=%q window=%q, want %q/%q", tc.locale, edit, window, tc.edit, tc.window)
		}
	}
}

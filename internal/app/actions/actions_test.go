package actions_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root with go.mod")
		}
		dir = parent
	}
}

func TestActionTableIntegrityAndNoDefaultConflicts(t *testing.T) {
	tbl := actions.Table()
	if len(tbl) == 0 {
		t.Fatal("action table must not be empty")
	}

	seen := make(map[string]bool, len(tbl))
	for _, def := range tbl {
		if strings.TrimSpace(def.ID) == "" {
			t.Fatal("action table entry has empty ID")
		}
		if seen[def.ID] {
			t.Fatalf("duplicate action ID %q in action table", def.ID)
		}
		seen[def.ID] = true
		if def.TitleKey == "" {
			t.Fatalf("action %q missing TitleKey", def.ID)
		}
		if def.MenuGroup != actions.MenuNone && def.MenuLabelKey == "" {
			t.Fatalf("menu action %q missing MenuLabelKey", def.ID)
		}
	}

	for _, goos := range []string{"darwin", "linux", "windows"} {
		res := actions.Resolve(nil, goos)
		if len(res.Warnings) > 0 {
			t.Fatalf("default action table has warnings on %s: %+v", goos, res.Warnings)
		}
		if len(res.Conflicts) > 0 {
			t.Fatalf("default action table has conflicts on %s: %+v", goos, res.Conflicts)
		}
	}

	if _, ok := actions.ByID("cite.quickPaste"); !ok {
		t.Fatal("expected cite.quickPaste in single action table")
	}
}

func TestServerOpsDoNotAutomaticallyBecomeUIActions(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	beforeCount := len(actions.Table())

	type dummyIn struct{}
	type dummyOut struct{}
	if err := op.Register(reg, op.Spec{
		Name:        "synthetic.serveronly",
		Description: "Synthetic op verifying UI action isolation",
		Surfaces:    op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonNotYet), HTTP: op.On()},
		Effect:      op.EffectRead,
	}, func(context.Context, op.Caller, dummyIn) (dummyOut, error) {
		return dummyOut{}, nil
	}); err != nil {
		t.Fatalf("register synthetic op: %v", err)
	}

	afterTable := actions.Table()
	if len(afterTable) != beforeCount {
		t.Fatalf("registering server op mutated UI action table: %d -> %d", beforeCount, len(afterTable))
	}
	if _, ok := actions.ByID("synthetic.serveronly"); ok {
		t.Fatal("server op automatically became a UI action")
	}
	for _, opName := range []string{"paper.list", "paper.delete", "job.cancel", "secret.set", "setting.apply"} {
		if _, ok := actions.ByID(opName); ok {
			t.Fatalf("server op %q must not appear in UI action table", opName)
		}
	}
}

func TestActionsTypeScriptGeneratedUpToDate(t *testing.T) {
	ts1, err := actions.GenerateTypeScript()
	if err != nil {
		t.Fatalf("GenerateTypeScript 1: %v", err)
	}
	ts2, err := actions.GenerateTypeScript()
	if err != nil {
		t.Fatalf("GenerateTypeScript 2: %v", err)
	}
	if !bytes.Equal(ts1, ts2) {
		t.Fatal("GenerateTypeScript is not deterministic")
	}
	committed, err := os.ReadFile(filepath.Join(repoRoot(t), "src", "api", "actions.gen.ts"))
	if err != nil {
		t.Fatalf("read src/api/actions.gen.ts: %v (run go run ./internal/tools/armari-gen)", err)
	}
	if !bytes.Equal(committed, ts1) {
		t.Fatal("src/api/actions.gen.ts is out of date; run: go run ./internal/tools/armari-gen")
	}
}

func TestResolveKeymapOverridesAndConflicts(t *testing.T) {
	t.Run("valid_override_and_unbind_and_swap", func(t *testing.T) {
		// Override unbound action theme.cycle + swap palette.toggle and import.open.
		res := actions.Resolve(map[string]string{
			"theme.cycle":    "CmdOrCtrl+Shift+T",
			"palette.toggle": "CmdOrCtrl+I",
			"import.open":    "CmdOrCtrl+K",
		}, "darwin")
		if len(res.Conflicts) != 0 || len(res.Warnings) != 0 {
			t.Fatalf("unexpected conflicts/warnings on valid swap: conflicts=%+v warnings=%+v", res.Conflicts, res.Warnings)
		}
		if got := res.AcceleratorFor("palette.toggle"); got != "Cmd+I" {
			t.Fatalf("palette.toggle accelerator = %q, want Cmd+I", got)
		}
		if got := res.AcceleratorFor("import.open"); got != "Cmd+K" {
			t.Fatalf("import.open accelerator = %q, want Cmd+K", got)
		}
		if got := res.AcceleratorFor("theme.cycle"); got != "Cmd+Shift+T" {
			t.Fatalf("theme.cycle accelerator = %q, want Cmd+Shift+T", got)
		}

		// Unbinding palette.toggle frees CmdOrCtrl+K for theme.cycle.
		resUnbind := actions.Resolve(map[string]string{
			"palette.toggle": "",
			"theme.cycle":    "CmdOrCtrl+K",
		}, "linux")
		if len(resUnbind.Conflicts) != 0 || len(resUnbind.Warnings) != 0 {
			t.Fatalf("unexpected conflicts/warnings after unbind: %+v %+v", resUnbind.Conflicts, resUnbind.Warnings)
		}
		if got := resUnbind.AcceleratorFor("palette.toggle"); got != "" {
			t.Fatalf("expected unbound palette.toggle to return empty accelerator, got %q", got)
		}
		if got := resUnbind.AcceleratorFor("theme.cycle"); got != "Ctrl+K" {
			t.Fatalf("theme.cycle on linux = %q, want Ctrl+K", got)
		}
	})

	t.Run("override_conflicts_with_default_and_modifier_normalization", func(t *testing.T) {
		// Override import.open to Cmd+K on darwin -> conflicts with palette.toggle default CmdOrCtrl+K.
		resDarwin := actions.Resolve(map[string]string{
			"import.open": "Cmd+k",
		}, "darwin")
		if len(resDarwin.Conflicts) != 1 {
			t.Fatalf("expected 1 conflict on darwin, got %+v", resDarwin.Conflicts)
		}
		ids := resDarwin.Conflicts[0].ActionIDs
		if !slices.Contains(ids, "import.open") || !slices.Contains(ids, "palette.toggle") {
			t.Fatalf("expected conflict between import.open and palette.toggle, got %v", ids)
		}

		// Different modifier order & Ctrl vs CmdOrCtrl on linux.
		resLinux := actions.Resolve(map[string]string{
			"theme.cycle": "shift+ctrl+c",
		}, "linux")
		if len(resLinux.Conflicts) != 1 {
			t.Fatalf("expected 1 conflict on linux against cite.copyBibtex (CmdOrCtrl+Shift+C), got %+v", resLinux.Conflicts)
		}
		if !slices.Contains(resLinux.Conflicts[0].ActionIDs, "theme.cycle") || !slices.Contains(resLinux.Conflicts[0].ActionIDs, "cite.copyBibtex") {
			t.Fatalf("unexpected conflicting IDs: %v", resLinux.Conflicts[0].ActionIDs)
		}
	})

	t.Run("override_vs_override_and_alias_and_invalid_entries", func(t *testing.T) {
		resDup := actions.Resolve(map[string]string{
			"theme.cycle": "Alt+X",
			"import.open": "alt+x",
		}, "windows")
		if len(resDup.Conflicts) != 1 {
			t.Fatalf("expected override-vs-override conflict, got %+v", resDup.Conflicts)
		}

		// Binding theme.cycle to ArrowDown conflicts with library.next's Down alias.
		resAlias := actions.Resolve(map[string]string{
			"theme.cycle": "ArrowDown",
		}, "darwin")
		if len(resAlias.Conflicts) != 1 {
			t.Fatalf("expected alias conflict with library.next, got %+v", resAlias.Conflicts)
		}

		// Unknown action and invalid accelerator emit warnings and fail validation.
		resBad := actions.Resolve(map[string]string{
			"does.not.exist": "CmdOrCtrl+L",
			"theme.cycle":    "BadMod+L",
		}, "darwin")
		if len(resBad.Warnings) != 2 {
			t.Fatalf("expected 2 warnings, got %+v", resBad.Warnings)
		}
		if err := actions.ValidateKeymapForOS(map[string]string{"import.open": "Cmd+K"}, "darwin"); !errors.Is(err, config.ErrInvalidValue) {
			t.Fatalf("expected ErrInvalidValue for conflict, got %v", err)
		}
	})
}

func TestConfigManagerApplyRejectsKeymapConflictBeforeWriting(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	mgr, err := config.Open(config.Options{
		ConfigPath: cfgPath,
		Validator:  actions.ValidateConfig,
	})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	seedRes, err := mgr.Apply(ctx, map[string]any{
		"ui.keymap.cite.quickPaste": "Alt+Shift+Space",
	}, mgr.Snapshot().Revision)
	if err != nil {
		t.Fatalf("seed valid keymap override: %v", err)
	}
	beforeBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Applying a conflicting shortcut (import.open -> CmdOrCtrl+K, clashing with palette.toggle default)
	// must fail before modifying config.toml.
	if _, err := mgr.Apply(ctx, map[string]any{
		"ui.keymap.import.open": "CmdOrCtrl+K",
	}, seedRes.Revision); !errors.Is(err, config.ErrInvalidValue) {
		t.Fatalf("conflicting Apply err = %v, want ErrInvalidValue", err)
	}

	afterBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("config.toml modified on rejected keymap conflict:\ngot:\n%s\nwant:\n%s", afterBytes, beforeBytes)
	}

	// Resetting cite.quickPaste with nil removes the override cleanly.
	resetRes, err := mgr.Apply(ctx, map[string]any{
		"ui.keymap.cite.quickPaste": nil,
	}, seedRes.Revision)
	if err != nil {
		t.Fatalf("reset keymap override: %v", err)
	}
	if _, exists := mgr.Snapshot().Config.UI.Keymap["cite.quickPaste"]; exists {
		t.Fatalf("expected cite.quickPaste override deleted after nil reset, got %+v", mgr.Snapshot().Config.UI.Keymap)
	}
	if resetRes.Revision == seedRes.Revision {
		t.Fatal("expected revision to advance after keymap reset")
	}
}

func TestConfigManagerReloadPreservesLastGoodOnKeymapConflict(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	mgr, err := config.Open(config.Options{
		ConfigPath: cfgPath,
		Validator:  actions.ValidateConfig,
	})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	if _, err := mgr.Apply(ctx, map[string]any{
		"ui.keymap.theme.cycle": "Alt+Shift+T",
	}, mgr.Snapshot().Revision); err != nil {
		t.Fatalf("seed Apply: %v", err)
	}

	// Simulate manual edit introducing a conflict against palette.toggle's default shortcut.
	badTOML := `config_version = 1
[ui.keymap]
"theme.cycle" = "CmdOrCtrl+K"
`
	if err := os.WriteFile(cfgPath, []byte(badTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := mgr.Reload(ctx)
	if err == nil {
		t.Fatal("expected Reload error on conflicting ui.keymap")
	}
	if snap.Config.UI.Keymap["theme.cycle"] != "Alt+Shift+T" {
		t.Fatalf("Reload did not preserve last-known-good keymap: got %+v", snap.Config.UI.Keymap)
	}
	if mgr.LastError() == nil {
		t.Fatal("expected mgr.LastError() to record keymap conflict")
	}
}

func TestConfigOpenFallsBackToDefaultsOnInvalidKeymap(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
	}{
		{
			name: "conflictWithDefault",
			toml: "config_version = 1\n[privacy]\ndownload_pdf = false\n[ui]\ntheme = \"dark\"\n[ui.keymap]\n\"import.open\" = \"CmdOrCtrl+K\"\n",
		},
		{
			name: "invalidSyntax",
			toml: "config_version = 1\n[privacy]\ndownload_pdf = false\n[ui]\ntheme = \"dark\"\n[ui.keymap]\n\"import.open\" = \"BadMod+K\"\n",
		},
		{
			name: "unknownAction",
			toml: "config_version = 1\n[privacy]\ndownload_pdf = false\n[ui]\ntheme = \"dark\"\n[ui.keymap]\n\"nope.action\" = \"Ctrl+K\"\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(cfgPath, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			// M-C-19: an invalid file never stops startup; it runs on defaults and the
			// diagnostic is reported in LastError.
			mgr, err := config.Open(config.Options{
				ConfigPath: cfgPath,
				Validator:  actions.ValidateConfig,
			})
			if err != nil {
				t.Fatalf("config.Open(%s) err = %v, want nil", tc.name, err)
			}
			defer func() { _ = mgr.Close() }()
			snap := mgr.Snapshot()
			if !errors.Is(snap.LastError, config.ErrInvalidValue) {
				t.Fatalf("LastError(%s) = %v, want ErrInvalidValue", tc.name, snap.LastError)
			}
			if len(snap.Config.UI.Keymap) != 0 {
				t.Fatalf("invalid keymap leaked into the running config: %+v", snap.Config.UI.Keymap)
			}
			// Only the keymap is reset: unrelated settings and privacy opt-outs survive.
			if snap.Config.UI.Theme != "dark" || snap.Config.Privacy.DownloadPDF {
				t.Fatalf("unrelated settings were reset: theme=%q download_pdf=%v", snap.Config.UI.Theme, snap.Config.Privacy.DownloadPDF)
			}
		})
	}
}

func TestAcceleratorSharedFixturesAndPlatformFormatting(t *testing.T) {
	fixtures := []struct {
		raw     string
		goos    string
		wantCan string
		wantAcc string
	}{
		{"Mod+K", "darwin", "Super+k", "Cmd+K"},
		{"Mod+K", "linux", "Ctrl+k", "Ctrl+K"},
		{"Super+Shift+P", "windows", "Super+Shift+p", "Win+Shift+P"},
		{"Win+Shift+P", "linux", "Super+Shift+p", "Super+Shift+P"},
		{"Cmd+Shift+P", "darwin", "Super+Shift+p", "Cmd+Shift+P"},
		{"Ctrl+PrintScreen", "linux", "Ctrl+PrintScreen", "Ctrl+PrintScreen"},
		{"Ctrl+Num5", "windows", "Ctrl+Num5", "Ctrl+Num5"},
		{"Alt+MediaPlayPause", "linux", "Alt+MediaPlayPause", "Alt+MediaPlayPause"},
	}
	for _, tc := range fixtures {
		acc, err := actions.ParseAccelerator(tc.raw, tc.goos)
		if err != nil {
			t.Fatalf("ParseAccelerator(%q, %q): %v", tc.raw, tc.goos, err)
		}
		if got := acc.Canonical(); got != tc.wantCan {
			t.Errorf("%s (%s) Canonical = %q, want %q", tc.raw, tc.goos, got, tc.wantCan)
		}
		if got := acc.MyGoStringFor(tc.goos); got != tc.wantAcc {
			t.Errorf("%s (%s) MyGoStringFor = %q, want %q", tc.raw, tc.goos, got, tc.wantAcc)
		}
	}
}

func TestLibraryBatchKeyboardActionsPresent(t *testing.T) {
	expected := map[string]string{
		"library.extendNext":   "Shift+J",
		"library.extendPrev":   "Shift+K",
		"library.selectAll":    "CmdOrCtrl+A",
		"library.toggleFlag":   "F",
		"library.editMetadata": "E",
		"library.moveToTrash":  "Delete",
	}
	for id, shortcut := range expected {
		def, ok := actions.ByID(id)
		if !ok {
			t.Fatalf("expected action %q in table", id)
		}
		if def.DefaultShortcut != shortcut {
			t.Fatalf("action %q shortcut = %q, want %q", id, def.DefaultShortcut, shortcut)
		}
		if def.Scope != actions.ScopeLibrary {
			t.Fatalf("action %q scope = %q, want %q", id, def.Scope, actions.ScopeLibrary)
		}
	}
}

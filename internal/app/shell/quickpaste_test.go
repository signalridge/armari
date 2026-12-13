package shell

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/secret"
)

type fakeGlobalShortcutBinder struct {
	registered map[string]func()
	events     []string
}

func newFakeGlobalShortcutBinder() *fakeGlobalShortcutBinder {
	return &fakeGlobalShortcutBinder{
		registered: make(map[string]func()),
	}
}

func (f *fakeGlobalShortcutBinder) Register(acc, _ string, fn func()) error {
	f.registered[acc] = fn
	f.events = append(f.events, "reg:"+acc)
	return nil
}

func (f *fakeGlobalShortcutBinder) Unregister(acc string) {
	delete(f.registered, acc)
	f.events = append(f.events, "unreg:"+acc)
}

type fakeQuickPastePanel struct {
	visible bool
	title   string
	closed  bool
	focused bool
}

func (p *fakeQuickPastePanel) Show()                 { p.visible = true }
func (p *fakeQuickPastePanel) Hide()                 { p.visible = false }
func (p *fakeQuickPastePanel) Focus()                { p.focused = true }
func (p *fakeQuickPastePanel) IsVisible() bool       { return p.visible }
func (p *fakeQuickPastePanel) Size() (int, int)      { return 640, 420 }
func (p *fakeQuickPastePanel) SetPosition(int, int)  {}
func (p *fakeQuickPastePanel) SetTitle(title string) { p.title = title }
func (p *fakeQuickPastePanel) Close()                { p.closed = true }

func TestQuickPasteManagerSyncShortcutAndToggle(t *testing.T) {
	binder := newFakeGlobalShortcutBinder()
	var shownCount int
	mgr := newQuickPasteManager(binder, func() { shownCount++ })
	panel := &fakeQuickPastePanel{}
	mgr.panel = panel

	if err := mgr.SyncShortcut(nil, "darwin"); err != nil {
		t.Fatalf("SyncShortcut default: %v", err)
	}
	if _, ok := binder.registered["CmdOrCtrl+Shift+P"]; !ok {
		t.Fatalf("expected CmdOrCtrl+Shift+P registered, got %+v", binder.registered)
	}

	// Triggering registered hotkey toggles panel visibility and invokes onShown.
	binder.registered["CmdOrCtrl+Shift+P"]()
	if !panel.visible || !panel.focused || shownCount != 1 {
		t.Fatalf("after first toggle: visible=%v focused=%v shown=%d", panel.visible, panel.focused, shownCount)
	}
	binder.registered["CmdOrCtrl+Shift+P"]()
	if panel.visible {
		t.Fatal("expected second toggle to hide quick-paste panel")
	}

	// Override cite.quickPaste via ui.keymap: unregisters old, registers new.
	if err := mgr.SyncShortcut(map[string]string{"cite.quickPaste": "Alt+Shift+Space"}, "darwin"); err != nil {
		t.Fatalf("SyncShortcut override: %v", err)
	}
	if _, ok := binder.registered["CmdOrCtrl+Shift+P"]; ok {
		t.Fatal("old shortcut still registered after override")
	}
	if _, ok := binder.registered["Alt+Shift+Space"]; !ok {
		t.Fatalf("new shortcut Alt+Shift+Space not registered: %+v", binder.registered)
	}

	// Unbinding removes global shortcut cleanly.
	if err := mgr.SyncShortcut(map[string]string{"cite.quickPaste": ""}, "darwin"); err != nil {
		t.Fatalf("SyncShortcut unbind: %v", err)
	}
	if len(binder.registered) != 0 {
		t.Fatalf("expected 0 registered shortcuts after unbind, got %+v", binder.registered)
	}

	// Re-bind then Stop unregisters and closes panel.
	_ = mgr.SyncShortcut(nil, "linux")
	mgr.Stop()
	if len(binder.registered) != 0 || !panel.closed {
		t.Fatalf("Stop did not clean up: registered=%+v closed=%v", binder.registered, panel.closed)
	}
	if !slices.Contains(binder.events, "unreg:CmdOrCtrl+Shift+P") {
		t.Fatalf("expected unregister event in %v", binder.events)
	}
}

func TestDesktopRuntimeWiresQuickPasteAndKeymapOps(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("ARMARI_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("ARMARI_LIBRARY_DIR", filepath.Join(tmp, "lib"))
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	rt := NewDesktopRuntime(HostBridge{})
	rt.secrets = secret.NewStore(secret.NewMemoryBackend())
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() { _ = rt.Stop(context.Background()) }()

	reg := rt.OpRegistry()
	if reg == nil {
		t.Fatal("expected OpRegistry on started DesktopRuntime")
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		ClientID:     "desktop-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}

	// setting.get, paper.search, and citation.export must be wired on desktop OpRegistry.
	settingRes, err := reg.Invoke(ctx, caller, "setting.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("op setting.get failed: %v", err)
	}
	var settingOut struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(settingRes.JSON, &settingOut); err != nil {
		t.Fatalf("unmarshal setting.get: %v", err)
	}

	// setting.apply must reject conflicting keymap against default shortcuts.
	if _, err := reg.Invoke(ctx, caller, "setting.apply", []byte(`{"changes":{"ui.keymap.import.open":"CmdOrCtrl+K"},"expectedRevision":"`+settingOut.Revision+`"}`)); err == nil {
		t.Fatal("expected setting.apply to reject conflicting ui.keymap override")
	}

	// paper.search must execute across the library without returning unavailable.
	if _, err := reg.Invoke(ctx, caller, "paper.search", []byte(`{"query":"attention"}`)); err != nil {
		t.Fatalf("op paper.search failed: %v", err)
	}

	// citation.export must execute without returning unavailable.
	if _, err := reg.Invoke(ctx, caller, "citation.export", []byte(`{"scope":{"all":true},"format":"bibtex"}`)); err != nil {
		t.Fatalf("op citation.export failed: %v", err)
	}
}

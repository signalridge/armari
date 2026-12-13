package shell

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
)

func setupTestEnv(t *testing.T, dataDir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")
}

// TestDesktopFirstRunWizard covers the M1 first launch: no library is created
// until the wizard completes, completion applies the chosen network mode, name
// and folder and binds the registry without a restart, and the next launch goes
// straight to the library.
func TestDesktopFirstRunWizard(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	setupTestEnv(t, dataDir)
	attDir := filepath.Join(t.TempDir(), "papers")

	var mu sync.Mutex
	var gotReg *op.Registry
	var gotBus *event.Bus
	rt := NewDesktopRuntime(HostBridge{SetOps: func(reg *op.Registry, bus *event.Bus) {
		mu.Lock()
		gotReg, gotBus = reg, bus
		mu.Unlock()
	}})
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}
	t.Cleanup(stop)

	st, err := rt.SetupStatus(ctx)
	if err != nil || !st.Needed {
		t.Fatalf("SetupStatus = %+v err=%v, want needed on a fresh data dir", st, err)
	}
	if st.DefaultNetworkMode != string(device.NetworkOffline) {
		t.Fatalf("default network mode = %q, want offline (M-C-30)", st.DefaultNetworkMode)
	}
	if want, _ := config.DefaultLibraryDir(); st.DefaultLibraryDir != want || !filepath.IsAbs(st.DefaultLibraryDir) {
		t.Fatalf("default library dir = %q, want the Finder-visible %q (spec l.436)", st.DefaultLibraryDir, want)
	}
	if rt.ActiveLibraryID() != "" || rt.OpRegistry() != nil {
		t.Fatal("no library may be open before the wizard completes")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "armari.db")); !os.IsNotExist(err) {
		t.Fatalf("armari.db exists before the wizard completed (stat err=%v)", err)
	}
	mu.Lock()
	if gotReg != nil {
		mu.Unlock()
		t.Fatal("the transport must not hold a registry before the wizard completes")
	}
	mu.Unlock()

	id, err := rt.CompleteSetup(ctx, SetupInput{LibraryName: "Thesis", LibraryDir: attDir, NetworkMode: "identifiers_and_title"})
	if err != nil {
		t.Fatalf("CompleteSetup: %v", err)
	}
	if rt.ActiveLibraryID() != id || rt.OpRegistry() == nil {
		t.Fatalf("active = %q, want the new library %q with a registry", rt.ActiveLibraryID(), id)
	}
	mu.Lock()
	if gotReg == nil || gotBus == nil {
		mu.Unlock()
		t.Fatal("completing the wizard must bind the registry and bus to the transport")
	}
	mu.Unlock()
	if st, _ := rt.SetupStatus(ctx); st.Needed {
		t.Fatal("setup must not be needed after completion")
	}
	b, err := rt.Host().LookupBinding(ctx, id)
	if err != nil || b.Name != "Thesis" || b.NetworkMode != device.NetworkIdentifiersAndTitle {
		t.Fatalf("binding = %+v err=%v, want the wizard's name and network mode", b, err)
	}
	if fi, err := os.Stat(attDir); err != nil || !fi.IsDir() {
		t.Fatalf("attachment folder not created: %v", err)
	}
	if _, err := rt.CompleteSetup(ctx, SetupInput{}); err == nil {
		t.Fatal("a completed wizard must not run twice")
	}
	stop()

	rt2 := startDesktopRuntimeForTest(t, dataDir)
	if st, _ := rt2.SetupStatus(ctx); st.Needed {
		t.Fatal("relaunch must not show the wizard again")
	}
	if rt2.ActiveLibraryID() != id {
		t.Fatalf("relaunch opened %q, want %q", rt2.ActiveLibraryID(), id)
	}
}

// TestDesktopFirstRunWizardRejectsBadInputLeavesNothing keeps the wizard
// retryable: a refused submission creates no library and the status stays
// "needed".
func TestDesktopFirstRunWizardRejectsBadInputLeavesNothing(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	setupTestEnv(t, dataDir)
	rt := NewDesktopRuntime()
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	if _, err := rt.CompleteSetup(ctx, SetupInput{NetworkMode: "carrier-pigeon"}); err == nil {
		t.Fatal("an unknown network mode must be refused")
	}
	if _, err := rt.CompleteSetup(ctx, SetupInput{LibraryDir: "relative/papers"}); err == nil {
		t.Fatal("a relative attachment folder must be refused")
	}
	if st, _ := rt.SetupStatus(ctx); !st.Needed {
		t.Fatal("a refused submission must leave the wizard open")
	}
	if bs, _ := rt.Host().Bindings(ctx); len(bs) != 0 {
		t.Fatalf("bindings = %+v, want none", bs)
	}
	if _, err := rt.CompleteSetup(ctx, SetupInput{}); err != nil {
		t.Fatalf("a retry with valid input must succeed: %v", err)
	}
}

// TestDesktopFirstRunWizardImportsLaunchPDF keeps a PDF passed on the very
// first launch and imports it once the wizard has created the library.
func TestDesktopFirstRunWizardImportsLaunchPDF(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	setupTestEnv(t, dataDir)
	rt := NewDesktopRuntime()
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	pdf := filepath.Join(t.TempDir(), "launch.pdf")
	if err := os.WriteFile(pdf, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	importLaunchPaths(ctx, rt, []string{pdf}) // no library yet
	if _, err := rt.CompleteSetup(ctx, SetupInput{NetworkMode: "offline"}); err != nil {
		t.Fatalf("CompleteSetup: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		var n int
		if err := rt.Container().DB.Reader().QueryRow("SELECT count(*) FROM papers").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("papers after wizard = %d, want the launch PDF imported", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestQuickPasteHotkeyWaitsForSetup proves the hotkey is not registered while
// the first-run wizard is pending and is registered once it completes.
func TestQuickPasteHotkeyWaitsForSetup(t *testing.T) {
	ctx := context.Background()
	setupTestEnv(t, t.TempDir())
	rt := NewDesktopRuntime()
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	if !rt.SetupPending() {
		t.Fatal("fresh data dir must report setup pending")
	}
	binder := newFakeGlobalShortcutBinder()
	qp := newQuickPasteManager(binder, nil)
	rt.mu.Lock()
	rt.quickPaste = qp
	rt.mu.Unlock()

	rt.syncQuickPasteShortcut(qp, nil)
	if len(binder.registered) != 0 {
		t.Fatalf("hotkey registered while setup pending: %v", binder.events)
	}
	panel := &fakeQuickPastePanel{}
	qp.panel = panel
	gated := setupGatedQuickPaste{inner: qp, pending: rt.SetupPending}
	gated.Show()
	gated.Toggle()
	trayActionsFor(rt).QuickPaste()
	if panel.visible {
		t.Fatal("quick-paste panel opened while setup pending")
	}
	var emitted []string
	dispatchMenuAction(ctx, rt, func(id string) { emitted = append(emitted, id) }, "file.import.files")
	dispatchMenuAction(ctx, rt, func(id string) { emitted = append(emitted, id) }, "cite.quickPaste")
	if len(emitted) != 0 || panel.visible {
		t.Fatalf("library action dispatched while setup pending: %v", emitted)
	}
	menuDisabled := func() map[string]bool {
		out := map[string]bool{}
		for _, top := range buildAppMenu(ctx, rt, nil).Items() {
			for _, sub := range top.Submenu {
				if sub.ID != "" {
					out[sub.ID] = sub.Disabled
				}
			}
		}
		return out
	}
	if m := menuDisabled(); !m["cite.quickPaste"] || !m["file.import.files"] || m["settings.open"] {
		t.Fatalf("menu gating while pending = %v", m)
	}
	if !libraryDependentAction("cite.quickPaste") || libraryDependentAction("settings.open") {
		t.Fatal("menu gating set is wrong")
	}

	if _, err := rt.CompleteSetup(ctx, SetupInput{LibraryDir: filepath.Join(t.TempDir(), "papers")}); err != nil {
		t.Fatalf("CompleteSetup: %v", err)
	}
	if rt.SetupPending() {
		t.Fatal("setup must not be pending after completion")
	}
	if len(binder.registered) != 1 {
		t.Fatalf("hotkey not registered after setup: %v", binder.events)
	}
	if m := menuDisabled(); m["cite.quickPaste"] || m["file.import.files"] {
		t.Fatalf("menu still disabled after setup: %v", m)
	}
	gated.Show()
	if !panel.visible {
		t.Fatal("quick-paste panel must open after setup")
	}
}

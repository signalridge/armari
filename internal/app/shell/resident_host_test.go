package shell

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
)

func startDesktopRuntimeForTest(t *testing.T, dataDir string) *DesktopRuntime {
	t.Helper()
	rt := NewDesktopRuntime()
	if err := rt.Start(context.Background(), "1.0.0-test", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})
	return rt
}

// TestDesktopRuntimeRunsOnSharedHostForEveryBoundLibrary covers the B4
// contract: the desktop starts a fresh data directory on resident.Host, runs
// the periodic maintenance scheduler for every open library, opens libraries
// bound later lazily through the host, switches between them without
// restarting, and reopens every bound library on the next launch.
func TestDesktopRuntimeRunsOnSharedHostForEveryBoundLibrary(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", t.TempDir())
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	wantTasks := []string{"check_files", "check_restore_rebuild", "probe_services", "purge_idempotency_receipts", "reconcile_paper_docs", "trash_purge"}

	rt := startDesktopRuntimeForTest(t, dataDir)
	if rt.Host() == nil {
		t.Fatal("desktop runtime must run on a resident.Host")
	}
	libA := rt.Container()
	if libA == nil || libA.LibraryID == "" || rt.ActiveLibraryID() != libA.LibraryID {
		t.Fatalf("fresh data dir must open a bound default library, got %+v", libA)
	}
	if got := rt.Scheduler().TaskNames(); !slices.Equal(got, wantTasks) {
		t.Fatalf("desktop periodic tasks = %v, want %v", got, wantTasks)
	}

	// Bind a second library after startup: the host opens it lazily on switch.
	libBDir := filepath.Join(t.TempDir(), "b")
	dbB, err := store.Open(ctx, libBDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open(libB): %v", err)
	}
	dbBPath := dbB.DBPath()
	if err := dbB.Close(); err != nil {
		t.Fatalf("close libB seed: %v", err)
	}
	libB, err := rt.Host().DeviceStore().RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "research-b",
		DBPath:        dbBPath,
		AttachmentDir: filepath.Join(libBDir, "files"),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	if err := rt.SwitchLibrary(ctx, "research-b"); err != nil {
		t.Fatalf("SwitchLibrary(research-b): %v", err)
	}
	if rt.ActiveLibraryID() != libB.ID || rt.Container() == libA {
		t.Fatalf("after switch active = %q, want %q with its own container", rt.ActiveLibraryID(), libB.ID)
	}
	if got := rt.Scheduler().TaskNames(); !slices.Equal(got, wantTasks) {
		t.Fatalf("library B periodic tasks = %v, want %v", got, wantTasks)
	}
	if err := rt.SwitchLibrary(ctx, libA.LibraryID); err != nil {
		t.Fatalf("SwitchLibrary(back): %v", err)
	}
	if rt.Container() != libA {
		t.Fatal("switching back must reuse the open library A container")
	}
	if err := rt.SwitchLibrary(ctx, "missing"); err == nil {
		t.Fatal("SwitchLibrary(missing) must fail")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("SwitchLibrary(missing) err = %v, want CodeNotFound", err)
	}
	if rt.ActiveLibraryID() != libA.LibraryID {
		t.Fatalf("failed switch changed the current library to %q", rt.ActiveLibraryID())
	}

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
	if rt.Host() != nil || rt.Container() != nil || rt.ActiveLibraryID() != "" {
		t.Fatal("Stop must release the host and clear the current library")
	}

	// Next launch: both bound libraries are opened by the host up front.
	rt2 := startDesktopRuntimeForTest(t, dataDir)
	if rt2.ActiveLibraryID() != libA.LibraryID {
		t.Fatalf("relaunch current library = %q, want default %q", rt2.ActiveLibraryID(), libA.LibraryID)
	}
	status := rt2.Host().ExternalStatus(ctx)
	if got := status["openLibraries"]; got != 2 {
		t.Fatalf("relaunch open libraries = %v, want 2", got)
	}
	if err := rt2.SwitchLibrary(ctx, "research-b"); err != nil {
		t.Fatalf("relaunch SwitchLibrary(research-b): %v", err)
	}
}

func shellTestEnv(t *testing.T, dataDir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", t.TempDir())
	t.Setenv("ARMARI_SECRET_STORE", "memory")
}

// bindLibraryForTest registers a library binding in the data dir's device.db
// while no runtime is running. When create is false the database is never
// created, simulating an unmounted volume or deleted folder.
func bindLibraryForTest(t *testing.T, dataDir, name string, create bool) device.LibraryBinding {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), name)
	dbPath := filepath.Join(dir, "armari.db")
	if create {
		db, err := store.Open(ctx, dir, store.Options{})
		if err != nil {
			t.Fatalf("store.Open(%s): %v", name, err)
		}
		dbPath = db.DBPath()
		_ = db.Close()
	}
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer func() { _ = dev.Close() }()
	b, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          name,
		DBPath:        dbPath,
		AttachmentDir: filepath.Join(dir, "files"),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary(%s): %v", name, err)
	}
	return b
}

// TestDesktopRuntimeStartsWithUnavailableSecondLibrary: a stale non-default
// binding must not stop the desktop from launching; routing to it reports
// unavailable and status lists it.
func TestDesktopRuntimeStartsWithUnavailableSecondLibrary(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shellTestEnv(t, dataDir)

	rt := startDesktopRuntimeForTest(t, dataDir)
	defaultID := rt.ActiveLibraryID()
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}

	missing := bindLibraryForTest(t, dataDir, "gone", false)

	rt2 := startDesktopRuntimeForTest(t, dataDir)
	if rt2.ActiveLibraryID() != defaultID {
		t.Fatalf("current library = %q, want default %q", rt2.ActiveLibraryID(), defaultID)
	}
	_, err := rt2.resolveLibrary(ctx, "gone")
	if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnavailable {
		t.Fatalf("-L gone err = %v, want CodeUnavailable", err)
	}
	if err := rt2.SwitchLibrary(ctx, "gone"); err == nil {
		t.Fatal("SwitchLibrary to an unavailable library must fail")
	}
	if rt2.ActiveLibraryID() != defaultID {
		t.Fatalf("failed switch changed the current library to %q", rt2.ActiveLibraryID())
	}
	if err := rt2.Host().Ready(ctx); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	list, _ := rt2.Host().ExternalStatus(ctx)["unavailableLibraries"].([]map[string]any)
	if len(list) != 1 || list[0]["id"] != missing.ID {
		t.Fatalf("unavailableLibraries = %v, want the missing library", list)
	}
}

// TestDesktopSwitchLibraryRacesShutdownAndSwitches runs concurrent switches
// against shutdown (go test -race). Whatever the interleaving, the transport
// must end detached: a switch must never re-bind a registry after Stop.
func TestDesktopSwitchLibraryRacesShutdownAndSwitches(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shellTestEnv(t, dataDir)

	var (
		mu   sync.Mutex
		last *op.Registry
	)
	rt := NewDesktopRuntime(HostBridge{SetOps: func(reg *op.Registry, _ *event.Bus) {
		mu.Lock()
		last = reg
		mu.Unlock()
	}})
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	completeSetupForTest(t, rt)
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	defaultID := rt.ActiveLibraryID()
	bindLibraryOnRunningHost(t, rt, "second")

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sels := []string{"second", defaultID}
			for j := 0; j < 20; j++ {
				_ = rt.SwitchLibrary(ctx, sels[(i+j)%2])
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond)
		_ = rt.Stop(ctx)
	}()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if last != nil {
		t.Fatal("a SwitchLibrary re-bound the transport registry after shutdown detached it")
	}
}

func bindLibraryOnRunningHost(t *testing.T, rt *DesktopRuntime, name string) {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), name)
	db, err := store.Open(ctx, dir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open(%s): %v", name, err)
	}
	dbPath := db.DBPath()
	_ = db.Close()
	if _, err := rt.Host().DeviceStore().RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          name,
		DBPath:        dbPath,
		AttachmentDir: filepath.Join(dir, "files"),
	}); err != nil {
		t.Fatalf("RegisterLibrary(%s): %v", name, err)
	}
}

// TestNonInteractiveCallersIgnoreDesktopCurrentLibrary covers the regression:
// after the UI switches to a second library, CLI/MCP callers that name no
// library must still land in the stable default library, while an explicit
// selector reaches the named one.
func TestNonInteractiveCallersIgnoreDesktopCurrentLibrary(t *testing.T) {
	ctx := context.Background()
	shellTestEnv(t, t.TempDir())
	rt := NewDesktopRuntime()
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	completeSetupForTest(t, rt)
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	defaultID := rt.ActiveLibraryID()
	bindLibraryOnRunningHost(t, rt, "second")
	if err := rt.SwitchLibrary(ctx, "second"); err != nil {
		t.Fatalf("SwitchLibrary(second): %v", err)
	}
	secondID := rt.ActiveLibraryID()
	if secondID == defaultID {
		t.Fatal("switch did not change the current library")
	}

	lib, err := rt.resolveLibrary(ctx, "")
	if err != nil {
		t.Fatalf("resolveLibrary(\"\"): %v", err)
	}
	if lib.ID != defaultID {
		t.Fatalf("empty selector resolved to %q, want the default library %q (UI shows %q)", lib.ID, defaultID, secondID)
	}
	if lib, err = rt.resolveLibrary(ctx, "second"); err != nil || lib.ID != secondID {
		t.Fatalf("explicit selector resolved to %v (err %v), want %q", lib, err, secondID)
	}

	// The op path used by UDS and local HTTP callers resolves the same way.
	caller := op.Caller{Transport: op.TransportCLI, Locality: op.LocalityLocal, Principal: "owner",
		Scopes: op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline)}
	if _, err := rt.invoke(ctx, caller, "paper.list", []byte(`{}`)); err != nil {
		t.Fatalf("invoke paper.list with empty library: %v", err)
	}
}

func TestDesktopHostShellOpenExternalDispatchesURLAndPath(t *testing.T) {
	origReady := shellAppReadyFn
	origExt := shellOpenExternalFn
	origPath := shellOpenPathFn
	t.Cleanup(func() {
		shellAppReadyFn = origReady
		shellOpenExternalFn = origExt
		shellOpenPathFn = origPath
	})

	shellAppReadyFn = func() bool { return true }
	var extCalls, pathCalls []string
	shellOpenExternalFn = func(u string) error { extCalls = append(extCalls, u); return nil }
	shellOpenPathFn = func(p string) error { pathCalls = append(pathCalls, p); return nil }

	var sh desktopHostShell
	ctx := context.Background()
	if err := sh.OpenExternal(ctx, "https://scholar.google.com/scholar?q=attention"); err != nil {
		t.Fatalf("OpenExternal(url): %v", err)
	}
	if err := sh.OpenExternal(ctx, "/tmp/sample.pdf"); err != nil {
		t.Fatalf("OpenExternal(path): %v", err)
	}
	if len(extCalls) != 1 || extCalls[0] != "https://scholar.google.com/scholar?q=attention" {
		t.Fatalf("shellOpenExternalFn calls = %v, want [https://scholar.google.com/scholar?q=attention]", extCalls)
	}
	if len(pathCalls) != 1 || pathCalls[0] != "/tmp/sample.pdf" {
		t.Fatalf("shellOpenPathFn calls = %v, want [/tmp/sample.pdf]", pathCalls)
	}
}

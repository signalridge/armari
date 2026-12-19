package resident_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

type inFlightProbeArgs struct{}

func (inFlightProbeArgs) Kind() string { return "test_inflight_probe" }

func TestLibraryRouterInFlightCountReflectsSchedulerJobs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	db, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = cfgMgr.Close() }()
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatalf("secret.Open: %v", err)
	}

	lr, err := resident.NewHost(context.Background(), dataDir, libDir, "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: false,
	})
	if err != nil {
		t.Fatalf("resident.NewHost: %v", err)
	}
	defer lr.CloseAll()

	if got := lr.InFlightCount(); got != 0 {
		t.Fatalf("initial InFlightCount = %d, want 0", got)
	}

	open, err := lr.Resolve(context.Background(), "")
	if err != nil {
		t.Fatalf("lr.Resolve default: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	if err := sched.Register(open.Container.Sched, river.WorkFunc(func(wctx context.Context, _ *river.Job[inFlightProbeArgs]) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-wctx.Done():
			return wctx.Err()
		}
	})); err != nil {
		t.Fatalf("sched.Register: %v", err)
	}

	// Enqueue BEFORE Sched.Start so the job is 'available' in SQLite:
	// InFlightCount is 0, while BusyCount must already report >= 1.
	if _, err := sched.Enqueue(context.Background(), open.Container.Sched, inFlightProbeArgs{}, sched.JobMeta{}, nil); err != nil {
		t.Fatalf("sched.Enqueue: %v", err)
	}
	if got := lr.BusyCount(context.Background()); got != 1 {
		t.Fatalf("lr.BusyCount with queued available job = %d, want 1", got)
	}

	if err := open.Container.Sched.Start(context.Background()); err != nil {
		t.Fatalf("Sched.Start: %v", err)
	}
	defer func() { _ = open.Container.Sched.Stop(context.Background()) }()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("probe worker did not start")
	}

	if got := lr.InFlightCount(); got != 1 {
		t.Fatalf("lr.InFlightCount while River job active = %d, want 1", got)
	}
	if got := lr.BusyCount(context.Background()); got != 1 {
		t.Fatalf("lr.BusyCount while River job active = %d, want 1", got)
	}

	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for lr.BusyCount(context.Background()) != 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if got := lr.InFlightCount(); got != 0 {
		t.Fatalf("lr.InFlightCount after completion = %d, want 0", got)
	}
	if got := lr.BusyCount(context.Background()); got != 0 {
		t.Fatalf("lr.BusyCount after completion = %d, want 0", got)
	}
}

func newHostEnv(t *testing.T) (*config.Manager, *secret.Store) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_SECRET_STORE", "memory")
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatalf("secret.Open: %v", err)
	}
	return cfgMgr, secStore
}

// bindTwoLibraries initializes two real library stores and binds both in a
// fresh device.db under dataDir, returning the binding IDs by name.
func bindTwoLibraries(t *testing.T, dataDir string) map[string]string {
	t.Helper()
	ctx := context.Background()
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer func() { _ = dev.Close() }()
	ids := make(map[string]string)
	for _, name := range []string{"default", "second"} {
		dir := filepath.Join(dataDir, name)
		db, err := store.Open(ctx, dir, store.Options{})
		if err != nil {
			t.Fatalf("store.Open(%s): %v", name, err)
		}
		libUUID, err := db.LibraryUUID(ctx)
		if err != nil {
			t.Fatalf("LibraryUUID(%s): %v", name, err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close(%s): %v", name, err)
		}
		b, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
			Name:          name,
			LibraryUUID:   libUUID,
			DBPath:        filepath.Join(dir, "armari.db"),
			AttachmentDir: filepath.Join(dir, "files"),
		})
		if err != nil {
			t.Fatalf("RegisterLibrary(%s): %v", name, err)
		}
		ids[name] = b.ID
	}
	return ids
}

// TestHostRegistersMaintenanceTasksForEveryOpenLibrary proves the shared host
// (used by both `armari serve` and the desktop app) registers the periodic
// maintenance tasks on every open library, not only on one composition root.
func TestHostRegistersMaintenanceTasksForEveryOpenLibrary(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)

	h, err := resident.NewHost(context.Background(), dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: true,
	})
	if err != nil {
		t.Fatalf("resident.NewHost: %v", err)
	}
	defer h.CloseAll()

	want := []string{"check_files", "check_restore_rebuild", "probe_services", "purge_idempotency_receipts", "reconcile_paper_docs", "trash_purge"}
	for name, id := range ids {
		lib, err := h.Resolve(context.Background(), id)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", name, err)
		}
		if lib.Scheduler == nil {
			t.Fatalf("library %s has no periodic scheduler", name)
		}
		if got := lib.Scheduler.TaskNames(); !slices.Equal(got, want) {
			t.Fatalf("library %s periodic tasks = %v, want %v", name, got, want)
		}
	}
	status := h.ExternalStatus(context.Background())
	if got, _ := status["periodicTasks"].([]string); !slices.Equal(got, want) {
		t.Fatalf("ExternalStatus periodicTasks = %v, want %v", status["periodicTasks"], want)
	}
	if got := status["openLibraries"]; got != 2 {
		t.Fatalf("ExternalStatus openLibraries = %v, want 2", got)
	}
}

// TestHostSkipsUnavailableNonDefaultBinding proves one stale binding cannot
// take the whole resident down: the default library stays up, Resolve on the
// missing library reports unavailable with a reason, Ready stays healthy and
// ExternalStatus lists the skipped library.
func TestHostSkipsUnavailableNonDefaultBinding(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)
	secondDB, err := os.ReadFile(filepath.Join(dataDir, "second", "armari.db"))
	if err != nil {
		t.Fatalf("read second library: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(dataDir, "second")); err != nil {
		t.Fatalf("remove second library: %v", err)
	}

	h, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true, StartRuntime: true,
	})
	if err != nil {
		t.Fatalf("NewHost with a missing non-default binding must succeed: %v", err)
	}
	defer h.CloseAll()

	if _, err := h.Resolve(ctx, ""); err != nil {
		t.Fatalf("Resolve default: %v", err)
	}
	_, err = h.Resolve(ctx, "second")
	if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnavailable {
		t.Fatalf("Resolve(second) err = %v, want CodeUnavailable", err)
	}
	if err := h.Ready(ctx); err != nil {
		t.Fatalf("Ready must ignore a skipped library: %v", err)
	}
	status := h.ExternalStatus(ctx)
	if got := status["openLibraries"]; got != 1 {
		t.Fatalf("openLibraries = %v, want 1", got)
	}
	list, _ := status["unavailableLibraries"].([]map[string]any)
	if len(list) != 1 || list[0]["id"] != ids["second"] || list[0]["name"] != "second" || list[0]["reason"] == "" {
		t.Fatalf("unavailableLibraries = %v, want the second library with a reason", status["unavailableLibraries"])
	}

	// Remounting the same library (same database, same UUID) recovers without
	// restarting the host.
	if err := os.MkdirAll(filepath.Join(dataDir, "second"), 0o755); err != nil {
		t.Fatalf("recreate second dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "second", "armari.db"), secondDB, 0o600); err != nil {
		t.Fatalf("restore second library: %v", err)
	}
	if _, err := h.Resolve(ctx, "second"); err != nil {
		t.Fatalf("Resolve(second) after remount: %v", err)
	}
	if _, ok := h.ExternalStatus(ctx)["unavailableLibraries"]; ok {
		t.Fatal("recovered library must leave the unavailable list")
	}
}

// TestHostFailsClosedWhenDefaultBindingUnavailable keeps M-H-05: the default
// library is never skipped.
func TestHostFailsClosedWhenDefaultBindingUnavailable(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	bindTwoLibraries(t, dataDir)
	if err := os.RemoveAll(filepath.Join(dataDir, "default")); err != nil {
		t.Fatalf("remove default library: %v", err)
	}
	if _, err := resident.NewHost(context.Background(), dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true,
	}); err == nil {
		t.Fatal("NewHost must fail closed when the default library is unavailable")
	}
}

func TestHostCloseAllContextRespectsDeadline(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	bindTwoLibraries(t, dataDir)
	h, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true, StartRuntime: true,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}

	drainCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	h.CloseAllContext(drainCtx)

	if h.DeviceStore() != nil {
		t.Fatal("expected DeviceStore to be closed after CloseAllContext")
	}
}

func TestHostUpdatesCachedLibDirAfterChangeLibraryDir(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	newLibDir := filepath.Join(t.TempDir(), "lib-new")
	if err := os.MkdirAll(newLibDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bindTwoLibraries(t, dataDir)

	h, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	defer h.CloseAll()

	lib, err := h.Resolve(ctx, "")
	if err != nil {
		t.Fatalf("Resolve default: %v", err)
	}

	owner := op.Caller{
		Transport: op.TransportCLI,
		Locality:  op.LocalityLocal,
		Principal: "owner",
		LibraryID: lib.ID,
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeWrite),
		Host:      op.HostCapabilities{Paths: true, ReadLocalFiles: true},
	}

	if _, err := lib.Reg.Invoke(ctx, owner, "library.move", []byte(`{"targetDir":"`+filepath.ToSlash(newLibDir)+`","switchOnly":true}`)); err != nil {
		t.Fatalf("library.move: %v", err)
	}

	status := h.ExternalStatus(ctx)
	dirs, _ := status["attachmentDirs"].(map[string]string)
	if dirs[""] != newLibDir || dirs[lib.ID] != newLibDir {
		t.Fatalf("ExternalStatus attachmentDirs = %v, want %q for default and %q", dirs, newLibDir, lib.ID)
	}

	listRes, err := lib.Reg.Invoke(ctx, owner, "library.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("library.list: %v", err)
	}
	if !strings.Contains(string(listRes.JSON), filepath.ToSlash(newLibDir)) && !strings.Contains(string(listRes.JSON), newLibDir) {
		t.Fatalf("library.list did not reflect updated attachmentDir %q: %s", newLibDir, listRes.JSON)
	}
}

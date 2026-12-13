package shell

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestLifecycleOrderAndRollback(t *testing.T) {
	var events []string
	lc := NewLifecycle(
		Component{
			Name:  "one",
			Start: func(context.Context) error { events = append(events, "start:one"); return nil },
			Stop:  func(context.Context) error { events = append(events, "stop:one"); return nil },
		},
		Component{
			Name:  "two",
			Start: func(context.Context) error { events = append(events, "start:two"); return nil },
			Stop:  func(context.Context) error { events = append(events, "stop:two"); return nil },
		},
		Component{
			Name:  "three",
			Start: func(context.Context) error { events = append(events, "start:three"); return nil },
			Stop:  func(context.Context) error { events = append(events, "stop:three"); return nil },
		},
	)

	ctx := context.Background()
	if err := lc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := lc.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// Calling Stop twice must be a safe no-op.
	if err := lc.Stop(ctx); err != nil {
		t.Fatalf("second Stop: %v", err)
	}

	want := []string{"start:one", "start:two", "start:three", "stop:three", "stop:two", "stop:one"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}

	// Failure on the 3rd component must stop 2 and 1 in reverse order.
	events = nil
	boom := errors.New("boom")
	lcFail := NewLifecycle(
		Component{
			Name:  "one",
			Start: func(context.Context) error { events = append(events, "start:one"); return nil },
			Stop:  func(context.Context) error { events = append(events, "stop:one"); return nil },
		},
		Component{
			Name:  "two",
			Start: func(context.Context) error { events = append(events, "start:two"); return nil },
			Stop:  func(context.Context) error { events = append(events, "stop:two"); return nil },
		},
		Component{
			Name:  "three",
			Start: func(context.Context) error { events = append(events, "start:three"); return boom },
			Stop:  func(context.Context) error { events = append(events, "stop:three"); return nil },
		},
	)
	err := lcFail.Start(ctx)
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}
	wantFail := []string{"start:one", "start:two", "start:three", "stop:two", "stop:one"}
	if !reflect.DeepEqual(events, wantFail) {
		t.Fatalf("fail events = %v, want %v", events, wantFail)
	}
}

func TestDesktopRuntimeWiresOpsAndEventBus(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	// Seed one paper so paper.list and paper.get both succeed through DesktopRuntime.
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO papers(id, type, title, status, added_at, updated_at, seq) VALUES ('p-shell-1', 'article', 'Shell Ops Paper', 'ok', 100, 100, 1)`,
	); err != nil {
		_ = db.Close()
		t.Fatalf("seed paper: %v", err)
	}
	_ = db.Close()

	var (
		activeReg *op.Registry
		activeBus *event.Bus
	)
	rt := NewDesktopRuntime(HostBridge{
		SetOps: func(reg *op.Registry, bus *event.Bus) {
			activeReg = reg
			activeBus = bus
		},
	})
	if activeReg != nil {
		t.Fatal("expected nil op registry before Start")
	}
	if err := rt.Start(ctx, "1.0.0", false); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}()
	if activeReg == nil || activeBus == nil {
		t.Fatal("expected HostBridge.SetOps to receive non-nil registry and event bus")
	}

	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		ClientID:     "desktop-main",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}

	// Op 1: paper.list through runtime op.Registry.
	listRes, err := activeReg.Invoke(ctx, caller, "paper.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("Invoke paper.list: %v", err)
	}
	if !reflect.ValueOf(listRes.JSON).IsValid() || len(listRes.JSON) == 0 {
		t.Fatalf("expected non-empty paper.list JSON")
	}

	// Op 2: paper.get through runtime op.Registry.
	getRes, err := activeReg.Invoke(ctx, caller, "paper.get", []byte(`{"selector":{"id":"p-shell-1"}}`))
	if err != nil {
		t.Fatalf("Invoke paper.get: %v", err)
	}
	if got := string(getRes.JSON); got == "" || !containsStr(got, "Shell Ops Paper") {
		t.Fatalf("unexpected Invoke paper.get output: %s", got)
	}

	// Unknown operation rejected with notFound.
	_, unkErr := activeReg.Invoke(ctx, caller, "unknown.op", []byte(`{}`))
	if e, ok := errs.As(unkErr); !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("unknown op err = %v, want CodeNotFound", unkErr)
	}

	// Canceled context rejected with canceled.
	cCtx, cCancel := context.WithCancel(ctx)
	cCancel()
	_, canErr := activeReg.Invoke(cCtx, caller, "paper.list", []byte(`{}`))
	if e, ok := errs.As(canErr); !ok || e.Code != errs.CodeCanceled {
		t.Fatalf("canceled op err = %v, want CodeCanceled", canErr)
	}

	// Stop clears Ops binding and event bus.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
	if activeReg != nil || activeBus != nil {
		t.Fatal("expected HostBridge.SetOps(nil, nil) on Stop")
	}
}

func TestDesktopRuntimeConfigLanguageAuthorityAndLiveSwitch(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[ui]\nlanguage = \"de\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)
	t.Setenv(config.EnvConfigFile, cfgPath)
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	var activeReg *op.Registry
	rt := NewDesktopRuntime(HostBridge{
		SetOps: func(reg *op.Registry, _ *event.Bus) {
			activeReg = reg
		},
	})
	if err := rt.Start(ctx, "1.0.0", false); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}()
	if activeReg == nil {
		t.Fatal("expected activeReg to be populated")
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		ClientID:     "desktop-main",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}

	// Initial locale.get reflects config.toml's authoritative ui.language.
	resGet, err := activeReg.Invoke(ctx, caller, "locale.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("locale.get: %v", err)
	}
	var st ops.LocaleStateOut
	if err := json.Unmarshal(resGet.JSON, &st); err != nil {
		t.Fatal(err)
	}
	if st.Configured != "de" || st.Resolved != "de" {
		t.Fatalf("initial locale.get = %+v, want configured='de' resolved='de'", st)
	}
	if len(st.Supported) < 5 {
		t.Fatalf("expected 5 languages in supported, got %+v", st.Supported)
	}

	// locale.set writes config.toml and updates resolved state live.
	resSet, err := activeReg.Invoke(ctx, caller, "locale.set", []byte(`{"tag":"ja"}`))
	if err != nil {
		t.Fatalf("locale.set(ja): %v", err)
	}
	if err := json.Unmarshal(resSet.JSON, &st); err != nil {
		t.Fatal(err)
	}
	if st.Configured != "ja" || st.Resolved != "ja" {
		t.Fatalf("after locale.set(ja) = %+v", st)
	}
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfgBytes), "ja") {
		t.Fatalf("expected config.toml on disk to persist 'ja', got:\n%s", string(cfgBytes))
	}

	// setting.apply on ui.language also updates locale.get live.
	resSettingGet, err := activeReg.Invoke(ctx, caller, "setting.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("setting.get: %v", err)
	}
	var setSnap ops.SettingGetOut
	if err := json.Unmarshal(resSettingGet.JSON, &setSnap); err != nil {
		t.Fatal(err)
	}
	applyPayload, err := json.Marshal(ops.SettingApplyIn{
		Changes:          map[string]any{"ui.language": "zh-Hant"},
		ExpectedRevision: setSnap.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := activeReg.Invoke(ctx, caller, "setting.apply", applyPayload); err != nil {
		t.Fatalf("setting.apply ui.language: %v", err)
	}
	resGet2, err := activeReg.Invoke(ctx, caller, "locale.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("locale.get after setting.apply: %v", err)
	}
	if err := json.Unmarshal(resGet2.JSON, &st); err != nil {
		t.Fatal(err)
	}
	if st.Configured != "zh-Hant" || st.Resolved != "zh-Hant" {
		t.Fatalf("after setting.apply(zh-Hant) = %+v", st)
	}
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || (len(sub) > 0 && findSub(s, sub)))
}

func findSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

type fakeDaemonHTTPHandle struct {
	mu          sync.Mutex
	addr        string
	sseClosed   bool
	closedCount int
}

func (f *fakeDaemonHTTPHandle) CloseSSE() {
	f.mu.Lock()
	f.sseClosed = true
	f.mu.Unlock()
}

func (f *fakeDaemonHTTPHandle) Close(context.Context) error {
	f.mu.Lock()
	f.closedCount++
	f.mu.Unlock()
	return nil
}

func TestDesktopRuntimeEmbedsDaemonFullOpsAndConfigReconcile(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	var (
		mu      sync.Mutex
		started []*fakeDaemonHTTPHandle
	)
	rt := NewDesktopRuntime(HostBridge{
		StartHTTPListener: func(
			addr, _ string,
			_ *op.Registry,
			_ *event.Bus,
			_ *config.Manager,
			_ *secret.Store,
			_ func(context.Context, op.Caller, string) (pdfserve.ResolvedAttachment, error),
			_ func(context.Context, op.Caller, string) (pdfserve.DownloadAttachment, error),
			_ func(context.Context, http.ResponseWriter, *http.Request, op.Caller, string) error,
			_ func(context.Context) error,
			_ func(context.Context) (context.Context, func(), bool),
			_ func(context.Context, string) (map[string]bool, error),
			_ func(context.Context, op.Caller, string, []byte) (op.InvokeResult, error),
		) (HTTPListenerHandle, error) {
			h := &fakeDaemonHTTPHandle{addr: addr}
			mu.Lock()
			started = append(started, h)
			mu.Unlock()
			return h, nil
		},
	})
	if err := rt.Start(ctx, "1.0.0", false); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}()

	srv := rt.DaemonServer()
	if srv == nil {
		t.Fatal("expected embedded daemon server")
	}
	if got := srv.RuntimeInfo().Role; got != daemon.RoleDesktop {
		t.Fatalf("daemon role = %q, want %q", got, daemon.RoleDesktop)
	}

	// Verify UDS daemon client reaches full wired ops across domains.
	client, err := srv.Client()
	if err != nil {
		t.Fatalf("daemon.Server.Client: %v", err)
	}
	defer client.Close()

	for _, opName := range []string{"app.get", "setting.list", "privacy.get", "job.list", "paper.list", "discover.list", "subscription.list"} {
		out, err := client.Invoke(ctx, daemon.Caller{
			Transport: string(op.TransportCLI),
			Subject:   "local-owner",
			ClientID:  "test-cli",
		}, opName, []byte(`{}`))
		if err != nil {
			t.Fatalf("daemon Invoke %s: %v", opName, err)
		}
		if len(out) == 0 {
			t.Fatalf("daemon Invoke %s returned empty JSON", opName)
		}
	}

	// Subscribe to bus and enable mcp.http_enabled via setting.set -> config Generation()
	// advances, DomainConfig fires, and daemon starts its loopback HTTP listener.
	sub := rt.EventBus().Subscribe(16)
	defer sub.Close()
	beforeGen := rt.Container().Config.Generation()
	rev := rt.Container().Config.Snapshot().Revision

	setPayload, _ := json.Marshal(map[string]any{
		"expectedRevision": rev,
		"changes": map[string]any{
			"mcp.http_enabled": true,
			"mcp.http_port":    43199,
		},
	})
	if _, err := client.Invoke(ctx, daemon.Caller{
		Transport: string(op.TransportCLI),
		Subject:   "local-owner",
		ClientID:  "test-cli",
	}, "setting.apply", setPayload); err != nil {
		t.Fatalf("setting.apply mcp.http_enabled: %v", err)
	}

	if afterGen := rt.Container().Config.Generation(); afterGen <= beforeGen {
		t.Fatalf("config Generation did not advance: before=%d after=%d", beforeGen, afterGen)
	}

	gotConfigEv := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case ev := <-sub.C():
			if ev.Domain == event.DomainConfig {
				gotConfigEv = true
			}
		default:
		}
		mu.Lock()
		n := len(started)
		mu.Unlock()
		if gotConfigEv && n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gotConfigEv {
		t.Fatal("expected event.DomainConfig broadcast after setting.set")
	}
	mu.Lock()
	if len(started) != 1 || started[0].addr != "127.0.0.1:43199" {
		mu.Unlock()
		t.Fatalf("expected daemon HTTP listener started on 127.0.0.1:43199, got %+v", started)
	}
	handle := started[0]
	mu.Unlock()

	// Stop runtime -> daemon drains and closes the HTTP listener.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}
	handle.mu.Lock()
	closed := handle.closedCount
	sseClosed := handle.sseClosed
	handle.mu.Unlock()
	if closed != 1 || !sseClosed {
		t.Fatalf("expected HTTP listener SSE closed and Close called once on Stop, got sse=%v closed=%d", sseClosed, closed)
	}
}

// TestReproR2D_2_DesktopStandbyDoesNotOpenContainerAndQuitsCleanly verifies review #2:
// while another resident daemon (RoleServe) owns the UDS socket, DesktopRuntime.Start
// waits in standby BEFORE opening wire.Container or SQLite, and calling DesktopRuntime.Stop
// before canceling appCtx unblocks Start cleanly and leaves nothing open or created.
func TestReproR2D_2_DesktopStandbyDoesNotOpenContainerAndQuitsCleanly(t *testing.T) {
	dataDir := t.TempDir()
	libDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	holder, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          dataDir,
		Version:             "1.0.0-test",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewServer holder: %v", err)
	}
	if err := holder.Start(context.Background()); err != nil {
		t.Fatalf("holder.Start: %v", err)
	}
	defer func() { _ = holder.Stop(context.Background()) }()

	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()

	rt := NewDesktopRuntime()
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- rt.Start(appCtx, "1.0.0-test", false)
	}()

	// Stay in standby briefly: must NOT open Container or touch armari.db.
	select {
	case err := <-startErrCh:
		t.Fatalf("DesktopRuntime.Start returned prematurely while UDS was owned by RoleServe: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if rt.Container() != nil {
		t.Fatal("expected rt.Container() == nil while in daemon standby")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "armari.db")); !os.IsNotExist(statErr) {
		t.Fatalf("expected armari.db not to be created during standby, statErr=%v", statErr)
	}

	// Quitting during standby via Stop (even before cancelApp) must cancel Start
	// and exit cleanly with nothing leaked.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("rt.Stop during standby: %v", err)
	}
	select {
	case startErr := <-startErrCh:
		if startErr == nil {
			t.Fatal("expected Start to return cancellation error after Stop during standby")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DesktopRuntime.Start to exit after Stop during standby")
	}
	if rt.Container() != nil {
		t.Fatal("expected rt.Container() == nil after stopping during standby")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "armari.db")); !os.IsNotExist(statErr) {
		t.Fatalf("expected armari.db still absent after stopping during standby, statErr=%v", statErr)
	}
}

// TestReproR2D_3_DesktopDaemonRejectsStopAndRestartWithoutDraining verifies review #3:
// an embedded desktop daemon (RoleDesktop) rejects external Shutdown, Restart,
// and version-mismatch EnsureRunning restart attempts with a clear "quit the desktop app"
// error BEFORE setting draining=true, and continues serving requests normally.
func TestReproR2D_3_DesktopDaemonRejectsStopAndRestartWithoutDraining(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	rt := NewDesktopRuntime()
	if err := rt.Start(ctx, "1.0.0", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}()

	client, info, err := daemon.Discover(ctx, dataDir)
	if err != nil {
		t.Fatalf("daemon.Discover: %v", err)
	}
	defer client.Close()
	if info.Role != daemon.RoleDesktop {
		t.Fatalf("Role = %q, want %q", info.Role, daemon.RoleDesktop)
	}

	// 1. External daemon stop must be rejected with CodePolicyDenied ("quit the desktop app").
	if err := client.Shutdown(ctx); err == nil {
		t.Fatal("expected Shutdown against RoleDesktop to fail")
	} else {
		ce := errs.FromError(err)
		if ce.Code != errs.CodePolicyDenied || !strings.Contains(strings.ToLower(ce.Message), "quit the desktop app") {
			t.Fatalf("Shutdown error = (%s) %q, want policyDenied mentioning quit the desktop app", ce.Code, ce.Message)
		}
	}

	// 2. External daemon restart must be rejected with CodePolicyDenied ("quit the desktop app").
	if _, err := client.Restart(ctx); err == nil {
		t.Fatal("expected Restart against RoleDesktop to fail")
	} else {
		ce := errs.FromError(err)
		if ce.Code != errs.CodePolicyDenied || !strings.Contains(strings.ToLower(ce.Message), "quit the desktop app") {
			t.Fatalf("Restart error = (%s) %q, want policyDenied mentioning quit the desktop app", ce.Code, ce.Message)
		}
	}

	// 3. Version-mismatch EnsureRunning (newer CLI against older RoleDesktop) must
	// surface the quit-the-app error without wedging RoleDesktop in draining.
	if c2, err := daemon.EnsureRunning(ctx, daemon.ClientOptions{
		RuntimeDir:   dataDir,
		Version:      "2.0.0",
		StartTimeout: 2 * time.Second,
	}); err == nil {
		_ = c2.Close()
		t.Fatal("expected version-mismatch EnsureRunning against RoleDesktop to fail")
	} else if !strings.Contains(strings.ToLower(err.Error()), "quit the desktop app") {
		t.Fatalf("version-mismatch EnsureRunning error = %q, want message mentioning quit the desktop app", err.Error())
	}

	// 4. Desktop daemon must NOT be draining and must still serve operations.
	if rt.DaemonServer().Draining() {
		t.Fatal("RoleDesktop daemon wedged in draining=true after rejected stop/restart")
	}
	health, err := client.Health(ctx)
	if err != nil {
		t.Fatalf("client.Health: %v", err)
	}
	if health.Draining {
		t.Fatalf("health.Draining = true after rejected stop/restart")
	}
	if _, err := client.Invoke(ctx, daemon.Caller{
		Transport: string(op.TransportCLI),
		Subject:   "local-owner",
		ClientID:  "repro-r2d-3",
	}, "app.get", []byte(`{}`)); err != nil {
		t.Fatalf("app.get after rejected stop/restart failed: %v", err)
	}
}

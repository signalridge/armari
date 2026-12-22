package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
)

const (
	envTestDaemonMode    = "ARMARI_DAEMON_TEST_HELPER_MODE"
	envTestDaemonDir     = "ARMARI_DAEMON_TEST_HELPER_DIR"
	envTestDaemonVersion = "ARMARI_DAEMON_TEST_HELPER_VERSION"
	envTestDaemonRole    = "ARMARI_DAEMON_TEST_HELPER_ROLE"
)

// TestDaemonSubprocessHelper acts as a real child daemon process for subprocess
// tests (auto-start, auto-start failure, SIGTERM drain, version restart).
func TestDaemonSubprocessHelper(t *testing.T) {
	mode := os.Getenv(envTestDaemonMode)
	if mode == "" {
		return
	}
	dir := os.Getenv(envTestDaemonDir)
	ver := os.Getenv(envTestDaemonVersion)
	role := Role(os.Getenv(envTestDaemonRole))
	if role == "" {
		role = RoleAuto
	}

	switch mode {
	case "fail-exit":
		fmt.Fprintln(os.Stderr, "simulated startup failure: cannot open library")
		os.Exit(7)
	case "serve":
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer cancel()

		err := RunServe(ctx, ServerOptions{
			RuntimeDir:          dir,
			Version:             ver,
			Role:                role,
			IdleTimeout:         30 * time.Second,
			DrainTimeout:        3 * time.Second,
			DrainLinger:         80 * time.Millisecond,
			DisableFollowBinary: true,
			ReadyCheck:          func(context.Context) error { return nil },
			Invoker: InvokerFunc(func(_ context.Context, caller Caller, name string, input []byte) ([]byte, error) {
				return json.Marshal(map[string]any{
					"op":      name,
					"version": ver,
					"caller":  caller,
					"input":   json.RawMessage(input),
				})
			}),
		})
		if err != nil && !errors.Is(err, ErrAlreadyRunning) {
			fmt.Fprintf(os.Stderr, "daemon helper error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	case "serve-sigterm-readyz":
		srv, err := NewServer(ServerOptions{
			RuntimeDir:          dir,
			Version:             ver,
			Role:                RoleServe,
			DrainTimeout:        3 * time.Second,
			DrainLinger:         250 * time.Millisecond,
			DisableFollowBinary: true,
			ReadyCheck:          func(context.Context) error { return nil },
			Invoker: InvokerFunc(func(_ context.Context, _ Caller, name string, _ []byte) ([]byte, error) {
				return json.Marshal(map[string]any{"op": name})
			}),
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "new server: %v\n", err)
			os.Exit(1)
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-sigCh
			srv.BeginDrain()
			cancel()
		}()
		if err := srv.Serve(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "serve: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func startFakeInvokerServer(t *testing.T, opts ServerOptions) *Server {
	t.Helper()
	if opts.RuntimeDir == "" {
		opts.RuntimeDir = t.TempDir()
	}
	if opts.DrainTimeout == 0 {
		opts.DrainTimeout = 2 * time.Second
	}
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		_ = srv.Stop(stopCtx)
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	return srv
}

func TestDaemonTransportInvokeAndAuth(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dir,
		Version:    "1.2.3",
		Role:       RoleServe,
		ReadyCheck: func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, caller Caller, name string, input []byte) ([]byte, error) {
			switch name {
			case "paper.get":
				var in map[string]any
				_ = json.Unmarshal(input, &in)
				return json.Marshal(map[string]any{
					"id":        in["id"],
					"transport": caller.Transport,
					"libraryId": caller.LibraryID,
					"subject":   caller.Subject,
					"clientId":  caller.ClientID,
					"scopes":    caller.Scopes,
				})
			case "paper.missing":
				return nil, errs.New(errs.CodeNotFound, "paper not found")
			default:
				return nil, errs.New(errs.CodeUnsupported, "unknown op")
			}
		}),
	})

	client, info, err := Discover(context.Background(), dir)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer client.Close()

	if info.PID != os.Getpid() || info.Version != "1.2.3" {
		t.Fatalf("unexpected runtime info: %+v", info)
	}
	st, err := os.Stat(RuntimePath(dir))
	if err != nil {
		t.Fatalf("stat daemon.json: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("daemon.json perm = %o, want 0600", perm)
	}

	out, err := client.Invoke(context.Background(), Caller{
		Transport: "cli",
		LibraryID: "lib-main",
		Subject:   "local-user",
		ClientID:  "cli-1",
		Scopes:    []string{"armari:read"},
	}, "paper.get", []byte(`{"id":"p1"}`))
	if err != nil {
		t.Fatalf("Invoke paper.get: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got["id"] != "p1" || got["transport"] != "cli" || got["libraryId"] != "lib-main" {
		t.Fatalf("unexpected invoke result: %v", got)
	}

	// Structured error propagation.
	_, err = client.Invoke(context.Background(), Caller{Transport: "cli"}, "paper.missing", nil)
	e, ok := errs.As(err)
	if !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("expected notFound *errs.Error, got %T %+v", err, err)
	}
	if status, _ := errs.HTTPStatus(e); status != http.StatusNotFound {
		t.Fatalf("HTTPStatus(e) = %d, want 404", status)
	}

	// Browser Origin / Sec-Fetch-* must be rejected with 403.
	req, _ := http.NewRequest(http.MethodPost, client.BaseURL()+"/api/v1/ops/paper.get", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	resp, err := client.HTTPClient().Do(req)
	if err != nil {
		t.Fatalf("browser guard request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Origin request status = %d, want 403", resp.StatusCode)
	}

	// Status check via DaemonStatus.
	report, err := DaemonStatus(context.Background(), ClientOptions{RuntimeDir: dir})
	if err != nil || !report.Running || !report.Ready || report.Version != "1.2.3" {
		t.Fatalf("DaemonStatus = %+v, err=%v", report, err)
	}
}

func TestDaemonHealthzReadyzAndDrain(t *testing.T) {
	dir := t.TempDir()
	var ready atomic.Bool
	ready.Store(false)

	inHandler := make(chan struct{})
	releaseHandler := make(chan struct{})

	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		Role:         RoleServe,
		DrainTimeout: 3 * time.Second,
		DrainLinger:  40 * time.Millisecond,
		ReadyCheck: func(_ context.Context) error {
			if !ready.Load() {
				return errors.New("schema_mismatch: waiting for library")
			}
			return nil
		},
		ExternalStatus: func(_ context.Context) map[string]any {
			return map[string]any{"ollama": "offline"}
		},
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, _ string, _ []byte) ([]byte, error) {
			close(inHandler)
			<-releaseHandler
			return []byte(`{"drained":true}`), nil
		}),
	})

	client, err := srv.Client()
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	defer client.Close()

	// healthz is 200 even when readyCheck fails; external status doesn't block healthz.
	h, err := client.Health(context.Background())
	if err != nil || !h.Alive {
		t.Fatalf("Health = %+v, err=%v", h, err)
	}
	var r1 ReadyStatus
	extDeadline := time.Now().Add(time.Second)
	for time.Now().Before(extDeadline) {
		r1, err = client.Ready(context.Background())
		if err != nil && !r1.Ready && r1.External["ollama"] == "offline" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err == nil || r1.Ready || r1.External["ollama"] != "offline" {
		t.Fatalf("expected not ready with cached external status while ReadyCheck fails, got %+v err=%v", r1, err)
	}

	// Once ReadyCheck passes, readyz returns 200.
	ready.Store(true)
	r2, err := client.Ready(context.Background())
	if err != nil || !r2.Ready {
		t.Fatalf("expected ready=true, got %+v err=%v", r2, err)
	}

	// Start an in-flight operation, then trigger drain/stop.
	opDone := make(chan error, 1)
	go func() {
		out, ierr := client.Invoke(context.Background(), Caller{Transport: "cli"}, "slow.op", nil)
		if ierr == nil && !strings.Contains(string(out), `"drained":true`) {
			ierr = fmt.Errorf("unexpected output: %s", out)
		}
		opDone <- ierr
	}()
	<-inHandler

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- srv.Stop(context.Background())
	}()

	// Immediately during drain linger, readyz must return 503 with draining=true.
	deadline := time.Now().Add(time.Second)
	saw503 := false
	for time.Now().Before(deadline) {
		r3, rerr := client.Ready(context.Background())
		if rerr != nil && r3.Draining {
			saw503 = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !saw503 {
		t.Fatalf("expected readyz 503 draining=true during Stop")
	}

	// Unblock in-flight op; both op and Stop must complete cleanly.
	close(releaseHandler)
	if err := <-opDone; err != nil {
		t.Fatalf("in-flight op failed during drain: %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("srv.Stop: %v", err)
	}
	if _, err := ReadRuntime(dir); err == nil {
		t.Fatalf("daemon.json still exists after Stop")
	}
}

func TestDaemonSIGTERMSubprocessReadyz503AndDrain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SIGTERM test")
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestDaemonSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		envTestDaemonMode+"=serve-sigterm-readyz",
		envTestDaemonDir+"="+dir,
		envTestDaemonVersion+"=1.0.0",
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	var waitErr error
	waitDone := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		select {
		case <-waitDone:
		default:
			_ = cmd.Process.Kill()
			<-waitDone
		}
	})

	var client *Client
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, _, derr := Discover(context.Background(), dir)
		if derr == nil {
			client = c
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if client == nil {
		t.Fatalf("helper daemon failed to start")
	}
	defer client.Close()

	if r, err := client.Ready(context.Background()); err != nil || !r.Ready {
		t.Fatalf("initial Ready = %+v err=%v", r, err)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	saw503 := false
	probeDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(probeDeadline) {
		r, rerr := client.Ready(context.Background())
		if rerr != nil && r.Draining {
			saw503 = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !saw503 {
		t.Fatalf("expected readyz to return 503 draining=true after SIGTERM")
	}

	select {
	case <-waitDone:
		if waitErr != nil {
			t.Fatalf("child exited with error after SIGTERM: %v", waitErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("child did not exit after SIGTERM")
	}
}

func TestDaemonSingleInstanceStandbyAndDesktopTakeover(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()

	// 1. First server (RoleAuto) binds.
	srv1, err := NewServer(ServerOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		Role:         RoleAuto,
		IdleTimeout:  -1,
		DrainTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan error, 1)
	go func() { done1 <- srv1.Serve(ctx1) }()

	waitHealthy := func() RuntimeInfo {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if c, info, err := Discover(context.Background(), dir); err == nil {
				_ = c.Close()
				return info
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for healthy daemon")
		return RuntimeInfo{}
	}
	info1 := waitHealthy()

	// 2. Duplicate RoleAuto fails immediately with ErrAlreadyRunning (does not wait/crash-loop).
	dupAuto, err := NewServer(ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleAuto,
	})
	if err != nil {
		t.Fatalf("NewServer dupAuto: %v", err)
	}
	if err := dupAuto.Start(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("duplicate RoleAuto err = %v, want ErrAlreadyRunning", err)
	}

	// 3. Second RoleServe enters standby without failing, then acquires when slot opens.
	standbyHit := make(chan RuntimeInfo, 1)
	srvServe, err := NewServer(ServerOptions{
		RuntimeDir:      dir,
		Version:         "1.0.0",
		Role:            RoleServe,
		StandbyInterval: 25 * time.Millisecond,
		DrainTimeout:    2 * time.Second,
		OnStandby: func(existing RuntimeInfo) {
			select {
			case standbyHit <- existing:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewServer srvServe: %v", err)
	}
	ctxServe, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	serveStarted := make(chan error, 1)
	go func() { serveStarted <- srvServe.Start(ctxServe) }()

	select {
	case existing := <-standbyHit:
		if existing.InstanceID != info1.InstanceID {
			t.Fatalf("standby saw wrong instance: %+v vs %+v", existing, info1)
		}
	case err := <-serveStarted:
		t.Fatalf("RoleServe did not enter standby; returned %v", err)
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for RoleServe standby callback")
	}

	// Stop srv1 -> srvServe must take over cleanly.
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("srv1 Serve: %v", err)
	}
	select {
	case err := <-serveStarted:
		if err != nil {
			t.Fatalf("srvServe.Start after srv1 stopped: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for srvServe to take over")
	}
	_ = srvServe.Stop(context.Background())

	// 4. RoleDesktop asks running RoleAuto to step down and takes over.
	srvAuto, err := NewServer(ServerOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		Role:         RoleAuto,
		IdleTimeout:  -1,
		DrainTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer srvAuto: %v", err)
	}
	autoDone := make(chan error, 1)
	go func() { autoDone <- srvAuto.Serve(context.Background()) }()
	waitHealthy()

	srvDesktop := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:      dir,
		Version:         "1.0.0",
		Role:            RoleDesktop,
		StandbyInterval: 25 * time.Millisecond,
		DrainTimeout:    2 * time.Second,
	})
	if err := <-autoDone; err != nil {
		t.Fatalf("srvAuto exit after desktop takeover: %v", err)
	}
	if srvDesktop.RuntimeInfo().Role != RoleDesktop {
		t.Fatalf("expected desktop role after takeover, got %s", srvDesktop.RuntimeInfo().Role)
	}
}

func TestDaemonAutoIdleExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	var busyJobs atomic.Int32
	busyJobs.Store(1)

	srv, err := NewServer(ServerOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		Role:         RoleAuto,
		IdleTimeout:  80 * time.Millisecond,
		DrainTimeout: 2 * time.Second,
		BusyCount:    func() int { return int(busyJobs.Load()) },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(context.Background()) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, _, err := Discover(context.Background(), dir); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// While BusyCount() > 0, daemon must NOT idle-exit.
	select {
	case err := <-serveDone:
		t.Fatalf("daemon exited prematurely while busy: %v", err)
	case <-time.After(160 * time.Millisecond):
	}

	// Once idle, daemon must exit automatically.
	busyJobs.Store(0)
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("idle exit returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("auto-started daemon did not idle exit")
	}
}

func TestDaemonVersionMismatchRestartWhenIdleAndNewerRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	inFlight := make(chan struct{})
	releaseOp := make(chan struct{})
	restarted := make(chan struct{})

	var restartMu sync.Mutex
	var v2Srv *Server

	srv1, err := NewServer(ServerOptions{
		RuntimeDir:          dir,
		Version:             "1.0.0",
		Role:                RoleServe,
		DrainTimeout:        2 * time.Second,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, name string, _ []byte) ([]byte, error) {
			if name == "hold" {
				close(inFlight)
				<-releaseOp
			}
			return []byte(`{"version":"1.0.0"}`), nil
		}),
		OnRestart: func() error {
			restartMu.Lock()
			defer restartMu.Unlock()
			s2, err := NewServer(ServerOptions{
				RuntimeDir:          dir,
				Version:             "1.1.0",
				Role:                RoleServe,
				DrainTimeout:        2 * time.Second,
				DisableFollowBinary: true,
				ReadyCheck:          func(context.Context) error { return nil },
				Invoker: InvokerFunc(func(_ context.Context, _ Caller, _ string, _ []byte) ([]byte, error) {
					return []byte(`{"version":"1.1.0"}`), nil
				}),
			})
			if err != nil {
				return err
			}
			if err := s2.Start(context.Background()); err != nil {
				return err
			}
			v2Srv = s2
			close(restarted)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv1.Serve(context.Background()) }()
	t.Cleanup(func() {
		_ = srv1.Stop(context.Background())
		<-serveDone
		restartMu.Lock()
		s2 := v2Srv
		restartMu.Unlock()
		if s2 != nil {
			_ = s2.Stop(context.Background())
		}
	})

	// Wait for v1.0.0.
	noSpawn := inProcessSpawn(t)
	c1, err := EnsureRunning(context.Background(), ClientOptions{RuntimeDir: dir, Version: "1.0.0", SpawnFunc: noSpawn})
	if err != nil {
		t.Fatalf("EnsureRunning v1.0.0: %v", err)
	}

	// Start a busy operation on v1.0.0.
	opDone := make(chan error, 1)
	go func() {
		_, err := c1.Invoke(context.Background(), Caller{Transport: "cli"}, "hold", nil)
		opDone <- err
	}()
	<-inFlight

	// Client v1.1.0 calls EnsureRunning while v1.0.0 is busy: it must wait until idle, then restart.
	ensureDone := make(chan *Client, 1)
	ensureErr := make(chan error, 1)
	go func() {
		c2, err := EnsureRunning(context.Background(), ClientOptions{
			RuntimeDir:   dir,
			Version:      "1.1.0",
			StartTimeout: 5 * time.Second,
			SpawnFunc:    noSpawn,
		})
		if err != nil {
			ensureErr <- err
			return
		}
		ensureDone <- c2
	}()

	// While busy, restart must NOT have fired yet.
	select {
	case <-restarted:
		t.Fatalf("daemon restarted while request was still in flight")
	case <-time.After(120 * time.Millisecond):
	}

	// Release in-flight op -> daemon finishes it, restarts into v1.1.0, client connects!
	close(releaseOp)
	if err := <-opDone; err != nil {
		t.Fatalf("busy op failed: %v", err)
	}

	var c2 *Client
	select {
	case err := <-ensureErr:
		t.Fatalf("EnsureRunning v1.1.0 failed: %v", err)
	case c2 = <-ensureDone:
		defer c2.Close()
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for EnsureRunning v1.1.0")
	}
	_ = c1.Close()

	out, err := c2.Invoke(context.Background(), Caller{Transport: "cli"}, "ping", nil)
	if err != nil || !strings.Contains(string(out), `"1.1.0"`) {
		t.Fatalf("expected v1.1.0 response, got %q err=%v", out, err)
	}

	// Client older than running daemon (v1.0.0 < v1.1.0) must be refused without restarting daemon.
	_, err = EnsureRunning(context.Background(), ClientOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		StartTimeout: 2 * time.Second,
		SpawnFunc:    noSpawn,
	})
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("older client against newer daemon err = %v, want ErrUnavailable+ErrVersionMismatch", err)
	}
}

func TestDaemonAutoStartSubprocessAndFailureLogPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Run("failure_returns_unavailable_exit6_and_log_path", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "logs", "daemon.log")

		_, err := EnsureRunning(context.Background(), ClientOptions{
			RuntimeDir:   dir,
			LogPath:      logPath,
			Version:      "1.0.0",
			StartTimeout: 3 * time.Second,
			Executable:   exe,
			SpawnArgs:    []string{"-test.run=^TestDaemonSubprocessHelper$"},
			SpawnEnv: append(os.Environ(),
				envTestDaemonMode+"=fail-exit",
				envTestDaemonDir+"="+dir,
			),
		})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		e, ok := errs.As(err)
		if !ok {
			t.Fatalf("expected *errs.Error, got %T", err)
		}
		if errs.CLIExitCode(err) != 6 {
			t.Fatalf("CLIExitCode() = %d, want 6", errs.CLIExitCode(err))
		}
		if e.Details["logPath"] != logPath {
			t.Fatalf("Details[logPath] = %v, want %q", e.Details["logPath"], logPath)
		}
		if !strings.Contains(err.Error(), logPath) {
			t.Fatalf("error string %q must contain logPath %q", err.Error(), logPath)
		}
		if !strings.Contains(err.Error(), "simulated startup failure") {
			t.Fatalf("error string %q should include child log tail", err.Error())
		}
	})

	t.Run("concurrent_autostart_and_stop", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "logs", "daemon.log")

		opts := ClientOptions{
			RuntimeDir:   dir,
			LogPath:      logPath,
			Version:      "1.0.0",
			StartTimeout: 15 * time.Second,
			Executable:   exe,
			SpawnArgs:    []string{"-test.run=^TestDaemonSubprocessHelper$"},
			SpawnEnv: append(os.Environ(),
				envTestDaemonMode+"=serve",
				envTestDaemonDir+"="+dir,
				envTestDaemonVersion+"=1.0.0",
				envTestDaemonRole+"=auto",
			),
		}
		t.Cleanup(func() {
			_ = StopDaemon(context.Background(), opts)
		})

		// Concurrent EnsureRunning calls must converge on one live daemon.
		const n = 3
		clients := make(chan *Client, n)
		errs := make(chan error, n)
		for range n {
			go func() {
				c, err := EnsureRunning(context.Background(), opts)
				if err != nil {
					errs <- err
					return
				}
				clients <- c
			}()
		}

		pids := map[int]bool{}
		for range n {
			select {
			case err := <-errs:
				t.Fatalf("concurrent EnsureRunning error: %v", err)
			case c := <-clients:
				pids[c.RuntimeInfo().PID] = true
				out, err := c.Invoke(context.Background(), Caller{Transport: "cli"}, "library.list", []byte(`{"limit":10}`))
				if err != nil || !strings.Contains(string(out), `"library.list"`) {
					t.Fatalf("Invoke failed: out=%q err=%v", out, err)
				}
				_ = c.Close()
			case <-time.After(20 * time.Second):
				t.Fatalf("timed out waiting for concurrent EnsureRunning")
			}
		}
		if len(pids) != 1 {
			t.Fatalf("expected all clients to converge on 1 daemon PID, got %v", pids)
		}

		if err := StopDaemon(context.Background(), opts); err != nil {
			t.Fatalf("StopDaemon: %v", err)
		}
		st, err := DaemonStatus(context.Background(), opts)
		if err != nil || st.Running {
			t.Fatalf("expected Running=false after StopDaemon, got %+v err=%v", st, err)
		}
	})
}

func TestDaemonFollowBinaryDetectsChangeAndForgetMine(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "fake-bin")
	if err := os.WriteFile(f, []byte("v1"), 0o700); err != nil {
		t.Fatal(err)
	}
	st1, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	if binaryReplaced(f, st1) {
		t.Fatalf("binaryReplaced = true before change")
	}
	if err := os.WriteFile(f, []byte("v2-longer"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !binaryReplaced(f, st1) {
		t.Fatalf("binaryReplaced = false after size change")
	}

	// forgetRuntimeIfMine must never remove another instance's daemon.json.
	other := RuntimeInfo{
		PID:        os.Getpid(),
		InstanceID: "other-instance",
		Socket:     filepath.Join(dir, "daemon.sock"),
		Started:    nowRFC3339(),
	}
	if err := writeRuntimeAtomic(dir, other); err != nil {
		t.Fatal(err)
	}
	forgetRuntimeIfMine(dir, "my-instance")
	if _, err := ReadRuntime(dir); err != nil {
		t.Fatalf("forgetRuntimeIfMine removed another instance's runtime file: %v", err)
	}
	forgetRuntimeIfMine(dir, "other-instance")
	if _, err := ReadRuntime(dir); err == nil {
		t.Fatalf("forgetRuntimeIfMine did not remove own runtime file")
	}
}

func TestDaemonDoesNotIdleExitOrUpgradeExecWhileBackgroundWorkBusy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	// Part A: RoleAuto must NOT idle-exit while BusyCount() > 0, and once
	// BusyCount() returns to 0 it must wait IdleTimeout before exiting rather
	// than exiting immediately on stale lastActivity.
	dirA := t.TempDir()
	var busyAuto atomic.Int32
	busyAuto.Store(1)

	srvAuto, err := NewServer(ServerOptions{
		RuntimeDir:          dirA,
		Version:             "1.0.0",
		Role:                RoleAuto,
		IdleTimeout:         120 * time.Millisecond,
		DrainTimeout:        2 * time.Second,
		DisableFollowBinary: true,
		BusyCount:           func() int { return int(busyAuto.Load()) },
	})
	if err != nil {
		t.Fatalf("NewServer RoleAuto: %v", err)
	}
	autoDone := make(chan error, 1)
	go func() { autoDone <- srvAuto.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srvAuto.Stop(context.Background()) })

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, _, err := Discover(context.Background(), dirA); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Exceed IdleTimeout while busy > 0.
	select {
	case err := <-autoDone:
		t.Fatalf("RoleAuto daemon exited prematurely while BusyCount > 0: %v", err)
	case <-time.After(220 * time.Millisecond):
	}

	busyAuto.Store(0)
	select {
	case err := <-autoDone:
		if err != nil {
			t.Fatalf("RoleAuto daemon idle-exit err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("RoleAuto daemon did not idle-exit after BusyCount returned to 0")
	}

	// Part B: RoleServe with FollowBinary must NOT upgrade-restart while
	// BusyCount() > 0 even after the binary file is replaced and IdleSettle elapses;
	// once BusyCount() drops to 0 it triggers OnRestart.
	dirB := t.TempDir()
	fakeExe := filepath.Join(dirB, "armari-bin")
	if err := os.WriteFile(fakeExe, []byte("v1-binary"), 0o700); err != nil {
		t.Fatalf("write fakeExe: %v", err)
	}

	var busyServe atomic.Int32
	busyServe.Store(1)
	restarted := make(chan struct{}, 1)

	srvServe, err := NewServer(ServerOptions{
		RuntimeDir:     dirB,
		Version:        "1.0.0",
		Role:           RoleServe,
		FollowBinary:   true,
		ExecutablePath: fakeExe,
		FollowTick:     20 * time.Millisecond,
		IdleSettle:     40 * time.Millisecond,
		DrainTimeout:   2 * time.Second,
		DrainLinger:    -1,
		BusyCount:      func() int { return int(busyServe.Load()) },
		OnRestart: func() error {
			select {
			case restarted <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer RoleServe: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srvServe.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srvServe.Stop(context.Background()) })

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, _, err := Discover(context.Background(), dirB); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Replace the binary on disk while BusyCount() == 1.
	if err := os.WriteFile(fakeExe, []byte("v2-binary-replaced"), 0o700); err != nil {
		t.Fatalf("replace fakeExe: %v", err)
	}

	// Must NOT restart while BusyCount() > 0 (wait well past FollowTick + IdleSettle).
	select {
	case <-restarted:
		t.Fatalf("FollowBinary triggered upgrade restart while BusyCount > 0")
	case <-time.After(220 * time.Millisecond):
	}

	// Release background work -> FollowBinary restart proceeds cleanly.
	busyServe.Store(0)
	select {
	case <-restarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("FollowBinary did not trigger restart after BusyCount returned to 0")
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("RoleServe Serve err after restart = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("RoleServe Serve did not return after OnRestart")
	}
}

func TestDaemonRestartRequestedRightAfterEnqueueWaitsAndCallsBusyCountOutsideStateMu(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	dir := t.TempDir()
	var queuedOrActive atomic.Int32
	restarted := make(chan struct{}, 1)
	var srvRef atomic.Pointer[Server]
	var busyCheckedDraining atomic.Bool

	srv, err := NewServer(ServerOptions{
		RuntimeDir:          dir,
		Version:             "1.0.0",
		Role:                RoleServe,
		DisableFollowBinary: true,
		RestartSettle:       80 * time.Millisecond,
		DrainTimeout:        2 * time.Second,
		DrainLinger:         -1,
		ReadyCheck:          func(context.Context) error { return nil },
		BusyCount: func() int {
			// Must NOT deadlock when calling Server methods that acquire stateMu!
			if s := srvRef.Load(); s != nil {
				_ = s.Draining()
				busyCheckedDraining.Store(true)
			}
			return int(queuedOrActive.Load())
		},
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, name string, _ []byte) ([]byte, error) {
			if name == "enqueue" {
				queuedOrActive.Store(1)
			}
			return []byte(`{"enqueued":true}`), nil
		}),
		OnRestart: func() error {
			select {
			case restarted <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srvRef.Store(srv)

	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	c, err := EnsureRunning(context.Background(), ClientOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		StartTimeout: 3 * time.Second,
		SpawnFunc:    inProcessSpawn(t),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer c.Close()

	// Invoke an op that enqueues background work, then immediately request Restart.
	if _, err := c.Invoke(context.Background(), Caller{Transport: "cli"}, "enqueue", nil); err != nil {
		t.Fatalf("Invoke enqueue: %v", err)
	}
	rep, err := c.Restart(context.Background())
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if rep.State != "waiting" || rep.Busy < 1 {
		t.Fatalf("Restart reply right after enqueue = %+v, want state=waiting busy>=1", rep)
	}
	if !busyCheckedDraining.Load() {
		t.Fatal("expected BusyCount callback to run and call srv.Draining() without deadlock")
	}

	// Simulate brief stage-handoff settle: queuedOrActive stays 1 for 100ms, then drops to 0.
	select {
	case <-restarted:
		t.Fatal("daemon restarted while queued job was still pending")
	case <-time.After(120 * time.Millisecond):
	}

	queuedOrActive.Store(0)
	select {
	case <-restarted:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not restart after queued job drained and settle elapsed")
	}
	<-serveDone
}

func TestEnsureRunning_ReadOnlyReusesVersionMismatchedDesktopDaemon(t *testing.T) {
	ctx := context.Background()
	rtDir := t.TempDir()
	srv, err := NewServer(ServerOptions{
		RuntimeDir:          rtDir,
		Version:             "0.1.5",
		Role:                RoleDesktop,
		DrainTimeout:        2 * time.Second,
		DisableFollowBinary: true,
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, opName string, _ []byte) ([]byte, error) {
			if opName == "library.list" {
				return []byte(`{"libraries":[]}`), nil
			}
			return nil, errs.New(errs.CodeNotFound, fmt.Sprintf("unknown operation %q", opName))
		}),
	})
	if err != nil {
		t.Fatalf("NewServer RoleDesktop: %v", err)
	}
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, _, err := Discover(ctx, rtDir); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 1. Default (writes) still fails with quit-the-desktop-app error.
	if c, err := EnsureRunning(ctx, ClientOptions{
		RuntimeDir:   rtDir,
		Version:      "0.2.1",
		StartTimeout: 2 * time.Second,
	}); err == nil {
		_ = c.Close()
		t.Fatal("expected write EnsureRunning to reject mismatched RoleDesktop")
	}

	// 2. Read-only compatibility mode reuses RoleDesktop (both newer and older CLI) and emits warning.
	for _, cliVer := range []string{"0.2.1", "0.1.0"} {
		var warnBuf strings.Builder
		c, err := EnsureRunning(ctx, ClientOptions{
			RuntimeDir:                   rtDir,
			Version:                      cliVer,
			StartTimeout:                 2 * time.Second,
			AllowReadOnlyVersionMismatch: true,
			WarningWriter:                &warnBuf,
		})
		if err != nil {
			t.Fatalf("read-only EnsureRunning (CLI %s vs desktop 0.1.5): %v", cliVer, err)
		}
		raw, err := c.Invoke(ctx, Caller{Transport: "cli"}, "library.list", nil)
		_ = c.Close()
		if err != nil || string(raw) != `{"libraries":[]}` {
			t.Fatalf("Invoke library.list over mismatched desktop: raw=%s err=%v", raw, err)
		}
		if !strings.Contains(warnBuf.String(), "read-only compatibility mode") {
			t.Fatalf("expected compatibility warning on WarningWriter, got %q", warnBuf.String())
		}
		if srv.Draining() {
			t.Fatal("RoleDesktop should never enter draining state")
		}
	}
}

func TestDaemonUDSMissingTransportDoesNotDefaultToDeadLocalHTTP(t *testing.T) {
	dir := t.TempDir()
	var gotTransport atomic.Value
	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleServe,
		Invoker: InvokerFunc(func(_ context.Context, caller Caller, _ string, _ []byte) ([]byte, error) {
			gotTransport.Store(caller.Transport)
			return []byte(`{"ok":true}`), nil
		}),
	})
	_ = srv

	client, _, err := Discover(context.Background(), dir)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer client.Close()

	req, err := http.NewRequest(http.MethodPost, client.BaseURL()+"/api/v1/ops/paper.get", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.HTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200", resp.StatusCode)
	}
	if tr, _ := gotTransport.Load().(string); tr != "" {
		t.Fatalf("missing X-Armari-Transport produced %q, want empty string", tr)
	}
}

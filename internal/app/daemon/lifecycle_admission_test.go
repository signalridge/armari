package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/procguard"
	"github.com/signalridge/armari/internal/platform/store"
)

var (
	realBinOnce sync.Once
	realBinDir  string
	realBinPath string
	realBinErr  error
)

// inProcessSpawn is the SpawnFunc for tests whose daemon is an in-process
// *Server. EnsureRunning's default spawn runs `<test binary> serve --auto`, which
// re-executes the whole test suite as a detached process nothing ever reaps, so a
// test that races its own in-process daemon must never reach it. The fake "child"
// stays alive until the test ends, so the client simply keeps polling discovery
// for the in-process daemon.
func inProcessSpawn(t *testing.T) func(context.Context, string) (*SpawnedProcess, error) {
	t.Helper()
	exited := make(chan error)
	t.Cleanup(func() { close(exited) })
	return func(context.Context, string) (*SpawnedProcess, error) {
		return &SpawnedProcess{PID: 999999, Exited: exited}, nil
	}
}

// envSpawnLog names the file a stray self-spawned test binary records itself in.
const envSpawnLog = "ARMARI_DAEMON_TEST_SPAWN_LOG"

// TestMain guards against a daemon test accidentally auto-starting a real
// daemon. EnsureRunning's default spawn command is `<os.Executable()> serve
// --auto`; inside this package os.Executable() is the test binary itself, so a
// test that reaches the spawn path without a SpawnFunc or helper Executable
// would re-exec the whole test suite as a detached "daemon" that nothing reaps
// (the orphaned `daemon.test serve --auto` processes). Such a child refuses to
// run and records itself; the parent suite then fails.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		if p := os.Getenv(envSpawnLog); p != "" {
			if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				fmt.Fprintf(f, "%s ppid=%d args=%v\n", time.Now().Format(time.RFC3339Nano), os.Getppid(), os.Args[1:])
				_ = f.Close()
			}
		}
		fmt.Fprintln(os.Stderr, "daemon test binary was spawned as a daemon (serve ...); refusing to run")
		os.Exit(97)
	}
	spawnLog, spawnDir := "", ""
	// Helper subprocesses (envTestDaemonMode) leave through os.Exit inside the
	// test body and never reach the cleanup below, so only the parent suite
	// creates the spawn-log dir.
	if os.Getenv(envTestDaemonMode) != "" {
		procguard.ExitWithParent()
		os.Exit(m.Run())
	}
	// A test-binary child that inherited the spawn-log variable is not the
	// top-level suite: it must not create (and, when killed, leak) its own dir.
	if os.Getenv(envSpawnLog) != "" {
		procguard.ExitWithParent()
		os.Exit(m.Run())
	}
	procguard.ExportParent()
	if dir, err := os.MkdirTemp("", "armari-daemon-spawnlog-*"); err == nil {
		spawnDir = dir
		spawnLog = filepath.Join(dir, "spawns.log")
		_ = os.Setenv(envSpawnLog, spawnLog)
	}
	code := m.Run()
	if spawnLog != "" {
		if b, err := os.ReadFile(spawnLog); err == nil && len(b) > 0 {
			fmt.Fprintf(os.Stderr, "daemon tests spawned the test binary as a daemon (give the test a SpawnFunc):\n%s", b)
			code = 1
		}
	}
	if spawnDir != "" {
		_ = os.RemoveAll(spawnDir)
	}
	if realBinDir != "" {
		_ = os.RemoveAll(realBinDir)
	}
	os.Exit(code)
}

func realArmariBinary(t *testing.T) string {
	t.Helper()
	realBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "armari-daemon-testbin-*")
		if err != nil {
			realBinErr = err
			return
		}
		realBinDir = dir
		binName := "armari"
		if runtime.GOOS == "windows" {
			binName = "armari.exe"
		}
		realBinPath = filepath.Join(dir, binName)
		buildCmd := exec.Command("go", "build", "-o", realBinPath, "github.com/signalridge/armari")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			realBinErr = fmt.Errorf("build armari binary: %w\n%s", err, out)
		}
	})
	if realBinErr != nil {
		t.Fatal(realBinErr)
	}
	return realBinPath
}

// Production binary must support `serve --auto` and handle forwarded calls.
func TestRepro_1_RealBinaryAutoStartAndInvoke(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	binPath := realArmariBinary(t)

	dir := t.TempDir()
	seedDB, err := store.Open(context.Background(), dir, store.Options{})
	if err != nil {
		t.Fatalf("seed empty store: %v", err)
	}
	_ = seedDB.Close()

	logPath := filepath.Join(dir, "logs", "daemon.log")
	opts := ClientOptions{
		RuntimeDir:   dir,
		LogPath:      logPath,
		StartTimeout: 5 * time.Second,
		Executable:   binPath,
		SpawnEnv: append(os.Environ(),
			"ARMARI_DATA_DIR="+dir,
		),
	}
	t.Cleanup(func() {
		_ = StopDaemon(context.Background(), opts)
	})

	client, err := EnsureRunning(context.Background(), opts)
	if err != nil {
		t.Fatalf("EnsureRunning real binary: %v", err)
	}
	defer client.Close()

	out, err := client.Invoke(context.Background(), Caller{Transport: "cli"}, "paper.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("Invoke paper.list: %v", err)
	}
	if !strings.Contains(string(out), `"data"`) {
		t.Fatalf("unexpected paper.list response: %s", out)
	}
	if err := StopDaemon(context.Background(), opts); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
}

// Stop must enforce a single hard deadline across OnDrain, concurrent callers,
// and in-flight requests, canceling/closing active work before releasing the socket.
func TestRepro_2_DrainHardDeadlineAndForceClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	hookEntered := make(chan struct{})
	releaseHook := make(chan struct{})
	t.Cleanup(func() { close(releaseHook) })

	srv, err := NewServer(ServerOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		Role:         RoleServe,
		DrainTimeout: 60 * time.Millisecond,
		DrainLinger:  10 * time.Millisecond,
		ReadyCheck:   func(context.Context) error { return nil },
		Invoker:      InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) { return []byte(`{}`), nil }),
		OnDrain: func(context.Context) error {
			close(hookEntered)
			<-releaseHook
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Non-nil background context must still obey DrainTimeout, and a second
	// caller with an even shorter ctx must not block indefinitely.
	stop1Done := make(chan error, 1)
	start := time.Now()
	go func() {
		stop1Done <- srv.Stop(context.Background())
	}()
	<-hookEntered

	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	stop2Done := make(chan error, 1)
	go func() {
		stop2Done <- srv.Stop(ctx2)
	}()

	select {
	case <-stop2Done:
	case <-time.After(120 * time.Millisecond):
		t.Fatalf("concurrent Stop(ctx2) blocked past its context deadline")
	}

	select {
	case <-stop1Done:
	case <-time.After(250 * time.Millisecond):
		t.Fatalf("Stop(Background) blocked >250ms despite DrainTimeout=60ms (elapsed=%v)", time.Since(start))
	}

	// Test 2b: On HTTP shutdown expiry, in-flight ops must be canceled and closed
	// BEFORE socket ownership is released to a successor.
	dir2 := t.TempDir()
	inOp := make(chan struct{})
	var opFinishedAfterStop atomic.Bool
	var opErr atomic.Value
	srv2, err := NewServer(ServerOptions{
		RuntimeDir:   dir2,
		Version:      "1.0.0",
		Role:         RoleServe,
		DrainTimeout: 60 * time.Millisecond,
		DrainLinger:  -1,
		ReadyCheck:   func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(ctx context.Context, _ Caller, _ string, _ []byte) ([]byte, error) {
			close(inOp)
			select {
			case <-ctx.Done():
				opErr.Store(ctx.Err())
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
				opFinishedAfterStop.Store(true)
				return []byte(`{"late":true}`), nil
			}
		}),
	})
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	if err := srv2.Start(context.Background()); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	c2, err := srv2.Client()
	if err != nil {
		t.Fatalf("Client 2: %v", err)
	}
	defer c2.Close()

	invokeDone := make(chan error, 1)
	go func() {
		_, err := c2.Invoke(context.Background(), Caller{Transport: "cli"}, "hang", nil)
		invokeDone <- err
	}()
	<-inOp

	if err := srv2.Stop(context.Background()); err == nil {
		// Stop may return deadline error; either way, op must already be canceled/closed.
	}
	<-invokeDone
	if opFinishedAfterStop.Load() {
		t.Fatalf("in-flight operation completed normally after Stop expired")
	}
	if opErr.Load() == nil {
		t.Fatalf("in-flight operation context was not canceled on drain expiry")
	}
}

// Real RunServe SIGTERM exposes 503 during production default linger,
// and /readyz requires invoker + readyCheck and checks draining before ExternalStatus.
func TestRepro_3_RunServeSIGTERM503AndReadinessEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SIGTERM test")
	}

	// Part A: Server with nil Invoker and nil ReadyCheck must NOT report Ready=true.
	dirA := t.TempDir()
	srvA := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dirA,
		Version:    "1.0.0",
		Role:       RoleServe,
	})
	cA, err := srvA.Client()
	if err != nil {
		t.Fatalf("Client A: %v", err)
	}
	defer cA.Close()
	if r, err := cA.Ready(context.Background()); err == nil || r.Ready {
		t.Fatalf("server with nil Invoker and nil ReadyCheck reported Ready=true: %+v", r)
	}

	// Part B: handleReadyz must never invoke ExternalStatus synchronously while draining.
	dirB := t.TempDir()
	var extCalls atomic.Int32
	srvB := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dirB,
		Version:    "1.0.0",
		Role:       RoleServe,
		ReadyCheck: func(context.Context) error { return nil },
		Invoker:    InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) { return []byte(`{}`), nil }),
		ExternalStatus: func(context.Context) map[string]any {
			extCalls.Add(1)
			return map[string]any{"ollama": "ok"}
		},
	})
	cB, err := srvB.Client()
	if err != nil {
		t.Fatalf("Client B: %v", err)
	}
	defer cB.Close()
	// Wait for the initial background snapshot to populate.
	extWait := time.Now().Add(time.Second)
	for extCalls.Load() == 0 && time.Now().Before(extWait) {
		time.Sleep(5 * time.Millisecond)
	}
	callsBeforeDrain := extCalls.Load()
	srvB.BeginDrain()
	_, _ = cB.Ready(context.Background())
	if extCalls.Load() != callsBeforeDrain {
		t.Fatalf("Ready() triggered ExternalStatus synchronously while draining (%d -> %d)", callsBeforeDrain, extCalls.Load())
	}

	// Part C: Real RunServe with production defaults (no explicit DrainLinger override)
	// must keep listener open briefly returning 503 after SIGTERM.
	binPath := realArmariBinary(t)
	dirC := t.TempDir()
	seedDBC, err := store.Open(context.Background(), dirC, store.Options{})
	if err != nil {
		t.Fatalf("seed store C: %v", err)
	}
	_ = seedDBC.Close()
	cmd := exec.Command(binPath, "serve")
	cmd.Env = append(os.Environ(), "ARMARI_DATA_DIR="+dirC)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start armari serve: %v", err)
	}
	waitDone := make(chan struct{})
	var waitErr error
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

	var cC *Client
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, _, derr := Discover(context.Background(), dirC); derr == nil {
			cC = c
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cC == nil {
		t.Fatalf("armari serve did not become discoverable")
	}
	defer cC.Close()

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	r, rerr := cC.Ready(context.Background())
	if rerr == nil || !r.Draining {
		t.Fatalf("40ms after SIGTERM expected 503 draining=true, got ready=%+v err=%v", r, rerr)
	}
	select {
	case <-waitDone:
		if waitErr != nil {
			t.Fatalf("armari serve exited with error after SIGTERM: %v", waitErr)
		}
	case <-time.After(6 * time.Second):
		t.Fatalf("armari serve did not exit after SIGTERM")
	}
}

// (srvBReadyzCheckDraining removed; ExternalStatus runs asynchronously in background)

// Operation admission and idle-to-draining must be atomic; RoleServe
// enables FollowBinary by default.
func TestRepro_4_AtomicAdmissionAndFollowBinaryDefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	srv, err := NewServer(ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleServe,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if !srv.opts.FollowBinary {
		t.Fatalf("RoleServe must enable FollowBinary by default")
	}

	// Verify concurrent Invoke vs BeginDrain/pendingRestart never admits an op
	// while transitioning to draining, and pendingRestart waits until admitted ops finish.
	var activeDuringRestart atomic.Int32
	var sawActiveAtRestart atomic.Bool
	srv2 := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:   t.TempDir(),
		Version:      "1.0.0",
		Role:         RoleServe,
		DrainTimeout: 2 * time.Second,
		DrainLinger:  -1,
		ReadyCheck:   func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, _ string, _ []byte) ([]byte, error) {
			activeDuringRestart.Add(1)
			defer activeDuringRestart.Add(-1)
			time.Sleep(15 * time.Millisecond)
			return []byte(`{}`), nil
		}),
		OnRestart: func() error {
			if activeDuringRestart.Load() != 0 {
				sawActiveAtRestart.Store(true)
			}
			return nil
		},
	})
	c, err := srv2.Client()
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	defer c.Close()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Invoke(context.Background(), Caller{Transport: "cli"}, "work", nil)
		}()
	}
	time.Sleep(5 * time.Millisecond)
	_, _ = c.Restart(context.Background())
	wg.Wait()
	if sawActiveAtRestart.Load() {
		t.Fatalf("OnRestart ran while an admitted Invoke was still active")
	}
}

// Losing simultaneous auto-start contender continues discovery while winner finishes starting,
// and EnsureRunning skips already-draining daemons.
func TestRepro_9_SimultaneousContenderWaitAndSkipDraining(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "daemon.log")

	var loserExited atomic.Bool
	// Simulate loser exiting cleanly (code 0) immediately while winner publishes daemon.json 120ms later.
	client, err := EnsureRunning(context.Background(), ClientOptions{
		RuntimeDir:   dir,
		LogPath:      logPath,
		Version:      "1.0.0",
		StartTimeout: 2 * time.Second,
		SpawnFunc: func(ctx context.Context, _ string) (*SpawnedProcess, error) {
			exited := make(chan error, 1)
			go func() {
				time.Sleep(10 * time.Millisecond)
				loserExited.Store(true)
				exited <- nil
				close(exited)
			}()
			go func() {
				time.Sleep(120 * time.Millisecond)
				srv, err := NewServer(ServerOptions{
					RuntimeDir:   dir,
					Version:      "1.0.0",
					Role:         RoleAuto,
					IdleTimeout:  -1,
					DrainTimeout: time.Second,
					ReadyCheck:   func(context.Context) error { return nil },
					Invoker:      InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) { return []byte(`{"ok":true}`), nil }),
				})
				if err == nil {
					if srv.Start(context.Background()) == nil {
						t.Cleanup(func() { _ = srv.Stop(context.Background()) })
					}
				}
			}()
			return &SpawnedProcess{PID: 999999, Exited: exited}, nil
		},
	})
	if err != nil {
		t.Fatalf("EnsureRunning when contender exited 0 and winner published at 120ms: %v", err)
	}
	_ = client.Close()
	if !loserExited.Load() {
		t.Fatalf("expected loser process to have exited before winner published")
	}

	// Part B: EnsureRunning must NOT return an already-draining daemon.
	dirB := t.TempDir()
	srvDraining := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:   dirB,
		Version:      "1.0.0",
		Role:         RoleServe,
		DrainLinger:  400 * time.Millisecond,
		DrainTimeout: 2 * time.Second,
		ReadyCheck:   func(context.Context) error { return nil },
		Invoker:      InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) { return []byte(`{}`), nil }),
	})
	srvDraining.BeginDrain()

	ctxB, cancelB := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelB()
	cB, errB := EnsureRunning(ctxB, ClientOptions{
		RuntimeDir:   dirB,
		Version:      "1.0.0",
		StartTimeout: 200 * time.Millisecond,
		SpawnFunc:    inProcessSpawn(t),
	})
	if errB == nil {
		_ = cB.Close()
		t.Fatalf("EnsureRunning returned a client bound to a draining daemon")
	}
}

// Oversized response must return explicit error (never silent truncation),
// and ClientOptions.HTTPTimeout must be honored.
func TestRepro_10_ResponseLimitAndClientTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleServe,
		ReadyCheck: func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, name string, _ []byte) ([]byte, error) {
			if name == "huge" {
				// > 16 MiB valid JSON payload
				big := strings.Repeat("x", defaultMaxOpBodyBytes+128)
				return []byte(`{"data":"` + big + `"}`), nil
			}
			time.Sleep(150 * time.Millisecond)
			return []byte(`{"slow":true}`), nil
		}),
	})
	_ = srv

	c, err := EnsureRunning(context.Background(), ClientOptions{
		RuntimeDir:  dir,
		Version:     "1.0.0",
		HTTPTimeout: 60 * time.Millisecond,
		SpawnFunc:   inProcessSpawn(t),
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer c.Close()

	// 1. Short HTTPTimeout (60ms) must cut off 150ms call.
	if _, err := c.Invoke(context.Background(), Caller{Transport: "cli"}, "slow", nil); err == nil {
		t.Fatalf("expected Invoke to fail due to 60ms HTTPTimeout")
	}

	// 2. Oversized response (>16 MiB) must return explicit error, not truncated invalid JSON.
	cLong, err := EnsureRunning(context.Background(), ClientOptions{
		RuntimeDir:  dir,
		Version:     "1.0.0",
		HTTPTimeout: 10 * time.Second,
		SpawnFunc:   inProcessSpawn(t),
	})
	if err != nil {
		t.Fatalf("EnsureRunning long: %v", err)
	}
	defer cLong.Close()
	if out, err := cLong.Invoke(context.Background(), Caller{Transport: "cli"}, "huge", nil); err == nil {
		t.Fatalf("expected explicit size-limit error, got nil error and len=%d", len(out))
	}
}

// DaemonStatus and StopDaemon preserve cancellation/indeterminate errors,
// and StopDaemon completes cleanly when a standby takes over immediately.
func TestRepro_11_ManagementCommandsCancellationAndStandby(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleServe,
		ReadyCheck: func(context.Context) error { return nil },
		Invoker:    InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) { return []byte(`{}`), nil }),
	})
	_ = srv

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := DaemonStatus(canceledCtx, ClientOptions{RuntimeDir: dir}); !errors.Is(err, context.Canceled) {
		t.Fatalf("DaemonStatus(canceled) err = %v, want context.Canceled", err)
	}
	if err := StopDaemon(canceledCtx, ClientOptions{RuntimeDir: dir}); !errors.Is(err, context.Canceled) {
		t.Fatalf("StopDaemon(canceled) err = %v, want context.Canceled", err)
	}

	// Corrupt daemon.json must return an error, not Running=false.
	dirCorrupt := t.TempDir()
	if err := os.WriteFile(RuntimePath(dirCorrupt), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DaemonStatus(context.Background(), ClientOptions{RuntimeDir: dirCorrupt}); err == nil {
		t.Fatalf("DaemonStatus on corrupt daemon.json returned nil error")
	}

	// StopDaemon completes cleanly when a standby daemon immediately takes over.
	dirStandby := t.TempDir()
	s1, err := NewServer(ServerOptions{
		RuntimeDir:          dirStandby,
		Version:             "1.0.0",
		Role:                RoleServe,
		DrainTimeout:        time.Second,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker:             InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) { return []byte(`{}`), nil }),
	})
	if err != nil {
		t.Fatalf("NewServer s1: %v", err)
	}
	go func() { _ = s1.Serve(context.Background()) }()
	t.Cleanup(func() { _ = s1.Stop(context.Background()) })

	s1Discovered := false
	waitUp := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitUp) {
		if c, _, derr := Discover(context.Background(), dirStandby); derr == nil {
			_ = c.Close()
			s1Discovered = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !s1Discovered {
		t.Fatal("s1 failed to become discoverable before starting s2 standby")
	}

	standbyCh := make(chan struct{})
	var standbyOnce sync.Once
	s2, err := NewServer(ServerOptions{
		RuntimeDir:          dirStandby,
		Version:             "1.0.0",
		Role:                RoleServe,
		StandbyInterval:     15 * time.Millisecond,
		DrainTimeout:        time.Second,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		OnStandby: func(RuntimeInfo) {
			standbyOnce.Do(func() { close(standbyCh) })
		},
		Invoker: InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) { return []byte(`{}`), nil }),
	})
	if err != nil {
		t.Fatalf("NewServer s2: %v", err)
	}
	s2Ctx, s2Cancel := context.WithCancel(context.Background())
	defer s2Cancel()
	go func() { _ = s2.Serve(s2Ctx) }()
	t.Cleanup(func() { _ = s2.Stop(context.Background()) })

	select {
	case <-standbyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("s2 never entered standby mode")
	}

	if err := StopDaemon(context.Background(), ClientOptions{RuntimeDir: dirStandby, StartTimeout: 2 * time.Second}); err != nil {
		t.Fatalf("StopDaemon when standby took over returned error: %v", err)
	}
}

// Semver prerelease comparison and errs.Error RequestID/CommitState round-trip.
func TestRepro_12_SemverPrereleaseAndOpErrorFields(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	cmp, ok := CompareVersions("v1.0.0-rc.10", "v1.0.0-rc.2")
	if !ok || cmp <= 0 {
		t.Fatalf("CompareVersions(v1.0.0-rc.10, v1.0.0-rc.2) = (%d, %v), want (>0, true)", cmp, ok)
	}

	dir := t.TempDir()
	startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleServe,
		ReadyCheck: func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) {
			return nil, errs.New(errs.CodeConflict, "revision mismatch").
				WithRequestID("req-123").
				WithCommitState(errs.CommitNotCommitted)
		}),
	})
	c, _, err := Discover(context.Background(), dir)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer c.Close()

	_, err = c.Invoke(context.Background(), Caller{Transport: "cli"}, "paper.update", nil)
	e, ok := errs.As(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T %v", err, err)
	}
	if e.RequestID != "req-123" || e.CommitState != errs.CommitNotCommitted {
		t.Fatalf("errs.Error lost fields: %+v", e)
	}
}

// Helper usage check for HTTP status code expectation in tests.
var _ = http.StatusServiceUnavailable

func TestPostLockDiscoveryErrorHandling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	assertAutostartLockReleased := func(t *testing.T, dir string) {
		t.Helper()
		fl := flock.New(filepath.Join(dir, "autostart.lock"))
		locked, err := fl.TryLock()
		if err != nil {
			t.Fatalf("TryLock autostart.lock: %v", err)
		}
		if !locked {
			t.Fatalf("autostart.lock remained locked after ensureRunning returned")
		}
		_ = fl.Unlock()
	}

	t.Run("corrupt_daemon_json", func(t *testing.T) {
		dir := t.TempDir()
		var spawns atomic.Int32
		opts := ClientOptions{
			RuntimeDir:   dir,
			StartTimeout: 2 * time.Second,
			HTTPTimeout:  200 * time.Millisecond,
			SpawnFunc: func(context.Context, string) (*SpawnedProcess, error) {
				spawns.Add(1)
				return nil, errors.New("unexpected spawn")
			},
		}

		var once sync.Once
		_, err := ensureRunning(context.Background(), opts, func() {
			once.Do(func() {
				_ = os.WriteFile(RuntimePath(dir), []byte("{corrupt"), 0o600)
			})
		})
		if err == nil {
			t.Fatal("expected error on post-lock corrupt daemon.json, got nil")
		}
		if spawns.Load() != 0 {
			t.Fatalf("expected 0 spawns on corrupt daemon.json, got %d (err=%v)", spawns.Load(), err)
		}
		assertAutostartLockReleased(t, dir)
	})

	t.Run("slow_healthz_retries_without_spawn", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "armari-slowhz-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })

		sockPath := filepath.Join(dir, "daemon.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("net.Listen unix: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		var healthCalls atomic.Int32
		unblockSlow := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-unblockSlow:
			default:
				close(unblockSlow)
			}
		})

		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/healthz" {
					http.NotFound(w, r)
					return
				}
				if healthCalls.Add(1) == 1 {
					// Block past HTTPTimeout on the first post-lock probe.
					select {
					case <-unblockSlow:
					case <-r.Context().Done():
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(HealthStatus{
					Alive:      true,
					Status:     "ok",
					PID:        os.Getpid(),
					Version:    "1.0.0",
					Role:       RoleServe,
					InstanceID: "inst-slow",
					Started:    time.Now().UTC().Format(time.RFC3339),
				})
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })

		var spawns atomic.Int32
		opts := ClientOptions{
			RuntimeDir:   dir,
			Version:      "1.0.0",
			StartTimeout: 2 * time.Second,
			HTTPTimeout:  120 * time.Millisecond,
			SpawnFunc: func(context.Context, string) (*SpawnedProcess, error) {
				spawns.Add(1)
				return nil, errors.New("unexpected spawn")
			},
		}

		var once sync.Once
		c, err := ensureRunning(context.Background(), opts, func() {
			once.Do(func() {
				if werr := writeRuntimeAtomic(dir, RuntimeInfo{
					PID:        os.Getpid(),
					Version:    "1.0.0",
					Role:       RoleServe,
					InstanceID: "inst-slow",
					Socket:     sockPath,
					Started:    time.Now().UTC().Format(time.RFC3339),
				}); werr != nil {
					t.Errorf("writeRuntimeAtomic: %v", werr)
				}
			})
		})
		if c != nil {
			_ = c.Close()
		}
		if err != nil {
			t.Fatalf("expected slow post-lock probe retry to succeed without spawn, got: %v (spawns=%d)", err, spawns.Load())
		}
		if spawns.Load() != 0 {
			t.Fatalf("expected 0 spawns when post-lock healthz timed out then recovered, got %d", spawns.Load())
		}
		assertAutostartLockReleased(t, dir)
	})

	t.Run("canceled_context_returns_without_spawn", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		var spawns atomic.Int32
		opts := ClientOptions{
			RuntimeDir:   dir,
			StartTimeout: 2 * time.Second,
			HTTPTimeout:  200 * time.Millisecond,
			SpawnFunc: func(context.Context, string) (*SpawnedProcess, error) {
				spawns.Add(1)
				return nil, errors.New("unexpected spawn")
			},
		}

		var once sync.Once
		_, err := ensureRunning(ctx, opts, func() {
			once.Do(cancel)
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
		if spawns.Load() != 0 {
			t.Fatalf("expected 0 spawns on canceled post-lock ctx, got %d", spawns.Load())
		}
		assertAutostartLockReleased(t, dir)
	})
}

func TestStopDrainsInFlightOpsBeforeOnDrain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	inOp := make(chan struct{})
	releaseOp := make(chan struct{})
	var drained atomic.Bool
	var sawDrainedDuringOp atomic.Bool

	srv, err := NewServer(ServerOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		Role:         RoleServe,
		DrainTimeout: 2 * time.Second,
		DrainLinger:  -1,
		ReadyCheck:   func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, _ string, _ []byte) ([]byte, error) {
			close(inOp)
			<-releaseOp
			if drained.Load() {
				sawDrainedDuringOp.Store(true)
			}
			return []byte(`{"ok":true}`), nil
		}),
		OnDrain: func(context.Context) error {
			drained.Store(true)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	c, err := EnsureRunning(context.Background(), ClientOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		StartTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer c.Close()

	invDone := make(chan error, 1)
	go func() {
		_, err := c.Invoke(context.Background(), Caller{Transport: "cli"}, "test.slow", []byte(`{}`))
		invDone <- err
	}()
	<-inOp

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- srv.Stop(context.Background())
	}()

	time.Sleep(40 * time.Millisecond)
	if drained.Load() {
		close(releaseOp)
		t.Fatal("OnDrain ran before in-flight op finished")
	}
	close(releaseOp)

	if err := <-invDone; err != nil {
		t.Fatalf("in-flight Invoke failed: %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if sawDrainedDuringOp.Load() {
		t.Fatal("in-flight op observed OnDrain state before completion")
	}
	if !drained.Load() {
		t.Fatal("expected OnDrain to run after in-flight ops drained")
	}
}

func TestBindLocalTransportSerializesConcurrentStaleSocketRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket test")
	}
	dir, err := os.MkdirTemp("", "armari-sock-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")

	// Create a genuine stale Unix socket node (listener closed without unlinking).
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("seed stale socket: %v", err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = ln.Close()

	const workers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	winners := make(chan *boundTransport, workers)
	errsCh := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			bt, berr := bindLocalTransport(dir, sock)
			if berr != nil {
				errsCh <- berr
				return
			}
			winners <- bt
		}()
	}
	close(start)
	wg.Wait()
	close(winners)
	close(errsCh)

	var won []*boundTransport
	for bt := range winners {
		won = append(won, bt)
	}
	defer func() {
		for _, bt := range won {
			bt.close()
		}
	}()
	if len(won) != 1 {
		t.Fatalf("expected exactly 1 bind winner on stale socket, got %d", len(won))
	}
	for berr := range errsCh {
		if !errors.Is(berr, ErrAlreadyRunning) {
			t.Fatalf("expected loser error ErrAlreadyRunning, got %v", berr)
		}
	}

	// The winning socket must still exist on disk and accept connections.
	conn, derr := net.DialTimeout("unix", sock, time.Second)
	if derr != nil {
		t.Fatalf("winning socket was unlinked or unreachable: %v", derr)
	}
	_ = conn.Close()
}

func TestOnDrainReceivesValidContextAfterShutdownTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	dir := t.TempDir()
	inOp := make(chan struct{})
	releaseOp := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseOp:
		default:
			close(releaseOp)
		}
	})

	var hookCtxErr atomic.Value
	var hookCompleted atomic.Bool

	srv, err := NewServer(ServerOptions{
		RuntimeDir:   dir,
		Version:      "1.0.0",
		Role:         RoleServe,
		DrainTimeout: 50 * time.Millisecond,
		DrainLinger:  -1,
		ReadyCheck:   func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, _ string, _ []byte) ([]byte, error) {
			close(inOp)
			// Hold the HTTP request open past DrainTimeout so srv.Shutdown(drainCtx) times out.
			<-releaseOp
			return []byte(`{"ok":true}`), nil
		}),
		OnDrain: func(ctx context.Context) error {
			if err := ctx.Err(); err != nil {
				hookCtxErr.Store(err)
				return err
			}
			// Simulate bounded database/library close work that must complete cleanly.
			select {
			case <-time.After(30 * time.Millisecond):
				hookCompleted.Store(true)
				return nil
			case <-ctx.Done():
				hookCtxErr.Store(ctx.Err())
				return ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	c, err := srv.Client()
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	defer c.Close()

	invokeDone := make(chan error, 1)
	go func() {
		_, err := c.Invoke(context.Background(), Caller{Transport: "cli"}, "hang", nil)
		invokeDone <- err
	}()
	<-inOp

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- srv.Stop(context.Background())
	}()

	stopErr := <-stopDone
	close(releaseOp)
	<-invokeDone

	if v := hookCtxErr.Load(); v != nil {
		t.Fatalf("OnDrain observed canceled/expired context: %v (stopErr=%v)", v, stopErr)
	}
	if !hookCompleted.Load() {
		t.Fatalf("OnDrain did not complete before Stop returned (stopErr=%v)", stopErr)
	}
}

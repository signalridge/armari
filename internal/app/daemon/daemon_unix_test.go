//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestDaemonStaleSocketRecovery(t *testing.T) {
	dir := t.TempDir()
	sock := defaultSocketPath(dir)

	// Create a real stale Unix socket node (os.ModeSocket returning ECONNREFUSED)
	// by binding via syscall and closing the fd without unlinking.
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("syscall.Socket: %v", err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: sock}); err != nil {
		_ = syscall.Close(fd)
		t.Fatalf("syscall.Bind: %v", err)
	}
	if err := syscall.Close(fd); err != nil {
		t.Fatalf("syscall.Close: %v", err)
	}

	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleServe,
	})
	c, err := srv.Client()
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	defer c.Close()
	if h, err := c.Health(context.Background()); err != nil || !h.Alive {
		t.Fatalf("Health after stale socket recovery: %+v err=%v", h, err)
	}
}

func TestDaemonLongRuntimeDirUnixSocket(t *testing.T) {
	base := t.TempDir()
	longDir := filepath.Join(base, strings.Repeat("a", 50), strings.Repeat("b", 50))
	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir: longDir,
		Version:    "1.0.0",
		Role:       RoleServe,
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, _ string, _ []byte) ([]byte, error) {
			return []byte(`{"ok":true}`), nil
		}),
	})
	client, err := srv.Client()
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	defer client.Close()
	if len(client.RuntimeInfo().Socket) > maxUnixSocketPathLen {
		t.Fatalf("fallback socket path too long: %d", len(client.RuntimeInfo().Socket))
	}
	out, err := client.Invoke(context.Background(), Caller{Transport: "cli"}, "ping", nil)
	if err != nil || !strings.Contains(string(out), `"ok":true`) {
		t.Fatalf("Invoke over fallback socket failed: out=%q err=%v", out, err)
	}
}

// Ordinary files at the socket path must NEVER be deleted.
func TestRepro_8_PreserveOrdinaryFileAtSocketPath(t *testing.T) {
	dir := t.TempDir()
	sock := defaultSocketPath(dir)
	const sentinel = "do-not-delete-me"
	if err := os.WriteFile(sock, []byte(sentinel), 0o600); err != nil {
		t.Fatalf("write ordinary file: %v", err)
	}

	srv, err := NewServer(ServerOptions{
		RuntimeDir: dir,
		Version:    "1.0.0",
		Role:       RoleAuto,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err == nil {
		_ = srv.Stop(context.Background())
		t.Fatalf("expected Start to fail when ordinary file occupies socket path")
	}
	b, rerr := os.ReadFile(sock)
	if rerr != nil || string(b) != sentinel {
		t.Fatalf("ordinary file at socket path was deleted or altered: data=%q err=%v", string(b), rerr)
	}
}

func TestDaemonBoundTransportRaceAndSuccessorSocketPreserved(t *testing.T) {
	dir := t.TempDir()
	sock := defaultSocketPath(dir)

	// Part A: bindLocalTransport racing another owner's listener.Close() must
	// never fail with ENOENT in Lstat/DialTimeout; it either binds or returns
	// ErrAlreadyRunning.
	const iterations = 40
	var wg sync.WaitGroup
	errsCh := make(chan error, iterations*2)
	for i := 0; i < iterations; i++ {
		b1, err := bindLocalTransport(dir, sock)
		if err != nil {
			t.Fatalf("iter %d initial bind: %v", i, err)
		}
		ready := make(chan struct{})
		wg.Add(2)
		go func(b *boundTransport) {
			defer wg.Done()
			close(ready)
			b.close()
		}(b1)
		go func() {
			defer wg.Done()
			<-ready
			b2, err := bindLocalTransport(dir, sock)
			if err != nil {
				if !errors.Is(err, ErrAlreadyRunning) {
					errsCh <- err
				}
				return
			}
			b2.close()
		}()
		wg.Wait()
	}
	close(errsCh)
	for err := range errsCh {
		t.Fatalf("bindLocalTransport concurrent close/rebind error: %v", err)
	}

	// Part B: Closing an older boundTransport whose listener already closed and
	// whose path has been rebound by a successor must not unlink the successor's socket.
	bOld, err := bindLocalTransport(dir, sock)
	if err != nil {
		t.Fatalf("bind bOld: %v", err)
	}
	// Simulate http.Server.Shutdown closing the listener before bound.close() runs.
	_ = bOld.listener.Close()

	bNew, err := bindLocalTransport(dir, sock)
	if err != nil {
		t.Fatalf("bind successor bNew: %v", err)
	}
	defer bNew.close()

	bOld.close()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("successor socket was removed by stale boundTransport.close(): %v", err)
	}
}

func TestDaemonBoundTransportLiveReplacementPreserved(t *testing.T) {
	dir := t.TempDir()
	sock := defaultSocketPath(dir)

	bOld, err := bindLocalTransport(dir, sock)
	if err != nil {
		t.Fatalf("bind bOld: %v", err)
	}

	// Simulate an external unlink and successor rebind while bOld's listener is
	// still open: bOld.close() must not unlink the successor's socket node.
	if err := os.Remove(sock); err != nil {
		bOld.close()
		t.Fatalf("remove sock: %v", err)
	}
	bNew, err := bindLocalTransport(dir, sock)
	if err != nil {
		bOld.close()
		t.Fatalf("bind successor bNew: %v", err)
	}
	defer bNew.close()

	beforeInfo, err := os.Lstat(sock)
	if err != nil {
		t.Fatalf("stat successor sock: %v", err)
	}

	bOld.close()

	afterInfo, err := os.Lstat(sock)
	if err != nil {
		t.Fatalf("successor socket was removed by live-replaced bOld.close(): %v", err)
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		t.Fatalf("successor socket identity changed across bOld.close()")
	}
}

func TestDaemonAbstractUnixSocketLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("abstract Unix domain sockets are Linux-specific")
	}
	dir := t.TempDir()
	sock := "@armari-test-" + filepath.Base(filepath.Dir(dir)) + "-" + filepath.Base(dir)

	b1, err := bindLocalTransport(dir, sock)
	if err != nil {
		t.Fatalf("bind abstract socket: %v", err)
	}
	defer b1.close()

	if _, err := bindLocalTransport(dir, sock); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second bind on live abstract socket = %v, want ErrAlreadyRunning", err)
	}

	b1.close()

	b2, err := bindLocalTransport(dir, sock)
	if err != nil {
		t.Fatalf("rebind abstract socket after close: %v", err)
	}
	b2.close()
}

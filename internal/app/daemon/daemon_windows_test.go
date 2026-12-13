//go:build windows

package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWindowsNamedPipeDaemonRoundTripAndSingleInstance(t *testing.T) {
	dir := t.TempDir()
	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:          dir,
		Version:             "1.0.0",
		Role:                RoleServe,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, name string, _ []byte) ([]byte, error) {
			return []byte(`{"op":"` + name + `"}`), nil
		}),
	})

	info := srv.RuntimeInfo()
	if !strings.HasPrefix(info.Socket, `\\.\pipe\armari-`) {
		t.Fatalf("Socket = %q, want \\\\.\\pipe\\armari-*", info.Socket)
	}

	// Second bind on same runtimeDir must fail with ErrAlreadyRunning.
	if _, err := bindLocalTransport(dir, ""); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second bind err = %v, want ErrAlreadyRunning", err)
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

	out, err := c.Invoke(context.Background(), Caller{Transport: "cli"}, "daemon.ping", nil)
	if err != nil || !strings.Contains(string(out), `"daemon.ping"`) {
		t.Fatalf("Invoke = (%q, %v), want daemon.ping", out, err)
	}
}

func TestWindowsNamedPipeKeepsListeningHandleBetweenRapidConnections(t *testing.T) {
	dir := t.TempDir()
	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:          dir,
		Version:             "1.0.0",
		Role:                RoleServe,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(_ context.Context, _ Caller, name string, _ []byte) ([]byte, error) {
			return []byte(`{"op":"` + name + `"}`), nil
		}),
	})

	info := srv.RuntimeInfo()
	// Force a fresh named pipe dial on every request (no HTTP keep-alive reuse).
	for i := 0; i < 25; i++ {
		hc, baseURL, err := newLocalHTTPClient(info, 2*time.Second)
		if err != nil {
			t.Fatalf("newLocalHTTPClient[%d]: %v", i, err)
		}
		if tr, ok := hc.Transport.(*http.Transport); ok {
			tr.DisableKeepAlives = true
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/healthz", nil)
		if err != nil {
			t.Fatalf("NewRequest[%d]: %v", i, err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("healthz[%d]: %v", i, err)
		}
		_ = resp.Body.Close()
		hc.CloseIdleConnections()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("healthz[%d] status = %d, want 200", i, resp.StatusCode)
		}
		if _, err := bindLocalTransport(dir, ""); !errors.Is(err, ErrAlreadyRunning) {
			t.Fatalf("second bind[%d] err = %v, want ErrAlreadyRunning", i, err)
		}
	}
}

func TestWinPipeConnConcurrentDeadlineAndClose(t *testing.T) {
	dir := t.TempDir()
	bt, err := bindLocalTransport(dir, "")
	if err != nil {
		t.Fatalf("bindLocalTransport: %v", err)
	}
	defer bt.close()

	accepted := make(chan *winPipeConn, 1)
	go func() {
		c, aerr := bt.listener.Accept()
		if aerr == nil {
			if wc, ok := c.(*winPipeConn); ok {
				accepted <- wc
				return
			}
			_ = c.Close()
		}
		accepted <- nil
	}()

	clientConn, err := dialNamedPipe(context.Background(), bt.socket)
	if err != nil {
		t.Fatalf("dialNamedPipe: %v", err)
	}
	serverConn := <-accepted
	if serverConn != nil {
		defer serverConn.Close()
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 50 {
			_ = clientConn.SetReadDeadline(time.Now().Add(time.Millisecond))
			_ = clientConn.SetWriteDeadline(time.Now().Add(time.Millisecond))
		}
	}()
	go func() {
		defer wg.Done()
		_ = clientConn.Close()
	}()
	wg.Wait()
}

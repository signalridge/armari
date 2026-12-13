package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestServer_ExternalStatusEventDrivenNoPollingWhileIdle(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	var state atomic.Int32
	state.Store(1)

	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:          dir,
		Version:             "1.0.0",
		Role:                RoleServe,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) {
			return []byte(`{}`), nil
		}),
		ExternalStatus: func(context.Context) map[string]any {
			calls.Add(1)
			return map[string]any{"gen": state.Load()}
		},
	})

	// Wait for the initial startup refresh.
	deadline := time.Now().Add(time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("initial ExternalStatus calls = %d, want 1", got)
	}

	// While idle with no change notifications, ExternalStatus must not poll.
	time.Sleep(200 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("idle ExternalStatus calls = %d, want 1", got)
	}

	// Explicit change notification refreshes the cached snapshot promptly.
	state.Store(2)
	srv.NotifyExternalChanged()

	deadline = time.Now().Add(time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("after NotifyExternalChanged, calls = %d, want >= 2", got)
	}

	c, err := srv.Client()
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	defer c.Close()
	ready, err := c.Ready(context.Background())
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if gen, _ := ready.External["gen"].(float64); gen != 2 {
		t.Fatalf("ready.External[gen] = %v, want 2", ready.External["gen"])
	}
}

package wire

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/secret"
)

// A privacy change goes through config.Apply plus a DomainConfig event, which
// is what makes the runtime reconfigure services (and call OnConfigChanged).
func TestPrivacySetReconfiguresServices(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	var changed atomic.Int32
	rt, err := c.StartRuntime(ctx, RuntimeOptions{
		WatchDBInterval: time.Hour,
		OnConfigChanged: func(context.Context) { changed.Add(1) },
	})
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	reg, caller := newTestOpRegistryInternal(t, ctx, c)
	cur := invokeTestOpInternal[ops.PrivacyGetIn, ops.PrivacyGetOut](t, ctx, reg, caller, "privacy.get", ops.PrivacyGetIn{})
	// Flip a boolean policy switch so config.Apply really changes the file.
	next := !cur.Features.ScrapeTitle
	invokeTestOpInternal[ops.PrivacySetIn, ops.PrivacySetOut](t, ctx, reg, caller, "privacy.set", ops.PrivacySetIn{
		ScrapeTitle: op.PatchValue(next),
	})

	deadline := time.After(30 * time.Second) // positive wait: generous so -race/host load cannot flake it
	for changed.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("privacy.set did not lead to a service reconfigure")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

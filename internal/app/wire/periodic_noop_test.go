package wire

import (
	"context"
	"testing"

	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/secret"
)

// Idle periodic ticks must not enqueue visible no-op jobs: no subscriptions
// and no embedder mean there is nothing for the sweeps to do.
func TestPeriodicSweepsSkippedWhenIdle(t *testing.T) {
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

	if c.subscriptionScheduleHasWork(ctx) {
		t.Fatal("no subscriptions: schedule sweep must be skipped")
	}
	if c.reconcileEmbedHasWork(ctx) {
		t.Fatal("no papers or embedder: reconcile sweep must be skipped")
	}

	if _, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "feed", Kind: subscription.KindRSS, FeedURL: "https://example.com/feed.xml",
	}); err != nil {
		t.Fatalf("Create subscription: %v", err)
	}
	if !c.subscriptionScheduleHasWork(ctx) {
		t.Fatal("due subscription: schedule sweep must run")
	}
}

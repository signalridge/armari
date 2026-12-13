package ops_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
)

// Creating, updating or deleting a subscription (for example from the CLI) must publish a job-domain
// event, which is what the open Subscriptions page reloads on.
func TestSubscriptionWritesPublishJobEvent(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	store, err := subscription.New(seeded.DB, subscription.Options{OutboundGate: allowingSubGate{}})
	if err != nil {
		t.Fatal(err)
	}
	bus := event.NewBus(event.Options{})
	reg := op.NewRegistry()
	if err := ops.RegisterSubscription(reg, ops.SubscriptionDeps{Subscriptions: store, DB: seeded.DB, Bus: bus}); err != nil {
		t.Fatal(err)
	}
	sub := bus.Subscribe(16)
	defer sub.Close()
	owner := onlineOwnerCaller()

	gotJob := func(step string) {
		t.Helper()
		for _, ev := range sub.Drain() {
			if ev.Domain == event.DomainJob {
				return
			}
		}
		t.Fatalf("%s published no job-domain event", step)
	}

	res, err := reg.Invoke(ctx, owner, "subscription.create", mustMarshal(t, ops.SubscriptionCreateIn{
		Name: "Watch", Kind: "query", Query: "llm",
	}))
	if err != nil {
		t.Fatal(err)
	}
	gotJob("subscription.create")

	var created ops.SubscriptionWriteOut
	if err := json.Unmarshal(res.JSON, &created); err != nil {
		t.Fatal(err)
	}
	enabled := false
	rev := created.Subscription.Revision
	if _, err := reg.Invoke(ctx, owner, "subscription.update", mustMarshal(t, ops.SubscriptionUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &rev}, ID: created.Subscription.ID, Enabled: op.PatchValue(enabled),
	})); err != nil {
		t.Fatal(err)
	}
	gotJob("subscription.update")

	if _, err := reg.Invoke(ctx, owner, "subscription.delete", mustMarshal(t, ops.SubscriptionDeleteIn{ID: created.Subscription.ID})); err != nil {
		t.Fatal(err)
	}
	gotJob("subscription.delete")
}

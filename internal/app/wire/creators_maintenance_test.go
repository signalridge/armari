package wire_test

import (
	"context"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
)

// The background creator repair must publish a paper event naming the papers
// it changed, so open libraries refresh without a reopen. The bus classifies
// by paper ID, which keeps private papers' events away from remote callers.
func TestCreatorNormalizationPublishesPaperEvents(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	lib, err := library.New(db)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}
	p := &model.Paper{Status: model.StatusOK, Type: "article", Title: "Shouting", CitationKey: "SANH2019",
		Creators: []model.Creator{{Family: "SANH", Given: "Victor", Role: "author"}}}
	if err := lib.CreatePaper(ctx, p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	priv := &model.Paper{Status: model.StatusOK, Type: "article", Title: "Hidden", CitationKey: "LEE2020", Private: true,
		Creators: []model.Creator{{Family: "LEE", Given: "Ann", Role: "author"}}}
	if err := lib.CreatePaper(ctx, priv); err != nil {
		t.Fatalf("CreatePaper private: %v", err)
	}

	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	// Privacy classification applies on a library-scoped view of the bus.
	bus := event.NewBus(event.Options{}).Scoped("lib-test")
	sub := bus.Subscribe(16)
	defer sub.Close()
	c, err := wire.Open(ctx, db, wire.ContainerOptions{Device: devStore, LibraryDir: t.TempDir(), Events: bus})
	if err != nil {
		t.Fatalf("wire.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(ctx) })

	deadline := time.After(10 * time.Second)
	var gotPub, gotPriv bool
	for !(gotPub && gotPriv) {
		select {
		case env := <-sub.C():
			if env.Domain != event.DomainPaper || len(env.IDs) == 0 {
				continue
			}
			for _, id := range env.IDs {
				switch id {
				case p.ID:
					gotPub = !env.Private
				case priv.ID:
					gotPriv = env.Private
				}
			}
		case <-deadline:
			t.Fatalf("paper events: public named=%v, private kept local=%v", gotPub, gotPriv)
		}
	}
}

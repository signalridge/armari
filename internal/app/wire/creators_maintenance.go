package wire

import (
	"context"
	"log/slog"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/platform/event"
)

// startCreatorNormalization runs the one-shot stored-creator repair in the
// background so opening a large library never waits for it. It is a single
// write transaction with its meta marker (atomic, so a crash or cancellation
// leaves the marker unset and the next open retries); with the
// paper_creators(creator_id) index it takes well under a second at 10k papers.
func (c *Container) startCreatorNormalization(lib *library.Store) {
	ctx, cancel := context.WithCancel(context.Background())
	c.maintCancel = cancel
	c.maintDone = make(chan struct{})
	go func() {
		defer close(c.maintDone)
		res, err := lib.NormalizeStoredCreatorsOnce(ctx)
		if err == nil {
			c.publishCreatorsNormalized(res)
		}
		switch {
		case err != nil && ctx.Err() == nil:
			slog.Default().Warn("normalise stored creators failed", "error", err)
		case err == nil && res.Creators > 0:
			slog.Default().Info("normalised stored creators", "creators", res.Creators, "papers", res.Papers)
		}
	}()
}

// publishCreatorsNormalized tells open views that the repair renamed creators.
// Papers are named by ID so the bus keeps private papers' events local (M-R-09).
func (c *Container) publishCreatorsNormalized(res library.NormalizeStoredCreatorsResult) {
	if c.Events != nil && len(res.PaperIDs) > 0 {
		c.Events.Publish(event.DomainPaper, res.PaperIDs...)
	}
}

// stopCreatorNormalization cancels and waits for the background repair; it
// must run before the database closes.
func (c *Container) stopCreatorNormalization() {
	if c.maintCancel != nil {
		c.maintCancel()
		<-c.maintDone
		c.maintCancel = nil
	}
}

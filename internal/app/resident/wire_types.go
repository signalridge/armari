package resident

import (
	"context"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/store"
)

// app/resident is the only package allowed to import app/wire (the single
// composition root). These aliases expose the few wire types and helpers that
// Host users such as the desktop shell need, so they never import wire.

// Container is a library's wired service graph, owned by a Host.
type Container = wire.Container

// EventCallbacks receives UI-facing change notifications from library containers.
type EventCallbacks = wire.EventCallbacks

// JobsProgressEvent reports background job progress for one library.
type JobsProgressEvent = wire.JobsProgressEvent

// RuntimeOptions configures the per-library background runtime.
type RuntimeOptions = wire.RuntimeOptions

// SecretServiceName is the OS keychain service name for armari secrets.
const SecretServiceName = wire.SecretServiceName

// LibraryLinkMode returns the library's configured default attachment link mode.
func LibraryLinkMode(ctx context.Context, db *store.DB) (string, error) {
	return wire.LibraryLinkMode(ctx, db)
}

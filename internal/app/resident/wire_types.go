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

// OfflineRebuildOptions configures an offline parallel paper-level index rebuild.
type OfflineRebuildOptions = wire.OfflineRebuildOptions

// OfflineRebuildProgress reports incremental progress during RunOfflineRebuild.
type OfflineRebuildProgress = wire.OfflineRebuildProgress

// OfflineRebuildReport summarizes the outcome of RunOfflineRebuild.
type OfflineRebuildReport = wire.OfflineRebuildReport

// DefaultOfflineRebuildWorkers returns the conservative default PDFium worker count.
func DefaultOfflineRebuildWorkers() int {
	return wire.DefaultOfflineRebuildWorkers()
}

// RunOfflineRebuild executes an offline parallel index rebuild directly on SQLite.
func RunOfflineRebuild(ctx context.Context, opts OfflineRebuildOptions) (OfflineRebuildReport, error) {
	return wire.RunOfflineRebuild(ctx, opts)
}

// OrganizedSyncOptions configures syncing a pre-organized CSV manifest into attachments.
type OrganizedSyncOptions = wire.OrganizedSyncOptions

// OrganizedSyncReport summarizes the outcome of RunOrganizedCSVSync.
type OrganizedSyncReport = wire.OrganizedSyncReport

// RunOrganizedCSVSync syncs a pre-organized CSV manifest into attachments.
func RunOrganizedCSVSync(ctx context.Context, opts OrganizedSyncOptions) (OrganizedSyncReport, error) {
	return wire.RunOrganizedCSVSync(ctx, opts)
}

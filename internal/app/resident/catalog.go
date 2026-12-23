package resident

import (
	"context"
	"strings"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
)

// hostLibraryCatalog adapts a Host to ops.LibraryCatalog so library.list can
// report every bound library, including ones the host could not open.
type hostLibraryCatalog struct{ h *Host }

// Libraries lists every bound library with availability and paper counts. A
// binding the host has not tried to open yet (bound after startup) is opened
// on demand; one already known to be unavailable is not retried.
func (c hostLibraryCatalog) Libraries(ctx context.Context, includePrivate bool) ([]ops.LibraryEntry, error) {
	bindings, err := c.h.Bindings(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ops.LibraryEntry, 0, len(bindings))
	for _, b := range bindings {
		if c.h.isDeleting(b.ID) {
			continue
		}
		e := ops.LibraryEntry{
			ID:            b.ID,
			Name:          b.Name,
			AttachmentDir: b.AttachmentDir,
			PaperCount:    -1,
		}
		if c.h.isUpgrading(b.ID) {
			e.Upgrading, e.Reason = true, upgradingReason
			out = append(out, e)
			continue
		}
		// Known-unavailable libraries are reported from the host's cache so a
		// listing never re-attempts a slow or hung open while holding the host
		// lock; switching to one retries the open.
		lib, skipReason, known := c.h.cachedLibraryState(b.ID)
		if known && lib == nil {
			e.Reason = skipReason
			out = append(out, e)
			continue
		}
		if lib == nil {
			var rerr error
			if lib, rerr = c.h.Resolve(ctx, b.ID); rerr != nil {
				e.Reason = unavailableReason(rerr)
				out = append(out, e)
				continue
			}
		}
		e.Available = true
		if dir := c.h.libraryDirFor(ctx, lib); dir != "" {
			e.AttachmentDir = dir
		}
		if n, ok := countPapers(ctx, lib, includePrivate); ok {
			e.PaperCount = n
		}
		out = append(out, e)
	}
	return out, nil
}

// unavailableReason extracts the human-readable cause from a Resolve error.
func unavailableReason(err error) string {
	if coded, ok := errs.As(err); ok {
		return strings.TrimSpace(coded.Message)
	}
	return strings.TrimSpace(err.Error())
}

func countPapers(ctx context.Context, lib *Library, includePrivate bool) (int64, bool) {
	if lib == nil || lib.DB == nil || lib.DB.Reader() == nil {
		return 0, false
	}
	q := `SELECT COUNT(*) FROM papers WHERE deleted_at IS NULL`
	if !includePrivate {
		q += ` AND private = 0`
	}
	var n int64
	if err := lib.DB.Reader().QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, false
	}
	return n, true
}

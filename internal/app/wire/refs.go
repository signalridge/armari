package wire

import (
	"context"
	"database/sql"

	"github.com/signalridge/armari/internal/domain/library"
)

// RefMatchStats aliases library.RefMatchStats for callers of Container.RematchRefs.
type RefMatchStats = library.RefMatchStats

// RematchRefs re-evaluates matched_paper_id across all stored refs against the
// current set of active library papers (using DOI, arXiv ID, and normalized
// title + year, leaving ambiguous matches unlinked).
func (c *Container) RematchRefs(ctx context.Context) (RefMatchStats, error) {
	stats, diffs, err := c.pipelineDeps().ComputeRefRematchDiffs(ctx)
	if err != nil || len(diffs) == 0 {
		return stats, err
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return library.ApplyRefDiffsTx(ctx, tx, diffs)
	}); err != nil {
		return RefMatchStats{}, err
	}
	return stats, nil
}

package pipeline

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/scrape"
)

func (d Deps) refRematchOptions() library.RematchOptions {
	return library.RematchOptions{
		NormalizeTitle: scrape.NormalizeTitle,
		OnAmbiguous: func(paperID string, ordinal int, title, reason string, candCount int) {
			d.logger().Warn("reference match ambiguous; leaving unlinked",
				"paper_id", paperID,
				"ordinal", ordinal,
				"reason", reason,
				"title", title,
				"candidate_count", candCount,
			)
		},
	}
}

// saveParsedRefsTx stores refs for paperID, replacing the paper's old ones. refsRaw
// marks refs that are only raw citation strings (PaddleOCR): they never replace
// refs another parser already gave titles, authors or years to.
func (d Deps) saveParsedRefsTx(ctx context.Context, tx *sql.Tx, paperID string, refs []parse.RefEntry, refsRaw bool) error {
	if refsRaw {
		var structured bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM refs WHERE paper_id = ? AND (COALESCE(title, '') <> '' OR COALESCE(authors, '') <> ''))`, paperID).Scan(&structured); err != nil {
			return fmt.Errorf("check structured refs: %w", err)
		}
		if structured {
			return nil
		}
	}
	converted := make([]library.ParsedRef, len(refs))
	for i, r := range refs {
		converted[i] = library.ParsedRef{
			Ordinal: r.Ordinal,
			Raw:     r.Raw,
			Title:   r.Title,
			Authors: r.Authors,
			Year:    r.Year,
			DOI:     r.DOI,
		}
	}
	return library.SaveParsedRefsTx(ctx, tx, paperID, converted, d.refRematchOptions())
}

// ComputeRefRematchDiffs computes, without writing, how every stored reference
// would re-link against the current library papers.
func (d Deps) ComputeRefRematchDiffs(ctx context.Context) (library.RefMatchStats, []library.RefDiffUpdate, error) {
	if d.DB == nil {
		return library.RefMatchStats{}, nil, nil
	}
	return library.ComputeRefRematchDiffsQuery(ctx, d.DB.Reader(), d.refRematchOptions())
}

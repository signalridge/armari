package ops

import (
	"context"
	"database/sql"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
)

// ReferenceDeps configures reference.* operation dependencies.
type ReferenceDeps struct {
	CommonDeps
	NormalizeTitle func(string) string
}

// ReferenceView represents a parsed citation reference with caller-filtered
// matched_paper_id.
type ReferenceView struct {
	ID             string `json:"id"`
	PaperID        string `json:"paperId"`
	Ordinal        int    `json:"ordinal"`
	Raw            string `json:"raw"`
	Title          string `json:"title,omitzero"`
	Authors        string `json:"authors,omitzero"`
	Year           *int   `json:"year,omitzero"`
	DOI            string `json:"doi,omitzero"`
	MatchedPaperID string `json:"matchedPaperId,omitzero"`
}

// ReferenceListIn lists paginated parsed bibliography references for a visible paper.
type ReferenceListIn struct {
	Selector op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
	Page     op.Page     `json:"page,omitzero" jsonschema:"Keyset pagination parameters"`
	Budget   op.Budget   `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// ReferenceRematchIn triggers asynchronous reference-to-library matching across all stored refs.
type ReferenceRematchIn struct {
	WriteOpts
}

// ReferenceRematchOut reports the queued rematch_refs background job.
type ReferenceRematchOut struct {
	Queued    bool       `json:"queued"`
	QueuedJob *model.Job `json:"queuedJob,omitzero"`
}

// RegisterReference registers reference.* operations on r.
func RegisterReference(r *op.Registry, deps ReferenceDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "reference.list",
		Description: "List paginated parsed bibliography references for a visible paper, masking invisible matched papers.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "list_references",
		Effect:  op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in ReferenceListIn) (op.PageResult[ReferenceView], error) {
		return handleReferenceList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "reference.rematch",
		Description: "Queue a background rematch_refs job to re-evaluate matched_paper_id links across all stored references (B-10).",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ReferenceRematchIn) (ReferenceRematchOut, error) {
		return handleReferenceRematch(ctx, deps, caller, in)
	})
}

func handleReferenceList(ctx context.Context, deps ReferenceDeps, caller op.Caller, in ReferenceListIn) (op.PageResult[ReferenceView], error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return op.PageResult[ReferenceView]{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return op.PageResult[ReferenceView]{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return op.PageResult[ReferenceView]{}, err
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (op.PageResult[ReferenceView], error) {
		paperID, err := resolveVisiblePaperSelectorInput(ctx, tx, in.Selector, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return op.PageResult[ReferenceView]{}, err
		}

		fp, err := op.CanonicalHash(struct {
			LibraryID    string `json:"libraryId"`
			PaperID      string `json:"paperId"`
			AllowPrivate bool   `json:"allowPrivate"`
		}{
			LibraryID:    caller.LibraryID,
			PaperID:      paperID,
			AllowPrivate: caller.CanSeePrivate(),
		})
		if err != nil {
			return op.PageResult[ReferenceView]{}, errs.Wrap(errs.CodeInternal, "fingerprint reference list", err)
		}

		const sortKey = "ordinalAsc"
		var cur op.Cursor
		hasCursor := in.Page.Cursor != ""
		if hasCursor {
			cur, err = op.DecodeCursor(in.Page.Cursor, "reference.list", fp, sortKey)
			if err != nil {
				return op.PageResult[ReferenceView]{}, err
			}
		}

		var total int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM refs WHERE paper_id = ?`, paperID).Scan(&total); err != nil {
			return op.PageResult[ReferenceView]{}, errs.Wrap(errs.CodeInternal, "count references", err)
		}

		whereParts := []string{`r.paper_id = ?`}
		args := []any{paperID}
		if hasCursor {
			if len(cur.Values) != 2 {
				return op.PageResult[ReferenceView]{}, errs.New(errs.CodeInvalidArgument, "invalid reference cursor")
			}
			ord, ok0 := asInt64(cur.Values[0])
			rid, ok1 := cur.Values[1].(string)
			if !ok0 || !ok1 {
				return op.PageResult[ReferenceView]{}, errs.New(errs.CodeInvalidArgument, "invalid reference cursor types")
			}
			whereParts = append(whereParts, `(r.ordinal > ? OR (r.ordinal = ? AND r.id > ?))`)
			args = append(args, ord, ord, rid)
		}
		args = append(args, limit+1)

		// SQL JOIN masks private or trashed matched papers atomically within the read tx.
		privClause := ""
		if !caller.CanSeePrivate() {
			privClause = " AND m.private = 0"
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT r.id, r.paper_id, r.ordinal, r.raw, r.title, r.authors, r.year, r.doi,
			       CASE WHEN m.id IS NOT NULL AND m.deleted_at IS NULL`+privClause+` THEN r.matched_paper_id ELSE NULL END
			FROM refs r
			LEFT JOIN papers m ON m.id = r.matched_paper_id
			WHERE `+strings.Join(whereParts, " AND ")+`
			ORDER BY r.ordinal ASC, r.id ASC
			LIMIT ?
		`, args...)
		if err != nil {
			return op.PageResult[ReferenceView]{}, errs.Wrap(errs.CodeInternal, "list references", err)
		}
		defer rows.Close()

		refs := []ReferenceView{}
		for rows.Next() {
			var rv ReferenceView
			var title, authors, doi, matched sql.NullString
			var year sql.NullInt64
			if err := rows.Scan(&rv.ID, &rv.PaperID, &rv.Ordinal, &rv.Raw, &title, &authors, &year, &doi, &matched); err != nil {
				return op.PageResult[ReferenceView]{}, errs.Wrap(errs.CodeInternal, "scan reference", err)
			}
			rv.Title = title.String
			rv.Authors = authors.String
			rv.DOI = doi.String
			rv.MatchedPaperID = matched.String
			if year.Valid {
				y := int(year.Int64)
				rv.Year = &y
			}
			refs = append(refs, rv)
		}
		if err := rows.Err(); err != nil {
			return op.PageResult[ReferenceView]{}, errs.Wrap(errs.CodeInternal, "iterate references", err)
		}

		hasMore := len(refs) > limit
		if hasMore {
			refs = refs[:limit]
		}

		buildPage := func(prefix []ReferenceView, truncatedByBudget bool) (op.PageResult[ReferenceView], error) {
			if prefix == nil {
				prefix = []ReferenceView{}
			}
			t := total
			res := op.PageResult[ReferenceView]{
				Data:  prefix,
				Total: &t,
			}
			if truncatedByBudget {
				res.Warnings = append(res.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
			}
			if (hasMore || truncatedByBudget) && len(prefix) > 0 {
				last := prefix[len(prefix)-1]
				nextCur, err := op.EncodeCursor(op.Cursor{
					Op:          "reference.list",
					Fingerprint: fp,
					Sort:        sortKey,
					Values:      []any{last.Ordinal, last.ID},
				})
				if err != nil {
					return op.PageResult[ReferenceView]{}, err
				}
				res.NextCursor = nextCur
			}
			return res, nil
		}

		if in.Budget.MaxBytes > 0 {
			packed, encoded, truncated, err := op.PackWithinBudget(refs, in.Budget.MaxBytes, func(prefix []ReferenceView, trunc bool) (any, error) {
				return buildPage(prefix, trunc)
			})
			if err != nil {
				return op.PageResult[ReferenceView]{}, err
			}
			out, err := buildPage(packed, truncated)
			if err != nil {
				return op.PageResult[ReferenceView]{}, err
			}
			return out.WithEncodedBytes(encoded), nil
		}
		return buildPage(refs, false)
	})
}

func handleReferenceRematch(ctx context.Context, deps ReferenceDeps, caller op.Caller, in ReferenceRematchIn) (ReferenceRematchOut, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "reference.rematch", in.RequestID, hashIn,
		func(tx *sql.Tx) (model.Job, error) {
			return deps.enqueueRematchRefsTxJob(ctx, tx)
		},
		func(_ context.Context, job model.Job, replayed bool) (ReferenceRematchOut, error) {
			if !replayed && job.ID != "" {
				deps.publishJob(job.ID)
			}
			jCopy := job
			return ReferenceRematchOut{
				Queued:    job.ID != "",
				QueuedJob: &jCopy,
			}, nil
		},
	)
}

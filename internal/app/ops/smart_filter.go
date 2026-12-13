package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/platform/errs"
)

// SmartFilterDeps configures smart-filter.* operation dependencies.
type SmartFilterDeps struct {
	CommonDeps
}

// SmartFilterView describes a saved search query with optional parent and revision.
type SmartFilterView struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId,omitzero"`
	Name     string `json:"name"`
	Query    string `json:"query"`
	Revision int64  `json:"revision"`
}

// SmartFilterListIn lists all saved smart filters.
type SmartFilterListIn struct{}

// SmartFilterListOut lists all smart filters ordered by name.
type SmartFilterListOut struct {
	Items []SmartFilterView `json:"items"`
}

// SmartFilterGetIn fetches a smart filter by ID.
type SmartFilterGetIn struct {
	ID string `json:"id" jsonschema:"Smart filter ID"`
}

// SmartFilterCreateIn creates a validated smart filter, optionally under parentId.
type SmartFilterCreateIn struct {
	WriteOpts
	ParentID string `json:"parentId,omitzero" jsonschema:"Optional parent smart filter ID"`
	Name     string `json:"name" jsonschema:"Smart filter display name"`
	Query    string `json:"query" jsonschema:"Library query string"`
}

// SmartFilterUpdateIn updates an existing smart filter using optimistic locking and
// JSON Merge Patch semantics (M-I-16, M-I-17).
type SmartFilterUpdateIn struct {
	op.WriteMeta
	ID       string                `json:"id" jsonschema:"Smart filter ID"`
	Name     op.PatchField[string] `json:"name,omitzero" jsonschema:"New display name"`
	Query    op.PatchField[string] `json:"query,omitzero" jsonschema:"New validated library query string"`
	ParentID op.PatchField[string] `json:"parentId,omitzero" jsonschema:"New parent smart filter ID (null or empty moves to root)"`
}

// SmartFilterMoveIn reparents a smart filter while preventing hierarchy cycles.
type SmartFilterMoveIn struct {
	op.WriteMeta
	PlanToken string `json:"planToken,omitzero" jsonschema:"Plan fingerprint returned by dryRun to verify target state before committing"`
	ID        string `json:"id" jsonschema:"Smart filter ID"`
	ParentID  string `json:"parentId,omitzero" jsonschema:"Target parent smart filter ID (empty moves to root)"`
}

// SmartFilterMoveOut summarizes moving a smart filter or its dry-run preview (spec.md §6.3, M-I-12, M-I-19).
type SmartFilterMoveOut struct {
	SmartFilter   SmartFilterView   `json:"smartFilter"`
	DryRun        bool              `json:"dryRun,omitzero"`
	PlanToken     string            `json:"planToken,omitzero"`
	BeforeCount   int               `json:"beforeCount"`
	AfterCount    int               `json:"afterCount"`
	BeforeQueries []string          `json:"beforeQueries,omitzero"`
	AfterQueries  []string          `json:"afterQueries,omitzero"`
	Changes       []op.DryRunChange `json:"changes,omitzero"`
}

// SmartFilterDeleteIn deletes a smart filter by ID.
type SmartFilterDeleteIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"Smart filter ID"`
}

// SmartFilterDeleteOut summarizes smart filter deletion or dry-run preview.
type SmartFilterDeleteOut struct {
	Deleted   bool              `json:"deleted"`
	DryRun    bool              `json:"dryRun,omitzero"`
	PlanToken string            `json:"planToken,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterSmartFilter registers smart-filter.* operations on r.
func RegisterSmartFilter(r *op.Registry, deps SmartFilterDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "smart-filter.list",
		Description: "List all saved smart filters ordered by name.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, _ op.Caller, _ SmartFilterListIn) (SmartFilterListOut, error) {
		return handleSmartFilterList(ctx, deps)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "smart-filter.get",
		Description: "Get a saved smart filter by ID.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, _ op.Caller, in SmartFilterGetIn) (SmartFilterView, error) {
		return handleSmartFilterGet(ctx, deps, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "smart-filter.create",
		Description: "Validate a library query and save it as a smart filter.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in SmartFilterCreateIn) (SmartFilterView, error) {
		return handleSmartFilterCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "smart-filter.update",
		Description: "Validate query syntax and update an existing smart filter.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in SmartFilterUpdateIn) (SmartFilterView, error) {
		return handleSmartFilterUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "smart-filter.move",
		Description: "Move a smart filter under another parent filter (or root), preventing cycles.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in SmartFilterMoveIn) (SmartFilterMoveOut, error) {
		return handleSmartFilterMove(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "smart-filter.delete",
		Description: "Delete a saved smart filter by ID.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		Destructive:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in SmartFilterDeleteIn) (SmartFilterDeleteOut, error) {
		return handleSmartFilterDelete(ctx, deps, caller, in)
	})
}

func getSmartFilterInQuery(ctx context.Context, q rowQueryer, id string) (SmartFilterView, error) {
	if strings.TrimSpace(id) == "" {
		return SmartFilterView{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}
	rec, err := library.GetSmartFilterRecordQuery(ctx, q, id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return SmartFilterView{}, errs.New(errs.CodeNotFound, "smart filter not found")
		}
		return SmartFilterView{}, mapDomainError(err)
	}
	return SmartFilterView{
		ID:       rec.SmartFilter.ID,
		ParentID: rec.ParentID,
		Name:     rec.SmartFilter.Name,
		Query:    rec.SmartFilter.Query,
		Revision: rec.Revision,
	}, nil
}

func handleSmartFilterList(ctx context.Context, deps SmartFilterDeps) (SmartFilterListOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return SmartFilterListOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (SmartFilterListOut, error) {
		recs, err := library.ListSmartFilterRecordsQuery(ctx, tx)
		if err != nil {
			return SmartFilterListOut{}, mapDomainError(err)
		}
		items := make([]SmartFilterView, 0, len(recs))
		for _, rec := range recs {
			items = append(items, SmartFilterView{
				ID:       rec.SmartFilter.ID,
				ParentID: rec.ParentID,
				Name:     rec.SmartFilter.Name,
				Query:    rec.SmartFilter.Query,
				Revision: rec.Revision,
			})
		}
		return SmartFilterListOut{Items: items}, nil
	})
}

func handleSmartFilterGet(ctx context.Context, deps SmartFilterDeps, in SmartFilterGetIn) (SmartFilterView, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return SmartFilterView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (SmartFilterView, error) {
		return getSmartFilterInQuery(ctx, tx, in.ID)
	})
}

func handleSmartFilterCreate(ctx context.Context, deps SmartFilterDeps, caller op.Caller, in SmartFilterCreateIn) (SmartFilterView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "smart-filter.create", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			created, err := library.CreateSmartFilterWithParentTx(ctx, tx, in.ParentID, in.Name, in.Query)
			if err != nil {
				return "", mapDomainError(err)
			}
			return created.SmartFilter.ID, nil
		},
		func(ctx context.Context, id string, _ bool) (SmartFilterView, error) {
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (SmartFilterView, error) {
				return getSmartFilterInQuery(ctx, tx, id)
			})
		},
	)
}

func handleSmartFilterUpdate(ctx context.Context, deps SmartFilterDeps, caller op.Caller, in SmartFilterUpdateIn) (SmartFilterView, error) {
	if strings.TrimSpace(in.ID) == "" {
		return SmartFilterView{}, errs.New(errs.CodeInvalidArgument, "id is required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.Name.Set && in.Name.Clear {
		return SmartFilterView{}, errs.New(errs.CodeInvalidArgument, "smart filter name cannot be null").WithCommitState(errs.CommitNotCommitted)
	}
	if in.Query.Set && in.Query.Clear {
		return SmartFilterView{}, errs.New(errs.CodeInvalidArgument, "smart filter query cannot be null").WithCommitState(errs.CommitNotCommitted)
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "smart-filter.update", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			var namePtr *string
			if in.Name.Set {
				v := in.Name.Value
				namePtr = &v
			}
			var queryPtr *string
			if in.Query.Set {
				v := in.Query.Value
				queryPtr = &v
			}
			var parentPtr *string
			clearParent := false
			if in.ParentID.Set {
				if in.ParentID.Clear || strings.TrimSpace(in.ParentID.Value) == "" {
					clearParent = true
				} else {
					v := in.ParentID.Value
					parentPtr = &v
				}
			}
			updated, err := library.PatchSmartFilterTx(ctx, tx, in.ID, in.ExpectedRevision, namePtr, queryPtr, parentPtr, clearParent)
			if err != nil {
				return "", mapDomainError(err)
			}
			return updated.SmartFilter.ID, nil
		},
		func(ctx context.Context, id string, _ bool) (SmartFilterView, error) {
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (SmartFilterView, error) {
				return getSmartFilterInQuery(ctx, tx, id)
			})
		},
	)
}

func smartFilterRecordToView(rec library.SmartFilterRecord) SmartFilterView {
	return SmartFilterView{
		ID:       rec.SmartFilter.ID,
		ParentID: rec.ParentID,
		Name:     rec.SmartFilter.Name,
		Query:    rec.SmartFilter.Query,
		Revision: rec.Revision,
	}
}

func resolveSmartFilterMoveQueriesTx(ctx context.Context, q rowQueryer, rec library.SmartFilterRecord, targetParentID string) (beforeQueries, afterQueries []string, err error) {
	beforeQueries, err = library.ResolveSmartFilterChainQueriesTx(ctx, q, rec.SmartFilter.ID)
	if err != nil {
		return nil, nil, mapDomainError(err)
	}
	if targetParentID != "" {
		parentChain, err := library.ResolveSmartFilterChainQueriesTx(ctx, q, targetParentID)
		if err != nil {
			return nil, nil, mapDomainError(err)
		}
		afterQueries = append(parentChain, rec.SmartFilter.Query)
	} else {
		afterQueries = []string{rec.SmartFilter.Query}
	}
	return beforeQueries, afterQueries, nil
}

func countVisiblePapersForQueriesTx(ctx context.Context, q rowQueryer, allowPrivate bool, queries []string) (int, error) {
	compiled, err := compilePaperScopeWithExtraQueries(op.Scope{All: true}, queries, false, allowPrivate, false, false)
	if err != nil {
		return 0, err
	}
	if compiled.forceEmpty {
		return 0, nil
	}
	sqlStr := compiled.cteSQL + `SELECT COUNT(*) FROM papers ` + compiled.joinSQL + ` WHERE ` + strings.Join(compiled.whereParts, ` AND `)
	var count int
	if err := q.QueryRowContext(ctx, sqlStr, compiled.args...).Scan(&count); err != nil {
		return 0, errs.Wrap(errs.CodeInternal, "count papers for smart filter", err)
	}
	return count, nil
}

type smartFilterMoveCommitState struct {
	ID            string   `json:"id"`
	BeforeCount   int      `json:"beforeCount"`
	BeforeQueries []string `json:"beforeQueries,omitzero"`
	AfterQueries  []string `json:"afterQueries,omitzero"`
}

func handleSmartFilterMove(ctx context.Context, deps SmartFilterDeps, caller op.Caller, in SmartFilterMoveIn) (SmartFilterMoveOut, error) {
	if strings.TrimSpace(in.ID) == "" {
		return SmartFilterMoveOut{}, errs.New(errs.CodeInvalidArgument, "id is required").WithCommitState(errs.CommitNotCommitted)
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return SmartFilterMoveOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	targetParent := strings.TrimSpace(in.ParentID)
	buildMovePlan := func(rec library.SmartFilterRecord, afterQueries []string) any {
		return struct {
			ID           string   `json:"id"`
			Revision     int64    `json:"revision"`
			ParentID     string   `json:"parentId"`
			AfterQueries []string `json:"afterQueries"`
		}{ID: rec.SmartFilter.ID, Revision: rec.Revision, ParentID: targetParent, AfterQueries: afterQueries}
	}

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (SmartFilterMoveOut, error) {
			rec, err := library.ValidateSmartFilterMoveQuery(ctx, tx, in.ID, targetParent, in.ExpectedRevision)
			if err != nil {
				return SmartFilterMoveOut{}, mapDomainError(err)
			}
			beforeQueries, afterQueries, err := resolveSmartFilterMoveQueriesTx(ctx, tx, rec, targetParent)
			if err != nil {
				return SmartFilterMoveOut{}, err
			}
			beforeCount, err := countVisiblePapersForQueriesTx(ctx, tx, caller.CanSeePrivate(), beforeQueries)
			if err != nil {
				return SmartFilterMoveOut{}, err
			}
			afterCount, err := countVisiblePapersForQueriesTx(ctx, tx, caller.CanSeePrivate(), afterQueries)
			if err != nil {
				return SmartFilterMoveOut{}, err
			}
			token, err := computePlanToken("smart-filter.move", buildMovePlan(rec, afterQueries))
			if err != nil {
				return SmartFilterMoveOut{}, err
			}
			preview := smartFilterRecordToView(rec)
			preview.ParentID = targetParent
			return SmartFilterMoveOut{
				SmartFilter:   preview,
				DryRun:        true,
				PlanToken:     token,
				BeforeCount:   beforeCount,
				AfterCount:    afterCount,
				BeforeQueries: beforeQueries,
				AfterQueries:  afterQueries,
				Changes: []op.DryRunChange{{
					Kind:   "moveSmartFilter",
					Target: rec.SmartFilter.ID,
					Detail: fmt.Sprintf("parentId=%s matchCount=%d->%d", targetParent, beforeCount, afterCount),
				}},
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "smart-filter.move", in.RequestID, hashIn,
		func(tx *sql.Tx) (smartFilterMoveCommitState, error) {
			rec, err := library.ValidateSmartFilterMoveQuery(ctx, tx, in.ID, targetParent, in.ExpectedRevision)
			if err != nil {
				return smartFilterMoveCommitState{}, mapDomainError(err)
			}
			beforeQueries, afterQueries, err := resolveSmartFilterMoveQueriesTx(ctx, tx, rec, targetParent)
			if err != nil {
				return smartFilterMoveCommitState{}, err
			}
			if err := verifyPlanToken("smart-filter.move", in.PlanToken, buildMovePlan(rec, afterQueries)); err != nil {
				return smartFilterMoveCommitState{}, err
			}
			beforeCount, err := countVisiblePapersForQueriesTx(ctx, tx, caller.CanSeePrivate(), beforeQueries)
			if err != nil {
				return smartFilterMoveCommitState{}, err
			}
			moved, err := library.MoveSmartFilterTx(ctx, tx, in.ID, targetParent, in.ExpectedRevision)
			if err != nil {
				return smartFilterMoveCommitState{}, mapDomainError(err)
			}
			return smartFilterMoveCommitState{
				ID:            moved.SmartFilter.ID,
				BeforeCount:   beforeCount,
				BeforeQueries: beforeQueries,
				AfterQueries:  afterQueries,
			}, nil
		},
		func(ctx context.Context, st smartFilterMoveCommitState, _ bool) (SmartFilterMoveOut, error) {
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (SmartFilterMoveOut, error) {
				sf, err := getSmartFilterInQuery(ctx, tx, st.ID)
				if err != nil {
					return SmartFilterMoveOut{}, err
				}
				afterQueries := st.AfterQueries
				if len(afterQueries) == 0 {
					afterQueries, err = library.ResolveSmartFilterChainQueriesTx(ctx, tx, st.ID)
					if err != nil {
						return SmartFilterMoveOut{}, mapDomainError(err)
					}
				}
				afterCount, err := countVisiblePapersForQueriesTx(ctx, tx, caller.CanSeePrivate(), afterQueries)
				if err != nil {
					return SmartFilterMoveOut{}, err
				}
				return SmartFilterMoveOut{
					SmartFilter:   sf,
					BeforeCount:   st.BeforeCount,
					AfterCount:    afterCount,
					BeforeQueries: st.BeforeQueries,
					AfterQueries:  afterQueries,
				}, nil
			})
		},
	)
}

func handleSmartFilterDelete(ctx context.Context, deps SmartFilterDeps, caller op.Caller, in SmartFilterDeleteIn) (SmartFilterDeleteOut, error) {
	if strings.TrimSpace(in.ID) == "" {
		return SmartFilterDeleteOut{}, errs.New(errs.CodeInvalidArgument, "id is required").WithCommitState(errs.CommitNotCommitted)
	}
	buildDeletePlan := func(sf SmartFilterView) any {
		return struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		}{ID: sf.ID, Revision: sf.Revision}
	}
	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (SmartFilterDeleteOut, error) {
			sf, err := getSmartFilterInQuery(ctx, tx, in.ID)
			if err != nil {
				return SmartFilterDeleteOut{}, err
			}
			token, err := computePlanToken("smart-filter.delete", buildDeletePlan(sf))
			if err != nil {
				return SmartFilterDeleteOut{}, err
			}
			return SmartFilterDeleteOut{
				Deleted:   false,
				DryRun:    true,
				PlanToken: token,
				Changes:   []op.DryRunChange{{Kind: "deleteSmartFilter", Target: sf.ID, Detail: sf.Name}},
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "smart-filter.delete", in.RequestID, hashIn,
		func(tx *sql.Tx) (bool, error) {
			sf, err := getSmartFilterInQuery(ctx, tx, in.ID)
			if err != nil {
				return false, err
			}
			if err := verifyPlanToken("smart-filter.delete", in.PlanToken, buildDeletePlan(sf)); err != nil {
				return false, err
			}
			if err := library.DeleteSmartFilterTx(ctx, tx, in.ID); err != nil {
				return false, mapDomainError(err)
			}
			return true, nil
		},
		func(_ context.Context, deleted bool, _ bool) (SmartFilterDeleteOut, error) {
			return SmartFilterDeleteOut{Deleted: deleted}, nil
		},
	)
}

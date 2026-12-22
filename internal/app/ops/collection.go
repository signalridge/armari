package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

// CollectionDeps configures collection.* and collection-bib.* operation dependencies.
type CollectionDeps struct {
	CommonDeps
	BibStore CollectionBibStore
}

// CollectionView describes a collection folder with caller-visible active paper count and revision.
type CollectionView struct {
	ID             string `json:"id"`
	ParentID       string `json:"parentId,omitzero"`
	Name           string `json:"name"`
	Position       int    `json:"position"`
	DefaultPrivate bool   `json:"defaultPrivate,omitzero"`
	Count          int    `json:"count"`
	Revision       int64  `json:"revision"`
}

// CollectionListIn is the typed input for collection.list.
type CollectionListIn struct{}

// CollectionListOut lists all collections ordered by position and name.
type CollectionListOut struct {
	Collections []CollectionView `json:"collections"`
}

// CollectionGetIn fetches a single collection by ID.
type CollectionGetIn struct {
	ID string `json:"id" jsonschema:"Collection ID"`
}

// CollectionCreateIn creates a collection optionally nested under parentId.
type CollectionCreateIn struct {
	WriteOpts
	ParentID       string `json:"parentId,omitzero" jsonschema:"Optional parent collection ID"`
	Name           string `json:"name" jsonschema:"Collection name"`
	Position       int    `json:"position,omitzero" jsonschema:"Sort position within parent"`
	DefaultPrivate bool   `json:"defaultPrivate,omitzero" jsonschema:"Automatically mark papers imported into this folder private"`
}

// CollectionUpdateIn updates a collection's name, position, or defaultPrivate using
// optimistic locking and JSON Merge Patch semantics (M-I-16, M-I-17).
type CollectionUpdateIn struct {
	op.WriteMeta
	ID             string                `json:"id" jsonschema:"Collection ID"`
	Name           op.PatchField[string] `json:"name,omitzero" jsonschema:"New collection name"`
	Position       op.PatchField[int]    `json:"position,omitzero" jsonschema:"New sort position"`
	DefaultPrivate op.PatchField[bool]   `json:"defaultPrivate,omitzero" jsonschema:"Automatically mark papers imported into this folder private"`
}

// CollectionMoveIn reparents a collection while preventing cycles.
type CollectionMoveIn struct {
	op.WriteMeta
	ID       string `json:"id" jsonschema:"Collection ID to move"`
	ParentID string `json:"parentId,omitzero" jsonschema:"Target parent collection ID (empty moves to root)"`
	Position int    `json:"position,omitzero" jsonschema:"Target sort position"`
}

// CollectionDeleteIn deletes a collection and its nested subtree.
type CollectionDeleteIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"Collection ID"`
}

// CollectionDeleteOut reports deletion or dry-run preview.
type CollectionDeleteOut struct {
	Deleted   bool              `json:"deleted"`
	DryRun    bool              `json:"dryRun,omitzero"`
	PlanToken string            `json:"planToken,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// CollectionMembershipIn adds or removes scoped papers from a collection.
type CollectionMembershipIn struct {
	WriteOpts
	CollectionID string   `json:"collectionId" jsonschema:"Target collection ID"`
	Scope        op.Scope `json:"scope" jsonschema:"Non-empty visible paper scope"`
}

// CollectionMembershipOut reports the affected count or dry-run preview.
type CollectionMembershipOut struct {
	AffectedPapers int               `json:"affectedPapers"`
	DryRun         bool              `json:"dryRun,omitzero"`
	PlanToken      string            `json:"planToken,omitzero"`
	Changes        []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterCollection registers collection.* operations on r.
func RegisterCollection(r *op.Registry, deps CollectionDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "collection.list",
		Description: "List all collections ordered by position and name with visible active paper counts.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "list_collections",
		Effect:  op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in CollectionListIn) (CollectionListOut, error) {
		return handleCollectionList(ctx, deps, caller)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "collection.get",
		Description: "Get a collection by ID with its visible active paper count.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in CollectionGetIn) (CollectionView, error) {
		return handleCollectionGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "collection.create",
		Description: "Create a new collection optionally nested under a parent collection.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CollectionCreateIn) (CollectionView, error) {
		return handleCollectionCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "collection.update",
		Description: "Rename or reposition a collection.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CollectionUpdateIn) (CollectionView, error) {
		return handleCollectionUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "collection.move",
		Description: "Move a collection under another parent collection (rejecting cycles).",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CollectionMoveIn) (CollectionView, error) {
		return handleCollectionMove(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "collection.delete",
		Description: "Delete a collection and its descendant subcollections.",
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
	}, func(ctx context.Context, caller op.Caller, in CollectionDeleteIn) (CollectionDeleteOut, error) {
		return handleCollectionDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "collection.add",
		Description: "Add visible papers matching scope to a collection.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "add_to_collection",
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CollectionMembershipIn) (CollectionMembershipOut, error) {
		return handleCollectionAdd(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "collection.remove",
		Description: "Remove visible papers matching scope from a collection.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "remove_from_collection",
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CollectionMembershipIn) (CollectionMembershipOut, error) {
		return handleCollectionRemove(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return registerCollectionBib(r, deps)
}

func collectionVisibilityJoin(allowPrivate bool) string {
	if allowPrivate {
		return `LEFT JOIN papers p ON p.id = cp.paper_id AND p.deleted_at IS NULL`
	}
	return `LEFT JOIN papers p ON p.id = cp.paper_id AND p.deleted_at IS NULL AND p.private = 0`
}

func queryCollectionView(ctx context.Context, q rowQueryer, id string, allowPrivate bool) (CollectionView, error) {
	var c CollectionView
	var parent sql.NullString
	var defPriv int
	err := q.QueryRowContext(ctx, `
		SELECT c.id, c.parent_id, c.name, c.position, c.default_private, COUNT(p.id), c.revision
		FROM collections c
		LEFT JOIN collection_papers cp ON cp.collection_id = c.id
		`+collectionVisibilityJoin(allowPrivate)+`
		WHERE c.id = ?
		GROUP BY c.id
	`, id).Scan(&c.ID, &parent, &c.Name, &c.Position, &defPriv, &c.Count, &c.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return CollectionView{}, errs.New(errs.CodeNotFound, "collection not found")
	}
	if err != nil {
		return CollectionView{}, errs.Wrap(errs.CodeInternal, "load collection", err)
	}
	c.ParentID = parent.String
	c.DefaultPrivate = defPriv != 0
	return c, nil
}

func handleCollectionList(ctx context.Context, deps CollectionDeps, caller op.Caller) (CollectionListOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return CollectionListOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionListOut, error) {
		rows, err := tx.QueryContext(ctx, `
			SELECT c.id, c.parent_id, c.name, c.position, c.default_private, COUNT(p.id), c.revision
			FROM collections c
			LEFT JOIN collection_papers cp ON cp.collection_id = c.id
			`+collectionVisibilityJoin(caller.CanSeePrivate())+`
			GROUP BY c.id
			ORDER BY c.position ASC, c.name COLLATE NOCASE ASC
		`)
		if err != nil {
			return CollectionListOut{}, errs.Wrap(errs.CodeInternal, "list collections", err)
		}
		defer rows.Close()

		cols := []CollectionView{}
		for rows.Next() {
			var c CollectionView
			var parent sql.NullString
			var defPriv int
			if err := rows.Scan(&c.ID, &parent, &c.Name, &c.Position, &defPriv, &c.Count, &c.Revision); err != nil {
				return CollectionListOut{}, errs.Wrap(errs.CodeInternal, "scan collection", err)
			}
			c.ParentID = parent.String
			c.DefaultPrivate = defPriv != 0
			cols = append(cols, c)
		}
		if err := rows.Err(); err != nil {
			return CollectionListOut{}, errs.Wrap(errs.CodeInternal, "iterate collections", err)
		}
		return CollectionListOut{Collections: cols}, nil
	})
}

func handleCollectionGet(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionGetIn) (CollectionView, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return CollectionView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	if strings.TrimSpace(in.ID) == "" {
		return CollectionView{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionView, error) {
		return queryCollectionView(ctx, tx, in.ID, caller.CanSeePrivate())
	})
}

func handleCollectionCreate(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionCreateIn) (CollectionView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "collection.create", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			created, err := library.CreateCollectionWithDefaultPrivateTx(ctx, tx, in.ParentID, in.Name, in.Position, in.DefaultPrivate)
			if err != nil {
				return "", mapDomainError(err)
			}
			return created.ID, nil
		},
		func(ctx context.Context, id string, _ bool) (CollectionView, error) {
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionView, error) {
				return queryCollectionView(ctx, tx, id, caller.CanSeePrivate())
			})
		},
	)
}

func handleCollectionUpdate(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionUpdateIn) (CollectionView, error) {
	if strings.TrimSpace(in.ID) == "" {
		return CollectionView{}, errs.New(errs.CodeInvalidArgument, "id is required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.Name.Set && in.Name.Clear {
		return CollectionView{}, errs.New(errs.CodeInvalidArgument, "collection name cannot be null").WithCommitState(errs.CommitNotCommitted)
	}
	if in.Position.Set && in.Position.Clear {
		return CollectionView{}, errs.New(errs.CodeInvalidArgument, "collection position cannot be null").WithCommitState(errs.CommitNotCommitted)
	}
	if in.DefaultPrivate.Set && in.DefaultPrivate.Clear {
		return CollectionView{}, errs.New(errs.CodeInvalidArgument, "defaultPrivate cannot be null").WithCommitState(errs.CommitNotCommitted)
	}
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "collection.update", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			var namePtr *string
			if in.Name.Set {
				v := in.Name.Value
				namePtr = &v
			}
			var posPtr *int
			if in.Position.Set {
				v := in.Position.Value
				posPtr = &v
			}
			var defPrivPtr *bool
			if in.DefaultPrivate.Set {
				v := in.DefaultPrivate.Value
				defPrivPtr = &v
			}
			updated, err := library.PatchCollectionWithDefaultPrivateTx(ctx, tx, in.ID, in.ExpectedRevision, namePtr, posPtr, defPrivPtr)
			if err != nil {
				return "", mapDomainError(err)
			}
			return updated.Collection.ID, nil
		},
		func(ctx context.Context, id string, _ bool) (CollectionView, error) {
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionView, error) {
				return queryCollectionView(ctx, tx, id, caller.CanSeePrivate())
			})
		},
	)
}

func handleCollectionMove(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionMoveIn) (CollectionView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "collection.move", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			if err := library.MoveCollectionWithRevTx(ctx, tx, in.ID, in.ParentID, in.Position, in.ExpectedRevision); err != nil {
				return "", mapDomainError(err)
			}
			return in.ID, nil
		},
		func(ctx context.Context, id string, _ bool) (CollectionView, error) {
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionView, error) {
				return queryCollectionView(ctx, tx, id, caller.CanSeePrivate())
			})
		},
	)
}

func handleCollectionDelete(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionDeleteIn) (CollectionDeleteOut, error) {
	if strings.TrimSpace(in.ID) == "" {
		return CollectionDeleteOut{}, errs.New(errs.CodeInvalidArgument, "id is required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionDeleteOut, error) {
			col, err := queryCollectionView(ctx, tx, in.ID, true)
			if err != nil {
				return CollectionDeleteOut{}, err
			}
			token, err := computePlanToken("collection.delete", struct {
				ID       string `json:"id"`
				Revision int64  `json:"revision"`
				Count    int    `json:"count"`
			}{ID: col.ID, Revision: col.Revision, Count: col.Count})
			if err != nil {
				return CollectionDeleteOut{}, err
			}
			return CollectionDeleteOut{
				Deleted:   false,
				DryRun:    true,
				PlanToken: token,
				Changes:   []op.DryRunChange{{Kind: "deleteCollection", Target: col.ID, Detail: col.Name}},
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "collection.delete", in.RequestID, hashIn,
		func(tx *sql.Tx) ([]string, error) {
			col, err := queryCollectionView(ctx, tx, in.ID, true)
			if err != nil {
				return nil, err
			}
			if err := verifyPlanToken("collection.delete", in.PlanToken, struct {
				ID       string `json:"id"`
				Revision int64  `json:"revision"`
				Count    int    `json:"count"`
			}{ID: col.ID, Revision: col.Revision, Count: col.Count}); err != nil {
				return nil, err
			}
			rows, qerr := tx.QueryContext(ctx, `
				WITH RECURSIVE subtree(id) AS (
					SELECT id FROM collections WHERE id = ?
					UNION ALL
					SELECT c.id FROM collections c JOIN subtree s ON c.parent_id = s.id
				)
				SELECT id FROM subtree
			`, in.ID)
			if qerr != nil {
				return nil, errs.Wrap(errs.CodeInternal, "list collection subtree", qerr)
			}
			var deletedIDs []string
			for rows.Next() {
				var id string
				if serr := rows.Scan(&id); serr != nil {
					_ = rows.Close()
					return nil, errs.Wrap(errs.CodeInternal, "scan collection subtree", serr)
				}
				deletedIDs = append(deletedIDs, id)
			}
			if rerr := rows.Err(); rerr != nil {
				_ = rows.Close()
				return nil, errs.Wrap(errs.CodeInternal, "iterate collection subtree", rerr)
			}
			_ = rows.Close()
			if err := library.DeleteCollectionTx(ctx, tx, in.ID); err != nil {
				return nil, mapDomainError(err)
			}
			return deletedIDs, nil
		},
		func(_ context.Context, deletedIDs []string, replayed bool) (CollectionDeleteOut, error) {
			if !replayed && len(deletedIDs) > 0 && deps.BibStore != nil {
				libID, err := resolveBibLibraryID(ctx, deps.BibStore, caller, "", false)
				if err != nil {
					return CollectionDeleteOut{}, err
				}
				if libID != "" {
					for _, cid := range deletedIDs {
						unlock := collectionBibLocker.lock(colBibLockKey(libID, cid))
						berr := deps.BibStore.DeleteCollectionBib(ctx, libID, cid)
						unlock()
						if berr != nil && !errors.Is(berr, device.ErrNotFound) {
							return CollectionDeleteOut{}, mapDeviceErr(berr)
						}
					}
				}
			}
			return CollectionDeleteOut{Deleted: len(deletedIDs) > 0}, nil
		},
	)
}

func computeNetCollectionMembershipIDsTx(ctx context.Context, tx *sql.Tx, collectionID string, scopeIDs []string, isAdd bool) ([]string, error) {
	if len(scopeIDs) == 0 {
		return []string{}, nil
	}
	inClause, args := library.IDInClause("paper_id", scopeIDs)
	qArgs := append([]any{collectionID}, args...)
	rows, err := tx.QueryContext(ctx,
		`SELECT paper_id FROM collection_papers WHERE collection_id = ? AND `+inClause,
		qArgs...,
	)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "inspect collection membership", err)
	}
	defer rows.Close()

	existing := make(map[string]bool, len(scopeIDs))
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "scan collection member", err)
		}
		existing[pid] = true
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "iterate collection members", err)
	}

	net := make([]string, 0, len(scopeIDs))
	seen := make(map[string]bool, len(scopeIDs))
	for _, pid := range scopeIDs {
		if seen[pid] {
			continue
		}
		seen[pid] = true
		if isAdd && !existing[pid] {
			net = append(net, pid)
		} else if !isAdd && existing[pid] {
			net = append(net, pid)
		}
	}
	return net, nil
}

func handleCollectionMembership(
	ctx context.Context,
	deps CollectionDeps,
	caller op.Caller,
	opName string,
	actionKind string,
	in CollectionMembershipIn,
	isAdd bool,
	apply func(tx *sql.Tx, paperIDs []string) ([]string, error),
) (CollectionMembershipOut, error) {
	if strings.TrimSpace(in.CollectionID) == "" {
		return CollectionMembershipOut{}, errs.New(errs.CodeInvalidArgument, "collectionId is required").WithCommitState(errs.CommitNotCommitted)
	}
	if _, err := in.Scope.Validate(true); err != nil {
		return CollectionMembershipOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return CollectionMembershipOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}

	buildPlan := func(tx *sql.Tx, col CollectionView, netIDs []string) (any, error) {
		targets, err := loadPaperPlanTargetsTx(ctx, tx, netIDs)
		if err != nil {
			return nil, err
		}
		return struct {
			CollectionID  string            `json:"collectionId"`
			CollectionRev int64             `json:"collectionRev"`
			IsAdd         bool              `json:"isAdd"`
			Targets       []paperPlanTarget `json:"targets"`
		}{CollectionID: col.ID, CollectionRev: col.Revision, IsAdd: isAdd, Targets: targets}, nil
	}

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionMembershipOut, error) {
			col, err := queryCollectionView(ctx, tx, in.CollectionID, true)
			if err != nil {
				return CollectionMembershipOut{}, err
			}
			ids, err := resolveVisibleScopePaperIDsTx(ctx, tx, in.Scope, true, caller.CanSeePrivate(), false, false)
			if err != nil {
				return CollectionMembershipOut{}, err
			}
			netIDs, err := computeNetCollectionMembershipIDsTx(ctx, tx, in.CollectionID, ids, isAdd)
			if err != nil {
				return CollectionMembershipOut{}, err
			}
			plan, err := buildPlan(tx, col, netIDs)
			if err != nil {
				return CollectionMembershipOut{}, err
			}
			token, err := computePlanToken(opName, plan)
			if err != nil {
				return CollectionMembershipOut{}, err
			}
			changes := make([]op.DryRunChange, 0, len(netIDs))
			for _, pid := range netIDs {
				changes = append(changes, op.DryRunChange{
					Kind:   actionKind,
					Target: pid,
					Detail: fmt.Sprintf("collection %s", in.CollectionID),
				})
			}
			return CollectionMembershipOut{
				AffectedPapers: len(netIDs),
				DryRun:         true,
				PlanToken:      token,
				Changes:        changes,
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, opName, in.RequestID, hashIn,
		func(tx *sql.Tx) ([]string, error) {
			col, err := queryCollectionView(ctx, tx, in.CollectionID, true)
			if err != nil {
				return nil, err
			}
			paperIDs, err := resolveVisibleScopePaperIDsTx(ctx, tx, in.Scope, true, caller.CanSeePrivate(), false, false)
			if err != nil {
				return nil, err
			}
			netIDs, err := computeNetCollectionMembershipIDsTx(ctx, tx, in.CollectionID, paperIDs, isAdd)
			if err != nil {
				return nil, err
			}
			plan, err := buildPlan(tx, col, netIDs)
			if err != nil {
				return nil, err
			}
			if err := verifyPlanTokenMode(opName, in.PlanToken, plan, !isExplicitIDsScope(in.Scope)); err != nil {
				return nil, err
			}
			changed, err := apply(tx, netIDs)
			if err != nil {
				return nil, mapDomainError(err)
			}
			if changed == nil {
				changed = []string{}
			}
			return changed, nil
		},
		func(_ context.Context, changed []string, replayed bool) (CollectionMembershipOut, error) {
			if !replayed && len(changed) > 0 {
				deps.publishPaper(changed...)
				syncCollectionBibByIDBestEffort(ctx, deps.DB, deps.BibStore, caller, in.CollectionID)
			}
			return CollectionMembershipOut{AffectedPapers: len(changed)}, nil
		},
	)
}

func handleCollectionAdd(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionMembershipIn) (CollectionMembershipOut, error) {
	origin := callerOrigin(caller)
	return handleCollectionMembership(ctx, deps, caller, "collection.add", "addToCollection", in, true,
		func(tx *sql.Tx, paperIDs []string) ([]string, error) {
			if len(paperIDs) == 0 {
				if _, err := queryCollectionView(ctx, tx, in.CollectionID, true); err != nil {
					return nil, err
				}
				return nil, nil
			}
			return library.AddPapersToCollectionWithOriginTx(ctx, tx, in.CollectionID, paperIDs, origin)
		})
}

func handleCollectionRemove(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionMembershipIn) (CollectionMembershipOut, error) {
	return handleCollectionMembership(ctx, deps, caller, "collection.remove", "removeFromCollection", in, false,
		func(tx *sql.Tx, paperIDs []string) ([]string, error) {
			if len(paperIDs) == 0 {
				if _, err := queryCollectionView(ctx, tx, in.CollectionID, true); err != nil {
					return nil, err
				}
				return nil, nil
			}
			return library.RemovePapersFromCollectionTx(ctx, tx, in.CollectionID, paperIDs)
		})
}

// collectionsHaveDefaultPrivateTx reports whether any non-deleted collection in ids
// has default_private enabled.
func collectionsHaveDefaultPrivateTx(ctx context.Context, tx *sql.Tx, ids []string) (bool, error) {
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	if len(clean) == 0 {
		return false, nil
	}
	placeholders := strings.Repeat("?,", len(clean))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(clean))
	for i, id := range clean {
		args[i] = id
	}
	var count int
	q := `SELECT COUNT(1) FROM collections WHERE id IN (` + placeholders + `) AND default_private = 1`
	if err := tx.QueryRowContext(ctx, q, args...).Scan(&count); err != nil {
		return false, errs.Wrap(errs.CodeInternal, "query collection default_private", err)
	}
	return count > 0, nil
}

// resolvePrivateFromCollectionsTx computes the effective private flag when creating or
// importing a paper into collections, enforcing remote-caller restrictions.
func resolvePrivateFromCollectionsTx(ctx context.Context, tx *sql.Tx, caller op.Caller, explicit bool, collections []string) (bool, error) {
	if explicit {
		if caller.IsRemote() {
			return false, errs.New(errs.CodePolicyDenied, "remote callers cannot create private papers").WithCommitState(errs.CommitNotCommitted)
		}
		return true, nil
	}
	defPriv, err := collectionsHaveDefaultPrivateTx(ctx, tx, collections)
	if err != nil {
		return false, err
	}
	if defPriv && caller.IsRemote() {
		return false, errs.New(errs.CodePolicyDenied, "remote callers cannot import into private-by-default collections").WithCommitState(errs.CommitNotCommitted)
	}
	return defPriv, nil
}

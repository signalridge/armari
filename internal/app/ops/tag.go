package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
)

// TagDeps configures tag.* operation dependencies.
type TagDeps struct {
	CommonDeps
}

// TagListIn is the typed input for tag.list.
type TagListIn struct{}

// TagListOut lists tags with caller-visible active paper counts.
type TagListOut struct {
	Tags []TagDetailView `json:"tags"`
}

// TagGetIn fetches a tag by id or exact name.
type TagGetIn struct {
	ID   string `json:"id,omitzero" jsonschema:"Tag ID"`
	Name string `json:"name,omitzero" jsonschema:"Tag name"`
}

// TagDetailView describes a tag with its visible active paper count and revision.
type TagDetailView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Color    string `json:"color,omitzero"`
	Count    int    `json:"count"`
	Revision int64  `json:"revision"`
}

// TagCreateIn creates a global tag definition.
type TagCreateIn struct {
	WriteOpts
	Name  string `json:"name" jsonschema:"Tag name"`
	Color string `json:"color,omitzero" jsonschema:"Optional hex color"`
}

// TagUpdateIn renames or recolors an existing tag using optimistic locking and
// JSON Merge Patch semantics (M-I-16, M-I-17).
type TagUpdateIn struct {
	op.WriteMeta
	ID    string                `json:"id" jsonschema:"Tag ID"`
	Name  op.PatchField[string] `json:"name,omitzero" jsonschema:"New tag name"`
	Color op.PatchField[string] `json:"color,omitzero" jsonschema:"New color (null or empty clears)"`
	Merge bool                  `json:"merge,omitzero" jsonschema:"When another tag already has the new name, move all papers to that tag and delete this one"`
}

// TagDeleteIn deletes a global tag and updates paper FTS indexes.
type TagDeleteIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"Tag ID"`
}

// TagDeleteOut summarizes tag deletion or dry-run preview.
type TagDeleteOut struct {
	Deleted        bool              `json:"deleted"`
	AffectedPapers int               `json:"affectedPapers"`
	DryRun         bool              `json:"dryRun,omitzero"`
	PlanToken      string            `json:"planToken,omitzero"`
	Changes        []op.DryRunChange `json:"changes,omitzero"`
}

// TagApplyIn batch-adds and/or batch-removes tags across a paper scope (§11.3, M-I-05).
type TagApplyIn struct {
	WriteOpts
	Scope  op.Scope `json:"scope" jsonschema:"Non-empty target paper scope"`
	Add    []string `json:"add,omitzero" jsonschema:"Tag names to attach"`
	Remove []string `json:"remove,omitzero" jsonschema:"Tag names to detach"`
}

// TagApplyOut reports the result of tag.apply or its dry-run preview.
type TagApplyOut struct {
	AffectedPapers int               `json:"affectedPapers"`
	DryRun         bool              `json:"dryRun,omitzero"`
	PlanToken      string            `json:"planToken,omitzero"`
	Changes        []op.DryRunChange `json:"changes,omitzero"`
}

// TagSetIn replaces all tags on one visible paper.
type TagSetIn struct {
	WriteOpts
	Selector op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
	Tags     []string    `json:"tags" jsonschema:"Full replacement tag list"`
}

// TagSetOut reports the replacement tags on the paper or dry-run preview.
type TagSetOut struct {
	PaperID   string            `json:"paperId"`
	Tags      []TagView         `json:"tags"`
	DryRun    bool              `json:"dryRun,omitzero"`
	PlanToken string            `json:"planToken,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterTag registers tag.* operations on r.
func RegisterTag(r *op.Registry, deps TagDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "tag.list",
		Description: "List all tags ordered by name with visible active paper counts.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "list_tags",
		Effect:  op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in TagListIn) (TagListOut, error) {
		return handleTagList(ctx, deps, caller)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "tag.get",
		Description: "Get a tag by ID or exact name with its visible active paper count.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in TagGetIn) (TagDetailView, error) {
		return handleTagGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "tag.create",
		Description: "Create a new global tag definition.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in TagCreateIn) (TagDetailView, error) {
		return handleTagCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "tag.update",
		Description: "Rename or recolor a tag and sync affected paper FTS entries inside one transaction.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in TagUpdateIn) (TagDetailView, error) {
		return handleTagUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "tag.delete",
		Description: "Delete a global tag and update affected paper FTS entries atomically.",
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
	}, func(ctx context.Context, caller op.Caller, in TagDeleteIn) (TagDeleteOut, error) {
		return handleTagDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "tag.apply",
		Description: "Batch-add and batch-remove tags across papers matching scope.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "apply_tags",
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		CLICommands: []op.CLICommandMapping{
			{Noun: "tag", Verb: "add", Short: "Add tags to papers matching scope", PositionalArgs: "add"},
			{Noun: "tag", Verb: "remove", Short: "Remove tags from papers matching scope", PositionalArgs: "remove"},
		},
	}, func(ctx context.Context, caller op.Caller, in TagApplyIn) (TagApplyOut, error) {
		return handleTagApply(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "tag.set",
		Description: "Replace all tags on a single visible paper atomically.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in TagSetIn) (TagSetOut, error) {
		return handleTagSet(ctx, deps, caller, in)
	})
}

func tagVisibilityJoin(allowPrivate bool) string {
	if allowPrivate {
		return `LEFT JOIN papers p ON p.id = pt.paper_id AND p.deleted_at IS NULL`
	}
	return `LEFT JOIN papers p ON p.id = pt.paper_id AND p.deleted_at IS NULL AND p.private = 0`
}

func queryTagDetail(ctx context.Context, q rowQueryer, where string, allowPrivate bool, arg any) (TagDetailView, error) {
	var out TagDetailView
	var color sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT t.id, t.name, t.color, COUNT(p.id), t.revision
		FROM tags t
		LEFT JOIN paper_tags pt ON pt.tag_id = t.id
		`+tagVisibilityJoin(allowPrivate)+`
		WHERE `+where+`
		GROUP BY t.id
	`, arg).Scan(&out.ID, &out.Name, &color, &out.Count, &out.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return TagDetailView{}, errs.New(errs.CodeNotFound, "tag not found")
	}
	if err != nil {
		return TagDetailView{}, errs.Wrap(errs.CodeInternal, "load tag", err)
	}
	out.Color = color.String
	return out, nil
}

func handleTagList(ctx context.Context, deps TagDeps, caller op.Caller) (TagListOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return TagListOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (TagListOut, error) {
		rows, err := tx.QueryContext(ctx, `
			SELECT t.id, t.name, t.color, COUNT(p.id), t.revision
			FROM tags t
			LEFT JOIN paper_tags pt ON pt.tag_id = t.id
			`+tagVisibilityJoin(caller.CanSeePrivate())+`
			GROUP BY t.id
			ORDER BY t.name COLLATE NOCASE ASC, t.id ASC
		`)
		if err != nil {
			return TagListOut{}, errs.Wrap(errs.CodeInternal, "list tags", err)
		}
		defer rows.Close()

		tags := []TagDetailView{}
		for rows.Next() {
			var tv TagDetailView
			var color sql.NullString
			if err := rows.Scan(&tv.ID, &tv.Name, &color, &tv.Count, &tv.Revision); err != nil {
				return TagListOut{}, errs.Wrap(errs.CodeInternal, "scan tag", err)
			}
			tv.Color = color.String
			tags = append(tags, tv)
		}
		if err := rows.Err(); err != nil {
			return TagListOut{}, errs.Wrap(errs.CodeInternal, "iterate tags", err)
		}
		return TagListOut{Tags: tags}, nil
	})
}

func handleTagGet(ctx context.Context, deps TagDeps, caller op.Caller, in TagGetIn) (TagDetailView, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return TagDetailView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	id := strings.TrimSpace(in.ID)
	name := strings.TrimSpace(in.Name)
	if (id == "" && name == "") || (id != "" && name != "") {
		return TagDetailView{}, errs.New(errs.CodeInvalidArgument, "provide exactly one of id or name")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (TagDetailView, error) {
		if id != "" {
			return queryTagDetail(ctx, tx, `t.id = ?`, caller.CanSeePrivate(), id)
		}
		return queryTagDetail(ctx, tx, `t.name = ?`, caller.CanSeePrivate(), name)
	})
}

func handleTagCreate(ctx context.Context, deps TagDeps, caller op.Caller, in TagCreateIn) (TagDetailView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "tag.create", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			created, err := library.CreateTagTx(ctx, tx, in.Name, in.Color)
			if err != nil {
				return "", mapDomainError(err)
			}
			return created.ID, nil
		},
		func(ctx context.Context, tagID string, _ bool) (TagDetailView, error) {
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (TagDetailView, error) {
				return queryTagDetail(ctx, tx, `t.id = ?`, caller.CanSeePrivate(), tagID)
			})
		},
	)
}

func handleTagUpdate(ctx context.Context, deps TagDeps, caller op.Caller, in TagUpdateIn) (TagDetailView, error) {
	if strings.TrimSpace(in.ID) == "" {
		return TagDetailView{}, errs.New(errs.CodeInvalidArgument, "id is required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.Name.Set && in.Name.Clear {
		return TagDetailView{}, errs.New(errs.CodeInvalidArgument, "tag name cannot be null").WithCommitState(errs.CommitNotCommitted)
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type updateRef struct {
		TagID            string   `json:"tagId"`
		AffectedPaperIDs []string `json:"affectedPaperIds"`
	}

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "tag.update", in.RequestID, hashIn,
		func(tx *sql.Tx) (updateRef, error) {
			var namePtr *string
			if in.Name.Set {
				v := in.Name.Value
				namePtr = &v
			}
			var colorPtr *string
			clearColor := false
			if in.Color.Set {
				if in.Color.Clear || strings.TrimSpace(in.Color.Value) == "" {
					clearColor = true
				} else {
					v := in.Color.Value
					colorPtr = &v
				}
			}
			targetID, merged, err := mergeTagOnRenameTx(ctx, tx, in, namePtr)
			if err != nil {
				return updateRef{}, mapDomainError(err)
			}
			expectedRev := in.ExpectedRevision
			if targetID != in.ID {
				namePtr, expectedRev = nil, nil
			}
			updated, affected, err := library.PatchTagTx(ctx, tx, targetID, expectedRev, namePtr, colorPtr, clearColor)
			if err != nil {
				return updateRef{}, mapDomainError(err)
			}
			affected = append(affected, merged...)
			for _, pid := range affected {
				if err := enqueuePaperEmbedTx(ctx, deps.CommonDeps, tx, pid); err != nil {
					return updateRef{}, err
				}
			}
			return updateRef{TagID: updated.Tag.ID, AffectedPaperIDs: affected}, nil
		},
		func(ctx context.Context, ref updateRef, replayed bool) (TagDetailView, error) {
			if !replayed && len(ref.AffectedPaperIDs) > 0 {
				deps.publishPaper(ref.AffectedPaperIDs...)
			}
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (TagDetailView, error) {
				return queryTagDetail(ctx, tx, `t.id = ?`, caller.CanSeePrivate(), ref.TagID)
			})
		},
	)
}

// mergeTagOnRenameTx merges tag in.ID into the tag that already has the new name
// when the caller asked for it. It returns the ID of the tag to keep updating and
// the papers whose tags changed.
func mergeTagOnRenameTx(ctx context.Context, tx *sql.Tx, in TagUpdateIn, name *string) (string, []string, error) {
	if !in.Merge || name == nil {
		return in.ID, nil, nil
	}
	target, found, err := library.FindTagByNameTx(ctx, tx, strings.TrimSpace(*name))
	if err != nil || !found || target.ID == in.ID {
		return in.ID, nil, err
	}
	// Check existence and revision of the source before it disappears.
	if _, _, err := library.PatchTagTx(ctx, tx, in.ID, in.ExpectedRevision, nil, nil, false); err != nil {
		return "", nil, err
	}
	affected, err := library.MergeTagTx(ctx, tx, in.ID, target.ID)
	return target.ID, affected, err
}

func handleTagDelete(ctx context.Context, deps TagDeps, caller op.Caller, in TagDeleteIn) (TagDeleteOut, error) {
	if strings.TrimSpace(in.ID) == "" {
		return TagDeleteOut{}, errs.New(errs.CodeInvalidArgument, "id is required").WithCommitState(errs.CommitNotCommitted)
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return TagDeleteOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	buildDeletePlan := func(detail TagDetailView) any {
		return struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
			Count    int    `json:"count"`
		}{ID: detail.ID, Revision: detail.Revision, Count: detail.Count}
	}
	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (TagDeleteOut, error) {
			detail, err := queryTagDetail(ctx, tx, `t.id = ?`, true, in.ID)
			if err != nil {
				return TagDeleteOut{}, err
			}
			token, err := computePlanToken("tag.delete", buildDeletePlan(detail))
			if err != nil {
				return TagDeleteOut{}, err
			}
			return TagDeleteOut{
				Deleted:        false,
				AffectedPapers: detail.Count,
				DryRun:         true,
				PlanToken:      token,
				Changes: []op.DryRunChange{
					{Kind: "deleteTag", Target: detail.ID, Detail: detail.Name},
				},
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "tag.delete", in.RequestID, hashIn,
		func(tx *sql.Tx) ([]string, error) {
			detail, err := queryTagDetail(ctx, tx, `t.id = ?`, true, in.ID)
			if err != nil {
				return nil, err
			}
			if err := verifyPlanToken("tag.delete", in.PlanToken, buildDeletePlan(detail)); err != nil {
				return nil, err
			}
			affected, err := library.DeleteTagTx(ctx, tx, in.ID)
			if err != nil {
				return nil, mapDomainError(err)
			}
			for _, pid := range affected {
				if err := enqueuePaperEmbedTx(ctx, deps.CommonDeps, tx, pid); err != nil {
					return nil, err
				}
			}
			if affected == nil {
				affected = []string{}
			}
			return affected, nil
		},
		func(_ context.Context, affected []string, replayed bool) (TagDeleteOut, error) {
			if !replayed && len(affected) > 0 {
				deps.publishPaper(affected...)
			}
			return TagDeleteOut{
				Deleted:        true,
				AffectedPapers: len(affected),
			}, nil
		},
	)
}

func normalizeTagNames(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func handleTagApply(ctx context.Context, deps TagDeps, caller op.Caller, in TagApplyIn) (TagApplyOut, error) {
	if _, err := in.Scope.Validate(true); err != nil {
		return TagApplyOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	addList := normalizeTagNames(in.Add)
	removeList := normalizeTagNames(in.Remove)
	if len(addList) == 0 && len(removeList) == 0 {
		return TagApplyOut{}, errs.New(errs.CodeInvalidArgument, "at least one tag in add or remove is required").WithCommitState(errs.CommitNotCommitted)
	}
	addSet := make(map[string]bool, len(addList))
	for _, a := range addList {
		addSet[a] = true
	}
	for _, rm := range removeList {
		if addSet[rm] {
			return TagApplyOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("tag %q cannot appear in both add and remove", rm)).WithCommitState(errs.CommitNotCommitted)
		}
	}

	buildApplyPlan := func(tx *sql.Tx, ids []string) (any, error) {
		targets, err := loadPaperPlanTargetsTx(ctx, tx, ids)
		if err != nil {
			return nil, err
		}
		return struct {
			Targets []paperPlanTarget `json:"targets"`
			Add     []string          `json:"add,omitempty"`
			Remove  []string          `json:"remove,omitempty"`
		}{Targets: targets, Add: addList, Remove: removeList}, nil
	}

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (TagApplyOut, error) {
			ids, err := resolveVisibleScopePaperIDsTx(ctx, tx, in.Scope, true, caller.CanSeePrivate(), false, false)
			if err != nil {
				return TagApplyOut{}, err
			}
			plan, err := buildApplyPlan(tx, ids)
			if err != nil {
				return TagApplyOut{}, err
			}
			token, err := computePlanToken("tag.apply", plan)
			if err != nil {
				return TagApplyOut{}, err
			}
			changes := make([]op.DryRunChange, 0, len(ids))
			for _, pid := range ids {
				changes = append(changes, op.DryRunChange{
					Kind:   "applyTags",
					Target: pid,
					Detail: fmt.Sprintf("+%d -%d", len(addList), len(removeList)),
				})
			}
			return TagApplyOut{
				AffectedPapers: len(ids),
				DryRun:         true,
				PlanToken:      token,
				Changes:        changes,
			}, nil
		})
	}

	origin := callerOrigin(caller)

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "tag.apply", in.RequestID, hashIn,
		func(tx *sql.Tx) ([]string, error) {
			paperIDs, err := resolveVisibleScopePaperIDsTx(ctx, tx, in.Scope, true, caller.CanSeePrivate(), false, false)
			if err != nil {
				return nil, err
			}
			plan, err := buildApplyPlan(tx, paperIDs)
			if err != nil {
				return nil, err
			}
			if err := verifyPlanTokenMode("tag.apply", in.PlanToken, plan, !isExplicitIDsScope(in.Scope)); err != nil {
				return nil, err
			}
			if len(paperIDs) == 0 {
				return []string{}, nil
			}
			removeIDs := make(map[string]string, len(removeList))
			for _, name := range removeList {
				tag, found, err := library.FindTagByNameTx(ctx, tx, name)
				if err != nil {
					return nil, errs.Wrap(errs.CodeInternal, "lookup tag for removal", err)
				}
				if found {
					removeIDs[name] = tag.ID
				}
			}

			nowMs := deps.nowMilli()
			changedSet := make(map[string]bool)
			var changed []string
			for _, pid := range paperIDs {
				paperChanged := false
				for _, name := range addList {
					if _, err := library.AddPaperTagWithOriginTx(ctx, tx, nowMs, pid, name, "user", origin); err != nil {
						return nil, mapDomainError(err)
					}
					paperChanged = true
				}
				for _, tid := range removeIDs {
					removed, err := library.RemovePaperTagTx(ctx, tx, nowMs, pid, tid)
					if err != nil {
						return nil, mapDomainError(err)
					}
					if removed {
						paperChanged = true
					}
				}
				if paperChanged && !changedSet[pid] {
					changedSet[pid] = true
					changed = append(changed, pid)
					if err := enqueuePaperEmbedTx(ctx, deps.CommonDeps, tx, pid); err != nil {
						return nil, err
					}
				}
			}
			if changed == nil {
				changed = []string{}
			}
			return changed, nil
		},
		func(_ context.Context, changed []string, replayed bool) (TagApplyOut, error) {
			if !replayed && len(changed) > 0 {
				deps.publishPaper(changed...)
			}
			return TagApplyOut{AffectedPapers: len(changed)}, nil
		},
	)
}

func handleTagSet(ctx context.Context, deps TagDeps, caller op.Caller, in TagSetIn) (TagSetOut, error) {
	kind, val, err := in.Selector.Validate()
	if err != nil {
		return TagSetOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	names := normalizeTagNames(in.Tags)

	buildSetPlan := func(tx *sql.Tx, paperID string) (any, error) {
		targets, err := loadPaperPlanTargetsTx(ctx, tx, []string{paperID})
		if err != nil {
			return nil, err
		}
		return struct {
			Targets []paperPlanTarget `json:"targets"`
			Tags    []string          `json:"tags"`
		}{Targets: targets, Tags: names}, nil
	}

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (TagSetOut, error) {
			paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return TagSetOut{}, err
			}
			plan, err := buildSetPlan(tx, paperID)
			if err != nil {
				return TagSetOut{}, err
			}
			token, err := computePlanToken("tag.set", plan)
			if err != nil {
				return TagSetOut{}, err
			}
			return TagSetOut{
				PaperID:   paperID,
				Tags:      []TagView{},
				DryRun:    true,
				PlanToken: token,
				Changes: []op.DryRunChange{
					{Kind: "setPaperTags", Target: paperID, Detail: fmt.Sprintf("%d tags", len(names))},
				},
			}, nil
		})
	}

	origin := callerOrigin(caller)

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type setRef struct {
		PaperID string    `json:"paperId"`
		Tags    []TagView `json:"tags"`
	}

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "tag.set", in.RequestID, hashIn,
		func(tx *sql.Tx) (setRef, error) {
			paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return setRef{}, err
			}
			plan, err := buildSetPlan(tx, paperID)
			if err != nil {
				return setRef{}, err
			}
			if err := verifyPlanToken("tag.set", in.PlanToken, plan); err != nil {
				return setRef{}, err
			}
			saved, err := library.SetPaperTagsWithOriginTx(ctx, tx, deps.nowMilli(), paperID, names, "user", origin)
			if err != nil {
				return setRef{}, mapDomainError(err)
			}
			if err := enqueuePaperEmbedTx(ctx, deps.CommonDeps, tx, paperID); err != nil {
				return setRef{}, err
			}
			views := make([]TagView, 0, len(saved))
			for _, t := range saved {
				views = append(views, TagView{
					ID:     t.ID,
					Name:   t.Name,
					Color:  t.Color,
					Source: t.Source,
				})
			}
			// Keep model.Tag import useful and payload canonical.
			_ = json.Marshal
			_ = model.Tag{}
			return setRef{PaperID: paperID, Tags: views}, nil
		},
		func(_ context.Context, ref setRef, replayed bool) (TagSetOut, error) {
			if !replayed {
				deps.publishPaper(ref.PaperID)
			}
			if ref.Tags == nil {
				ref.Tags = []TagView{}
			}
			return TagSetOut{
				PaperID: ref.PaperID,
				Tags:    ref.Tags,
			}, nil
		},
	)
}

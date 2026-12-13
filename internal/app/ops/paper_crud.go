package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
)

func handlePaperCreate(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperCreateIn) (PaperGetOut, error) {
	libStore, err := requirePaperLibStore(deps)
	if err != nil {
		return PaperGetOut{}, err
	}
	if in.Private && caller.IsRemote() {
		return PaperGetOut{}, errs.New(errs.CodePolicyDenied, "remote callers cannot create private papers").WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, common, caller, "paper.create", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			tags := make([]model.Tag, 0, len(in.Tags))
			for _, name := range in.Tags {
				if t := strings.TrimSpace(name); t != "" {
					tags = append(tags, model.Tag{Name: t, Source: "user"})
				}
			}
			effectivePrivate, err := resolvePrivateFromCollectionsTx(ctx, tx, caller, in.Private, in.Collections)
			if err != nil {
				return "", err
			}
			p := model.Paper{
				Status:      in.Status,
				Type:        in.Type,
				Title:       in.Title,
				Abstract:    in.Abstract,
				Year:        in.Year,
				Date:        in.Date,
				Venue:       in.Venue,
				VenueShort:  in.VenueShort,
				Volume:      in.Volume,
				Issue:       in.Issue,
				Pages:       in.Pages,
				Publisher:   in.Publisher,
				DOI:         in.DOI,
				ArXivID:     in.ArXivID,
				PMID:        in.PMID,
				URL:         in.URL,
				Language:    in.Language,
				CitationKey: in.CitationKey,
				Rating:      in.Rating,
				Flagged:     in.Flagged,
				Private:     effectivePrivate,
				ReadStatus:  in.ReadStatus,
				Creators:    creatorsFromInputs(in.Creators),
				Tags:        tags,
				Collections: in.Collections,
				Extra:       in.Extra,
			}
			origin := callerOrigin(caller)
			if err := libStore.CreatePaperWithOriginTx(ctx, tx, &p, origin); err != nil {
				return "", mapDomainError(err)
			}
			if origin != "user" {
				if len(in.Tags) > 0 {
					if _, err := tx.ExecContext(ctx, `UPDATE paper_tags SET origin = ? WHERE paper_id = ?`, origin, p.ID); err != nil {
						return "", errs.Wrap(errs.CodeInternal, "record paper tag origin", err)
					}
				}
				if len(in.Collections) > 0 {
					if _, err := tx.ExecContext(ctx, `UPDATE collection_papers SET origin = ? WHERE paper_id = ?`, origin, p.ID); err != nil {
						return "", errs.Wrap(errs.CodeInternal, "record collection origin", err)
					}
				}
			}
			if strings.TrimSpace(p.Abstract) != "" {
				if _, err := chunk.ReplacePaperAbstractTx(ctx, tx, p.ID, p.Abstract, chunk.Options{}); err != nil {
					return "", errs.Wrap(errs.CodeInternal, "replace abstract chunks", err)
				}
			}
			if err := enqueuePaperEmbedTx(ctx, common, tx, p.ID); err != nil {
				return "", err
			}
			if err := common.enqueueRematchRefsTx(ctx, tx); err != nil {
				return "", err
			}
			return p.ID, nil
		},
		func(ctx context.Context, paperID string, replayed bool) (PaperGetOut, error) {
			if !replayed {
				common.publishPaper(paperID)
			}
			return loadPaperGetOutInReadTx(ctx, deps.DB, deps.libraryDir(ctx), caller, paperID, false)
		},
	)
}

func handlePaperUpdate(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperUpdateIn) (PaperGetOut, error) {
	libStore, err := requirePaperLibStore(deps)
	if err != nil {
		return PaperGetOut{}, err
	}
	if in.Private.Set && !in.Private.Clear && in.Private.Value && caller.IsRemote() {
		return PaperGetOut{}, errs.New(errs.CodePolicyDenied, "remote callers cannot mark papers private").WithCommitState(errs.CommitNotCommitted)
	}
	kind, val, err := in.Selector.Validate()
	if err != nil {
		return PaperGetOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}

	common := deps.common()
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	var deletedChunkIDs []int64
	var becamePrivate bool
	return runProjectedWrite(ctx, common, caller, "paper.update", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return "", err
			}
			rec, err := loadPaperRecordInTx(ctx, tx, paperID)
			if err != nil {
				return "", mapDomainError(err)
			}
			if err := op.CheckRevision(in.ExpectedRevision, rec.revision); err != nil {
				return "", err
			}

			patch, err := buildPaperUpdatePatch(rec.paper, in)
			if err != nil {
				return "", err
			}
			updated, err := libStore.UpdatePaperTx(ctx, tx, paperID, patch)
			if err != nil {
				return "", mapDomainError(err)
			}
			becamePrivate = !rec.paper.Private && updated.Private
			if in.Abstract.Set {
				deletedChunkIDs, _ = collectChunkIDsWhereTx(ctx, tx, `paper_id = ? AND kind = ?`, updated.ID, chunk.KindAbstract)
				if _, err := chunk.ReplacePaperAbstractTx(ctx, tx, updated.ID, updated.Abstract, chunk.Options{}); err != nil {
					return "", errs.Wrap(errs.CodeInternal, "replace abstract chunks", err)
				}
			}
			if in.Title.Set || in.Abstract.Set || in.Creators.Set {
				if err := enqueuePaperEmbedTx(ctx, common, tx, updated.ID); err != nil {
					return "", err
				}
			}
			if in.DOI.Set || in.ArXivID.Set || in.Title.Set || in.Year.Set {
				if err := common.enqueueRematchRefsTx(ctx, tx); err != nil {
					return "", err
				}
			}
			return updated.ID, nil
		},
		func(ctx context.Context, paperID string, replayed bool) (PaperGetOut, error) {
			if !replayed {
				common.deleteVectors(deletedChunkIDs)
				common.publishPaper(paperID)
				if becamePrivate {
					common.publishPaperHint()
				}
			}
			return loadPaperGetOutInReadTx(ctx, deps.DB, deps.libraryDir(ctx), caller, paperID, caller.CanSeeTrash())
		},
	)
}

func buildPaperUpdatePatch(cur model.Paper, in PaperUpdateIn) (library.PaperUpdate, error) {
	up := library.PaperUpdate{}
	if in.Status.Set {
		if in.Status.Clear {
			return up, errs.New(errs.CodeInvalidArgument, "status cannot be null")
		}
		v := in.Status.Value
		up.Status = &v
	}
	if in.Type.Set {
		if in.Type.Clear {
			return up, errs.New(errs.CodeInvalidArgument, "type cannot be null")
		}
		v := in.Type.Value
		up.Type = &v
	}
	if in.Title.Set {
		if in.Title.Clear {
			return up, errs.New(errs.CodeInvalidArgument, "title cannot be null")
		}
		v := in.Title.Value
		up.Title = &v
	}
	applyPatchStr := func(f op.PatchField[string], dst **string) {
		if !f.Set {
			return
		}
		if f.Clear {
			empty := ""
			*dst = &empty
			return
		}
		v := f.Value
		*dst = &v
	}
	applyPatchStr(in.Abstract, &up.Abstract)
	applyPatchStr(in.Date, &up.Date)
	applyPatchStr(in.Venue, &up.Venue)
	applyPatchStr(in.VenueShort, &up.VenueShort)
	applyPatchStr(in.Volume, &up.Volume)
	applyPatchStr(in.Issue, &up.Issue)
	applyPatchStr(in.Pages, &up.Pages)
	applyPatchStr(in.Publisher, &up.Publisher)
	applyPatchStr(in.DOI, &up.DOI)
	applyPatchStr(in.ArXivID, &up.ArXivID)
	applyPatchStr(in.PMID, &up.PMID)
	applyPatchStr(in.URL, &up.URL)
	applyPatchStr(in.Language, &up.Language)
	applyPatchStr(in.CitationKey, &up.CitationKey)

	if in.Year.Set {
		if in.Year.Clear {
			up.Year = library.ClearIntOpt()
		} else {
			up.Year = library.IntOpt(in.Year.Value)
		}
	}
	if in.Rating.Set {
		if in.Rating.Clear {
			z := 0
			up.Rating = &z
		} else {
			v := in.Rating.Value
			up.Rating = &v
		}
	}
	if in.Flagged.Set {
		if in.Flagged.Clear {
			f := false
			up.Flagged = &f
		} else {
			v := in.Flagged.Value
			up.Flagged = &v
		}
	}
	if in.Private.Set {
		if in.Private.Clear {
			f := false
			up.Private = &f
		} else {
			v := in.Private.Value
			up.Private = &v
		}
	}
	if in.ReadStatus.Set {
		if in.ReadStatus.Clear {
			r := model.ReadUnread
			up.ReadStatus = &r
		} else {
			v := in.ReadStatus.Value
			up.ReadStatus = &v
		}
	}
	if in.Creators.Set {
		if in.Creators.Clear {
			empty := []model.Creator{}
			up.Creators = &empty
		} else {
			c := creatorsFromInputs(in.Creators.Value)
			up.Creators = &c
		}
	}
	if in.Extra.Set {
		merged := make(map[string]any, len(cur.Extra))
		if in.Extra.Clear {
			for k := range cur.Extra {
				merged[k] = nil
			}
		} else {
			curRaw, err := op.Marshal(cur.Extra)
			if err != nil {
				return up, errs.Wrap(errs.CodeInternal, "encode current extra", err)
			}
			patchRaw, err := op.Marshal(in.Extra.Value)
			if err != nil {
				return up, errs.Wrap(errs.CodeInvalidArgument, "encode extra merge patch", err)
			}
			mergedRaw, err := op.ApplyMergePatch(curRaw, patchRaw)
			if err != nil {
				return up, err
			}
			var decoded map[string]any
			if err := json.Unmarshal(mergedRaw, &decoded); err != nil {
				return up, errs.Wrap(errs.CodeInvalidArgument, "merged extra must be a JSON object", err)
			}
			for k := range cur.Extra {
				if _, ok := decoded[k]; !ok {
					merged[k] = nil
				}
			}
			for k, v := range decoded {
				merged[k] = v
			}
		}
		up.Extra = merged
	}
	return up, nil
}

func handlePaperConfirm(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperConfirmIn) (PaperGetOut, error) {
	libStore, err := requirePaperLibStore(deps)
	if err != nil {
		return PaperGetOut{}, err
	}
	kind, val, err := in.Selector.Validate()
	if err != nil {
		return PaperGetOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, common, caller, "paper.confirm", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return "", err
			}
			rec, err := loadPaperRecordInTx(ctx, tx, paperID)
			if err != nil {
				return "", mapDomainError(err)
			}
			if err := op.CheckRevision(in.ExpectedRevision, rec.revision); err != nil {
				return "", err
			}
			statusOK := model.StatusOK
			updated, err := libStore.UpdatePaperTx(ctx, tx, paperID, library.PaperUpdate{
				Status: &statusOK,
			})
			if err != nil {
				return "", mapDomainError(err)
			}
			if err := common.enqueueRematchRefsTx(ctx, tx); err != nil {
				return "", err
			}
			return updated.ID, nil
		},
		func(ctx context.Context, paperID string, replayed bool) (PaperGetOut, error) {
			if !replayed {
				common.publishPaper(paperID)
			}
			return loadPaperGetOutInReadTx(ctx, deps.DB, deps.libraryDir(ctx), caller, paperID, caller.CanSeeTrash())
		},
	)
}

func handlePaperDelete(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperDeleteIn) (PaperDeleteOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperDeleteOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	if _, err := in.Scope.Validate(true); err != nil {
		return PaperDeleteOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (PaperDeleteOut, error) {
			ids, err := resolveVisibleScopePaperIDsTx(ctx, tx, in.Scope, true, caller.CanSeePrivate(), false, false)
			if err != nil {
				return PaperDeleteOut{}, err
			}
			targets, err := loadPaperPlanTargetsTx(ctx, tx, ids)
			if err != nil {
				return PaperDeleteOut{}, err
			}
			token, err := computePlanToken("paper.delete", targets)
			if err != nil {
				return PaperDeleteOut{}, err
			}
			changes := make([]op.DryRunChange, 0, len(ids))
			for _, id := range ids {
				changes = append(changes, op.DryRunChange{Kind: "softDeletePaper", Target: id})
			}
			return PaperDeleteOut{
				DeletedIDs: ids,
				DryRun:     true,
				PlanToken:  token,
				Changes:    changes,
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, common, caller, "paper.delete", in.RequestID, hashIn,
		func(tx *sql.Tx) ([]string, error) {
			ids, err := resolveVisibleScopePaperIDsTx(ctx, tx, in.Scope, true, caller.CanSeePrivate(), false, false)
			if err != nil {
				return nil, err
			}
			targets, err := loadPaperPlanTargetsTx(ctx, tx, ids)
			if err != nil {
				return nil, err
			}
			if err := verifyPlanTokenMode("paper.delete", in.PlanToken, targets, !isExplicitIDsScope(in.Scope)); err != nil {
				return nil, err
			}
			if len(ids) == 0 {
				return []string{}, nil
			}
			changed, err := library.SoftDeletePapersTx(ctx, tx, common.nowMilli(), ids)
			if err != nil {
				return nil, mapDomainError(err)
			}
			if err := common.enqueueRematchRefsTx(ctx, tx); err != nil {
				return nil, err
			}
			if changed == nil {
				changed = []string{}
			}
			return changed, nil
		},
		func(_ context.Context, changed []string, replayed bool) (PaperDeleteOut, error) {
			if !replayed && len(changed) > 0 {
				common.publishPaper(changed...)
			}
			if changed == nil {
				changed = []string{}
			}
			return PaperDeleteOut{DeletedIDs: changed}, nil
		},
	)
}

func resolveTrashRestoreTargetsTx(ctx context.Context, q rowQueryer, caller op.Caller, in PaperRestoreIn) ([]string, error) {
	if !caller.CanSeeTrash() {
		return nil, errs.New(errs.CodePolicyDenied, "trash access is not permitted for this caller").WithCommitState(errs.CommitNotCommitted)
	}
	hasSel := in.Selector != nil
	hasScope := in.Scope != nil
	if hasSel == hasScope {
		return nil, errs.New(errs.CodeInvalidArgument, "provide exactly one of selector or scope").WithCommitState(errs.CommitNotCommitted)
	}
	if hasSel {
		kind, val, err := in.Selector.Validate()
		if err != nil {
			return nil, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		id, err := resolveVisiblePaperSelector(ctx, q, kind, val, caller.CanSeePrivate(), true)
		if err != nil {
			return nil, err
		}
		var deletedAt sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT deleted_at FROM papers WHERE id = ?`, id).Scan(&deletedAt); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "check paper trash status", err)
		}
		if !deletedAt.Valid {
			return []string{}, nil
		}
		return []string{id}, nil
	}
	return resolveVisibleScopePaperIDsTx(ctx, q, *in.Scope, true, caller.CanSeePrivate(), true, true)
}

func handlePaperRestore(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperRestoreIn) (PaperRestoreOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperRestoreOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (PaperRestoreOut, error) {
			ids, err := resolveTrashRestoreTargetsTx(ctx, tx, caller, in)
			if err != nil {
				return PaperRestoreOut{}, err
			}
			targets, err := loadPaperPlanTargetsTx(ctx, tx, ids)
			if err != nil {
				return PaperRestoreOut{}, err
			}
			token, err := computePlanToken("paper.restore", targets)
			if err != nil {
				return PaperRestoreOut{}, err
			}
			changes := make([]op.DryRunChange, 0, len(ids))
			for _, id := range ids {
				changes = append(changes, op.DryRunChange{Kind: "restorePaper", Target: id})
			}
			return PaperRestoreOut{
				Restored:  []PaperRestoreItemOut{},
				DryRun:    true,
				PlanToken: token,
				Changes:   changes,
			}, nil
		})
	}

	type restoreRefItem struct {
		PaperID               string                   `json:"paperId"`
		Duplicates            []DuplicateCandidateView `json:"duplicates,omitempty"`
		CitationKeyReassigned bool                     `json:"citationKeyReassigned,omitempty"`
	}
	type restoreRef struct {
		Items     []restoreRefItem `json:"items"`
		NotifyIDs []string         `json:"notifyIds"`
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, common, caller, "paper.restore", in.RequestID, hashIn,
		func(tx *sql.Tx) (restoreRef, error) {
			ids, err := resolveTrashRestoreTargetsTx(ctx, tx, caller, in)
			if err != nil {
				return restoreRef{}, err
			}
			targets, err := loadPaperPlanTargetsTx(ctx, tx, ids)
			if err != nil {
				return restoreRef{}, err
			}
			if err := verifyPlanTokenMode("paper.restore", in.PlanToken, targets, in.Scope != nil && !isExplicitIDsScope(*in.Scope)); err != nil {
				return restoreRef{}, err
			}
			out := restoreRef{}
			notifySeen := map[string]bool{}
			nowMs := common.nowMilli()
			for _, id := range ids {
				res, notifyIDs, err := library.RestorePaperTx(ctx, tx, nowMs, id)
				if err != nil {
					return restoreRef{}, mapDomainError(err)
				}
				if err := common.clearPaperCancelTx(ctx, tx, res.Paper.ID); err != nil {
					return restoreRef{}, err
				}
				dups, err := projectDuplicateCandidatesTx(ctx, tx, res.Duplicates, caller.CanSeePrivate())
				if err != nil {
					return restoreRef{}, err
				}
				out.Items = append(out.Items, restoreRefItem{
					PaperID:               res.Paper.ID,
					Duplicates:            dups,
					CitationKeyReassigned: res.CitationKeyReassigned,
				})
				for _, nid := range notifyIDs {
					if !notifySeen[nid] {
						notifySeen[nid] = true
						out.NotifyIDs = append(out.NotifyIDs, nid)
					}
				}
			}
			if len(out.Items) > 0 {
				if err := common.enqueueRematchRefsTx(ctx, tx); err != nil {
					return restoreRef{}, err
				}
			}
			return out, nil
		},
		func(ctx context.Context, ref restoreRef, replayed bool) (PaperRestoreOut, error) {
			if !replayed && len(ref.NotifyIDs) > 0 {
				common.publishPaper(ref.NotifyIDs...)
			}
			out := PaperRestoreOut{
				Restored: make([]PaperRestoreItemOut, 0, len(ref.Items)),
			}
			for _, item := range ref.Items {
				pOut, err := loadPaperGetOutInReadTx(ctx, deps.DB, deps.libraryDir(ctx), caller, item.PaperID, false)
				if err != nil {
					if errs.FromError(err).Code == errs.CodeNotFound {
						continue
					}
					return PaperRestoreOut{}, err
				}
				out.Restored = append(out.Restored, PaperRestoreItemOut{
					Paper:                 pOut,
					Duplicates:            item.Duplicates,
					CitationKeyReassigned: item.CitationKeyReassigned,
				})
			}
			return out, nil
		},
	)
}

func handlePaperPurge(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperPurgeIn) (PaperPurgeOut, error) {
	if !caller.CanSeeTrash() {
		return PaperPurgeOut{}, errs.New(errs.CodePolicyDenied, "trash purge is not permitted for this caller").WithCommitState(errs.CommitNotCommitted)
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperPurgeOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()
	if in.Selector != nil && in.EmptyTrash {
		return PaperPurgeOut{}, errs.New(errs.CodeInvalidArgument, "selector and emptyTrash are mutually exclusive").WithCommitState(errs.CommitNotCommitted)
	}

	previewIDs := func(q rowQueryer) ([]string, error) {
		privClause := ""
		if !caller.CanSeePrivate() {
			privClause = " AND private = 0"
		}
		if in.Selector != nil {
			kind, val, err := in.Selector.Validate()
			if err != nil {
				return nil, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
			}
			id, err := resolveVisiblePaperSelector(ctx, q, kind, val, caller.CanSeePrivate(), true)
			if err != nil {
				return nil, err
			}
			var deletedAt sql.NullInt64
			if err := q.QueryRowContext(ctx, `SELECT deleted_at FROM papers WHERE id = ?`, id).Scan(&deletedAt); err != nil {
				return nil, errs.Wrap(errs.CodeInternal, "check purge paper status", err)
			}
			if !deletedAt.Valid {
				return nil, errs.New(errs.CodeInvalidArgument, "paper must be soft-deleted before purging").WithCommitState(errs.CommitNotCommitted)
			}
			return []string{id}, nil
		}
		where := `deleted_at IS NOT NULL` + privClause
		var args []any
		if !in.EmptyTrash {
			days := in.RetentionDays
			if days <= 0 {
				days = int(library.DefaultTrashRetention / (24 * time.Hour))
			}
			cutoff := common.nowFunc()().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
			where += ` AND deleted_at <= ?`
			args = append(args, cutoff)
		}
		rows, err := q.QueryContext(ctx, `SELECT id FROM papers WHERE `+where+` ORDER BY deleted_at ASC, id ASC`, args...)
		if err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "find papers to purge", err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, errs.Wrap(errs.CodeInternal, "scan purge paper id", err)
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (PaperPurgeOut, error) {
			ids, err := previewIDs(tx)
			if err != nil {
				return PaperPurgeOut{}, err
			}
			targets, err := loadPaperPlanTargetsTx(ctx, tx, ids)
			if err != nil {
				return PaperPurgeOut{}, err
			}
			token, err := computePlanToken("paper.purge", struct {
				Targets       []paperPlanTarget `json:"targets"`
				EmptyTrash    bool              `json:"emptyTrash"`
				RetentionDays int               `json:"retentionDays"`
			}{Targets: targets, EmptyTrash: in.EmptyTrash, RetentionDays: in.RetentionDays})
			if err != nil {
				return PaperPurgeOut{}, err
			}
			changes := make([]op.DryRunChange, 0, len(ids))
			for _, id := range ids {
				changes = append(changes, op.DryRunChange{Kind: "purgePaper", Target: id})
			}
			if ids == nil {
				ids = []string{}
			}
			return PaperPurgeOut{
				PurgedPaperIDs:  ids,
				AttachmentPaths: []string{},
				DryRun:          true,
				PlanToken:       token,
				Changes:         changes,
			}, nil
		})
	}

	if sdb := common.storeDB(); sdb != nil {
		purgeLock, err := sdb.AcquireTrashPurgeLock()
		if err != nil {
			return PaperPurgeOut{}, errs.New(errs.CodeBusy, "cannot purge trash while backup is active").WithCommitState(errs.CommitNotCommitted)
		}
		defer func() {
			_ = purgeLock.Close()
		}()
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	var deletedChunkIDs []int64
	var purgedPublic bool
	return runProjectedWrite(ctx, common, caller, "paper.purge", in.RequestID, hashIn,
		func(tx *sql.Tx) (library.PurgeResult, error) {
			ids, err := previewIDs(tx)
			if err != nil {
				return library.PurgeResult{}, err
			}
			targets, err := loadPaperPlanTargetsTx(ctx, tx, ids)
			if err != nil {
				return library.PurgeResult{}, err
			}
			if err := verifyPlanTokenMode("paper.purge", in.PlanToken, struct {
				Targets       []paperPlanTarget `json:"targets"`
				EmptyTrash    bool              `json:"emptyTrash"`
				RetentionDays int               `json:"retentionDays"`
			}{Targets: targets, EmptyTrash: in.EmptyTrash, RetentionDays: in.RetentionDays}, in.Selector == nil); err != nil {
				return library.PurgeResult{}, err
			}
			if len(ids) == 0 {
				return library.PurgeResult{
					PurgedPaperIDs:  []string{},
					AttachmentPaths: []string{},
				}, nil
			}
			ph, idArgs := library.InPlaceholders(ids)
			deletedChunkIDs, _ = collectChunkIDsWhereTx(ctx, tx, `paper_id IN (`+ph+`)`, idArgs...)
			var publicCount int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE private = 0 AND id IN (`+ph+`)`, idArgs...).Scan(&publicCount); err != nil {
				return library.PurgeResult{}, errs.Wrap(errs.CodeInternal, "count public papers to purge", err)
			}
			purgedPublic = publicCount > 0
			var combined library.PurgeResult
			nowMs := common.nowMilli()
			if len(ids) == 1 {
				combined, err = library.PurgePaperTx(ctx, tx, nowMs, ids[0])
				if err != nil {
					return library.PurgeResult{}, mapDomainError(err)
				}
			} else if in.EmptyTrash && caller.CanSeePrivate() {
				combined, err = library.EmptyTrashTx(ctx, tx, nowMs)
				if err != nil {
					return library.PurgeResult{}, mapDomainError(err)
				}
			} else {
				for _, id := range ids {
					res, err := library.PurgePaperTx(ctx, tx, nowMs, id)
					if err != nil {
						return library.PurgeResult{}, mapDomainError(err)
					}
					combined.PurgedPaperIDs = append(combined.PurgedPaperIDs, res.PurgedPaperIDs...)
					combined.AttachmentPaths = append(combined.AttachmentPaths, res.AttachmentPaths...)
					combined.ManagedAttachments = append(combined.ManagedAttachments, res.ManagedAttachments...)
				}
			}
			if combined.PurgedPaperIDs == nil {
				combined.PurgedPaperIDs = []string{}
			}
			if combined.AttachmentPaths == nil {
				combined.AttachmentPaths = []string{}
			}
			return combined, nil
		},
		func(ctx context.Context, res library.PurgeResult, replayed bool) (PaperPurgeOut, error) {
			if !replayed {
				common.deleteVectors(deletedChunkIDs)
				if sdb := common.storeDB(); sdb != nil {
					if libDir := common.libraryDir(ctx); libDir != "" {
						_ = files.FlushPendingDeletesLocked(ctx, sdb, libDir)
					}
				}
				if len(res.PurgedPaperIDs) > 0 {
					common.publishPaper(res.PurgedPaperIDs...)
					if purgedPublic {
						common.publishPaperHint()
					}
				}
			}
			return PaperPurgeOut{
				PurgedPaperIDs:  res.PurgedPaperIDs,
				AttachmentPaths: res.AttachmentPaths,
			}, nil
		},
	)
}

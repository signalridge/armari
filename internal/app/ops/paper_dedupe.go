package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/errs"
)

func handlePaperDuplicates(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperDuplicatesIn) (PaperDuplicatesOut, error) {
	libStore, err := requirePaperLibStore(deps)
	if err != nil {
		return PaperDuplicatesOut{}, err
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperDuplicatesOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}

	var cands []library.DuplicateCandidate
	if in.Selector != nil {
		kind, val, err := in.Selector.Validate()
		if err != nil {
			return PaperDuplicatesOut{}, err
		}
		paperID, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (string, error) {
			return resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), caller.CanSeeTrash())
		})
		if err != nil {
			return PaperDuplicatesOut{}, err
		}
		cands, err = libStore.FindDuplicates(ctx, paperID)
		if err != nil {
			return PaperDuplicatesOut{}, mapDomainError(err)
		}
	} else {
		if strings.TrimSpace(in.DOI) == "" && strings.TrimSpace(in.ArXivID) == "" && strings.TrimSpace(in.Title) == "" {
			return PaperDuplicatesOut{}, errs.New(errs.CodeInvalidArgument, "selector or at least one of doi, arxivId, title is required")
		}
		cands, err = libStore.FindDuplicateCandidates(ctx, library.DuplicateQuery{
			DOI:     in.DOI,
			ArXivID: in.ArXivID,
			Title:   in.Title,
			Year:    in.Year,
		})
		if err != nil {
			return PaperDuplicatesOut{}, mapDomainError(err)
		}
	}

	filtered, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) ([]DuplicateCandidateView, error) {
		return projectDuplicateCandidatesTx(ctx, tx, cands, caller.CanSeePrivate())
	})
	if err != nil {
		return PaperDuplicatesOut{}, err
	}
	return PaperDuplicatesOut{Items: filtered}, nil
}

func projectDuplicateCandidatesTx(ctx context.Context, q rowQueryer, cands []library.DuplicateCandidate, allowPrivate bool) ([]DuplicateCandidateView, error) {
	if len(cands) == 0 {
		return []DuplicateCandidateView{}, nil
	}
	ids := make([]string, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.PaperID)
	}
	ph, args := library.InPlaceholders(ids)
	querySQL := `SELECT id FROM papers WHERE id IN (` + ph + `) AND deleted_at IS NULL`
	if !allowPrivate {
		querySQL += ` AND private = 0`
	}
	rows, err := q.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "filter visible duplicate candidates", err)
	}
	defer rows.Close()

	visible := make(map[string]bool, len(cands))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "scan duplicate candidate visibility", err)
		}
		visible[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "iterate duplicate candidates", err)
	}

	out := make([]DuplicateCandidateView, 0, len(cands))
	for _, c := range cands {
		if !visible[c.PaperID] {
			continue
		}
		out = append(out, DuplicateCandidateView{
			PaperID: c.PaperID,
			Title:   c.Title,
			Year:    c.Year,
			DOI:     c.DOI,
			ArXivID: c.ArXivID,
			Reason:  string(c.Reason),
		})
	}
	return out, nil
}

func handlePaperMerge(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperMergeIn) (PaperMergeOut, error) {
	if _, err := requirePaperLibStore(deps); err != nil {
		return PaperMergeOut{}, err
	}
	if strings.TrimSpace(in.KeepID) == "" || strings.TrimSpace(in.SourceID) == "" {
		return PaperMergeOut{}, errs.New(errs.CodeInvalidArgument, "keepId and sourceId are required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.KeepID == in.SourceID {
		return PaperMergeOut{}, errs.New(errs.CodeInvalidArgument, "cannot merge a paper with itself").WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()

	buildMergePlan := func(tx *sql.Tx) (any, error) {
		targets, err := loadPaperPlanTargetsTx(ctx, tx, []string{in.KeepID, in.SourceID})
		if err != nil {
			return nil, err
		}
		conflicts, err := library.FindMergeConflictsTx(ctx, tx, in.KeepID, in.SourceID)
		if err != nil {
			return nil, mapDomainError(err)
		}
		return struct {
			KeepID    string                                `json:"keepId"`
			SourceID  string                                `json:"sourceId"`
			Targets   []paperPlanTarget                     `json:"targets"`
			Conflicts []library.MergeExtractionEditConflict `json:"conflicts,omitzero"`
		}{
			KeepID:    in.KeepID,
			SourceID:  in.SourceID,
			Targets:   targets,
			Conflicts: conflicts,
		}, nil
	}

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (PaperMergeOut, error) {
			if err := ensureVisiblePaperID(ctx, tx, in.KeepID, caller.CanSeePrivate(), caller.CanSeeTrash()); err != nil {
				return PaperMergeOut{}, err
			}
			if err := ensureVisiblePaperID(ctx, tx, in.SourceID, caller.CanSeePrivate(), caller.CanSeeTrash()); err != nil {
				return PaperMergeOut{}, err
			}
			plan, err := buildMergePlan(tx)
			if err != nil {
				return PaperMergeOut{}, err
			}
			token, err := computePlanToken("paper.merge", plan)
			if err != nil {
				return PaperMergeOut{}, err
			}
			conflicts, err := library.FindMergeConflictsTx(ctx, tx, in.KeepID, in.SourceID)
			if err != nil {
				return PaperMergeOut{}, mapDomainError(err)
			}
			changes := []op.DryRunChange{
				{Kind: "mergeInto", Target: in.KeepID, Detail: fmt.Sprintf("take %d fields from %s", len(in.TakeFromSource), in.SourceID)},
				{Kind: "deleteSourcePaper", Target: in.SourceID},
			}
			return PaperMergeOut{
				DryRun:    true,
				PlanToken: token,
				Changes:   changes,
				Conflicts: conflicts,
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	var deletedChunkIDs []int64
	// mergeNeedsHint: a public paper disappeared from the remote view (the
	// source is always removed; the kept paper may have turned private) while
	// the survivor is private, so no public event announces it.
	var mergeNeedsHint bool
	return runProjectedWrite(ctx, common, caller, "paper.merge", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			if err := ensureVisiblePaperID(ctx, tx, in.KeepID, caller.CanSeePrivate(), caller.CanSeeTrash()); err != nil {
				return "", err
			}
			if err := ensureVisiblePaperID(ctx, tx, in.SourceID, caller.CanSeePrivate(), caller.CanSeeTrash()); err != nil {
				return "", err
			}
			plan, err := buildMergePlan(tx)
			if err != nil {
				return "", err
			}
			if err := verifyPlanTokenMode("paper.merge", in.PlanToken, plan, true); err != nil {
				return "", err
			}
			deletedChunkIDs, _ = collectChunkIDsWhereTx(ctx, tx,
				`(paper_id = ? AND kind IN (?, ?)) OR (paper_id = ? AND attachment_id IS NULL)`,
				in.KeepID, chunk.KindNote, chunk.KindAbstract, in.SourceID,
			)
			var keepPrivate, sourcePrivate bool
			if err := tx.QueryRowContext(ctx, `SELECT private FROM papers WHERE id = ?`, in.KeepID).Scan(&keepPrivate); err != nil {
				return "", errs.Wrap(errs.CodeInternal, "read kept paper privacy", err)
			}
			if err := tx.QueryRowContext(ctx, `SELECT private FROM papers WHERE id = ?`, in.SourceID).Scan(&sourcePrivate); err != nil {
				return "", errs.Wrap(errs.CodeInternal, "read source paper privacy", err)
			}
			var overrides *library.PaperUpdate
			if in.CitationKey != nil || in.Status != nil {
				overrides = &library.PaperUpdate{
					CitationKey: in.CitationKey,
					Status:      in.Status,
				}
			}
			merged, err := library.MergePapersTx(ctx, tx, common.nowMilli(), in.KeepID, in.SourceID, library.MergeOptions{
				TakeFromSource:            in.TakeFromSource,
				Overrides:                 overrides,
				ExtractionEditResolutions: in.ExtractionEditResolutions,
			})
			if err != nil {
				return "", mapDomainError(err)
			}
			mergeNeedsHint = merged.Private && (!keepPrivate || !sourcePrivate)
			notes, err := library.ListNotesTx(ctx, tx, merged.ID)
			if err != nil {
				return "", mapDomainError(err)
			}
			if _, err := chunk.ReplacePaperNotesTx(ctx, tx, merged.ID, notes, chunk.Options{}); err != nil {
				return "", errs.Wrap(errs.CodeInternal, "sync merged note chunks", err)
			}
			if _, err := chunk.ReplacePaperAbstractTx(ctx, tx, merged.ID, merged.Abstract, chunk.Options{}); err != nil {
				return "", errs.Wrap(errs.CodeInternal, "sync merged abstract chunks", err)
			}
			if err := enqueuePaperEmbedTx(ctx, common, tx, merged.ID); err != nil {
				return "", err
			}
			if err := common.enqueueRematchRefsTx(ctx, tx); err != nil {
				return "", err
			}
			return merged.ID, nil
		},
		func(ctx context.Context, keepID string, replayed bool) (PaperMergeOut, error) {
			if !replayed {
				common.deleteVectors(deletedChunkIDs)
				common.publishPaper(keepID, in.SourceID)
				if mergeNeedsHint {
					common.publishPaperHint()
				}
			}
			pOut, err := loadPaperGetOutInReadTx(ctx, deps.DB, deps.libraryDir(ctx), caller, keepID, caller.CanSeeTrash())
			if err != nil {
				return PaperMergeOut{}, err
			}
			return PaperMergeOut{Paper: &pOut}, nil
		},
	)
}

func handlePaperRefresh(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperRefreshIn) (PaperRefreshOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperRefreshOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	if _, err := in.Scope.Validate(true); err != nil {
		return PaperRefreshOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()

	idErr := common.checkPrivacy(privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier}, nil)
	titleErr := common.checkPrivacy(privacy.RequestMeta{Kind: privacy.KindScrapeTitle}, nil)
	if idErr != nil && titleErr != nil {
		return PaperRefreshOut{}, idErr
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type refreshRef struct {
		Jobs []model.Job `json:"jobs"`
	}

	return runProjectedWrite(ctx, common, caller, "paper.refresh", in.RequestID, hashIn,
		func(tx *sql.Tx) (refreshRef, error) {
			ids, err := resolveVisibleScopePaperIDsTx(ctx, tx, in.Scope, true, caller.CanSeePrivate(), false, false)
			if err != nil {
				return refreshRef{}, err
			}
			slices.Sort(ids)
			jobs := make([]model.Job, 0, len(ids))
			for _, pid := range ids {
				var doi, arxivID sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT doi, arxiv_id FROM papers WHERE id = ?`, pid).Scan(&doi, &arxivID); err != nil {
					return refreshRef{}, errs.Wrap(errs.CodeInternal, "load paper identifiers for refresh", err)
				}
				payload, err := json.Marshal(struct {
					PaperID string `json:"paper_id"`
					DOI     string `json:"doi,omitempty"`
					ArXivID string `json:"arxiv_id,omitempty"`
				}{
					PaperID: pid,
					DOI:     doi.String,
					ArXivID: arxivID.String,
				})
				if err != nil {
					return refreshRef{}, errs.Wrap(errs.CodeInternal, "marshal refresh scrape payload", err)
				}
				job, enqueued, err := common.enqueueTx(ctx, tx, TxEnqueueRequest{
					Kind:      model.JobScrape,
					PaperID:   pid,
					Payload:   payload,
					DedupeKey: fmt.Sprintf("%s:%s:refresh:%d", model.JobScrape, pid, common.nowMilli()),
				})
				if err != nil {
					return refreshRef{}, err
				}
				if enqueued {
					jobs = append(jobs, job)
				}
			}
			return refreshRef{Jobs: jobs}, nil
		},
		func(_ context.Context, ref refreshRef, replayed bool) (PaperRefreshOut, error) {
			if !replayed && len(ref.Jobs) > 0 {
				jobIDs := make([]string, 0, len(ref.Jobs))
				for _, j := range ref.Jobs {
					jobIDs = append(jobIDs, j.ID)
				}
				common.publishJob(jobIDs...)
			}
			jobs := ref.Jobs
			if jobs == nil {
				jobs = []model.Job{}
			}
			return PaperRefreshOut{
				QueuedCount: len(jobs),
				Jobs:        jobs,
			}, nil
		},
	)
}

func enqueuePaperEmbedTx(ctx context.Context, common CommonDeps, tx *sql.Tx, paperID string) error {
	_, _, err := common.enqueueEmbedTx(ctx, tx, paperID)
	return err
}

func handlePaperDownloadPDF(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperDownloadPDFIn) (PaperDownloadPDFOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperDownloadPDFOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	kind, val, err := in.Selector.Validate()
	if err != nil {
		return PaperDownloadPDFOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	common := deps.common()
	hashIn := in
	hashIn.RequestID = ""

	type downloadRef struct {
		Queued   bool                      `json:"queued"`
		Reason   string                    `json:"reason,omitempty"`
		Evidence *model.OpenAccessEvidence `json:"evidence,omitempty"`
		Job      *model.Job                `json:"job,omitempty"`
	}

	return runProjectedWrite(ctx, common, caller, "paper.download-pdf", in.RequestID, hashIn,
		func(tx *sql.Tx) (downloadRef, error) {
			paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), false)
			if err != nil {
				return downloadRef{}, err
			}
			rec, err := loadPaperRecordInTx(ctx, tx, paperID)
			if err != nil {
				return downloadRef{}, mapDomainError(err)
			}
			var hasMain int
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM attachments WHERE paper_id = ? AND role = 'main')`, paperID).Scan(&hasMain); err != nil {
				return downloadRef{}, errs.Wrap(errs.CodeInternal, "check main attachment", err)
			}
			if hasMain == 1 {
				return downloadRef{Queued: false, Reason: "already_has_pdf"}, nil
			}
			ev, hasOA := model.VerifiedPaperOpenAccessEvidence(rec.paper)
			if !hasOA {
				return downloadRef{}, errs.New(errs.CodePolicyDenied, "no open-access PDF evidence available for this paper").WithCommitState(errs.CommitNotCommitted)
			}
			targetURL, err := url.Parse(ev.URL)
			if err != nil || !strings.EqualFold(targetURL.Scheme, "https") || targetURL.Hostname() == "" {
				return downloadRef{}, errs.New(errs.CodePolicyDenied, "open-access PDF URL must be a valid https URL").WithCommitState(errs.CommitNotCommitted)
			}
			if err := common.checkPrivacy(privacy.RequestMeta{
				Kind:    privacy.KindFetchPDF,
				PaperID: rec.paper.ID,
				Private: rec.paper.Private,
				Source:  ev.Source,
			}, targetURL); err != nil {
				return downloadRef{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
			}
			if err := common.clearPaperCancelTx(ctx, tx, rec.paper.ID); err != nil {
				return downloadRef{}, err
			}
			payload, err := json.Marshal(struct {
				PaperID string `json:"paper_id"`
				ArXivID string `json:"arxiv_id,omitempty"`
				OAURL   string `json:"open_access_pdf_url,omitempty"`
			}{
				PaperID: rec.paper.ID,
				ArXivID: rec.paper.ArXivID,
				OAURL:   ev.URL,
			})
			if err != nil {
				return downloadRef{}, errs.Wrap(errs.CodeInternal, "marshal fetch_pdf payload", err)
			}
			job, enqueued, err := common.enqueueTx(ctx, tx, TxEnqueueRequest{
				Kind:      model.JobFetchPDF,
				PaperID:   rec.paper.ID,
				Payload:   payload,
				DedupeKey: fmt.Sprintf("%s:%s:manual", model.JobFetchPDF, rec.paper.ID),
			})
			if err != nil {
				return downloadRef{}, err
			}
			evCopy := ev
			if !enqueued || job.ID == "" {
				return downloadRef{Queued: false, Reason: "already_queued", Evidence: &evCopy}, nil
			}
			return downloadRef{Queued: true, Evidence: &evCopy, Job: &job}, nil
		},
		func(_ context.Context, ref downloadRef, replayed bool) (PaperDownloadPDFOut, error) {
			if !replayed && ref.Queued && ref.Job != nil {
				common.publishJob(ref.Job.ID)
			}
			return PaperDownloadPDFOut{
				Queued:   ref.Queued,
				Reason:   ref.Reason,
				Evidence: ref.Evidence,
				Job:      ref.Job,
			}, nil
		},
	)
}

type paperPlanTarget struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

func loadPaperPlanTargetsTx(ctx context.Context, q rowQueryer, ids []string) ([]paperPlanTarget, error) {
	if len(ids) == 0 {
		return []paperPlanTarget{}, nil
	}
	sortedIDs := append([]string{}, ids...)
	slices.Sort(sortedIDs)
	ph, args := library.InPlaceholders(sortedIDs)
	rows, err := q.QueryContext(ctx, `SELECT id, revision FROM papers WHERE id IN (`+ph+`) ORDER BY id ASC`, args...)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "load paper revisions for plan token", err)
	}
	defer rows.Close()

	out := make([]paperPlanTarget, 0, len(sortedIDs))
	for rows.Next() {
		var t paperPlanTarget
		if err := rows.Scan(&t.ID, &t.Revision); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "scan paper revision for plan token", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "iterate paper revisions for plan token", err)
	}
	return out, nil
}

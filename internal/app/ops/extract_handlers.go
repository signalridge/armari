package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

func handleExtractionGet(ctx context.Context, deps ExtractDeps, caller op.Caller, in ExtractionGetIn) (ExtractionViewOut, error) {
	if deps.Extract == nil {
		return ExtractionViewOut{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return ExtractionViewOut{}, err
	}
	schemaID := resolveExtractSchemaID(in.SchemaID)
	view, err := deps.Extract.GetExtraction(ctx, paperID, schemaID)
	if err != nil {
		return ExtractionViewOut{}, mapExtractErr(err)
	}
	return projectExtractionView(view, caller), nil
}

func handleExtractionRun(ctx context.Context, deps ExtractDeps, caller op.Caller, in ExtractionRunIn) (op.AsyncOutcome[ExtractionViewOut], error) {
	if deps.Extract == nil {
		return op.AsyncOutcome[ExtractionViewOut]{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	if deps.Jobs == nil {
		return op.AsyncOutcome[ExtractionViewOut]{}, errs.New(errs.CodeUnavailable, "job queue is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return op.AsyncOutcome[ExtractionViewOut]{}, err
	}

	remoteLLM := isExtractionLLMRemote(ctx, deps)
	if remoteLLM && (len(caller.Scopes) > 0 || caller.IsRemote() || caller.Transport == op.TransportHTTP || caller.Transport == op.TransportMCPHTTP) {
		if !caller.HasScope(op.ScopeOnline) {
			return op.AsyncOutcome[ExtractionViewOut]{}, errs.New(errs.CodeInsufficientScope, "missing required scope \"armari:online\"").
				WithDetail("requiredScope", string(op.ScopeOnline))
		}
	}

	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return op.AsyncOutcome[ExtractionViewOut]{}, err
	}

	var isPrivate int
	if err := deps.DB.Reader().QueryRowContext(ctx, `SELECT private FROM papers WHERE id = ?`, paperID).Scan(&isPrivate); err == nil {
		if isPrivate != 0 && remoteLLM {
			return op.AsyncOutcome[ExtractionViewOut]{}, errs.New(errs.CodePolicyDenied, "private papers cannot be sent to a non-loopback LLM")
		}
	}

	schemaID := resolveExtractSchemaID(in.SchemaID)
	payload, _ := json.Marshal(map[string]any{
		"paper_id":  paperID,
		"schema_id": schemaID,
		"force":     in.Force,
	})
	dedupeKey := extractJobDedupeKey(paperID, schemaID, in.Force, in.RequestID)

	inputHash, err := hashOpInput(struct {
		PaperID  string
		SchemaID string
		Force    bool
	}{paperID, schemaID, in.Force})
	if err != nil {
		return op.AsyncOutcome[ExtractionViewOut]{}, err
	}

	var replayed bool
	job, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "extraction.run", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (model.Job, error) {
			j, err := deps.Jobs.EnqueueJobTx(ctx, tx, EnqueueJobInput{
				Kind:      model.JobExtract,
				PaperID:   paperID,
				Payload:   payload,
				DedupeKey: dedupeKey,
				Priority:  10,
			})
			if err != nil {
				return model.Job{}, mapPipelineErr(err)
			}
			return j, nil
		},
		func(_ context.Context, j model.Job, rep bool) (model.Job, error) {
			replayed = rep
			return j, nil
		},
	)
	if err != nil {
		return op.AsyncOutcome[ExtractionViewOut]{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Bus, event.DomainJob, job.ID)
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	return awaitJobShort(ctx, deps.Jobs, deps.Bus, shortWait, in.RequestID, job, func(doneJob model.Job) (ExtractionViewOut, error) {
		switch doneJob.Status {
		case model.JobFailed:
			return ExtractionViewOut{}, errs.New(errs.CodeInternal, doneJob.Error)
		case model.JobCanceled:
			return ExtractionViewOut{}, errs.New(errs.CodeCanceled, "extraction job canceled")
		case model.JobSkipped:
			return ExtractionViewOut{}, errs.New(errs.CodeUnavailable, "extraction job skipped: "+doneJob.Error)
		}
		view, vErr := deps.Extract.GetExtraction(ctx, paperID, schemaID)
		if vErr != nil {
			return ExtractionViewOut{}, mapExtractErr(vErr)
		}
		emitDomainEvent(deps.Bus, event.DomainPaper, paperID)
		return projectExtractionView(view, caller), nil
	})
}

func handleExtractionExport(ctx context.Context, deps ExtractDeps, caller op.Caller, in ExtractionExportIn) (ExtractionExportOut, error) {
	if deps.Extract == nil {
		return ExtractionExportOut{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return ExtractionExportOut{}, err
	}
	schemaID := resolveExtractSchemaID(in.SchemaID)
	format := strings.ToLower(strings.TrimSpace(in.Format))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "markdown" && format != "md" {
		return ExtractionExportOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported export format %q", in.Format))
	}
	if format == "md" {
		format = "markdown"
	}

	view, err := deps.Extract.GetExtraction(ctx, paperID, schemaID)
	if err != nil {
		return ExtractionExportOut{}, mapExtractErr(err)
	}
	var text string
	if format == "markdown" {
		text = extract.ExportMarkdown(view)
	} else {
		raw, expErr := extract.ExportJSON(view)
		if expErr != nil {
			return ExtractionExportOut{}, errs.Wrap(errs.CodeInternal, "export extraction JSON", expErr)
		}
		text = string(raw)
	}
	return ExtractionExportOut{
		PaperID:   view.PaperID,
		SchemaID:  view.SchemaID,
		Format:    format,
		Extracted: view.Extracted,
		Text:      text,
	}, nil
}

func runExtractEditOp(
	ctx context.Context,
	deps ExtractDeps,
	caller op.Caller,
	opName string,
	meta op.WriteMeta,
	sel op.Selector,
	rawSchemaID string,
	path string,
	rawIn any,
	mutate func(tx *sql.Tx, paperID, schemaID string) error,
) (ExtractionEditOut, error) {
	if deps.Extract == nil {
		return ExtractionEditOut{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return ExtractionEditOut{}, err
	}
	if strings.TrimSpace(path) == "" {
		return ExtractionEditOut{}, errs.New(errs.CodeInvalidArgument, "path is required")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, sel, false)
	if err != nil {
		return ExtractionEditOut{}, err
	}
	schemaID := resolveExtractSchemaID(rawSchemaID)
	inputHash, err := hashOpInput(rawIn)
	if err != nil {
		return ExtractionEditOut{}, err
	}

	type editRef struct {
		PaperID  string `json:"paperId"`
		SchemaID string `json:"schemaId"`
		Path     string `json:"path"`
		Revision int64  `json:"revision"`
	}

	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, opName, meta),
		inputHash,
		func(tx *sql.Tx) (editRef, error) {
			var curRev int64
			if err := tx.QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, paperID).Scan(&curRev); err != nil {
				return editRef{}, fmt.Errorf("load paper revision: %w", err)
			}
			if err := op.CheckRevision(meta.ExpectedRevision, curRev); err != nil {
				return editRef{}, err
			}
			if err := mutate(tx, paperID, schemaID); err != nil {
				return editRef{}, mapExtractErr(err)
			}
			nextRev := curRev + 1
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET revision = ?, updated_at = ? WHERE id = ?`, nextRev, time.Now().UnixMilli(), paperID); err != nil {
				return editRef{}, fmt.Errorf("bump paper revision: %w", err)
			}
			return editRef{PaperID: paperID, SchemaID: schemaID, Path: path, Revision: nextRev}, nil
		},
		func(_ context.Context, ref editRef, replayed bool) (ExtractionEditOut, error) {
			if !replayed {
				emitDomainEvent(deps.Bus, event.DomainPaper, ref.PaperID)
			}
			return ExtractionEditOut{
				OK:       true,
				PaperID:  ref.PaperID,
				SchemaID: ref.SchemaID,
				Path:     ref.Path,
				Revision: ref.Revision,
			}, nil
		},
	)
}

func handleExtractionSchemaList(ctx context.Context, deps ExtractDeps) (ExtractionSchemaListOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return ExtractionSchemaListOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	rows, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) ([]ExtractionSchemaView, error) {
		r, err := tx.QueryContext(ctx, `
			SELECT id, name, version, builtin
			FROM extraction_schemas
			ORDER BY builtin DESC, id ASC
		`)
		if err != nil {
			return nil, fmt.Errorf("query extraction schemas: %w", err)
		}
		defer r.Close()
		out := []ExtractionSchemaView{}
		for r.Next() {
			var v ExtractionSchemaView
			var b int
			if err := r.Scan(&v.ID, &v.Name, &v.Version, &b); err != nil {
				return nil, fmt.Errorf("scan extraction schema: %w", err)
			}
			v.Builtin = b != 0
			out = append(out, v)
		}
		return out, r.Err()
	})
	if err != nil {
		return ExtractionSchemaListOut{}, err
	}
	return ExtractionSchemaListOut{Items: rows}, nil
}

type extractBatchPlan struct {
	SchemaID          string
	SchemaVersion     int
	TotalPapers       int
	TargetIDs         []string
	SkippedCached     int
	SkippedNoChunks   int
	SkippedPrivate    int
	EstimatedLLMCalls int
	Changes           []op.DryRunChange
	TokenPayload      any
}

func buildExtractionBatchPlanTx(
	ctx context.Context,
	tx *sql.Tx,
	caller op.Caller,
	schemaID string,
	scope op.Scope,
	force bool,
	modelID string,
	remoteLLM bool,
) (extractBatchPlan, error) {
	schemaVer, err := resolveExtractionSchemaVersionTx(ctx, tx, schemaID)
	if err != nil {
		return extractBatchPlan{}, err
	}
	ids, err := resolveVisibleScopePaperIDsTx(ctx, tx, scope, true, caller.CanSeePrivate(), false, false)
	if err != nil {
		return extractBatchPlan{}, err
	}
	slices.Sort(ids)

	plan := extractBatchPlan{
		SchemaID:      schemaID,
		SchemaVersion: schemaVer,
		TotalPapers:   len(ids),
		TargetIDs:     []string{},
		Changes:       []op.DryRunChange{},
	}

	for _, pid := range ids {
		var isPriv int
		if err := tx.QueryRowContext(ctx, `SELECT private FROM papers WHERE id = ?`, pid).Scan(&isPriv); err != nil {
			return extractBatchPlan{}, errs.Wrap(errs.CodeInternal, "load paper privacy", err)
		}
		if isPriv != 0 && remoteLLM {
			plan.SkippedPrivate++
			continue
		}
		chunks, err := loadPaperChunksForEstimateTx(ctx, tx, pid)
		if err != nil {
			return extractBatchPlan{}, err
		}
		if len(chunks) == 0 {
			plan.SkippedNoChunks++
			continue
		}
		if !force {
			inputHash := extract.ComputeChunksInputHash(schemaID, schemaVer, chunks)
			cached, err := hasCachedExtractionTx(ctx, tx, pid, schemaID, schemaVer, modelID, inputHash)
			if err != nil {
				return extractBatchPlan{}, err
			}
			if cached {
				plan.SkippedCached++
				continue
			}
		}
		calls := extract.EstimateSegmentCount(chunks, extract.DefaultMaxInputTokens)
		plan.EstimatedLLMCalls += calls
		plan.TargetIDs = append(plan.TargetIDs, pid)
		plan.Changes = append(plan.Changes, op.DryRunChange{
			Kind:   "extract",
			Target: pid,
			Detail: fmt.Sprintf("%d LLM calls", calls),
		})
	}

	plan.TokenPayload = struct {
		SchemaID      string   `json:"schemaId"`
		SchemaVersion int      `json:"schemaVersion"`
		Force         bool     `json:"force"`
		TargetIDs     []string `json:"targetIds"`
	}{
		SchemaID:      schemaID,
		SchemaVersion: schemaVer,
		Force:         force,
		TargetIDs:     plan.TargetIDs,
	}
	return plan, nil
}

func handleExtractionBatch(ctx context.Context, deps ExtractDeps, caller op.Caller, in ExtractionBatchIn) (ExtractionBatchOut, error) {
	if deps.Extract == nil {
		return ExtractionBatchOut{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return ExtractionBatchOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	if _, err := in.Scope.Validate(true); err != nil {
		return ExtractionBatchOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}

	schemaID := resolveExtractSchemaID(in.SchemaID)
	modelID, remoteLLM, llmConfigured := configuredExtractionLLMInfo(ctx, deps)

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (ExtractionBatchOut, error) {
			plan, err := buildExtractionBatchPlanTx(ctx, tx, caller, schemaID, in.Scope, in.Force, modelID, remoteLLM)
			if err != nil {
				return ExtractionBatchOut{}, err
			}
			token, err := computePlanToken("extraction.batch", plan.TokenPayload)
			if err != nil {
				return ExtractionBatchOut{}, err
			}
			return ExtractionBatchOut{
				SchemaID:          plan.SchemaID,
				SchemaVersion:     plan.SchemaVersion,
				TotalPapers:       plan.TotalPapers,
				EligiblePapers:    len(plan.TargetIDs),
				QueuedCount:       0,
				SkippedCached:     plan.SkippedCached,
				SkippedNoChunks:   plan.SkippedNoChunks,
				SkippedPrivate:    plan.SkippedPrivate,
				EstimatedLLMCalls: plan.EstimatedLLMCalls,
				Model:             modelID,
				RemoteLLM:         remoteLLM,
				LLMConfigured:     llmConfigured,
				DryRun:            true,
				PlanToken:         token,
				Changes:           plan.Changes,
				PaperIDs:          plan.TargetIDs,
			}, nil
		})
	}

	if deps.Jobs == nil {
		return ExtractionBatchOut{}, errs.New(errs.CodeUnavailable, "job queue is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return ExtractionBatchOut{}, err
	}
	if remoteLLM && (len(caller.Scopes) > 0 || caller.IsRemote() || caller.Transport == op.TransportHTTP || caller.Transport == op.TransportMCPHTTP) {
		if !caller.HasScope(op.ScopeOnline) {
			return ExtractionBatchOut{}, errs.New(errs.CodeInsufficientScope, "missing required scope \"armari:online\"").
				WithDetail("requiredScope", string(op.ScopeOnline))
		}
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	hashIn.PlanToken = ""
	inputHash, err := hashOpInput(hashIn)
	if err != nil {
		return ExtractionBatchOut{}, err
	}

	type batchRef struct {
		SchemaID          string   `json:"schemaId"`
		SchemaVersion     int      `json:"schemaVersion"`
		TotalPapers       int      `json:"totalPapers"`
		EligiblePapers    int      `json:"eligiblePapers"`
		SkippedCached     int      `json:"skippedCached"`
		SkippedNoChunks   int      `json:"skippedNoChunks"`
		SkippedPrivate    int      `json:"skippedPrivate"`
		EstimatedLLMCalls int      `json:"estimatedLlmCalls"`
		JobIDs            []string `json:"jobIds"`
		PaperIDs          []string `json:"paperIds"`
	}

	var replayed bool
	ref, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "extraction.batch", op.WriteMeta{RequestID: in.RequestID}),
		inputHash,
		func(tx *sql.Tx) (batchRef, error) {
			plan, err := buildExtractionBatchPlanTx(ctx, tx, caller, schemaID, in.Scope, in.Force, modelID, remoteLLM)
			if err != nil {
				return batchRef{}, err
			}
			if err := verifyPlanTokenMode("extraction.batch", in.PlanToken, plan.TokenPayload, !isExplicitIDsScope(in.Scope)); err != nil {
				return batchRef{}, err
			}
			jobIDs := make([]string, 0, len(plan.TargetIDs))
			for _, pid := range plan.TargetIDs {
				payload, _ := json.Marshal(map[string]any{
					"paper_id":  pid,
					"schema_id": schemaID,
					"force":     in.Force,
				})
				j, err := deps.Jobs.EnqueueJobTx(ctx, tx, EnqueueJobInput{
					Kind:      model.JobExtract,
					PaperID:   pid,
					Payload:   payload,
					DedupeKey: extractJobDedupeKey(pid, schemaID, in.Force, in.RequestID),
					Priority:  10,
				})
				if err != nil {
					return batchRef{}, mapPipelineErr(err)
				}
				jobIDs = append(jobIDs, j.ID)
			}
			return batchRef{
				SchemaID:          plan.SchemaID,
				SchemaVersion:     plan.SchemaVersion,
				TotalPapers:       plan.TotalPapers,
				EligiblePapers:    len(plan.TargetIDs),
				SkippedCached:     plan.SkippedCached,
				SkippedNoChunks:   plan.SkippedNoChunks,
				SkippedPrivate:    plan.SkippedPrivate,
				EstimatedLLMCalls: plan.EstimatedLLMCalls,
				JobIDs:            jobIDs,
				PaperIDs:          plan.TargetIDs,
			}, nil
		},
		func(_ context.Context, r batchRef, rep bool) (batchRef, error) {
			replayed = rep
			return r, nil
		},
	)
	if err != nil {
		return ExtractionBatchOut{}, err
	}
	if !replayed && len(ref.JobIDs) > 0 {
		emitDomainEvent(deps.Bus, event.DomainJob, ref.JobIDs...)
	}
	return ExtractionBatchOut{
		SchemaID:          ref.SchemaID,
		SchemaVersion:     ref.SchemaVersion,
		TotalPapers:       ref.TotalPapers,
		EligiblePapers:    ref.EligiblePapers,
		QueuedCount:       len(ref.JobIDs),
		SkippedCached:     ref.SkippedCached,
		SkippedNoChunks:   ref.SkippedNoChunks,
		SkippedPrivate:    ref.SkippedPrivate,
		EstimatedLLMCalls: ref.EstimatedLLMCalls,
		Model:             modelID,
		RemoteLLM:         remoteLLM,
		LLMConfigured:     llmConfigured,
		JobIDs:            ref.JobIDs,
		PaperIDs:          ref.PaperIDs,
	}, nil
}

func extractKeywordsFromView(view *extract.ExtractionView) []string {
	if view == nil || len(view.Data) == 0 {
		return nil
	}
	var dataMap map[string]any
	if err := json.Unmarshal(view.Data, &dataMap); err != nil {
		return nil
	}
	rawList, ok := dataMap["keywords"].([]any)
	if !ok || len(rawList) == 0 {
		return nil
	}
	rawStrings := make([]string, 0, len(rawList))
	for _, item := range rawList {
		if s, ok := item.(string); ok {
			rawStrings = append(rawStrings, s)
		}
	}
	return normalizeTagNames(rawStrings)
}

func handleExtractionApplyTags(ctx context.Context, deps ExtractDeps, caller op.Caller, in ExtractionApplyTagsIn) (ExtractionApplyTagsOut, error) {
	if deps.Extract == nil {
		return ExtractionApplyTagsOut{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return ExtractionApplyTagsOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Selector, false)
	if err != nil {
		return ExtractionApplyTagsOut{}, err
	}
	schemaID := resolveExtractSchemaID(in.SchemaID)

	var tagNames []string
	if len(in.Tags) > 0 {
		tagNames = normalizeTagNames(in.Tags)
	} else {
		view, vErr := deps.Extract.GetExtraction(ctx, paperID, schemaID)
		if vErr != nil {
			return ExtractionApplyTagsOut{}, mapExtractErr(vErr)
		}
		tagNames = extractKeywordsFromView(view)
	}

	planPayload := struct {
		PaperID  string   `json:"paperId"`
		SchemaID string   `json:"schemaId"`
		Tags     []string `json:"tags"`
	}{
		PaperID:  paperID,
		SchemaID: schemaID,
		Tags:     tagNames,
	}

	if in.DryRun {
		var curRev int64
		if err := deps.DB.Reader().QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, paperID).Scan(&curRev); err != nil {
			return ExtractionApplyTagsOut{}, errs.Wrap(errs.CodeInternal, "load paper revision", err)
		}
		if err := op.CheckRevision(in.ExpectedRevision, curRev); err != nil {
			return ExtractionApplyTagsOut{}, err
		}
		token, err := computePlanToken("extraction.apply-tags", planPayload)
		if err != nil {
			return ExtractionApplyTagsOut{}, err
		}
		changes := make([]op.DryRunChange, 0, len(tagNames))
		for _, name := range tagNames {
			changes = append(changes, op.DryRunChange{
				Kind:   "addAutoTag",
				Target: paperID,
				Detail: name,
			})
		}
		return ExtractionApplyTagsOut{
			PaperID:   paperID,
			AddedTags: []TagView{},
			Revision:  curRev,
			DryRun:    true,
			PlanToken: token,
			Changes:   changes,
		}, nil
	}

	if err := requireTxDB(deps.DB); err != nil {
		return ExtractionApplyTagsOut{}, err
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	hashIn.PlanToken = ""
	inputHash, err := hashOpInput(hashIn)
	if err != nil {
		return ExtractionApplyTagsOut{}, err
	}

	type tagRef struct {
		PaperID   string    `json:"paperId"`
		AddedTags []TagView `json:"addedTags"`
		Revision  int64     `json:"revision"`
	}

	origin := callerOrigin(caller)
	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "extraction.apply-tags", op.WriteMeta{RequestID: in.RequestID}),
		inputHash,
		func(tx *sql.Tx) (tagRef, error) {
			var curRev int64
			if err := tx.QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, paperID).Scan(&curRev); err != nil {
				return tagRef{}, errs.Wrap(errs.CodeInternal, "load paper revision", err)
			}
			if err := op.CheckRevision(in.ExpectedRevision, curRev); err != nil {
				return tagRef{}, err
			}
			if err := verifyPlanToken("extraction.apply-tags", in.PlanToken, planPayload); err != nil {
				return tagRef{}, err
			}
			nowMs := time.Now().UnixMilli()
			added := make([]TagView, 0, len(tagNames))
			for _, name := range tagNames {
				t, err := library.AddPaperTagWithOriginTx(ctx, tx, nowMs, paperID, name, "auto", origin)
				if err != nil {
					return tagRef{}, mapDomainError(err)
				}
				added = append(added, TagView{
					ID:     t.ID,
					Name:   t.Name,
					Color:  t.Color,
					Source: t.Source,
				})
			}
			var nextRev int64
			if err := tx.QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, paperID).Scan(&nextRev); err != nil {
				return tagRef{}, errs.Wrap(errs.CodeInternal, "reload paper revision", err)
			}
			return tagRef{PaperID: paperID, AddedTags: added, Revision: nextRev}, nil
		},
		func(_ context.Context, ref tagRef, replayed bool) (ExtractionApplyTagsOut, error) {
			if !replayed && len(ref.AddedTags) > 0 {
				emitDomainEvent(deps.Bus, event.DomainPaper, ref.PaperID)
			}
			added := ref.AddedTags
			if added == nil {
				added = []TagView{}
			}
			return ExtractionApplyTagsOut{
				PaperID:   ref.PaperID,
				AddedTags: added,
				Revision:  ref.Revision,
			}, nil
		},
	)
}

func handleExtractionList(ctx context.Context, deps ExtractDeps, caller op.Caller, in ExtractionListIn) (ExtractionListOut, error) {
	if deps.Extract == nil {
		return ExtractionListOut{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return ExtractionListOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	if len(in.PaperIDs) == 0 {
		return ExtractionListOut{Items: []ExtractionSummaryView{}}, nil
	}
	schemaID := resolveExtractSchemaID(in.SchemaID)

	seen := make(map[string]bool, len(in.PaperIDs))
	uniq := make([]string, 0, len(in.PaperIDs))
	for _, id := range in.PaperIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
		if len(uniq) >= 200 {
			break
		}
	}
	if len(uniq) == 0 {
		return ExtractionListOut{Items: []ExtractionSummaryView{}}, nil
	}

	candidateIDs, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) ([]string, error) {
		ph, args := library.InPlaceholders(uniq)
		privClause := ""
		if !caller.CanSeePrivate() {
			privClause = " AND p.private = 0"
		}
		q := `
			SELECT p.id FROM papers p
			WHERE p.id IN (` + ph + `)
			  AND p.deleted_at IS NULL` + privClause + `
			  AND (
			    EXISTS (SELECT 1 FROM extractions e WHERE e.paper_id = p.id AND e.schema_id = ?)
			    OR EXISTS (SELECT 1 FROM extraction_edits ee WHERE ee.paper_id = p.id AND ee.schema_id = ?)
			  )`
		args = append(args, schemaID, schemaID)
		r, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "query extracted papers", err)
		}
		defer r.Close()
		var ids []string
		for r.Next() {
			var pid string
			if err := r.Scan(&pid); err != nil {
				return nil, errs.Wrap(errs.CodeInternal, "scan paper id", err)
			}
			ids = append(ids, pid)
		}
		return ids, r.Err()
	})
	if err != nil {
		return ExtractionListOut{}, err
	}

	items := make([]ExtractionSummaryView, 0, len(candidateIDs))
	for _, pid := range candidateIDs {
		view, err := deps.Extract.GetExtraction(ctx, pid, schemaID)
		if err != nil {
			continue
		}
		items = append(items, summarizeExtractionView(view))
	}
	return ExtractionListOut{Items: items}, nil
}

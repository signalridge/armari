package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

var errInvalidJobTransition = errors.New("job: invalid state transition")

// EnqueueJobInput describes a background job submission onto JobBackend.
type EnqueueJobInput struct {
	Kind      string
	Payload   json.RawMessage
	PaperID   string
	DedupeKey string
	Priority  int
}

// JobListFilter constrains job queries returned by JobBackend.
type JobListFilter struct {
	Statuses        []string
	Kinds           []string
	PaperID         string
	ExcludePrivate  bool
	ExcludeTrash    bool
	CursorCreatedAt *int64
	CursorID        string
	Limit           int
}

// JobBackend abstracts background scheduler operations for op handlers.
type JobBackend interface {
	ListJobs(ctx context.Context, filter JobListFilter) ([]model.Job, model.JobStats, error)
	GetJob(ctx context.Context, id string, excludePrivate, excludeTrash bool) (model.Job, error)
	CancelJob(ctx context.Context, id string, excludePrivate, excludeTrash bool) (model.Job, error)
	RetryJob(ctx context.Context, id string, excludePrivate, excludeTrash bool) (model.Job, error)
	RetryJobsByStatus(ctx context.Context, status string, excludePrivate, excludeTrash bool) (sched.BatchRetryResult, error)
	PauseJobs(ctx context.Context) error
	ResumeJobs(ctx context.Context) error
	EnqueueJob(ctx context.Context, in EnqueueJobInput) (model.Job, error)
	EnqueueJobTx(ctx context.Context, tx *sql.Tx, in EnqueueJobInput) (model.Job, error)
}

// JobDeps holds dependencies for job.* and index.* operations.
type JobDeps struct {
	Jobs      JobBackend
	DB        *store.DB
	Receipts  op.ReceiptStore
	Bus       *event.Bus
	ShortWait time.Duration
}

// JobListIn is the input for job.list.
type JobListIn struct {
	Statuses []string     `json:"statuses,omitzero" jsonschema:"Optional job status filter"`
	Kinds    []string     `json:"kinds,omitzero" jsonschema:"Optional job kind filter"`
	Paper    *op.Selector `json:"paper,omitzero" jsonschema:"Optional paper selector filter"`
	Page     op.Page      `json:"page,omitzero" jsonschema:"Pagination cursor and limit"`
	Budget   op.Budget    `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// JobListOut is the output for job.list.
type JobListOut struct {
	Data       []model.Job    `json:"data"`
	Stats      model.JobStats `json:"stats"`
	NextCursor string         `json:"nextCursor,omitzero"`
	Warnings   []errs.Warning `json:"warnings,omitzero"`
}

// JobGetIn is the input for job.get.
type JobGetIn struct {
	ID string `json:"id" jsonschema:"Job ID"`
}

// JobGetOut is the output for job.get.
type JobGetOut struct {
	Job model.Job `json:"job"`
}

// JobCancelIn is the input for job.cancel.
type JobCancelIn struct {
	IdempotentMeta
	ID string `json:"id" jsonschema:"Job ID to cancel"`
}

// JobActionOut is returned by job.cancel and job.retry.
type JobActionOut struct {
	Job       *model.Job        `json:"job,omitzero"`
	Succeeded int               `json:"succeeded,omitzero"`
	Failed    int               `json:"failed,omitzero"`
	Remaining int               `json:"remaining,omitzero"`
	DryRun    bool              `json:"dryRun,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// JobRetryIn is the input for job.retry.
type JobRetryIn struct {
	IdempotentMeta
	ID     string `json:"id,omitzero" jsonschema:"Specific job ID to retry"`
	Status string `json:"status,omitzero" jsonschema:"Or batch retry all visible jobs matching status: failed or skipped"`
}

// JobPauseIn is the input for job.pause.
type JobPauseIn struct {
	IdempotentMeta
}

// JobResumeIn is the input for job.resume.
type JobResumeIn struct {
	IdempotentMeta
}

// JobQueueStateOut is returned by job.pause and job.resume.
type JobQueueStateOut struct {
	Paused bool `json:"paused"`
}

// JobWaitIn is the input for job.wait (supports id, ids, paper, or all per M-A-16).
type JobWaitIn struct {
	ID        string       `json:"id,omitzero" jsonschema:"Single job ID to await"`
	IDs       []string     `json:"ids,omitzero" jsonschema:"Multiple job IDs to await"`
	Paper     *op.Selector `json:"paper,omitzero" jsonschema:"Await all visible jobs for this paper"`
	All       bool         `json:"all,omitzero" jsonschema:"Await all currently visible active jobs"`
	TimeoutMs int          `json:"timeoutMs,omitzero" jsonschema:"Maximum wait duration in milliseconds (default 10000, max 60000)"`
}

// JobWaitOut is the output for job.wait.
type JobWaitOut struct {
	Job       *model.Job  `json:"job,omitzero"`
	Jobs      []model.Job `json:"jobs,omitzero"`
	Completed bool        `json:"completed"`
	TimedOut  bool        `json:"timedOut,omitzero"`
}

// IndexRebuildIn is the input for index.rebuild.
type IndexRebuildIn struct {
	IdempotentMeta
	AllDerived bool `json:"allDerived,omitzero" jsonschema:"Rebuild all derived FTS, chunks, and vectors (not only FTS)"`
}

// IndexRebuildOut is the output for index.rebuild.
type IndexRebuildOut struct {
	Job        model.Job         `json:"job"`
	AllDerived bool              `json:"allDerived,omitzero"`
	DryRun     bool              `json:"dryRun,omitzero"`
	Changes    []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterJobs registers job.* and index.rebuild operations on r.
func RegisterJobs(r *op.Registry, deps JobDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "job.list",
		Description:    "List background pipeline jobs and caller-visible queue statistics with keyset pagination.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_jobs",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in JobListIn) (JobListOut, error) {
		return handleJobList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "job.get",
		Description:    "Get one background job by ID.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_job",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in JobGetIn) (JobGetOut, error) {
		return handleJobGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "job.cancel",
		Description:    "Cancel a queued/running job or return the current job when already terminal.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "cancel_job",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in JobCancelIn) (JobActionOut, error) {
		return handleJobCancel(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "job.retry",
		Description:    "Retry a single failed/canceled/skipped job or batch-retry visible failed/skipped jobs.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "retry_job",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in JobRetryIn) (JobActionOut, error) {
		return handleJobRetry(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "job.pause",
		Description:    "Pause background pipeline dispatch without aborting running leases.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, _ op.Caller, _ JobPauseIn) (JobQueueStateOut, error) {
		if deps.Jobs == nil {
			return JobQueueStateOut{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
		}
		if err := deps.Jobs.PauseJobs(ctx); err != nil {
			return JobQueueStateOut{}, mapPipelineErr(err)
		}
		emitDomainEvent(deps.Bus, event.DomainJob)
		return JobQueueStateOut{Paused: true}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "job.resume",
		Description:    "Resume claiming queued background pipeline jobs.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, _ op.Caller, _ JobResumeIn) (JobQueueStateOut, error) {
		if deps.Jobs == nil {
			return JobQueueStateOut{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
		}
		if err := deps.Jobs.ResumeJobs(ctx); err != nil {
			return JobQueueStateOut{}, mapPipelineErr(err)
		}
		emitDomainEvent(deps.Bus, event.DomainJob)
		return JobQueueStateOut{Paused: false}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "job.wait",
		Description:    "Wait until one or more background jobs reach a terminal state or timeout elapses.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "wait_job",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in JobWaitIn) (JobWaitOut, error) {
		return handleJobWait(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	return op.Register(r, op.Spec{
		Name:           "index.rebuild",
		Description:    "Enqueue a full-text or all-derived index rebuild job idempotently.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "rebuild_index",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		LongRunning:    true,
		ShortWait:      shortWait,
	}, func(ctx context.Context, caller op.Caller, in IndexRebuildIn) (op.AsyncOutcome[IndexRebuildOut], error) {
		return handleIndexRebuild(ctx, deps, caller, in)
	})
}

func handleJobList(ctx context.Context, deps JobDeps, caller op.Caller, in JobListIn) (JobListOut, error) {
	if deps.Jobs == nil {
		return JobListOut{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return JobListOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return JobListOut{}, err
	}

	var paperID string
	if in.Paper != nil {
		paperID, err = resolveSingleVisiblePaperID(ctx, deps.DB, caller, *in.Paper, true)
		if err != nil {
			return JobListOut{}, err
		}
	}

	excludePrivate := !caller.CanSeePrivate()
	excludeTrash := !caller.CanSeeTrash()

	fp, err := hashOpInput(struct {
		Statuses       []string
		Kinds          []string
		PaperID        string
		ExcludePrivate bool
		ExcludeTrash   bool
	}{in.Statuses, in.Kinds, paperID, excludePrivate, excludeTrash})
	if err != nil {
		return JobListOut{}, err
	}

	var curCreatedAt *int64
	var curID string
	if in.Page.Cursor != "" {
		cur, err := op.DecodeCursor(in.Page.Cursor, "job.list", fp, "createdDesc")
		if err != nil {
			return JobListOut{}, err
		}
		if len(cur.Values) != 2 {
			return JobListOut{}, errs.New(errs.CodeInvalidArgument, "invalid job keyset cursor")
		}
		ts, ok1 := asInt64(cur.Values[0])
		idVal, ok2 := cur.Values[1].(string)
		if !ok1 || !ok2 {
			return JobListOut{}, errs.New(errs.CodeInvalidArgument, "invalid job keyset cursor values")
		}
		curCreatedAt = &ts
		curID = idVal
	}

	jobs, stats, err := deps.Jobs.ListJobs(ctx, JobListFilter{
		Statuses:        in.Statuses,
		Kinds:           in.Kinds,
		PaperID:         paperID,
		ExcludePrivate:  excludePrivate,
		ExcludeTrash:    excludeTrash,
		CursorCreatedAt: curCreatedAt,
		CursorID:        curID,
		Limit:           limit + 1,
	})
	if err != nil {
		return JobListOut{}, mapPipelineErr(err)
	}

	hasMore := len(jobs) > limit
	if hasMore {
		jobs = jobs[:limit]
	}
	for i := range jobs {
		jobs[i] = sanitizeJobForCaller(jobs[i], caller)
	}

	encodeJobCursor := func(list []model.Job) (string, error) {
		if len(list) == 0 {
			return "", nil
		}
		last := list[len(list)-1]
		return op.EncodeCursor(op.Cursor{
			Op:          "job.list",
			Fingerprint: fp,
			Sort:        "createdDesc",
			Values:      []any{last.CreatedAt, last.ID},
		})
	}

	var packed []model.Job
	var truncated bool
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err = op.PackWithinBudget(jobs, in.Budget.MaxBytes, func(prefix []model.Job, trunc bool) (any, error) {
			hm := hasMore || trunc
			var cur string
			if hm {
				var cErr error
				cur, cErr = encodeJobCursor(prefix)
				if cErr != nil {
					return nil, cErr
				}
			}
			return JobListOut{
				Data:       prefix,
				Stats:      stats,
				NextCursor: cur,
				Warnings:   appendTruncated(nil, trunc),
			}, nil
		})
		if err != nil {
			return JobListOut{}, err
		}
		if truncated && len(packed) < len(jobs) {
			hasMore = true
		}
	} else {
		packed = jobs
	}
	if packed == nil {
		packed = []model.Job{}
	}

	var nextCursor string
	if hasMore {
		nextCursor, err = encodeJobCursor(packed)
		if err != nil {
			return JobListOut{}, err
		}
	}

	return JobListOut{
		Data:       packed,
		Stats:      stats,
		NextCursor: nextCursor,
		Warnings:   appendTruncated(nil, truncated),
	}, nil
}

func handleJobGet(ctx context.Context, deps JobDeps, caller op.Caller, in JobGetIn) (JobGetOut, error) {
	if deps.Jobs == nil {
		return JobGetOut{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return JobGetOut{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}
	job, err := deps.Jobs.GetJob(ctx, id, !caller.CanSeePrivate(), !caller.CanSeeTrash())
	if err != nil {
		return JobGetOut{}, mapPipelineErr(err)
	}
	return JobGetOut{Job: sanitizeJobForCaller(job, caller)}, nil
}

func handleJobCancel(ctx context.Context, deps JobDeps, caller op.Caller, in JobCancelIn) (JobActionOut, error) {
	if deps.Jobs == nil {
		return JobActionOut{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return JobActionOut{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}
	if in.DryRun {
		cur, err := deps.Jobs.GetJob(ctx, id, !caller.CanSeePrivate(), !caller.CanSeeTrash())
		if err != nil {
			return JobActionOut{}, mapPipelineErr(err)
		}
		cur = sanitizeJobForCaller(cur, caller)
		detail := fmt.Sprintf("cancel job (%s -> canceled)", cur.Status)
		if isTerminalStatus(cur.Status) {
			detail = fmt.Sprintf("job already terminal (%s)", cur.Status)
		}
		return JobActionOut{
			Job:    &cur,
			DryRun: true,
			Changes: []op.DryRunChange{{
				Kind:   "update",
				Target: id,
				Detail: detail,
			}},
		}, nil
	}
	job, err := deps.Jobs.CancelJob(ctx, id, !caller.CanSeePrivate(), !caller.CanSeeTrash())
	if err != nil {
		return JobActionOut{}, mapPipelineErr(err)
	}
	job = sanitizeJobForCaller(job, caller)
	if job.Status == model.JobCanceled {
		emitDomainEvent(deps.Bus, event.DomainJob, job.ID)
	}
	return JobActionOut{Job: &job, Succeeded: 1}, nil
}

func handleJobRetry(ctx context.Context, deps JobDeps, caller op.Caller, in JobRetryIn) (JobActionOut, error) {
	if deps.Jobs == nil {
		return JobActionOut{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
	}
	id := strings.TrimSpace(in.ID)
	status := strings.TrimSpace(in.Status)
	if id == "" && status == "" {
		return JobActionOut{}, errs.New(errs.CodeInvalidArgument, "either id or status is required")
	}
	if status != "" && status != model.JobFailed && status != model.JobSkipped {
		return JobActionOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("status must be failed or skipped, got %q", status))
	}

	excludePrivate := !caller.CanSeePrivate()
	excludeTrash := !caller.CanSeeTrash()

	if in.DryRun {
		if id != "" {
			cur, err := deps.Jobs.GetJob(ctx, id, excludePrivate, excludeTrash)
			if err != nil {
				return JobActionOut{}, mapPipelineErr(err)
			}
			cur = sanitizeJobForCaller(cur, caller)
			return JobActionOut{
				Job:    &cur,
				DryRun: true,
				Changes: []op.DryRunChange{{
					Kind:   "update",
					Target: id,
					Detail: fmt.Sprintf("retry job (%s -> queued)", cur.Status),
				}},
			}, nil
		}
		return JobActionOut{
			DryRun: true,
			Changes: []op.DryRunChange{{
				Kind:   "update",
				Target: status,
				Detail: "retry all visible " + status + " jobs",
			}},
		}, nil
	}

	if id != "" {
		job, err := deps.Jobs.RetryJob(ctx, id, excludePrivate, excludeTrash)
		if err != nil {
			return JobActionOut{}, mapPipelineErr(err)
		}
		job = sanitizeJobForCaller(job, caller)
		emitDomainEvent(deps.Bus, event.DomainJob, job.ID)
		return JobActionOut{Job: &job, Succeeded: 1}, nil
	}

	res, err := deps.Jobs.RetryJobsByStatus(ctx, status, excludePrivate, excludeTrash)
	if err != nil {
		return JobActionOut{Succeeded: res.Succeeded, Failed: res.Failed, Remaining: res.Remaining}, mapPipelineErr(err)
	}
	emitDomainEvent(deps.Bus, event.DomainJob)
	return JobActionOut{Succeeded: res.Succeeded, Failed: res.Failed, Remaining: res.Remaining}, nil
}

func handleJobWait(ctx context.Context, deps JobDeps, caller op.Caller, in JobWaitIn) (JobWaitOut, error) {
	if deps.Jobs == nil {
		return JobWaitOut{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
	}

	excludePrivate := !caller.CanSeePrivate()
	excludeTrash := !caller.CanSeeTrash()

	targetIDs := make([]string, 0, len(in.IDs)+1)
	if id := strings.TrimSpace(in.ID); id != "" {
		targetIDs = append(targetIDs, id)
	}
	for _, id := range in.IDs {
		if t := strings.TrimSpace(id); t != "" {
			targetIDs = append(targetIDs, t)
		}
	}

	var filterPaperID string
	if in.Paper != nil {
		pid, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, *in.Paper, true)
		if err != nil {
			return JobWaitOut{}, err
		}
		filterPaperID = pid
	}

	if len(targetIDs) == 0 && filterPaperID == "" && !in.All {
		return JobWaitOut{}, errs.New(errs.CodeInvalidArgument, "id, ids, paper, or all=true is required")
	}

	timeout := 10 * time.Second
	if in.TimeoutMs > 0 {
		if in.TimeoutMs > 60_000 {
			in.TimeoutMs = 60_000
		}
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}

	seenActive := make(map[string]struct{})
	snapshotJobs := func() ([]model.Job, bool, error) {
		if len(targetIDs) > 0 {
			out := make([]model.Job, 0, len(targetIDs))
			allDone := true
			for _, id := range targetIDs {
				j, err := deps.Jobs.GetJob(ctx, id, excludePrivate, excludeTrash)
				if err != nil {
					return nil, false, err
				}
				if !isTerminalStatus(j.Status) {
					allDone = false
				}
				out = append(out, j)
			}
			return out, allDone, nil
		}
		// Always check non-terminal jobs directly so >200 newer terminal rows
		// never hide an older queued/running job in the selection.
		pending, _, err := deps.Jobs.ListJobs(ctx, JobListFilter{
			Statuses:       []string{model.JobQueued, model.JobRunning},
			PaperID:        filterPaperID,
			ExcludePrivate: excludePrivate,
			ExcludeTrash:   excludeTrash,
			Limit:          200,
		})
		if err != nil {
			return nil, false, err
		}
		for _, j := range pending {
			seenActive[j.ID] = struct{}{}
		}
		if len(pending) > 0 {
			return pending, false, nil
		}
		if len(seenActive) > 0 {
			out := make([]model.Job, 0, len(seenActive))
			for id := range seenActive {
				if j, gErr := deps.Jobs.GetJob(ctx, id, excludePrivate, excludeTrash); gErr == nil {
					out = append(out, j)
				}
			}
			return out, true, nil
		}
		items, _, err := deps.Jobs.ListJobs(ctx, JobListFilter{
			PaperID:        filterPaperID,
			ExcludePrivate: excludePrivate,
			ExcludeTrash:   excludeTrash,
			Limit:          50,
		})
		if err != nil {
			return nil, false, err
		}
		return items, true, nil
	}

	formatWaitOut := func(jobs []model.Job, done, timedOut bool) JobWaitOut {
		sanitized := make([]model.Job, len(jobs))
		for i := range jobs {
			sanitized[i] = sanitizeJobForCaller(jobs[i], caller)
		}
		out := JobWaitOut{
			Jobs:      sanitized,
			Completed: done,
			TimedOut:  timedOut,
		}
		if len(sanitized) == 1 && strings.TrimSpace(in.ID) != "" {
			cp := sanitized[0]
			out.Job = &cp
		}
		return out
	}

	jobs, done, err := snapshotJobs()
	if err != nil {
		return JobWaitOut{}, mapPipelineErr(err)
	}
	if done {
		return formatWaitOut(jobs, true, false), nil
	}

	var sub *event.Subscription
	if deps.Bus != nil {
		sub = deps.Bus.Subscribe(8)
		defer sub.Close()
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	// Job events drive the wait; the ticker only covers hosts without an event
	// bus and events dropped by a full subscription.
	poll := time.Second
	if sub == nil {
		poll = 25 * time.Millisecond
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return JobWaitOut{}, errs.Wrap(errs.CodeCanceled, "caller stopped waiting", ctx.Err())
		case <-deadline.C:
			jobs, done, err := snapshotJobs()
			if err != nil {
				return JobWaitOut{}, mapPipelineErr(err)
			}
			return formatWaitOut(jobs, done, !done), nil
		case <-ticker.C:
		case _, ok := <-eventChan(sub):
			if !ok {
				sub = nil
			}
		}
		jobs, done, err := snapshotJobs()
		if err != nil {
			return JobWaitOut{}, mapPipelineErr(err)
		}
		if done {
			return formatWaitOut(jobs, true, false), nil
		}
	}
}

func eventChan(sub *event.Subscription) <-chan event.Envelope {
	if sub == nil {
		return nil
	}
	return sub.C()
}

func isTerminalStatus(status string) bool {
	return status == model.JobDone || status == model.JobFailed || status == model.JobCanceled || status == model.JobSkipped
}

func handleIndexRebuild(ctx context.Context, deps JobDeps, caller op.Caller, in IndexRebuildIn) (op.AsyncOutcome[IndexRebuildOut], error) {
	if deps.Jobs == nil {
		return op.AsyncOutcome[IndexRebuildOut]{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
	}
	if in.DryRun {
		return op.AsyncOutcome[IndexRebuildOut]{
			Result: IndexRebuildOut{
				AllDerived: in.AllDerived,
				DryRun:     true,
				Changes: []op.DryRunChange{{
					Kind:   "create",
					Target: model.JobRebuildIndex,
					Detail: fmt.Sprintf("enqueue index rebuild (allDerived=%v)", in.AllDerived),
				}},
			},
		}, nil
	}

	payload, _ := json.Marshal(map[string]any{"rebuild_all_derived": in.AllDerived})
	dedupeKey := sched.DedupeKey(model.JobRebuildIndex, "req", in.RequestID)
	if in.RequestID == "" {
		uid, _ := uuid.NewV7()
		dedupeKey = sched.DedupeKey(model.JobRebuildIndex, uid.String())
	}
	enqIn := EnqueueJobInput{
		Kind:      model.JobRebuildIndex,
		Payload:   payload,
		DedupeKey: dedupeKey,
		Priority:  sched.PriorityInteractive,
	}

	var job model.Job
	var replayed bool
	if deps.DB != nil && deps.DB.Writer() != nil {
		inputHash, err := hashOpInput(struct{ AllDerived bool }{in.AllDerived})
		if err != nil {
			return op.AsyncOutcome[IndexRebuildOut]{}, err
		}
		var errTx error
		job, errTx = op.RunIdempotentProjected(
			ctx,
			deps.DB,
			receiptStoreFor(deps.DB, deps.Receipts),
			op.DefaultReceiptTTL,
			nil,
			newIdempotentReceiptKey(caller, "index.rebuild", in.IdempotentMeta),
			inputHash,
			func(tx *sql.Tx) (model.Job, error) {
				j, err := deps.Jobs.EnqueueJobTx(ctx, tx, enqIn)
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
		if errTx != nil {
			return op.AsyncOutcome[IndexRebuildOut]{}, errTx
		}
	} else {
		var err error
		job, err = deps.Jobs.EnqueueJob(ctx, enqIn)
		if err != nil {
			return op.AsyncOutcome[IndexRebuildOut]{}, mapPipelineErr(err)
		}
	}

	if !replayed {
		emitDomainEvent(deps.Bus, event.DomainJob, job.ID)
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	return awaitJobShort(ctx, deps.Jobs, deps.Bus, shortWait, in.RequestID, job, func(doneJob model.Job) (IndexRebuildOut, error) {
		if doneJob.Status == model.JobFailed {
			return IndexRebuildOut{}, errs.New(errs.CodeInternal, doneJob.Error)
		}
		if doneJob.Status == model.JobCanceled {
			return IndexRebuildOut{}, errs.New(errs.CodeCanceled, "index rebuild canceled")
		}
		return IndexRebuildOut{Job: doneJob, AllDerived: in.AllDerived}, nil
	})
}

// SchedJobBackend adapts *sched.Scheduler to JobBackend.
type SchedJobBackend struct {
	Sched *sched.Scheduler
	// Lane returns the insert options (the lane) of a job kind; nil means the
	// kind's default lane. Parse jobs for a cloud or remote service go to the
	// wide parse_remote lane, the same as when the pipeline enqueues them.
	Lane func(kind string) *river.InsertOpts
}

func parseRiverJobID(raw string) (int64, bool) {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "river:"))
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func formatRiverJobID(id int64) string {
	return "river:" + strconv.FormatInt(id, 10)
}

func schedStatsToModel(st sched.Stats) model.JobStats {
	return model.JobStats{
		Queued:   st.Available + st.Scheduled + st.Retryable + st.Pending,
		Running:  st.Running,
		Done:     st.Completed,
		Failed:   st.Discarded,
		Skipped:  st.Skipped,
		Canceled: st.Cancelled,
		Total:    st.Total,
		Paused:   st.Paused,
	}
}

func schedViewToModelJob(v sched.JobView) model.Job {
	errMsg := v.SkipReason
	if errMsg == "" {
		errMsg = v.LastError
	}
	var prog *model.JobProgress
	if v.Progress != nil {
		prog = &model.JobProgress{
			Phase:   v.Progress.Phase,
			Current: v.Progress.Current,
			Total:   v.Progress.Total,
			Message: v.Progress.Message,
			Summary: v.Progress.Summary,
		}
	}
	return model.Job{
		ID:         formatRiverJobID(v.ID),
		Kind:       v.Kind,
		PaperID:    v.PaperID,
		Status:     sched.StateToUI(v.State, v.ErrorClass),
		Priority:   v.Priority,
		Attempts:   v.Attempt,
		Error:      errMsg,
		ErrorClass: v.ErrorClass,
		Progress:   prog,
		CreatedAt:  v.CreatedAt,
		StartedAt:  v.AttemptedAt,
		FinishedAt: v.FinalizedAt,
	}
}

func (b *SchedJobBackend) ListJobs(ctx context.Context, filter JobListFilter) ([]model.Job, model.JobStats, error) {
	if b == nil || b.Sched == nil {
		return nil, model.JobStats{}, sched.ErrJobNotFound
	}
	lim := filter.Limit
	if lim <= 0 {
		lim = 100
	}
	var cursorID int64
	if filter.CursorCreatedAt != nil {
		cursorID, _ = parseRiverJobID(filter.CursorID)
	}
	views, err := b.Sched.ListJobs(ctx, sched.ListFilter{
		Kinds:             filter.Kinds,
		UIStatuses:        filter.Statuses,
		PaperID:           filter.PaperID,
		ExcludePrivate:    filter.ExcludePrivate,
		ExcludeTrash:      filter.ExcludeTrash,
		BeforeCreatedAt:   filter.CursorCreatedAt,
		BeforeCreatedAtID: cursorID,
		OrderCreatedDesc:  true,
		Limit:             lim,
	})
	if err != nil {
		return nil, model.JobStats{}, err
	}
	items := make([]model.Job, 0, len(views))
	for _, v := range views {
		items = append(items, schedViewToModelJob(v))
	}
	sStats, err := b.Sched.StatsFiltered(ctx, sched.StatsFilter{
		ExcludePrivate: filter.ExcludePrivate,
		ExcludeTrash:   filter.ExcludeTrash,
		Kinds:          filter.Kinds,
	})
	if err != nil {
		return nil, model.JobStats{}, err
	}
	return items, schedStatsToModel(sStats), nil
}

// sanitizeJobForCaller strips private-paper references and local filesystem
// paths from job progress metadata when the caller lacks visibility (M-R-09, M-R-10).
func sanitizeJobForCaller(j model.Job, caller op.Caller) model.Job {
	if j.Progress == nil {
		return j
	}
	canSeePrivate := caller.CanSeePrivate()
	canExposePaths := caller.CanExposePaths()
	if canSeePrivate && canExposePaths {
		return j
	}
	prog := *j.Progress
	if j.Kind == model.JobImportZotero {
		prog.Message = ""
		if prog.Summary != nil {
			cleaned := make(map[string]any, len(prog.Summary))
			for k, v := range prog.Summary {
				switch k {
				case "warnings", "errors":
					if !canExposePaths || !canSeePrivate {
						continue
					}
				case "paperIds", "preview", "previewTruncated":
					if !canSeePrivate {
						continue
					}
				}
				cleaned[k] = v
			}
			prog.Summary = cleaned
		}
	}
	j.Progress = &prog
	return j
}

func (b *SchedJobBackend) ensureJobVisible(ctx context.Context, id string, excludePrivate, excludeTrash bool) (int64, model.Job, error) {
	if b == nil || b.Sched == nil {
		return 0, model.Job{}, sched.ErrJobNotFound
	}
	riverID, ok := parseRiverJobID(id)
	if !ok {
		return 0, model.Job{}, sched.ErrJobNotFound
	}
	v, err := b.Sched.GetJob(ctx, riverID)
	if err != nil {
		return 0, model.Job{}, err
	}
	if excludePrivate && v.IsPrivate {
		return 0, model.Job{}, sched.ErrJobNotFound
	}
	m := schedViewToModelJob(v)
	if (excludePrivate || excludeTrash) && m.PaperID != "" && b.Sched.Reader() != nil {
		conds := []string{"id = ?"}
		if excludeTrash {
			conds = append(conds, "deleted_at IS NULL")
		}
		if excludePrivate {
			conds = append(conds, "private = 0")
		}
		var visCount int
		if qErr := b.Sched.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE `+strings.Join(conds, " AND "), m.PaperID).Scan(&visCount); qErr != nil || visCount == 0 {
			return 0, model.Job{}, sched.ErrJobNotFound
		}
	}
	return riverID, m, nil
}

func (b *SchedJobBackend) GetJob(ctx context.Context, id string, excludePrivate, excludeTrash bool) (model.Job, error) {
	_, job, err := b.ensureJobVisible(ctx, id, excludePrivate, excludeTrash)
	return job, err
}

func (b *SchedJobBackend) CancelJob(ctx context.Context, id string, excludePrivate, excludeTrash bool) (model.Job, error) {
	riverID, cur, err := b.ensureJobVisible(ctx, id, excludePrivate, excludeTrash)
	if err != nil {
		return model.Job{}, err
	}
	if isTerminalStatus(cur.Status) {
		return cur, nil
	}
	if err := b.Sched.CancelJob(ctx, riverID); err != nil {
		return model.Job{}, err
	}
	return b.GetJob(ctx, id, excludePrivate, excludeTrash)
}

func (b *SchedJobBackend) RetryJob(ctx context.Context, id string, excludePrivate, excludeTrash bool) (model.Job, error) {
	riverID, cur, err := b.ensureJobVisible(ctx, id, excludePrivate, excludeTrash)
	if err != nil {
		return model.Job{}, err
	}
	if cur.Status == model.JobQueued || cur.Status == model.JobRunning || cur.Status == model.JobDone {
		return model.Job{}, fmt.Errorf("%w: cannot retry job in status %s", errInvalidJobTransition, cur.Status)
	}
	if err := b.Sched.RetryJob(ctx, riverID); err != nil {
		return model.Job{}, err
	}
	return b.GetJob(ctx, id, excludePrivate, excludeTrash)
}

func (b *SchedJobBackend) RetryJobsByStatus(ctx context.Context, status string, excludePrivate, excludeTrash bool) (sched.BatchRetryResult, error) {
	if b == nil || b.Sched == nil {
		return sched.BatchRetryResult{}, sched.ErrJobNotFound
	}
	if !excludePrivate && !excludeTrash {
		return b.Sched.RetryByStatus(ctx, nil, []string{status})
	}
	reader := b.Sched.Reader()
	if reader == nil {
		return sched.BatchRetryResult{}, errs.New(errs.CodeUnavailable, "scheduler database unavailable")
	}
	vis := sched.VisibilityJobClause(excludePrivate, excludeTrash)
	stClause, stArgs := sched.UIStatusSQLClause([]string{status})
	q := `
		SELECT rj.id
		FROM river_job rj
		LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
		WHERE ` + stClause + ` AND ` + vis + `
		ORDER BY COALESCE(sj.created_at, 0) DESC, rj.id DESC LIMIT 500`
	rows, err := reader.QueryContext(ctx, q, stArgs...)
	if err != nil {
		return sched.BatchRetryResult{}, fmt.Errorf("list visible jobs for retry: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return sched.BatchRetryResult{}, err
		}
		ids = append(ids, id)
	}
	rows.Close()

	var res sched.BatchRetryResult
	for _, id := range ids {
		if err := b.Sched.RetryJob(ctx, id); err != nil {
			res.Failed++
			if res.Err == nil {
				res.Err = err
			}
		} else {
			res.Succeeded++
		}
	}
	return res, res.Err
}

func (b *SchedJobBackend) PauseJobs(ctx context.Context) error {
	if b == nil || b.Sched == nil {
		return sched.ErrJobNotFound
	}
	return b.Sched.PauseAllQueues(ctx)
}

func (b *SchedJobBackend) ResumeJobs(ctx context.Context) error {
	if b == nil || b.Sched == nil {
		return sched.ErrJobNotFound
	}
	return b.Sched.ResumeAllQueues(ctx)
}

func (b *SchedJobBackend) EnqueueJob(ctx context.Context, in EnqueueJobInput) (model.Job, error) {
	if b == nil || b.Sched == nil {
		return model.Job{}, sched.ErrJobNotFound
	}
	var out model.Job
	err := b.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		j, err := b.EnqueueJobTx(ctx, tx, in)
		if err != nil {
			return err
		}
		out = j
		return nil
	})
	return out, err
}

func (b *SchedJobBackend) EnqueueJobTx(ctx context.Context, tx *sql.Tx, in EnqueueJobInput) (model.Job, error) {
	if b == nil || b.Sched == nil {
		return model.Job{}, sched.ErrJobNotFound
	}
	args, meta, err := pipeline.BuildJobArgs(pipeline.EnqueueInput{
		Kind:      in.Kind,
		PaperID:   in.PaperID,
		Payload:   in.Payload,
		DedupeKey: in.DedupeKey,
		Priority:  in.Priority,
	})
	if err != nil {
		return model.Job{}, err
	}
	var opts *river.InsertOpts
	if b.Lane != nil {
		opts = b.Lane(in.Kind)
	}
	res, err := b.Sched.InsertTx(ctx, tx, args, meta, opts)
	if err != nil {
		return model.Job{}, err
	}
	nowMS := res.Job.CreatedAt.UnixMilli()
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	return model.Job{
		ID:        formatRiverJobID(res.Job.ID),
		Kind:      res.Job.Kind,
		PaperID:   meta.PaperID,
		Status:    sched.StateToUI(string(res.Job.State), ""),
		Priority:  res.Job.Priority,
		Attempts:  res.Job.Attempt,
		CreatedAt: nowMS,
	}, nil
}

func mapPipelineErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, sched.ErrJobNotFound) || errors.Is(err, sql.ErrNoRows):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, sched.ErrInvalidArgument):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, errInvalidJobTransition) || errors.Is(err, sched.ErrDuplicateActiveJob):
		return errs.Wrap(errs.CodeConflict, err.Error(), err)
	case errors.Is(err, sched.ErrCanceled):
		return errs.Wrap(errs.CodeCanceled, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}

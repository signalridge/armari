package pipeline

import (
	"context"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/sched"
)

// Stages runs the River stage workers. Deps are re-read for every job so that
// services swapped by runtime reconfiguration are always current.
type Stages struct {
	deps func() Deps
}

// NewStages returns the stage set for the library whose current dependencies
// are produced by deps.
func NewStages(deps func() Deps) *Stages { return &Stages{deps: deps} }

type stageWorker[T river.JobArgs] struct {
	river.WorkerDefaults[T]
	run func(context.Context, *river.Job[T]) error
	// timeout overrides the scheduler's job timeout when positive.
	timeout time.Duration
}

// Timeout returns the per-worker job timeout (0 means the scheduler default).
func (w *stageWorker[T]) Timeout(*river.Job[T]) time.Duration { return w.timeout }

func (w *stageWorker[T]) Work(ctx context.Context, job *river.Job[T]) error {
	return w.run(ctx, job)
}

func newWorker[T river.JobArgs](run func(context.Context, *river.Job[T]) error) *stageWorker[T] {
	return &stageWorker[T]{run: run}
}

// layoutJobTimeout lets the slowest cloud layout job run to its own deadline
// (the scheduler's 5 minute default would cancel it, and every retry would
// upload the PDF again and spend the daily quota again).
const layoutJobTimeout = max(parse.MinerUCloudJobTimeout, parse.PaddleOCRCloudJobTimeout) + 5*time.Minute

func newWorkerWithTimeout[T river.JobArgs](timeout time.Duration, run func(context.Context, *river.Job[T]) error) *stageWorker[T] {
	return &stageWorker[T]{run: run, timeout: timeout}
}

// Register registers every pipeline stage worker with s. The embed and
// reconcile workers stay with app/wire, which owns the model-switch state.
func (st *Stages) Register(s *sched.Scheduler) error {
	regs := []func() error{
		func() error { return sched.Register(s, newWorker(st.RunIdentify)) },
		func() error { return sched.Register(s, newWorker(st.RunScrape)) },
		func() error { return sched.Register(s, newWorker(st.RunFetchPDF)) },
		func() error { return sched.Register(s, newWorker(st.RunParseBuiltin)) },
		func() error { return sched.Register(s, newWorker(st.RunParseGROBID)) },
		func() error { return sched.Register(s, newWorkerWithTimeout(layoutJobTimeout, st.RunParseLayout)) },
		func() error { return sched.Register(s, newWorker(st.RunChunk)) },
		func() error { return sched.Register(s, newWorker(st.RunExtract)) },
		func() error { return sched.Register(s, newWorker(st.RunCheckFiles)) },
		func() error { return sched.Register(s, newWorker(st.RunTrashPurge)) },
		func() error { return sched.Register(s, newWorker(st.RunRebuildIndex)) },
		func() error { return sched.Register(s, newWorker(st.RunRematchRefs)) },
		func() error { return sched.Register(s, newWorker(st.RunSubscriptionRefresh)) },
		func() error { return sched.Register(s, newWorker(st.RunSubscriptionSchedule)) },
		func() error { return sched.Register(s, newWorker(st.RunPreprintRecheck)) },
		func() error { return sched.Register(s, newWorker(st.RunRetractionCheck)) },
	}
	for _, reg := range regs {
		if err := reg(); err != nil {
			return err
		}
	}
	return nil
}

// RunIdentify runs the identify stage.
func (st *Stages) RunIdentify(ctx context.Context, job *river.Job[IdentifyJobArgs]) error {
	return st.deps().runIdentifyStage(ctx, job)
}

// RunScrape runs the scrape stage.
func (st *Stages) RunScrape(ctx context.Context, job *river.Job[ScrapeJobArgs]) error {
	return st.deps().runScrapeStage(ctx, job)
}

// RunFetchPDF runs the fetch_pdf stage.
func (st *Stages) RunFetchPDF(ctx context.Context, job *river.Job[FetchPDFJobArgs]) error {
	return st.deps().runFetchPDFStage(ctx, job)
}

// RunParseBuiltin runs the builtin parse stage.
func (st *Stages) RunParseBuiltin(ctx context.Context, job *river.Job[ParseBuiltinJobArgs]) error {
	return st.deps().runParseBuiltinStage(ctx, job)
}

// RunParseGROBID runs the GROBID parse stage.
func (st *Stages) RunParseGROBID(ctx context.Context, job *river.Job[ParseGROBIDJobArgs]) error {
	return st.deps().runParseGROBIDStage(ctx, job)
}

// RunParseLayout runs the layout (Docling/MinerU) parse stage.
func (st *Stages) RunParseLayout(ctx context.Context, job *river.Job[ParseLayoutJobArgs]) error {
	return st.deps().runParseLayoutStage(ctx, job)
}

// RunChunk runs the chunk stage.
func (st *Stages) RunChunk(ctx context.Context, job *river.Job[ChunkJobArgs]) error {
	return st.deps().runChunkStage(ctx, job)
}

// RunExtract runs the structured-extraction stage.
func (st *Stages) RunExtract(ctx context.Context, job *river.Job[ExtractJobArgs]) error {
	return st.deps().runExtractStage(ctx, job)
}

// RunCheckFiles runs the check_files maintenance stage.
func (st *Stages) RunCheckFiles(ctx context.Context, job *river.Job[CheckFilesJobArgs]) error {
	return st.deps().runCheckFilesStage(ctx, job)
}

// RunTrashPurge runs the trash_purge maintenance stage.
func (st *Stages) RunTrashPurge(ctx context.Context, job *river.Job[TrashPurgeJobArgs]) error {
	return st.deps().runTrashPurgeStage(ctx, job)
}

// RunRebuildIndex runs the rebuild_index maintenance stage.
func (st *Stages) RunRebuildIndex(ctx context.Context, job *river.Job[RebuildIndexJobArgs]) error {
	return st.deps().runRebuildIndexStage(ctx, job)
}

// RunRematchRefs runs the rematch_refs maintenance stage.
func (st *Stages) RunRematchRefs(ctx context.Context, job *river.Job[RematchRefsJobArgs]) error {
	return st.deps().runRematchRefsStage(ctx, job)
}

// RunSubscriptionRefresh runs the subscription_refresh stage.
func (st *Stages) RunSubscriptionRefresh(ctx context.Context, job *river.Job[SubscriptionRefreshJobArgs]) error {
	return st.deps().runSubscriptionRefreshStage(ctx, job)
}

// RunSubscriptionSchedule runs the periodic subscription due-sweep.
func (st *Stages) RunSubscriptionSchedule(ctx context.Context, job *river.Job[SubscriptionScheduleJobArgs]) error {
	return st.deps().runSubscriptionScheduleSweep(ctx, job)
}

// RunPreprintRecheck runs the preprint recheck stage.
func (st *Stages) RunPreprintRecheck(ctx context.Context, job *river.Job[PreprintRecheckJobArgs]) error {
	return st.deps().runPreprintRecheckStage(ctx, job)
}

// RunRetractionCheck runs the retraction check stage.
func (st *Stages) RunRetractionCheck(ctx context.Context, job *river.Job[RetractionCheckJobArgs]) error {
	return st.deps().runRetractionCheckStage(ctx, job)
}

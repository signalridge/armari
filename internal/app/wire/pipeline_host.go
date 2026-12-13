package wire

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/sched"
)

// pipelineHost adapts Container to pipeline.Host: the embedding-model state,
// scraper construction and library-level settings stay owned by the container.
type pipelineHost struct{ c *Container }

var _ pipeline.Host = pipelineHost{}

func (h pipelineHost) LibraryDir(ctx context.Context) (string, error) { return h.c.LibraryDir(ctx) }

func (h pipelineHost) Notifier() library.Notifier { return h.c.Notifier() }

func (h pipelineHost) SearcherInstance() *search.Searcher { return h.c.SearcherInstance() }

func (h pipelineHost) VecIndex() *vindex.Flat { return h.c.vecIndex }

func (h pipelineHost) EmbedModelID() string {
	h.c.mu.RLock()
	defer h.c.mu.RUnlock()
	if h.c.embedSpec != nil {
		return h.c.embedSpec.ID
	}
	return ""
}

func (h pipelineHost) EnqueueEmbedTx(ctx context.Context, tx *sql.Tx, args pipeline.EmbedJobArgs, priority int) error {
	if h.c.builtinEmbedModelMissing() {
		// Certain to be skipped; the model install backfill embeds it later.
		return nil
	}
	return h.c.EnqueueEmbedTx(ctx, tx, args, priority)
}

func (h pipelineHost) BackgroundEmbedPriority() int { return h.c.backgroundEmbedPriority() }

func (h pipelineHost) KnownEmbedSpecsTx(ctx context.Context, tx *sql.Tx) []embed.ModelSpec {
	return h.c.knownEmbedSpecsTx(ctx, tx)
}

func (h pipelineHost) LLM() (llm.LLM, string) {
	h.c.mu.RLock()
	defer h.c.mu.RUnlock()
	return h.c.llmClient, h.c.llmURL
}

func (h pipelineHost) BuildScrapers(ctx context.Context) []scrape.Scraper {
	return h.c.buildScrapers(ctx)
}

func (h pipelineHost) LibraryFilenameTemplate(ctx context.Context) (string, error) {
	tmpl, err := LibraryFilenameTemplate(ctx, h.c.DB)
	if err != nil {
		return "", err
	}
	if tmpl == "" {
		tmpl = DefaultFilenameTemplate
	}
	return tmpl, nil
}

func (h pipelineHost) RetractionChecker() *retraction.Checker {
	return h.c.retractionChecker(context.Background())
}

func (h pipelineHost) Logger() *slog.Logger { return h.c.logger() }

// pipelineDeps snapshots the container's current services for the pipeline
// stages. It is re-evaluated for every job, so reconfigured services are seen.
func (c *Container) pipelineDeps() pipeline.Deps {
	return pipeline.Deps{
		DB:                     c.DB,
		Sched:                  c.Sched,
		Library:                c.Library,
		Subscriptions:          c.Subscriptions,
		Privacy:                c.Privacy,
		Extract:                c.Extract,
		ServiceMgr:             c.ServiceMgr,
		PDFFetcher:             c.PDFFetcher,
		IdlePDFium:             c.IdlePDFium,
		Host:                   pipelineHost{c: c},
		HTTPTransport:          c.httpTransport,
		MinerUCloudJobTimeout:  c.mineruCloudTimeout,
		ParseRemoteConcurrency: c.parseRemoteConcurrency(),
	}
}

// parseRemoteConcurrency is the configured width of the parse_remote lane.
func (c *Container) parseRemoteConcurrency() int {
	if c.Config == nil {
		return 0
	}
	return c.Config.Snapshot().Config.Runtime.ParseRemoteConcurrency
}

// jobLane is the lane options of a job kind, for enqueues outside the pipeline
// (manual, CLI, MCP): the same choice the pipeline makes.
func (c *Container) jobLane(kind string) *river.InsertOpts {
	return c.pipelineDeps().JobLaneOpts(kind)
}

// pipelineStages returns the pipeline stage set bound to this container.
func (c *Container) pipelineStages() *pipeline.Stages {
	return pipeline.NewStages(c.pipelineDeps)
}

// completeTx finishes a job inside a fenced write transaction.
func completeTx[T river.JobArgs](ctx context.Context, c *Container, job *river.Job[T], paperID string, fn func(*sql.Tx) error) error {
	var s *sched.Scheduler
	if c != nil {
		s = c.Sched
	}
	return pipeline.CompleteTx(ctx, s, job, paperID, fn)
}

func runFencedPaperTx(ctx context.Context, c *Container, paperID string, fn func(*sql.Tx) error) error {
	var s *sched.Scheduler
	if c != nil {
		s = c.Sched
	}
	return pipeline.RunFencedPaperTx(ctx, s, paperID, fn)
}

func (c *Container) acquirePool(ctx context.Context, provider string, priority int) (func(), error) {
	var s *sched.Scheduler
	if c != nil {
		s = c.Sched
	}
	return pipeline.AcquirePool(ctx, s, provider, priority)
}

func wrapStageWriteErr(err error) error { return pipeline.WrapStageWriteErr(err) }

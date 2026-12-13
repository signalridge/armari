package pipeline

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"time"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// Host is the part of a running library the stages need but do not own: the
// resolved library directory, the embedding-model state (owned by app/wire, which
// guards model switches), scraper construction and the in-memory vector cache.
// app/wire implements it on top of Container; tests can fake it.
type Host interface {
	// LibraryDir returns the absolute library directory.
	LibraryDir(ctx context.Context) (string, error)
	// Notifier forwards paper-changed notifications to the UI layer.
	Notifier() library.Notifier
	// SearcherInstance returns the current searcher so stages can invalidate its cache; may be nil.
	SearcherInstance() *search.Searcher
	// VecIndex returns the resident vector cache; may be nil.
	VecIndex() *vindex.Flat
	// EmbedModelID returns the currently serving embedding model ID, or "".
	EmbedModelID() string
	// EnqueueEmbedTx enqueues an embed job inside tx.
	EnqueueEmbedTx(ctx context.Context, tx *sql.Tx, args EmbedJobArgs, priority int) error
	// BackgroundEmbedPriority is the priority used for non-interactive embed jobs.
	BackgroundEmbedPriority() int
	// KnownEmbedSpecsTx lists embedding models whose vectors may be reused.
	KnownEmbedSpecsTx(ctx context.Context, tx *sql.Tx) []embed.ModelSpec
	// LLM returns the configured LLM client and its service URL; the client is nil when unset.
	LLM() (llm.LLM, string)
	// BuildScrapers returns the metadata scrapers for the current configuration.
	BuildScrapers(ctx context.Context) []scrape.Scraper
	// LibraryFilenameTemplate returns the managed attachment filename template (never empty).
	LibraryFilenameTemplate(ctx context.Context) (string, error)
	// RetractionChecker returns the retraction checker bound to the current
	// privacy policy and approvals; nil disables retraction checks.
	RetractionChecker() *retraction.Checker
	// Logger returns the library logger.
	Logger() *slog.Logger
}

// Deps is everything the pipeline stages need. Stages are plain functions of
// Deps, so they can be exercised against a real SQLite library and a fake Host
// without constructing a full app/wire container.
type Deps struct {
	DB            *store.DB
	Sched         *sched.Scheduler
	Library       *library.Store
	Subscriptions *subscription.Store
	Privacy       *privacy.Manager
	Extract       *extract.Service
	ServiceMgr    *parse.ServiceManager
	PDFFetcher    *scrape.PDFFetcher
	IdlePDFium    *scrape.IdlePDFium
	Host          Host
	// HTTPTransport is the base transport under the privacy-checked client of
	// the layout parse stage; nil means the default transport.
	HTTPTransport http.RoundTripper
	// MinerUCloudJobTimeout overrides the MinerU cloud job deadline (tests only; 0 = default).
	MinerUCloudJobTimeout time.Duration
	// ParseRemoteConcurrency is the width of the parse_remote lane (0 = default).
	// A parse provider that runs elsewhere gets that many slots, so the lane is
	// not throttled back to one job by the per-provider limit.
	ParseRemoteConcurrency int
	// PaddleOCRCloudJobTimeout overrides the AI Studio job deadline (tests only; 0 = default).
	PaddleOCRCloudJobTimeout time.Duration
}

func (d Deps) logger() *slog.Logger {
	if d.Host != nil {
		if l := d.Host.Logger(); l != nil {
			return l
		}
	}
	return slog.Default()
}

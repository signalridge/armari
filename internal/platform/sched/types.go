package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/platform/retryafter"
)

// Standard River queue names aligned with armari concurrency categories.
const (
	// QueueDefault is the maintenance lane: periodic sweeps, index rebuilds,
	// file checks and sync. It keeps the River default name so rows queued by
	// older builds keep draining.
	QueueDefault = river.QueueDefault
	// QueueMaintenance names QueueDefault by its role (spec.md §8.2).
	QueueMaintenance = QueueDefault
	// QueueNetwork carries per-paper scrape, PDF fetch and subscription refresh.
	QueueNetwork = "network"
	// QueueGraph carries external citation-graph expansion on its own lane so a
	// scrape backlog cannot starve it.
	QueueGraph = "graph"
	// QueueImport carries long user-initiated library imports (Zotero migration)
	// so one running import cannot hold a maintenance slot for hours.
	QueueImport = "import"
	QueueParse  = "parse"
	// QueueParseRemote carries parse jobs whose work happens on another machine
	// (a cloud parser, a parser service on the LAN). They wait on the network,
	// not on this CPU, so the lane is wider than QueueParse, which stays small
	// for the CPU-bound local parsers.
	QueueParseRemote = "parse_remote"
	QueueEmbed       = "embed"
	QueueLLM         = "llm"
)

// AllQueues lists all standard River queue names managed by armari.
var AllQueues = []string{
	QueueDefault,
	QueueNetwork,
	QueueGraph,
	QueueImport,
	QueueParse,
	QueueParseRemote,
	QueueEmbed,
	QueueLLM,
}

// Default parse lane sizes: QueueParse is CPU-bound local work, QueueParseRemote
// waits on remote services.
const (
	DefaultParseWorkers       = 2
	DefaultParseRemoteWorkers = 4
)

// River priority values (1 is highest, 4 is lowest).
const (
	PriorityInteractive = 1
	PriorityHigh        = 2
	PriorityBackground  = 3
	PriorityLow         = 4
)

// MaxEmbedBatchSize caps the number of texts sent in a single embedding request
// so local models (such as Ollama on CPU) do not time out on large documents.
const MaxEmbedBatchSize = 16

// FailureClass classifies how a stage error affects retries and job reporting.
type FailureClass string

const (
	ClassTransient FailureClass = "transient"
	ClassDefer     FailureClass = "defer"
	ClassNeedsUser FailureClass = "needs_user"
	ClassPermanent FailureClass = "permanent"
	ClassSkipped   FailureClass = "skipped"
	ClassCanceled  FailureClass = "canceled"
)

// Sentinel errors returned by sched operations and fencing checks.
var (
	ErrAttemptFenced      = errors.New("sched: attempt fenced by newer attempt or non-running state")
	ErrCanceled           = errors.New("sched: job or paper canceled")
	ErrJobNotFound        = errors.New("sched: job not found")
	ErrReadOnly           = errors.New("sched: scheduler is read-only")
	ErrAlreadyStart       = errors.New("sched: scheduler already started")
	ErrDuplicateActiveJob = errors.New("sched: duplicate active job for dedupe_key")
	ErrInvalidArgument    = errors.New("sched: invalid job argument")
)

// Default timing and concurrency constants.
const (
	DefaultFetchPollInterval            = 30 * time.Second
	DefaultNotificationFallbackInterval = 30 * time.Second
	DefaultFetchCooldown                = 50 * time.Millisecond
	DefaultJobTimeout                   = 5 * time.Minute
	DefaultRescueStuckJobsAfter         = 10 * time.Minute
	DefaultSoftStopTimeout              = 3 * time.Second
	DefaultRetryBaseBackoff             = 5 * time.Second
	DefaultRetryMaxBackoff              = 5 * time.Minute
	DefaultMaxAttempts                  = 6
	DefaultCoalesceWindow               = 25 * time.Millisecond
	DefaultProviderPause                = 30 * time.Second
	DefaultPruneInterval                = 15 * time.Minute
)

// Claim identifies a specific execution claim on a River job.
// Gen increases monotonically on every claim so snoozed retries receive a new
// claim identity even when River preserves job.Attempt.
type Claim struct {
	JobID   int64
	Attempt int
	Gen     int64
}

type claimContextKey struct{}

// WithClaim binds claim to ctx for downstream workers and FenceTx callers.
func WithClaim(ctx context.Context, c Claim) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, claimContextKey{}, c)
}

// ClaimFromContext extracts the execution Claim bound by fencedWorker, if present.
func ClaimFromContext(ctx context.Context) (Claim, bool) {
	if ctx == nil {
		return Claim{}, false
	}
	c, ok := ctx.Value(claimContextKey{}).(Claim)
	return c, ok && c.Gen > 0
}

type priorityContextKey struct{}

// WithPriority binds a River priority to ctx for downstream provider pool acquisition.
func WithPriority(ctx context.Context, priority int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, priorityContextKey{}, priority)
}

// PriorityFromContext extracts the bound priority from ctx or returns fallback.
func PriorityFromContext(ctx context.Context, fallback int) int {
	if ctx != nil {
		if p, ok := ctx.Value(priorityContextKey{}).(int); ok && p > 0 {
			return p
		}
	}
	return fallback
}

// DefaultQueues returns the default River queue configuration for armari.
//
// Each work class owns its lane and cap (spec.md §8.2), so a backlog in one
// class never holds slots another class needs. Within a lane River orders by
// priority, which lets interactive enqueues jump the waiting background jobs.
// No queue is ever removed: rows queued under an older kind-to-queue layout
// stay in their old queue and still run, because workers are registered per
// kind and every configured queue can execute any kind.
func DefaultQueues() map[string]river.QueueConfig {
	return QueuesWithParse(DefaultParseWorkers, DefaultParseRemoteWorkers)
}

// QueuesWithParse is DefaultQueues with the two parse lanes resized; a size
// below 1 keeps the default.
func QueuesWithParse(local, remote int) map[string]river.QueueConfig {
	if local < 1 {
		local = DefaultParseWorkers
	}
	if remote < 1 {
		remote = DefaultParseRemoteWorkers
	}
	return map[string]river.QueueConfig{
		QueueDefault:     {MaxWorkers: 2},
		QueueNetwork:     {MaxWorkers: 3},
		QueueGraph:       {MaxWorkers: 2},
		QueueImport:      {MaxWorkers: 1},
		QueueParse:       {MaxWorkers: local},
		QueueParseRemote: {MaxWorkers: remote},
		QueueEmbed:       {MaxWorkers: 1},
		QueueLLM:         {MaxWorkers: 1},
	}
}

// Config configures a Scheduler instance.
type Config struct {
	// Writer is the single-writer SQLite pool (MaxOpenConns must be 1).
	Writer *sql.DB
	// Reader is an optional read-only SQLite pool; defaults to Writer.
	Reader *sql.DB
	// WithTx optionally runs fn inside an immediate write transaction on Writer.
	// When nil, Scheduler begins and commits transactions on Writer directly.
	WithTx func(ctx context.Context, fn func(*sql.Tx) error) error

	// ReadOnly configures an insert-only / query-only client that skips River
	// migrations and never starts background workers.
	ReadOnly bool

	// Queues overrides DefaultQueues when non-empty.
	Queues map[string]river.QueueConfig
	// PeriodicJobs registers River periodic jobs (sweeps) on the client.
	PeriodicJobs []*river.PeriodicJob

	FetchPollInterval            time.Duration
	NotificationFallbackInterval time.Duration
	FetchCooldown                time.Duration
	JobTimeout                   time.Duration
	RescueStuckJobsAfter         time.Duration
	SoftStopTimeout              time.Duration
	RetryBaseBackoff             time.Duration
	RetryMaxBackoff              time.Duration
	MaxAttempts                  int
	CoalesceWindow               time.Duration
	DefaultProviderPause         time.Duration
	PruneInterval                time.Duration

	EventSink EventSink
	Logger    *slog.Logger
	TestOnly  bool
}

// PaperArgs is an optional interface implemented by job args associated with
// a specific paper and/or document serialization key.
type PaperArgs interface {
	river.JobArgs
	GetPaperID() string
	GetDocKey() string
}

// JobMeta provides armari-specific tracking metadata when enqueuing a job.
type JobMeta struct {
	PaperID          string
	DocKey           string
	DedupeKey        string
	Priority         int
	ResetPaperCancel bool
}

// JobProgress carries incremental progress and optional final summary metadata
// stored in river_job.metadata under the "armari_progress" key.
type JobProgress struct {
	Phase   string         `json:"phase,omitempty"`
	Current int            `json:"current"`
	Total   int            `json:"total"`
	Message string         `json:"message,omitempty"`
	Summary map[string]any `json:"summary,omitempty"`
}

// JobView is a simplified snapshot of a River job joined with sched_jobs metadata.
type JobView struct {
	ID          int64        `json:"id"`
	Kind        string       `json:"kind"`
	Queue       string       `json:"queue"`
	PaperID     string       `json:"paperId,omitempty"`
	DocKey      string       `json:"docKey,omitempty"`
	DedupeKey   string       `json:"dedupeKey,omitempty"`
	State       string       `json:"state"`
	Priority    int          `json:"priority"`
	Attempt     int          `json:"attempt"`
	MaxAttempts int          `json:"maxAttempts"`
	ErrorClass  string       `json:"errorClass,omitempty"`
	SkipReason  string       `json:"skipReason,omitempty"`
	LastError   string       `json:"lastError,omitempty"`
	IsPrivate   bool         `json:"isPrivate,omitempty"`
	Progress    *JobProgress `json:"progress,omitempty"`
	CreatedAt   int64        `json:"createdAt"`
	AttemptedAt *int64       `json:"attemptedAt,omitempty"`
	FinalizedAt *int64       `json:"finalizedAt,omitempty"`
	EventKind   string       `json:"eventKind,omitempty"`
}

// ListFilter filters jobs returned by Scheduler.ListJobs.
type ListFilter struct {
	Kinds             []string
	States            []string
	UIStatuses        []string
	PaperID           string
	ExcludePrivate    bool
	ExcludeTrash      bool
	BeforeID          int64
	BeforeCreatedAt   *int64
	BeforeCreatedAtID int64
	OrderCreatedDesc  bool
	Limit             int
	Offset            int
}

// StatsFilter constrains Scheduler.StatsFiltered visibility.
type StatsFilter struct {
	ExcludePrivate bool
	ExcludeTrash   bool
	// Kinds, when non-empty, counts only jobs of these kinds.
	Kinds []string
}

// Stats summarizes River job counts across states.
type Stats struct {
	Available int  `json:"available"`
	Running   int  `json:"running"`
	Scheduled int  `json:"scheduled"`
	Retryable int  `json:"retryable"`
	Pending   int  `json:"pending"`
	Completed int  `json:"completed"`
	Cancelled int  `json:"cancelled"`
	Discarded int  `json:"discarded"`
	Skipped   int  `json:"skipped"`
	Total     int  `json:"total"`
	Paused    bool `json:"paused"`
}

// StateToUI maps River state and sched error_class to the canonical UI/API status string.
func StateToUI(state, errClass string) string {
	switch state {
	case "available", "pending", "scheduled", "retryable":
		return "queued"
	case "running":
		return "running"
	case "completed":
		if errClass == string(ClassSkipped) {
			return "skipped"
		}
		return "done"
	case "discarded":
		return "failed"
	case "cancelled":
		if errClass == string(ClassNeedsUser) || errClass == string(ClassPermanent) {
			return "failed"
		}
		return "canceled"
	default:
		return state
	}
}

// UIStatusSQLClause returns a SQL predicate and args matching UIStatuses consistently with StateToUI.
func UIStatusSQLClause(statuses []string) (string, []any) {
	var parts []string
	var args []any
	for _, raw := range statuses {
		st := strings.ToLower(strings.TrimSpace(raw))
		switch st {
		case "queued":
			parts = append(parts, `rj.state IN ('available', 'pending', 'scheduled', 'retryable')`)
		case "running":
			parts = append(parts, `rj.state = 'running'`)
		case "done":
			parts = append(parts, `(rj.state = 'completed' AND COALESCE(sj.error_class, '') <> ?)`)
			args = append(args, string(ClassSkipped))
		case "skipped":
			parts = append(parts, `(rj.state = 'completed' AND COALESCE(sj.error_class, '') = ?)`)
			args = append(args, string(ClassSkipped))
		case "failed":
			parts = append(parts, `(rj.state = 'discarded' OR (rj.state = 'cancelled' AND COALESCE(sj.error_class, '') IN (?, ?)))`)
			args = append(args, string(ClassNeedsUser), string(ClassPermanent))
		case "canceled":
			parts = append(parts, `(rj.state = 'cancelled' AND COALESCE(sj.error_class, '') NOT IN (?, ?))`)
			args = append(args, string(ClassNeedsUser), string(ClassPermanent))
		default:
			if st != "" {
				parts = append(parts, `rj.state = ?`)
				args = append(args, st)
			}
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// BatchRetryResult summarizes a bulk retry or requeue operation.
type BatchRetryResult struct {
	Succeeded int
	Failed    int
	Remaining int
	Err       error
}

// StageError wraps an underlying error with a sched FailureClass and optional defer delay.
type StageError struct {
	Class      FailureClass
	Delay      time.Duration
	SkipReason string
	Err        error
}

// Error implements error.
func (e *StageError) Error() string {
	if e == nil {
		return ""
	}
	if e.Class == ClassSkipped && e.SkipReason != "" {
		return fmt.Sprintf("skipped: %s", e.SkipReason)
	}
	if e.Err == nil {
		return string(e.Class)
	}
	return fmt.Sprintf("%s: %s", e.Class, e.Err.Error())
}

// Unwrap returns the wrapped error.
func (e *StageError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// TransientError marks an error as transient (retried with exponential backoff).
func TransientError(err error) error {
	if err == nil {
		return nil
	}
	return &StageError{Class: ClassTransient, Err: err}
}

// DeferError defers a job via river.JobSnooze(delay) without consuming an attempt.
//
// The delay is bounded by retryafter.Max: deferrals are fed by remote
// Retry-After values, and a hostile or confused header must not park a job for days.
func DeferError(delay time.Duration, err error) error {
	delay = retryafter.Clamp(delay)
	return &StageError{Class: ClassDefer, Delay: delay, Err: err}
}

// NeedsUserError marks an error as requiring user action (cancels retries).
func NeedsUserError(err error) error {
	if err == nil {
		return nil
	}
	return &StageError{Class: ClassNeedsUser, Err: err}
}

// PermanentError marks an error as permanent (cancels retries).
func PermanentError(err error) error {
	if err == nil {
		return nil
	}
	return &StageError{Class: ClassPermanent, Err: err}
}

// SkipError marks a job as skipped with reason without retrying.
func SkipError(reason string) error {
	return &StageError{Class: ClassSkipped, SkipReason: reason}
}

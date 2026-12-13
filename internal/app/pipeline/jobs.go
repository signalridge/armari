package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/platform/sched"
)

// Job kind names aligned with model.Job* constants.
const (
	KindIdentify             = "identify"
	KindScrape               = "scrape"
	KindFetchPDF             = "fetch_pdf"
	KindParseBuiltin         = "parse.builtin"
	KindParseGROBID          = "parse.grobid"
	KindParseLayout          = "parse.layout"
	KindChunk                = "chunk"
	KindEmbed                = "embed"
	KindExtract              = "extract"
	KindCheckFiles           = "check_files"
	KindTrashPurge           = "trash_purge"
	KindRebuildIndex         = "rebuild_index"
	KindRematchRefs          = "rematch_refs"
	KindReconcile            = "reconcile_embed"
	KindSubscriptionRefresh  = "subscription_refresh"
	KindGraphExpand          = "graph_expand"
	KindSubscriptionSchedule = "subscription_schedule"
	KindPreprintRecheck      = "preprint_recheck"
	KindRetractionCheck      = "retraction_check"
	KindSync                 = "sync"
	KindImportZotero         = "import_zotero"
)

// Default River unique-state lists live in sched; PendingUniqueStates was removed
// because River requires Running in custom ByState lists.

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// IdentifyJobArgs identifies PDF metadata/identifiers (spec.md §8.1).
type IdentifyJobArgs struct {
	PaperID          string `json:"paperId" river:"unique"`
	AttachmentID     string `json:"attachmentId,omitempty" river:"unique"`
	AttachmentSHA256 string `json:"attachmentSha256,omitempty" river:"unique"`
	Filename         string `json:"filename,omitempty"`
	Force            bool   `json:"force,omitempty"`
	RunTag           string `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (IdentifyJobArgs) Kind() string { return KindIdentify }

// GetPaperID implements PaperArgs.
func (a IdentifyJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a IdentifyJobArgs) GetDocKey() string { return a.PaperID }

// InsertOpts provides default River insert options for identify jobs.
func (a IdentifyJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueParse,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ScrapeJobArgs enriches paper metadata from external sources (spec.md §8.1).
type ScrapeJobArgs struct {
	PaperID      string   `json:"paperId" river:"unique"`
	AttachmentID string   `json:"attachmentId,omitempty"`
	DOI          string   `json:"doi,omitempty"`
	ArXivID      string   `json:"arxivId,omitempty"`
	Sources      []string `json:"sources,omitempty"`
	Force        bool     `json:"force,omitempty"`
	RunTag       string   `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (ScrapeJobArgs) Kind() string { return KindScrape }

// GetPaperID implements PaperArgs.
func (a ScrapeJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs on the network lane so slow network stages never block local parse/chunk/embed.
func (a ScrapeJobArgs) GetDocKey() string { return "net:" + a.PaperID }

// InsertOpts provides default River insert options for scrape jobs.
func (a ScrapeJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueNetwork,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// FetchPDFJobArgs downloads an open-access PDF for a paper (spec.md §8.1).
type FetchPDFJobArgs struct {
	PaperID      string `json:"paperId" river:"unique"`
	ArXivID      string `json:"arxivId,omitempty"`
	ArXivVersion string `json:"arxivVersion,omitempty"`
	Force        bool   `json:"force,omitempty"`
	RunTag       string `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (FetchPDFJobArgs) Kind() string { return KindFetchPDF }

// GetPaperID implements PaperArgs.
func (a FetchPDFJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs on the network lane.
func (a FetchPDFJobArgs) GetDocKey() string { return "net:" + a.PaperID }

// InsertOpts provides default River insert options for fetch_pdf jobs.
func (a FetchPDFJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueNetwork,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ParseBuiltinJobArgs parses an attachment with the built-in PDFium adapter (spec.md §8.1).
type ParseBuiltinJobArgs struct {
	PaperID          string `json:"paperId"`
	AttachmentID     string `json:"attachmentId" river:"unique"`
	AttachmentSHA256 string `json:"attachmentSha256,omitempty" river:"unique"`
	Parser           string `json:"parser,omitempty"`
	RunTag           string `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (ParseBuiltinJobArgs) Kind() string { return KindParseBuiltin }

// GetPaperID implements PaperArgs.
func (a ParseBuiltinJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a ParseBuiltinJobArgs) GetDocKey() string {
	return firstNonEmptyStr(a.PaperID, a.AttachmentID)
}

// InsertOpts provides default River insert options for parse.builtin jobs.
func (a ParseBuiltinJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueParse,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ParseGROBIDJobArgs parses an attachment with GROBID (spec.md §8.1).
type ParseGROBIDJobArgs struct {
	PaperID          string `json:"paperId"`
	AttachmentID     string `json:"attachmentId" river:"unique"`
	AttachmentSHA256 string `json:"attachmentSha256,omitempty" river:"unique"`
	Parser           string `json:"parser,omitempty"`
}

// Kind implements river.JobArgs.
func (ParseGROBIDJobArgs) Kind() string { return KindParseGROBID }

// GetPaperID implements PaperArgs.
func (a ParseGROBIDJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a ParseGROBIDJobArgs) GetDocKey() string {
	return firstNonEmptyStr(a.PaperID, a.AttachmentID)
}

// InsertOpts provides default River insert options for parse.grobid jobs.
func (a ParseGROBIDJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueParse,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ParseLayoutJobArgs parses an attachment with Docling or MinerU (spec.md §8.1).
type ParseLayoutJobArgs struct {
	PaperID          string `json:"paperId"`
	AttachmentID     string `json:"attachmentId" river:"unique"`
	AttachmentSHA256 string `json:"attachmentSha256,omitempty" river:"unique"`
	Parser           string `json:"parser,omitempty"`
}

// Kind implements river.JobArgs.
func (ParseLayoutJobArgs) Kind() string { return KindParseLayout }

// GetPaperID implements PaperArgs.
func (a ParseLayoutJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a ParseLayoutJobArgs) GetDocKey() string {
	return firstNonEmptyStr(a.PaperID, a.AttachmentID)
}

// InsertOpts provides default River insert options for parse.layout jobs.
func (a ParseLayoutJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueParse,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ChunkJobArgs chunks a current parsed document and syncs FTS + embeddings (spec.md §8.1, §8.6).
type ChunkJobArgs struct {
	PaperID        string `json:"paperId" river:"unique"`
	AttachmentID   string `json:"attachmentId,omitempty" river:"unique"`
	DocID          string `json:"docId,omitempty" river:"unique"`
	ChunkerVersion string `json:"chunkerVersion,omitempty" river:"unique"`
	SkipEmbed      bool   `json:"skipEmbed,omitempty"`
}

// Kind implements river.JobArgs.
func (ChunkJobArgs) Kind() string { return KindChunk }

// GetPaperID implements PaperArgs.
func (a ChunkJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a ChunkJobArgs) GetDocKey() string {
	return firstNonEmptyStr(a.PaperID, a.AttachmentID, a.DocID)
}

// InsertOpts provides default River insert options for chunk jobs.
func (a ChunkJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueParse,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// EmbedJobArgs is the River job payload for the embedding stage (spec.md §8.1, §9.4).
type EmbedJobArgs struct {
	PaperID      string `json:"paperId" river:"unique"`
	AttachmentID string `json:"attachmentId,omitempty"`
	DocID        string `json:"docId,omitempty"`
	ModelID      string `json:"modelId,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (EmbedJobArgs) Kind() string { return KindEmbed }

// GetPaperID implements PaperArgs.
func (a EmbedJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs for per-document serialization.
func (a EmbedJobArgs) GetDocKey() string { return a.PaperID }

// InsertOpts provides default River insert options for embedding jobs.
func (a EmbedJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueEmbed,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ExtractJobArgs runs structured LLM extraction for a paper (spec.md §8.1, §10).
type ExtractJobArgs struct {
	PaperID  string `json:"paperId" river:"unique"`
	SchemaID string `json:"schemaId,omitempty" river:"unique"`
	Force    bool   `json:"force,omitempty"`
	RunTag   string `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (ExtractJobArgs) Kind() string { return KindExtract }

// GetPaperID implements PaperArgs.
func (a ExtractJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a ExtractJobArgs) GetDocKey() string { return a.PaperID }

// InsertOpts provides default River insert options for extract jobs.
func (a ExtractJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueLLM,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// RematchRefsJobArgs re-evaluates bibliography reference links off interactive writer paths (A-15/E-08/B-10).
type RematchRefsJobArgs struct {
	Reason string `json:"reason,omitempty"`
}

// Kind implements river.JobArgs.
func (RematchRefsJobArgs) Kind() string { return KindRematchRefs }

// GetPaperID implements PaperArgs.
func (RematchRefsJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs.
func (RematchRefsJobArgs) GetDocKey() string { return "maintenance:rematch_refs" }

// InsertOpts provides default River insert options for rematch_refs jobs.
// Queued coalescing is handled by Scheduler.EnqueueRematchRefs so a follow-up
// job can be queued while a prior attempt is still running.
func (RematchRefsJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityLow,
	}
}

// CheckFilesJobArgs verifies managed/linked attachment file integrity on disk.
type CheckFilesJobArgs struct {
	Bucket string `json:"bucket,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (CheckFilesJobArgs) Kind() string { return KindCheckFiles }

// GetPaperID implements PaperArgs.
func (CheckFilesJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs.
func (CheckFilesJobArgs) GetDocKey() string { return "maintenance:check_files" }

// InsertOpts provides default River insert options for check_files jobs.
func (CheckFilesJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityLow,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// TrashPurgeJobArgs purges expired soft-deleted papers and pending file deletes.
type TrashPurgeJobArgs struct {
	Bucket string `json:"bucket,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (TrashPurgeJobArgs) Kind() string { return KindTrashPurge }

// GetPaperID implements PaperArgs.
func (TrashPurgeJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs.
func (TrashPurgeJobArgs) GetDocKey() string { return "maintenance:trash_purge" }

// InsertOpts provides default River insert options for trash_purge jobs.
func (TrashPurgeJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityLow,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// RebuildIndexJobArgs rebuilds FTS indexes and optionally all derived artifacts.
type RebuildIndexJobArgs struct {
	RebuildAllDerived bool   `json:"rebuildAllDerived,omitempty" river:"unique"`
	RunTag            string `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (RebuildIndexJobArgs) Kind() string { return KindRebuildIndex }

// GetPaperID implements PaperArgs.
func (RebuildIndexJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs.
func (RebuildIndexJobArgs) GetDocKey() string { return "maintenance:rebuild_index" }

// InsertOpts provides default River insert options for rebuild_index jobs.
func (RebuildIndexJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityBackground,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ReconcileEmbedArgs is the River periodic sweep job payload that finds papers
// with missing or stale embeddings and enqueues chunk/embed jobs.
type ReconcileEmbedArgs struct{}

// Kind implements river.JobArgs.
func (ReconcileEmbedArgs) Kind() string { return KindReconcile }

// InsertOpts provides default River insert options for reconcile_embed.
func (ReconcileEmbedArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityLow,
		UniqueOpts: river.UniqueOpts{
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// SubscriptionRefreshJobArgs refreshes one saved query/RSS subscription or all
// eligible subscriptions when ID is empty.
type SubscriptionRefreshJobArgs struct {
	ID              string `json:"id,omitempty"`
	IncludeDisabled bool   `json:"includeDisabled,omitempty"`
}

// Kind implements river.JobArgs.
func (SubscriptionRefreshJobArgs) Kind() string { return KindSubscriptionRefresh }

// GetPaperID implements PaperArgs.
func (SubscriptionRefreshJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs.
func (a SubscriptionRefreshJobArgs) GetDocKey() string {
	if a.ID != "" {
		return "sub:" + a.ID
	}
	return "maintenance:subscription_refresh"
}

// InsertOpts provides default River insert options for subscription_refresh jobs.
func (SubscriptionRefreshJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueNetwork,
		Priority: sched.PriorityBackground,
	}
}

// GraphExpandJobArgs expands cached 1-hop citation graph nodes/edges for one
// non-private seed paper via approved external citation providers within a budget (M-P-27).
type GraphExpandJobArgs struct {
	LibraryID   string   `json:"libraryId,omitempty"`
	PaperID     string   `json:"paperId" river:"unique"`
	Providers   []string `json:"providers,omitempty"`
	Direction   string   `json:"direction,omitempty"`
	MaxRequests int      `json:"maxRequests,omitempty"`
	MaxNodes    int      `json:"maxNodes,omitempty"`
	MaxEdges    int      `json:"maxEdges,omitempty"`
	Force       bool     `json:"force,omitempty"`
	RunTag      string   `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (GraphExpandJobArgs) Kind() string { return KindGraphExpand }

// GetPaperID implements PaperArgs.
func (a GraphExpandJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs on the network lane so graph expansion never blocks local parse/embed.
func (a GraphExpandJobArgs) GetDocKey() string {
	return "graph:" + strings.TrimSpace(a.PaperID)
}

// InsertOpts provides default River insert options for graph_expand jobs.
func (a GraphExpandJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueGraph,
		Priority: sched.PriorityBackground,
		Tags:     sched.PaperTags(a.PaperID),
	}
}

// SubscriptionScheduleJobArgs is the River periodic sweep job payload that checks
// enabled subscriptions against their interval_minutes cadence and enqueues due
// subscription_refresh jobs.
type SubscriptionScheduleJobArgs struct{}

// Kind implements river.JobArgs.
func (SubscriptionScheduleJobArgs) Kind() string { return KindSubscriptionSchedule }

// GetPaperID implements PaperArgs.
func (SubscriptionScheduleJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs.
func (SubscriptionScheduleJobArgs) GetDocKey() string { return "maintenance:subscription_schedule" }

// InsertOpts provides default River insert options for subscription_schedule.
func (SubscriptionScheduleJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityLow,
		UniqueOpts: river.UniqueOpts{
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// PreprintRecheckJobArgs checks active non-private preprints upstream for formal
// publication records (M-P-12). When PaperID is empty, it sweeps due preprints.
type PreprintRecheckJobArgs struct {
	PaperID string `json:"paperId,omitempty"`
	Force   bool   `json:"force,omitempty"`
}

// Kind implements river.JobArgs.
func (PreprintRecheckJobArgs) Kind() string { return KindPreprintRecheck }

// GetPaperID implements PaperArgs.
func (a PreprintRecheckJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a PreprintRecheckJobArgs) GetDocKey() string {
	if a.PaperID != "" {
		return "net:" + a.PaperID
	}
	return "maintenance:preprint_recheck"
}

// InsertOpts provides default River insert options for preprint_recheck jobs.
func (a PreprintRecheckJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityLow,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// RetractionCheckJobArgs looks up retraction, expression-of-concern and
// correction notices for the DOI of one non-private paper (P1-13). When PaperID
// is empty it sweeps papers whose last check is older than
// RetractionRecheckInterval and fans out one job per paper.
type RetractionCheckJobArgs struct {
	PaperID string `json:"paperId,omitempty"`
	Force   bool   `json:"force,omitempty"`
}

// Kind implements river.JobArgs.
func (RetractionCheckJobArgs) Kind() string { return KindRetractionCheck }

// GetPaperID implements PaperArgs.
func (a RetractionCheckJobArgs) GetPaperID() string { return a.PaperID }

// GetDocKey implements PaperArgs.
func (a RetractionCheckJobArgs) GetDocKey() string {
	if a.PaperID != "" {
		return "net:" + a.PaperID
	}
	return "maintenance:retraction_check"
}

// InsertOpts provides default River insert options for retraction_check jobs.
func (a RetractionCheckJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityLow,
		Tags:     sched.PaperTags(a.PaperID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// SyncJobArgs runs one remote synchronization cycle for RemoteID (or all enabled
// remotes when RemoteID is empty) (spec.md §19.6).
type SyncJobArgs struct {
	RemoteID string `json:"remoteId,omitempty"`
	RunTag   string `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (SyncJobArgs) Kind() string { return KindSync }

// GetPaperID implements PaperArgs.
func (SyncJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs so only one sync job executes globally at a time (spec.md §19.6).
func (SyncJobArgs) GetDocKey() string { return "sync:global" }

// InsertOpts provides default River insert options for sync jobs.
func (SyncJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:    sched.QueueMaintenance,
		Priority: sched.PriorityBackground,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// ImportZoteroJobArgs runs a long-running Zotero 7 SQLite or Zotero/Paperlib CSV migration.
type ImportZoteroJobArgs struct {
	Path                  string   `json:"path"`
	DataDir               string   `json:"dataDir,omitempty"`
	LinkedBaseDir         string   `json:"linkedBaseDir,omitempty"`
	Format                string   `json:"format,omitempty"`
	LinkMode              string   `json:"linkMode,omitempty"`
	ConflictPolicy        string   `json:"conflictPolicy,omitempty"`
	IncludeGroupLibraries bool     `json:"includeGroupLibraries,omitempty"`
	IncludeAnnotations    bool     `json:"includeAnnotations"`
	IncludeNotes          bool     `json:"includeNotes"`
	PreserveCitationKeys  bool     `json:"preserveCitationKeys"`
	Private               bool     `json:"private,omitempty"`
	CollectionID          string   `json:"collectionId,omitempty"`
	CallerOrigin          string   `json:"callerOrigin,omitempty"`
	AllowPrivate          bool     `json:"allowPrivate,omitempty"`
	RestrictImportDirs    bool     `json:"restrictImportDirs,omitempty"`
	AllowedImportDirs     []string `json:"allowedImportDirs,omitempty"`
	RunTag                string   `json:"runTag,omitempty" river:"unique"`
}

// Kind implements river.JobArgs.
func (ImportZoteroJobArgs) Kind() string { return KindImportZotero }

// GetPaperID implements PaperArgs.
func (ImportZoteroJobArgs) GetPaperID() string { return "" }

// GetDocKey implements PaperArgs so only one Zotero migration runs on a library at a time.
func (ImportZoteroJobArgs) GetDocKey() string { return "zotero:import" }

// InsertOpts provides default River insert options for Zotero import jobs.
func (ImportZoteroJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       sched.QueueImport,
		Priority:    sched.PriorityHigh,
		MaxAttempts: 1,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: sched.ActiveUniqueStates,
		},
	}
}

// EnqueueInput describes a raw job request converted to typed River JobArgs and
// JobMeta by BuildJobArgs for ops, wire, and importer adapters (C1).
type EnqueueInput struct {
	Kind         string
	PaperID      string
	AttachmentID string
	Payload      []byte
	DedupeKey    string
	Priority     int
}

// NormalizePriority maps domain/op priority values into River's 1..4 scale.
// Legacy values >= 10 map to interactive, >= 5 to high, and <= 0 leave default.
func NormalizePriority(p int) int {
	if p <= 0 {
		return 0
	}
	if p >= 10 {
		return sched.PriorityInteractive
	}
	if p >= 5 {
		return sched.PriorityHigh
	}
	if p > sched.PriorityLow {
		return sched.PriorityLow
	}
	return p
}

// BuildJobArgs converts an EnqueueInput into a typed river.JobArgs and sched.JobMeta
// so ops, wire, and importer share a single kind->args conversion path.
func BuildJobArgs(in EnqueueInput) (river.JobArgs, sched.JobMeta, error) {
	raw := in.Payload
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	if !json.Valid(raw) {
		return nil, sched.JobMeta{}, fmt.Errorf("%w: invalid JSON payload for %s", sched.ErrInvalidArgument, in.Kind)
	}

	var common struct {
		PaperIDCamel string   `json:"paperId"`
		PaperIDSnake string   `json:"paper_id"`
		AttIDCamel   string   `json:"attachmentId"`
		AttIDSnake   string   `json:"attachment_id"`
		SHA256Camel  string   `json:"attachmentSha256"`
		SHA256Snake  string   `json:"sha256"`
		Filename     string   `json:"filename"`
		DOI          string   `json:"doi"`
		ArXivCamel   string   `json:"arxivId"`
		ArXivSnake   string   `json:"arxiv_id"`
		ArXivVerC    string   `json:"arxivVersion"`
		ArXivVerS    string   `json:"arxiv_version"`
		Sources      []string `json:"sources"`
		SchemaCamel  string   `json:"schemaId"`
		SchemaSnake  string   `json:"schema_id"`
		ModelCamel   string   `json:"modelId"`
		ModelSnake   string   `json:"model_id"`
		Parser       string   `json:"parser"`
		Force        bool     `json:"force"`
		RunTag       string   `json:"runTag"`
		AllCamel     bool     `json:"rebuildAllDerived"`
		AllSnake     bool     `json:"rebuild_all_derived"`
		Bucket       string   `json:"bucket"`
		Reason       string   `json:"reason"`
		SubID        string   `json:"id"`
		IncludeDis   bool     `json:"includeDisabled"`
		LibraryID    string   `json:"libraryId"`
		Providers    []string `json:"providers"`
		Direction    string   `json:"direction"`
		MaxRequests  int      `json:"maxRequests"`
		MaxNodes     int      `json:"maxNodes"`
		MaxEdges     int      `json:"maxEdges"`
		RemoteID     string   `json:"remoteId"`
	}
	if err := json.Unmarshal(raw, &common); err != nil {
		return nil, sched.JobMeta{}, fmt.Errorf("%w: decode JSON payload for %s: %w", sched.ErrInvalidArgument, in.Kind, err)
	}

	first := func(vals ...string) string {
		for _, v := range vals {
			if t := strings.TrimSpace(v); t != "" {
				return t
			}
		}
		return ""
	}

	paperID := first(in.PaperID, common.PaperIDCamel, common.PaperIDSnake)
	attID := first(in.AttachmentID, common.AttIDCamel, common.AttIDSnake)
	sha := first(common.SHA256Camel, common.SHA256Snake)
	arxivID := first(common.ArXivCamel, common.ArXivSnake)
	arxivVer := first(common.ArXivVerC, common.ArXivVerS)
	dedupeKey := strings.TrimSpace(in.DedupeKey)

	meta := sched.JobMeta{
		PaperID:   paperID,
		DedupeKey: dedupeKey,
		Priority:  NormalizePriority(in.Priority),
	}

	var args river.JobArgs
	switch in.Kind {
	case KindIdentify:
		args = IdentifyJobArgs{
			PaperID:          paperID,
			AttachmentID:     attID,
			AttachmentSHA256: sha,
			Filename:         common.Filename,
			Force:            common.Force,
			RunTag:           common.RunTag,
		}
	case KindScrape:
		runTag := common.RunTag
		if common.Force && runTag == "" {
			runTag = dedupeKey
		}
		args = ScrapeJobArgs{
			PaperID:      paperID,
			AttachmentID: attID,
			DOI:          common.DOI,
			ArXivID:      arxivID,
			Sources:      common.Sources,
			Force:        common.Force,
			RunTag:       runTag,
		}
	case KindFetchPDF:
		args = FetchPDFJobArgs{
			PaperID:      paperID,
			ArXivID:      arxivID,
			ArXivVersion: arxivVer,
			Force:        common.Force,
			RunTag:       common.RunTag,
		}
	case KindParseBuiltin:
		args = ParseBuiltinJobArgs{
			PaperID:          paperID,
			AttachmentID:     attID,
			AttachmentSHA256: sha,
			Parser:           first(common.Parser, "builtin"),
			RunTag:           common.RunTag,
		}
	case KindParseGROBID:
		args = ParseGROBIDJobArgs{
			PaperID:          paperID,
			AttachmentID:     attID,
			AttachmentSHA256: sha,
			Parser:           first(common.Parser, "grobid"),
		}
	case KindParseLayout:
		args = ParseLayoutJobArgs{
			PaperID:          paperID,
			AttachmentID:     attID,
			AttachmentSHA256: sha,
			Parser:           first(common.Parser, "layout"),
		}
	case KindChunk:
		args = ChunkJobArgs{
			PaperID:      paperID,
			AttachmentID: attID,
		}
	case KindEmbed:
		args = EmbedJobArgs{
			PaperID:      paperID,
			AttachmentID: attID,
			ModelID:      first(common.ModelCamel, common.ModelSnake),
		}
	case KindExtract:
		runTag := common.RunTag
		if common.Force && runTag == "" {
			runTag = dedupeKey
		}
		args = ExtractJobArgs{
			PaperID:  paperID,
			SchemaID: first(common.SchemaCamel, common.SchemaSnake),
			Force:    common.Force,
			RunTag:   runTag,
		}
	case KindCheckFiles:
		args = CheckFilesJobArgs{Bucket: common.Bucket}
	case KindTrashPurge:
		args = TrashPurgeJobArgs{Bucket: common.Bucket}
	case KindRebuildIndex:
		args = RebuildIndexJobArgs{
			RebuildAllDerived: common.AllCamel || common.AllSnake,
			RunTag:            first(common.RunTag, dedupeKey),
		}
	case KindRematchRefs:
		args = RematchRefsJobArgs{Reason: first(common.Reason, "manual")}
	case KindSubscriptionRefresh:
		args = SubscriptionRefreshJobArgs{
			ID:              common.SubID,
			IncludeDisabled: common.IncludeDis,
		}
	case KindGraphExpand:
		args = GraphExpandJobArgs{
			LibraryID:   strings.TrimSpace(common.LibraryID),
			PaperID:     paperID,
			Providers:   common.Providers,
			Direction:   strings.TrimSpace(common.Direction),
			MaxRequests: common.MaxRequests,
			MaxNodes:    common.MaxNodes,
			MaxEdges:    common.MaxEdges,
			Force:       common.Force,
			RunTag:      first(common.RunTag, dedupeKey),
		}
	case KindSubscriptionSchedule:
		args = SubscriptionScheduleJobArgs{}
	case KindPreprintRecheck:
		args = PreprintRecheckJobArgs{
			PaperID: paperID,
			Force:   common.Force,
		}
	case KindRetractionCheck:
		args = RetractionCheckJobArgs{
			PaperID: paperID,
			Force:   common.Force,
		}
	case KindSync:
		args = SyncJobArgs{
			RemoteID: strings.TrimSpace(common.RemoteID),
			RunTag:   first(common.RunTag, dedupeKey),
		}
	case KindReconcile:
		args = ReconcileEmbedArgs{}
	case KindImportZotero:
		var zArgs ImportZoteroJobArgs
		if err := json.Unmarshal(raw, &zArgs); err != nil {
			return nil, sched.JobMeta{}, fmt.Errorf("%w: decode %s payload: %w", sched.ErrInvalidArgument, in.Kind, err)
		}
		zArgs.RunTag = first(zArgs.RunTag, dedupeKey)
		args = zArgs
	default:
		return nil, meta, fmt.Errorf("%w: unsupported job kind %q", sched.ErrInvalidArgument, in.Kind)
	}

	if pa, ok := args.(sched.PaperArgs); ok {
		if meta.PaperID == "" {
			meta.PaperID = pa.GetPaperID()
		}
		meta.DocKey = pa.GetDocKey()
	}
	return args, meta, nil
}

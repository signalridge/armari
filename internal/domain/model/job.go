package model

// Job kinds: the pipeline stages of spec.md §8.1 plus maintenance jobs.
const (
	JobIdentify     = "identify"
	JobScrape       = "scrape"
	JobFetchPDF     = "fetch_pdf"
	JobParseBuiltin = "parse.builtin"
	JobParseGROBID  = "parse.grobid"
	JobParseLayout  = "parse.layout"
	JobChunk        = "chunk"
	JobEmbed        = "embed"
	JobExtract      = "extract"
	JobCheckFiles   = "check_files"
	JobRebuildIndex = "rebuild_index"
	JobImportZotero = "import_zotero"
	// JobRematchRefs re-evaluates matched_paper_id across refs after library writes.
	JobRematchRefs = "rematch_refs"
	// JobGraphExpand expands citation graph edges for non-private seed papers
	// via approved external citation providers within a strict budget (M-P-27).
	JobGraphExpand = "graph_expand"
	// JobTrashPurge is the maintenance job kind for purging expired trash items.
	JobTrashPurge = "trash_purge"
)

// Job statuses (jobs.status).
const (
	JobQueued   = "queued"
	JobRunning  = "running"
	JobDone     = "done"
	JobFailed   = "failed"
	JobSkipped  = "skipped"
	JobCanceled = "canceled"
)

// Error classes (jobs.error_class).
const (
	ErrTransient = "transient"
	ErrNeedsUser = "needs_user"
	ErrPermanent = "permanent"
)

// JobProgress reports incremental progress and optional result summary for
// long-running background jobs (e.g. Zotero migration).
type JobProgress struct {
	Phase   string         `json:"phase,omitempty"`
	Current int            `json:"current"`
	Total   int            `json:"total"`
	Message string         `json:"message,omitempty"`
	Summary map[string]any `json:"summary,omitempty"`
}

// Job is a row of the jobs table as the UI and MCP see it.
type Job struct {
	ID         string       `json:"id"`
	Kind       string       `json:"kind"`
	PaperID    string       `json:"paperId,omitempty"`
	Status     string       `json:"status"`
	Priority   int          `json:"priority"`
	Attempts   int          `json:"attempts"`
	Error      string       `json:"error,omitempty"`
	ErrorClass string       `json:"errorClass,omitempty"`
	Progress   *JobProgress `json:"progress,omitempty"`
	CreatedAt  int64        `json:"createdAt"`
	StartedAt  *int64       `json:"startedAt,omitempty"`
	FinishedAt *int64       `json:"finishedAt,omitempty"`
}

// JobStats summarizes job counts across the pipeline queue.
type JobStats struct {
	Queued   int  `json:"queued"`
	Running  int  `json:"running"`
	Done     int  `json:"done"`
	Failed   int  `json:"failed"`
	Skipped  int  `json:"skipped"`
	Canceled int  `json:"canceled"`
	Total    int  `json:"total"`
	Paused   bool `json:"paused"`
}

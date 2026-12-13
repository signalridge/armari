package ops

import (
	"context"
	"database/sql"
	"errors"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// CreatorInput describes a paper creator in create or update operations.
type CreatorInput struct {
	Family  string `json:"family"`
	Given   string `json:"given,omitzero"`
	Literal string `json:"literal,omitzero"`
	ORCID   string `json:"orcid,omitzero"`
	Role    string `json:"role,omitzero"`
}

// PaperCreateIn is the typed input for paper.create.
type PaperCreateIn struct {
	WriteOpts
	Status      string         `json:"status,omitzero" jsonschema:"Paper status: draft, needs_review, or ok"`
	Type        string         `json:"type,omitzero" jsonschema:"Publication type"`
	Title       string         `json:"title" jsonschema:"Paper title"`
	Abstract    string         `json:"abstract,omitzero" jsonschema:"Paper abstract"`
	Year        *int           `json:"year,omitzero" jsonschema:"Publication year"`
	Date        string         `json:"date,omitzero" jsonschema:"Publication date string"`
	Venue       string         `json:"venue,omitzero" jsonschema:"Journal or proceedings venue"`
	VenueShort  string         `json:"venueShort,omitzero" jsonschema:"Abbreviated venue name"`
	Volume      string         `json:"volume,omitzero" jsonschema:"Volume"`
	Issue       string         `json:"issue,omitzero" jsonschema:"Issue"`
	Pages       string         `json:"pages,omitzero" jsonschema:"Page range"`
	Publisher   string         `json:"publisher,omitzero" jsonschema:"Publisher"`
	DOI         string         `json:"doi,omitzero" jsonschema:"Digital Object Identifier"`
	ArXivID     string         `json:"arxivId,omitzero" jsonschema:"arXiv identifier"`
	PMID        string         `json:"pmid,omitzero" jsonschema:"PubMed identifier"`
	URL         string         `json:"url,omitzero" jsonschema:"Landing page or resource URL"`
	Language    string         `json:"language,omitzero" jsonschema:"ISO language code"`
	CitationKey string         `json:"citationKey,omitzero" jsonschema:"BibTeX/CSL citation key"`
	Rating      int            `json:"rating,omitzero" jsonschema:"Rating from 0 to 5"`
	Flagged     bool           `json:"flagged,omitzero" jsonschema:"Flagged state"`
	Private     bool           `json:"private,omitzero" jsonschema:"Private flag (hidden from remote callers)"`
	ReadStatus  string         `json:"readStatus,omitzero" jsonschema:"Read status: unread, reading, or read"`
	Creators    []CreatorInput `json:"creators,omitzero" jsonschema:"Ordered creators list"`
	Tags        []string       `json:"tags,omitzero" jsonschema:"Initial tag names"`
	Collections []string       `json:"collections,omitzero" jsonschema:"Initial collection IDs"`
	Extra       map[string]any `json:"extra,omitzero" jsonschema:"Arbitrary structured metadata"`
}

// PaperUpdateIn is the typed input for paper.update using JSON Merge Patch
// semantics (M-I-16) and optimistic concurrency (M-I-17).
type PaperUpdateIn struct {
	op.WriteMeta
	Selector    op.Selector                   `json:"selector" jsonschema:"Target visible paper selector"`
	Status      op.PatchField[string]         `json:"status,omitzero" jsonschema:"Paper status: draft, needs_review, or ok"`
	Type        op.PatchField[string]         `json:"type,omitzero" jsonschema:"Publication type"`
	Title       op.PatchField[string]         `json:"title,omitzero" jsonschema:"Paper title"`
	Abstract    op.PatchField[string]         `json:"abstract,omitzero" jsonschema:"Paper abstract (null clears)"`
	Year        op.PatchField[int]            `json:"year,omitzero" jsonschema:"Publication year (null clears)"`
	Date        op.PatchField[string]         `json:"date,omitzero" jsonschema:"Publication date (null clears)"`
	Venue       op.PatchField[string]         `json:"venue,omitzero" jsonschema:"Venue name (null clears)"`
	VenueShort  op.PatchField[string]         `json:"venueShort,omitzero" jsonschema:"Abbreviated venue name (null clears)"`
	Volume      op.PatchField[string]         `json:"volume,omitzero" jsonschema:"Volume (null clears)"`
	Issue       op.PatchField[string]         `json:"issue,omitzero" jsonschema:"Issue (null clears)"`
	Pages       op.PatchField[string]         `json:"pages,omitzero" jsonschema:"Page range (null clears)"`
	Publisher   op.PatchField[string]         `json:"publisher,omitzero" jsonschema:"Publisher (null clears)"`
	DOI         op.PatchField[string]         `json:"doi,omitzero" jsonschema:"DOI (null clears)"`
	ArXivID     op.PatchField[string]         `json:"arxivId,omitzero" jsonschema:"arXiv ID (null clears)"`
	PMID        op.PatchField[string]         `json:"pmid,omitzero" jsonschema:"PubMed ID (null clears)"`
	URL         op.PatchField[string]         `json:"url,omitzero" jsonschema:"URL (null clears)"`
	Language    op.PatchField[string]         `json:"language,omitzero" jsonschema:"Language code (null clears)"`
	CitationKey op.PatchField[string]         `json:"citationKey,omitzero" jsonschema:"Citation key (null clears)"`
	Rating      op.PatchField[int]            `json:"rating,omitzero" jsonschema:"Rating 0..5"`
	Flagged     op.PatchField[bool]           `json:"flagged,omitzero" jsonschema:"Flagged state"`
	Private     op.PatchField[bool]           `json:"private,omitzero" jsonschema:"Private flag"`
	ReadStatus  op.PatchField[string]         `json:"readStatus,omitzero" jsonschema:"Read status: unread, reading, or read"`
	Creators    op.PatchField[[]CreatorInput] `json:"creators,omitzero" jsonschema:"Full replacement creators list (null clears)"`
	Extra       op.PatchField[map[string]any] `json:"extra,omitzero" jsonschema:"JSON Merge Patch (RFC 7396) applied to paper.extra"`
}

// PaperConfirmIn is the typed input for paper.confirm.
type PaperConfirmIn struct {
	op.WriteMeta
	Selector op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
}

// PaperDeleteIn is the typed input for paper.delete (soft-delete to trash).
type PaperDeleteIn struct {
	WriteOpts
	Scope op.Scope `json:"scope" jsonschema:"Required non-empty paper scope to move to trash"`
}

// PaperDeleteOut reports deleted paper IDs or a dry-run preview.
type PaperDeleteOut struct {
	DeletedIDs []string          `json:"deletedIds"`
	DryRun     bool              `json:"dryRun,omitzero"`
	PlanToken  string            `json:"planToken,omitzero"`
	Changes    []op.DryRunChange `json:"changes,omitzero"`
}

// PaperRestoreIn is the typed input for paper.restore.
type PaperRestoreIn struct {
	WriteOpts
	Selector *op.Selector `json:"selector,omitzero" jsonschema:"Restore a single trashed paper by selector"`
	Scope    *op.Scope    `json:"scope,omitzero" jsonschema:"Restore multiple trashed papers by scope"`
}

// DuplicateCandidateView describes an active paper matching a duplicate check.
type DuplicateCandidateView struct {
	PaperID string `json:"paperId"`
	Title   string `json:"title"`
	Year    *int   `json:"year,omitzero"`
	DOI     string `json:"doi,omitzero"`
	ArXivID string `json:"arxivId,omitzero"`
	Reason  string `json:"reason"`
}

// PaperRestoreItemOut reports one restored paper and any detected duplicate warnings.
type PaperRestoreItemOut struct {
	Paper                 PaperGetOut              `json:"paper"`
	Duplicates            []DuplicateCandidateView `json:"duplicates,omitzero"`
	CitationKeyReassigned bool                     `json:"citationKeyReassigned,omitempty"`
}

// PaperRestoreOut reports restored papers or a dry-run preview.
type PaperRestoreOut struct {
	Restored  []PaperRestoreItemOut `json:"restored"`
	DryRun    bool                  `json:"dryRun,omitzero"`
	PlanToken string                `json:"planToken,omitzero"`
	Changes   []op.DryRunChange     `json:"changes,omitzero"`
}

// PaperPurgeIn is the typed input for paper.purge (permanent delete from trash).
type PaperPurgeIn struct {
	WriteOpts
	Selector      *op.Selector `json:"selector,omitzero" jsonschema:"Purge one specific trashed paper"`
	EmptyTrash    bool         `json:"emptyTrash,omitzero" jsonschema:"Purge all visible papers currently in trash"`
	RetentionDays int          `json:"retentionDays,omitzero" jsonschema:"Purge trashed papers deleted at least this many days ago (default 30 when neither selector nor emptyTrash is set)"`
}

// PaperPurgeOut summarizes permanently deleted papers and queued/flushed managed files.
type PaperPurgeOut struct {
	PurgedPaperIDs  []string          `json:"purgedPaperIds"`
	AttachmentPaths []string          `json:"attachmentPaths"`
	DryRun          bool              `json:"dryRun,omitzero"`
	PlanToken       string            `json:"planToken,omitzero"`
	Changes         []op.DryRunChange `json:"changes,omitzero"`
}

// PaperDuplicatesIn is the typed input for paper.duplicates.
type PaperDuplicatesIn struct {
	Selector *op.Selector `json:"selector,omitzero" jsonschema:"Existing visible paper to inspect for duplicate candidates"`
	DOI      string       `json:"doi,omitzero" jsonschema:"Candidate DOI (when selector is omitted)"`
	ArXivID  string       `json:"arxivId,omitzero" jsonschema:"Candidate arXiv ID (when selector is omitted)"`
	Title    string       `json:"title,omitzero" jsonschema:"Candidate title (when selector is omitted)"`
	Year     *int         `json:"year,omitzero" jsonschema:"Candidate year (when selector is omitted)"`
}

// PaperDuplicatesOut lists visible duplicate candidates.
type PaperDuplicatesOut struct {
	Items []DuplicateCandidateView `json:"items"`
}

// PaperMergeIn is the typed input for paper.merge.
type PaperMergeIn struct {
	WriteOpts
	KeepID                    string                                  `json:"keepId" jsonschema:"Target paper ID to retain"`
	SourceID                  string                                  `json:"sourceId" jsonschema:"Source paper ID to merge into keepId and remove"`
	TakeFromSource            []string                                `json:"takeFromSource,omitzero" jsonschema:"SQL column names to copy from sourceId instead of keepId"`
	CitationKey               *string                                 `json:"citationKey,omitzero" jsonschema:"Optional citation key override on kept paper"`
	Status                    *string                                 `json:"status,omitzero" jsonschema:"Optional status override on kept paper"`
	ExtractionEditResolutions []library.MergeExtractionEditResolution `json:"extractionEditResolutions,omitzero" jsonschema:"Explicit choices (keep or source) resolving conflicting extraction_edits rows"`
}

// PaperMergeOut returns the merged paper or a dry-run preview.
type PaperMergeOut struct {
	Paper     *PaperGetOut                          `json:"paper,omitzero"`
	DryRun    bool                                  `json:"dryRun,omitzero"`
	PlanToken string                                `json:"planToken,omitzero"`
	Changes   []op.DryRunChange                     `json:"changes,omitzero"`
	Conflicts []library.MergeExtractionEditConflict `json:"conflicts,omitzero"`
}

// PaperRefreshIn is the typed input for paper.refresh.
type PaperRefreshIn struct {
	WriteOpts
	Scope op.Scope `json:"scope" jsonschema:"Non-empty visible paper scope to queue for metadata refresh"`
}

// PaperRefreshOut reports queued scrape jobs.
type PaperRefreshOut struct {
	QueuedCount int         `json:"queuedCount"`
	Jobs        []model.Job `json:"jobs"`
}

// PaperDownloadPDFIn requests downloading an open-access PDF for a visible paper (M-P-04).
type PaperDownloadPDFIn struct {
	RequestID string      `json:"requestId,omitzero" jsonschema:"Idempotency key scoped to principal and operation"`
	Selector  op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
}

func (p PaperDownloadPDFIn) GetRequestID() string    { return p.RequestID }
func (p *PaperDownloadPDFIn) SetRequestID(id string) { p.RequestID = id }

// PaperDownloadPDFOut summarizes the queued fetch_pdf job and its justifying open-access evidence.
type PaperDownloadPDFOut struct {
	Queued   bool                      `json:"queued"`
	Reason   string                    `json:"reason,omitzero"`
	Evidence *model.OpenAccessEvidence `json:"evidence,omitzero"`
	Job      *model.Job                `json:"job,omitzero"`
}

func registerPaperWrites(r *op.Registry, deps PaperDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "paper.create",
		Description: "Create a new paper entry, sync FTS/abstract chunks, and enqueue indexing inside one transaction.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in PaperCreateIn) (PaperGetOut, error) {
		return handlePaperCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.update",
		Description: "Apply RFC 7396 merge-patch updates to a visible paper with optimistic concurrency and field-source locking.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in PaperUpdateIn) (PaperGetOut, error) {
		return handlePaperUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.confirm",
		Description: "Mark a draft or needs_review paper as ok and generate a citation key if missing.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in PaperConfirmIn) (PaperGetOut, error) {
		return handlePaperConfirm(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.delete",
		Description: "Soft-delete visible papers matching scope into trash.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		Destructive:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in PaperDeleteIn) (PaperDeleteOut, error) {
		return handlePaperDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.restore",
		Description: "Restore soft-deleted papers from trash while re-uniquifying citation keys and detecting duplicates.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in PaperRestoreIn) (PaperRestoreOut, error) {
		return handlePaperRestore(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.purge",
		Description: "Permanently purge trashed papers from SQLite and flush managed files under the purge lock.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		Destructive:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in PaperPurgeIn) (PaperPurgeOut, error) {
		return handlePaperPurge(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.duplicates",
		Description: "Find active visible candidate duplicate papers by DOI, arXiv ID, or normalized title and year.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in PaperDuplicatesIn) (PaperDuplicatesOut, error) {
		return handlePaperDuplicates(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.merge",
		Description: "Merge source paper into kept paper (attachments, annotations, notes, tags, collections, refs) atomically.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		Destructive:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in PaperMergeIn) (PaperMergeOut, error) {
		return handlePaperMerge(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.refresh",
		Description: "Enqueue metadata refresh scrape jobs for visible papers in scope after verifying privacy gates.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in PaperRefreshIn) (PaperRefreshOut, error) {
		return handlePaperRefresh(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "paper.download-pdf",
		Description: "Enqueue an open-access PDF download job only when verified open-access evidence or an arXiv ID exists.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in PaperDownloadPDFIn) (PaperDownloadPDFOut, error) {
		return handlePaperDownloadPDF(ctx, deps, caller, in)
	})
}

func handlePaperCounts(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperCountsIn) (PaperCountsOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperCountsOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (PaperCountsOut, error) {
		privClause := ""
		if !caller.CanSeePrivate() {
			privClause = " AND private = 0"
		}
		var out PaperCountsOut
		q := `
			SELECT
				COUNT(CASE WHEN deleted_at IS NULL` + privClause + ` THEN 1 END),
				COUNT(CASE WHEN deleted_at IS NULL` + privClause + ` AND added_at >= ? THEN 1 END),
				COUNT(CASE WHEN deleted_at IS NULL` + privClause + ` AND flagged = 1 THEN 1 END),
				COUNT(CASE WHEN deleted_at IS NULL` + privClause + ` AND read_status = 'unread' THEN 1 END),
				COUNT(CASE WHEN deleted_at IS NULL` + privClause + ` AND status = 'needs_review' THEN 1 END),
				COUNT(CASE WHEN deleted_at IS NULL` + privClause + ` AND (LOWER(origin) = 'mcp' OR LOWER(origin) LIKE 'mcp:%') THEN 1 END),
				COUNT(CASE WHEN deleted_at IS NOT NULL` + privClause + ` THEN 1 END)
			FROM papers`
		if err := tx.QueryRowContext(ctx, q, in.RecentSince).Scan(
			&out.All,
			&out.Recent,
			&out.Flagged,
			&out.Unread,
			&out.NeedsReview,
			&out.MCPAdded,
			&out.Trash,
		); err != nil {
			return PaperCountsOut{}, errs.Wrap(errs.CodeInternal, "query bucket counts", err)
		}
		if !caller.CanSeeTrash() {
			out.Trash = 0
		}
		return out, nil
	})
}

func requirePaperLibStore(deps PaperDeps) (*library.Store, error) {
	if deps.Papers == nil {
		return nil, errs.New(errs.CodeUnavailable, "library store is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	return deps.Papers, nil
}

func loadPaperGetOutInReadTx(ctx context.Context, db *store.DB, libDir string, caller op.Caller, paperID string, allowTrash bool) (PaperGetOut, error) {
	if db == nil || db.Reader() == nil {
		return PaperGetOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, db.Reader(), func(tx *sql.Tx) (PaperGetOut, error) {
		rec, err := loadPaperRecordInTx(ctx, tx, paperID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return PaperGetOut{}, errs.New(errs.CodeNotFound, "paper not found")
			}
			return PaperGetOut{}, errs.Wrap(errs.CodeInternal, "load paper", err)
		}
		if (rec.paper.Private && !caller.CanSeePrivate()) || (rec.paper.DeletedAt != nil && !(allowTrash && caller.CanSeeTrash())) {
			return PaperGetOut{}, errs.New(errs.CodeNotFound, "paper not found")
		}
		var noteViews []NoteView
		if caller.CanSeeContent() {
			noteViews, err = loadNotesInTx(ctx, tx, rec.paper.ID)
			if err != nil {
				return PaperGetOut{}, errs.Wrap(errs.CodeInternal, "load paper notes", err)
			}
		} else {
			noteViews = []NoteView{}
		}
		var hasFulltextInt int
		err = tx.QueryRowContext(ctx, `
			SELECT 1 FROM chunks c
			JOIN parsed_docs pd ON pd.id = c.doc_id
			WHERE c.paper_id = ? AND pd.is_current = 1
			  AND c.kind IN ('text','table','caption','equation')
			LIMIT 1
		`, rec.paper.ID).Scan(&hasFulltextInt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return PaperGetOut{}, errs.Wrap(errs.CodeInternal, "check paper fulltext", err)
		}
		return projectPaperGet(rec, noteViews, hasFulltextInt == 1, caller, libDir), nil
	})
}

func creatorsFromInputs(in []CreatorInput) []model.Creator {
	out := make([]model.Creator, 0, len(in))
	for _, c := range in {
		out = append(out, model.Creator{
			Family:  c.Family,
			Given:   c.Given,
			Literal: c.Literal,
			ORCID:   c.ORCID,
			Role:    c.Role,
		})
	}
	return out
}

package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// PaperDeps holds the dependencies needed to register paper.* operations.
type PaperDeps struct {
	CommonDeps
	Papers *library.Store
	// DB and LibraryDir remain directly settable for callers constructing
	// PaperDeps without an explicit CommonDeps literal; normalize merges them
	// into CommonDeps before handlers run.
	DB         *store.DB
	LibraryDir string
}

func (d *PaperDeps) normalize(fallback CommonDeps) {
	if d.CommonDeps.DB == nil && d.DB != nil {
		d.CommonDeps.DB = d.DB
	}
	if d.CommonDeps.LibraryDir == "" && d.LibraryDir != "" {
		d.CommonDeps.LibraryDir = d.LibraryDir
	}
	fillCommon(&d.CommonDeps, fallback)
	d.DB = d.CommonDeps.DB
	d.LibraryDir = d.CommonDeps.LibraryDir
}

func (d PaperDeps) common() CommonDeps {
	return d.CommonDeps
}

func (d PaperDeps) libraryDir(ctx context.Context) string {
	return d.CommonDeps.libraryDir(ctx)
}

// CreatorView represents an author, editor, or translator in camelCase JSON.
type CreatorView struct {
	ID      string `json:"id,omitzero"`
	Family  string `json:"family"`
	Given   string `json:"given"`
	Literal string `json:"literal,omitzero"`
	ORCID   string `json:"orcid,omitzero"`
	Role    string `json:"role"`
}

// TagView represents a tag assigned to a paper.
type TagView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Color  string `json:"color,omitzero"`
	Source string `json:"source,omitzero"`
}

// AttachmentView represents an attachment projection. Path is populated only when
// Caller.CanExposePaths() is true (M-A-08, M-R-10).
type AttachmentView struct {
	ID           string `json:"id"`
	Role         string `json:"role"`
	LinkMode     string `json:"linkMode"`
	Path         string `json:"path,omitzero"`
	ContentType  string `json:"contentType"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	PageCount    *int   `json:"pageCount,omitzero"`
	HasTextLayer *bool  `json:"hasTextLayer,omitzero"`
	State        string `json:"state"`
	AddedAt      int64  `json:"addedAt"`
}

// NoteView represents a Markdown note attached to a paper.
type NoteView struct {
	ID        string `json:"id"`
	BodyMD    string `json:"bodyMd"`
	Revision  int64  `json:"revision"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

// PaperGetIn is the typed input for paper.get (M-I-08).
type PaperGetIn struct {
	Selector     op.Selector `json:"selector" jsonschema:"Paper selector (id, doi, arxiv, citationKey, or sha256)"`
	IncludeTrash bool        `json:"includeTrash,omitzero" jsonschema:"Allow fetching soft-deleted papers (local owner only)"`
}

// PaperGetOut is the canonical output for paper.get.
type PaperGetOut struct {
	ID                 string                    `json:"id"`
	Seq                int64                     `json:"seq"`
	Revision           int64                     `json:"revision"`
	Status             string                    `json:"status"`
	Type               string                    `json:"type"`
	Title              string                    `json:"title"`
	Abstract           string                    `json:"abstract"`
	Year               *int                      `json:"year,omitzero"`
	Date               string                    `json:"date,omitzero"`
	Venue              string                    `json:"venue"`
	VenueShort         string                    `json:"venueShort"`
	Volume             string                    `json:"volume,omitzero"`
	Issue              string                    `json:"issue,omitzero"`
	Pages              string                    `json:"pages,omitzero"`
	Publisher          string                    `json:"publisher,omitzero"`
	DOI                string                    `json:"doi,omitzero"`
	ArXivID            string                    `json:"arxivId,omitzero"`
	PMID               string                    `json:"pmid,omitzero"`
	URL                string                    `json:"url,omitzero"`
	Language           string                    `json:"language,omitzero"`
	CitationKey        string                    `json:"citationKey,omitzero"`
	Rating             int                       `json:"rating"`
	Flagged            bool                      `json:"flagged"`
	Private            bool                      `json:"private"`
	ReadStatus         string                    `json:"readStatus"`
	AddedAt            int64                     `json:"addedAt"`
	UpdatedAt          int64                     `json:"updatedAt"`
	DeletedAt          *int64                    `json:"deletedAt,omitzero"`
	Creators           []CreatorView             `json:"creators"`
	Tags               []TagView                 `json:"tags"`
	Collections        []string                  `json:"collections"`
	Attachments        []AttachmentView          `json:"attachments"`
	Notes              []NoteView                `json:"notes"`
	HasFulltext        bool                      `json:"hasFulltext"`
	OpenAccessEvidence *model.OpenAccessEvidence `json:"openAccessEvidence,omitzero"`
	Retraction         *RetractionView           `json:"retraction,omitzero"`
	Extra              map[string]any            `json:"extra,omitzero"`
	FieldSources       map[string]string         `json:"fieldSources,omitzero"`
}

// PaperListIn is the typed input for paper.list (M-I-10, M-I-13, M-I-14, M-I-21).
type PaperListIn struct {
	Scope         op.Scope  `json:"scope,omitzero" jsonschema:"Optional paper scope; omitted targets all visible papers"`
	SmartFilterID string    `json:"smartFilterId,omitzero" jsonschema:"Optional saved smart filter ID whose ancestor hierarchy queries are intersected"`
	Sort          string    `json:"sort,omitzero" jsonschema:"Sort order: addedDesc, addedAsc, updatedDesc, yearDesc, yearAsc, titleAsc, titleDesc, ratingDesc, relevance"`
	Page          op.Page   `json:"page,omitzero" jsonschema:"Keyset pagination parameters"`
	OnlyDeleted   bool      `json:"onlyDeleted,omitzero" jsonschema:"List soft-deleted trash papers (local owner only)"`
	AddedSince    int64     `json:"addedSince,omitzero" jsonschema:"Filter active papers added on or after this Unix ms timestamp"`
	Budget        op.Budget `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// PaperCountsIn is the typed input for paper.counts.
type PaperCountsIn struct {
	RecentSince int64 `json:"recentSince,omitzero" jsonschema:"Unix ms cutoff for the recent bucket"`
}

// PaperCountsOut reports visibility-filtered sidebar bucket counts.
type PaperCountsOut struct {
	All         int `json:"all"`
	Recent      int `json:"recent"`
	Flagged     int `json:"flagged"`
	Unread      int `json:"unread"`
	NeedsReview int `json:"needsReview"`
	MCPAdded    int `json:"mcpAdded"`
	Trash       int `json:"trash"`
}

// PaperSummaryView is the list-view projection for paper.list.
type PaperSummaryView struct {
	ID          string          `json:"id"`
	Seq         int64           `json:"seq"`
	Revision    int64           `json:"revision"`
	Status      string          `json:"status"`
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Year        *int            `json:"year,omitzero"`
	Venue       string          `json:"venue"`
	VenueShort  string          `json:"venueShort"`
	DOI         string          `json:"doi,omitzero"`
	ArXivID     string          `json:"arxivId,omitzero"`
	CitationKey string          `json:"citationKey,omitzero"`
	Rating      int             `json:"rating"`
	Flagged     bool            `json:"flagged"`
	Private     bool            `json:"private"`
	ReadStatus  string          `json:"readStatus"`
	AddedAt     int64           `json:"addedAt"`
	UpdatedAt   int64           `json:"updatedAt"`
	DeletedAt   *int64          `json:"deletedAt,omitzero"`
	Creators    []CreatorView   `json:"creators"`
	Tags        []TagView       `json:"tags"`
	Collections []string        `json:"collections"`
	MainFile    *AttachmentView `json:"mainFile,omitzero"`
	HasPDF      bool            `json:"hasPdf"`
	Retraction  *RetractionView `json:"retraction,omitzero"`
}

// RetractionView is the retraction and correction outcome stored for a paper
// (P1-13). It is present only for a paper whose DOI has been looked up.
type RetractionView struct {
	// Status is retracted, concern or corrected.
	Status string `json:"status"`
	// NoticeDOIs lists the DOIs of the notices; NoticeURL links the notice matching Status.
	NoticeDOIs []string `json:"noticeDois,omitzero"`
	NoticeURL  string   `json:"noticeUrl,omitzero"`
	// Reasons carries the notice labels or Retraction Watch reasons.
	Reasons   []string `json:"reasons,omitzero"`
	CheckedAt int64    `json:"checkedAt,omitzero"`
}

// retractionViewFromExtra projects extra.retraction. A result belongs to the
// DOI it was computed for: once the paper's DOI is changed or cleared the
// result is hidden until the next check replaces it. Clean and unchecked
// outcomes are never stored, so absent means nothing to flag.
func retractionViewFromExtra(extra map[string]any, doi string) *RetractionView {
	res, ok := retraction.ParseExtra(extra)
	if !ok || res.Status == retraction.StatusUnchecked || res.Status == retraction.StatusClean {
		return nil
	}
	if cur, ok := ident.NormalizeDOI(doi); !ok || cur != res.DOI {
		return nil
	}
	v := &RetractionView{Status: res.Status, NoticeDOIs: res.NoticeDOIs, Reasons: res.Reasons, CheckedAt: res.CheckedAt}
	if d := primaryNoticeDOI(res); d != "" {
		v.NoticeURL = "https://doi.org/" + d
	}
	return v
}

// primaryNoticeDOI picks the notice to link: the first one that carries the
// overall status (so a retracted paper links its retraction notice rather than
// an older correction), else the first notice DOI.
func primaryNoticeDOI(res retraction.Result) string {
	for _, n := range res.Notices {
		if n.DOI != "" && n.Status == res.Status {
			return n.DOI
		}
	}
	if len(res.NoticeDOIs) > 0 {
		return res.NoticeDOIs[0]
	}
	return ""
}

// RegisterPaper registers paper.* operations on r.
func RegisterPaper(r *op.Registry, deps PaperDeps) error {
	deps.normalize(CommonDeps{})
	if err := op.Register(r, op.Spec{
		Name:        "paper.get",
		Description: "Get full metadata, tags, collections, notes, and attachments for a single visible paper.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "get_paper",
		Effect:  op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in PaperGetIn) (PaperGetOut, error) {
		return handlePaperGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.list",
		Description: "List visible papers with scope filtering, SQL visibility filtering, and keyset cursor pagination.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "list_papers",
		Effect:  op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in PaperListIn) (op.PageResult[PaperSummaryView], error) {
		return handlePaperList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "paper.counts",
		Description: "Return SQLite bucket counts for visible library buckets.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in PaperCountsIn) (PaperCountsOut, error) {
		return handlePaperCounts(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return registerPaperWrites(r, deps)
}

type rowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type paperRecord struct {
	paper    model.Paper
	revision int64
}

func withReadTx[T any](ctx context.Context, db *sql.DB, fn func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	if db == nil {
		return zero, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return zero, errs.Wrap(errs.CodeInternal, "begin read transaction", err)
	}
	defer func() { _ = tx.Rollback() }()
	out, err := fn(tx)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, errs.Wrap(errs.CodeInternal, "commit read transaction", err)
	}
	return out, nil
}

func handlePaperGet(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperGetIn) (PaperGetOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return PaperGetOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}

	kind, val, err := in.Selector.Validate()
	if err != nil {
		return PaperGetOut{}, err
	}

	allowTrash := in.IncludeTrash && caller.CanSeeTrash()

	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (PaperGetOut, error) {
		paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), allowTrash)
		if err != nil {
			return PaperGetOut{}, err
		}

		rec, err := loadPaperRecordInTx(ctx, tx, paperID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return PaperGetOut{}, errs.New(errs.CodeNotFound, "paper not found")
			}
			return PaperGetOut{}, errs.Wrap(errs.CodeInternal, "load paper", err)
		}

		// End-of-handler visibility guard (M-A-08): never return invisible rows.
		if (rec.paper.Private && !caller.CanSeePrivate()) || (rec.paper.DeletedAt != nil && !allowTrash) {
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
			SELECT 1 FROM paper_docs
			WHERE paper_id = ? AND status = 'ok'
			LIMIT 1
		`, rec.paper.ID).Scan(&hasFulltextInt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return PaperGetOut{}, errs.Wrap(errs.CodeInternal, "check paper fulltext", err)
		}

		return projectPaperGet(rec, noteViews, hasFulltextInt == 1, caller, deps.libraryDir(ctx)), nil
	})
}

func resolveVisiblePaperSelector(
	ctx context.Context,
	reader rowQueryer,
	kind op.SelectorKind,
	val string,
	allowPrivate bool,
	allowTrash bool,
) (string, error) {
	visParts := make([]string, 0, 2)
	if !allowTrash {
		visParts = append(visParts, "p.deleted_at IS NULL")
	}
	if !allowPrivate {
		visParts = append(visParts, "p.private = 0")
	}
	visSQL := ""
	if len(visParts) > 0 {
		visSQL = " AND " + strings.Join(visParts, " AND ")
	}

	var sqlStr string
	var args []any

	switch kind {
	case op.SelectorID:
		sqlStr = `SELECT p.id FROM papers p WHERE p.id = ?` + visSQL + ` LIMIT 2`
		args = []any{val}
	case op.SelectorDOI:
		norm, ok := ident.NormalizeDOI(val)
		if !ok {
			return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid doi %q", val))
		}
		sqlStr = `SELECT p.id FROM papers p WHERE p.doi = ?` + visSQL + ` ORDER BY p.added_at ASC, p.seq ASC LIMIT 10`
		args = []any{norm}
	case op.SelectorArXiv:
		norm, _, ok := ident.NormalizeArXiv(val)
		if !ok {
			return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid arxiv id %q", val))
		}
		sqlStr = `SELECT p.id FROM papers p WHERE p.arxiv_id = ?` + visSQL + ` ORDER BY p.added_at ASC, p.seq ASC LIMIT 10`
		args = []any{norm}
	case op.SelectorCitationKey:
		sqlStr = `SELECT p.id FROM papers p WHERE p.citation_key = ?` + visSQL + ` ORDER BY p.added_at ASC, p.seq ASC LIMIT 10`
		args = []any{val}
	case op.SelectorSHA256:
		if len(val) == 64 {
			sqlStr = `SELECT DISTINCT p.id FROM attachments a JOIN papers p ON p.id = a.paper_id WHERE a.sha256 = ?` + visSQL + ` ORDER BY p.added_at ASC, p.seq ASC LIMIT 10`
			args = []any{val}
		} else {
			sqlStr = `SELECT DISTINCT p.id FROM attachments a JOIN papers p ON p.id = a.paper_id WHERE a.sha256 >= ? AND a.sha256 < ?` + visSQL + ` ORDER BY p.added_at ASC, p.seq ASC LIMIT 10`
			args = []any{val, val + "g"}
		}
	default:
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported selector kind %q", kind))
	}

	rows, err := reader.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return "", errs.Wrap(errs.CodeInternal, "resolve paper selector", err)
	}
	defer rows.Close()

	var matches []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", errs.Wrap(errs.CodeInternal, "scan selector match", err)
		}
		matches = append(matches, id)
	}
	if err := rows.Err(); err != nil {
		return "", errs.Wrap(errs.CodeInternal, "iterate selector matches", err)
	}

	if len(matches) == 0 {
		return "", errs.New(errs.CodeNotFound, "paper not found")
	}
	if len(matches) > 1 {
		return "", errs.New(errs.CodeAmbiguousSelector, "selector matched multiple visible papers").
			WithDetail("candidateIds", matches)
	}
	return matches[0], nil
}

func handlePaperList(ctx context.Context, deps PaperDeps, caller op.Caller, in PaperListIn) (op.PageResult[PaperSummaryView], error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return op.PageResult[PaperSummaryView]{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}

	if in.OnlyDeleted && !caller.CanSeeTrash() {
		return op.PageResult[PaperSummaryView]{}, errs.New(errs.CodePolicyDenied, "trash access is not permitted for this caller")
	}

	if in.Budget.MaxBytes < 0 {
		return op.PageResult[PaperSummaryView]{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}

	limit, err := in.Page.Normalize()
	if err != nil {
		return op.PageResult[PaperSummaryView]{}, err
	}

	sortKey := strings.TrimSpace(in.Sort)
	if sortKey == "" {
		sortKey = "addedDesc"
	}
	sortSpec, ok := paperSortSpecs[sortKey]
	if !ok {
		return op.PageResult[PaperSummaryView]{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported sort %q", in.Sort))
	}

	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (op.PageResult[PaperSummaryView], error) {
		var extraQueries []string
		if strings.TrimSpace(in.SmartFilterID) != "" {
			chain, err := library.ResolveSmartFilterChainQueriesTx(ctx, tx, in.SmartFilterID)
			if err != nil {
				return op.PageResult[PaperSummaryView]{}, mapDomainError(err)
			}
			extraQueries = chain
		}

		compiled, err := compilePaperScopeWithExtraQueries(in.Scope, extraQueries, false, caller.CanSeePrivate(), in.OnlyDeleted, in.OnlyDeleted)
		if err != nil {
			return op.PageResult[PaperSummaryView]{}, err
		}
		scopeKind := compiled.kind
		whereParts := compiled.whereParts
		args := compiled.args
		joinSQL := compiled.joinSQL
		cteSQL := compiled.cteSQL
		forceEmpty := compiled.forceEmpty
		ftsActive := joinSQL != ""
		if in.AddedSince > 0 {
			whereParts = append(whereParts, `papers.added_at >= ?`)
			args = append(args, in.AddedSince)
		}

		orderBy := sortSpec.orderBy
		if sortKey == "relevance" && !ftsActive {
			orderBy = `papers.added_at DESC, papers.seq DESC`
		}

		indexGen := ""
		if scopeKind == op.ScopeFilter || ftsActive {
			var gen string
			err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'paper_fts_gen'`).Scan(&gen)
			if errors.Is(err, sql.ErrNoRows) {
				gen = "0"
			} else if err != nil {
				return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "read paper_fts_gen", err)
			}
			indexGen = gen
		}

		fp, err := op.CanonicalHash(struct {
			LibraryID          string   `json:"libraryId"`
			Scope              op.Scope `json:"scope,omitzero"`
			SmartFilterID      string   `json:"smartFilterId,omitzero"`
			SmartFilterQueries []string `json:"smartFilterQueries,omitzero"`
			Sort               string   `json:"sort"`
			OnlyDeleted        bool     `json:"onlyDeleted"`
			AddedSince         int64    `json:"addedSince,omitzero"`
			ExcludePrivate     bool     `json:"excludePrivate"`
			IncludeTrash       bool     `json:"includeTrash"`
			ExposePaths        bool     `json:"exposePaths"`
			PolicyRevision     uint64   `json:"policyRevision"`
			IndexGen           string   `json:"indexGen,omitzero"`
		}{
			LibraryID:          caller.LibraryID,
			Scope:              in.Scope,
			SmartFilterID:      in.SmartFilterID,
			SmartFilterQueries: extraQueries,
			Sort:               sortKey,
			OnlyDeleted:        in.OnlyDeleted,
			AddedSince:         in.AddedSince,
			ExcludePrivate:     !caller.CanSeePrivate(),
			IncludeTrash:       caller.CanSeeTrash(),
			ExposePaths:        caller.CanExposePaths(),
			PolicyRevision:     caller.PolicyRevision,
			IndexGen:           indexGen,
		})
		if err != nil {
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "compute query fingerprint", err)
		}

		var cur op.Cursor
		hasCursor := in.Page.Cursor != ""
		if hasCursor {
			cur, err = op.DecodeCursor(in.Page.Cursor, "paper.list", fp, sortKey)
			if err != nil {
				return op.PageResult[PaperSummaryView]{}, err
			}
		}

		var lastScoreByID map[string]float64
		finalizePage := func(views []PaperSummaryView, total int, hasMore bool) (op.PageResult[PaperSummaryView], error) {
			if views == nil {
				views = []PaperSummaryView{}
			}
			buildPage := func(prefix []PaperSummaryView, truncatedByBudget bool) (op.PageResult[PaperSummaryView], error) {
				if prefix == nil {
					prefix = []PaperSummaryView{}
				}
				t := total
				res := op.PageResult[PaperSummaryView]{
					Data:  prefix,
					Total: &t,
				}
				if truncatedByBudget {
					res.Warnings = append(res.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
				}
				if (hasMore || truncatedByBudget) && len(prefix) > 0 {
					last := prefix[len(prefix)-1]
					var curVals []any
					if sortKey == "relevance" {
						if ftsActive {
							curVals = []any{lastScoreByID[last.ID], last.AddedAt, last.Seq}
						} else {
							curVals = []any{last.AddedAt, last.Seq}
						}
					} else {
						curVals = sortSpec.cursorValues(last)
					}
					nextCur, err := op.EncodeCursor(op.Cursor{
						Op:          "paper.list",
						Fingerprint: fp,
						Sort:        sortKey,
						Values:      curVals,
					})
					if err != nil {
						return op.PageResult[PaperSummaryView]{}, err
					}
					res.NextCursor = nextCur
				}
				return res, nil
			}
			if in.Budget.MaxBytes > 0 {
				packed, encoded, truncated, err := op.PackWithinBudget(views, in.Budget.MaxBytes, func(prefix []PaperSummaryView, trunc bool) (any, error) {
					return buildPage(prefix, trunc)
				})
				if err != nil {
					return op.PageResult[PaperSummaryView]{}, err
				}
				out, err := buildPage(packed, truncated)
				if err != nil {
					return op.PageResult[PaperSummaryView]{}, err
				}
				return out.WithEncodedBytes(encoded), nil
			}
			return buildPage(views, false)
		}

		if forceEmpty {
			return finalizePage(nil, 0, false)
		}

		baseWhereSQL := strings.Join(whereParts, " AND ")

		var total int
		countSQL := cteSQL + `SELECT COUNT(*) FROM papers ` + joinSQL + ` WHERE ` + baseWhereSQL
		if err := tx.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "count visible papers", err)
		}
		if total == 0 {
			return finalizePage(nil, 0, false)
		}

		pageWhereParts := append([]string{}, whereParts...)
		pageArgs := append([]any{}, args...)
		if hasCursor {
			var (
				pred    string
				curArgs []any
			)
			if sortKey == "relevance" && !ftsActive {
				pred, curArgs, err = paperSortSpecs["addedDesc"].keysetWhere(cur.Values)
			} else {
				pred, curArgs, err = sortSpec.keysetWhere(cur.Values)
			}
			if err != nil {
				return op.PageResult[PaperSummaryView]{}, err
			}
			pageWhereParts = append(pageWhereParts, pred)
			pageArgs = append(pageArgs, curArgs...)
		}

		scoreExpr := "0.0"
		if ftsActive {
			scoreExpr = "bm25(paper_fts)"
		}
		selectSQL := cteSQL + `
			SELECT
				papers.id, papers.seq, papers.revision, papers.status, papers.type, papers.title,
				papers.year, papers.venue, papers.venue_short,
				papers.doi, papers.arxiv_id, papers.citation_key,
				papers.rating, papers.flagged, papers.private, papers.read_status,
				papers.added_at, papers.updated_at, papers.deleted_at,
				json_extract(papers.extra, '$.retraction'),
				` + scoreExpr + `
			FROM papers ` + joinSQL + `
			WHERE ` + strings.Join(pageWhereParts, " AND ") + `
			ORDER BY ` + orderBy + `
			LIMIT ?`
		pageArgs = append(pageArgs, limit+1)

		rows, err := tx.QueryContext(ctx, selectSQL, pageArgs...)
		if err != nil {
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "query visible papers", err)
		}

		var rawPapers []paperRecord
		var paperIDs []string
		lastScoreByID = make(map[string]float64)
		for rows.Next() {
			var p model.Paper
			var rev int64
			var score float64
			var year, deletedAt sql.NullInt64
			var doi, arxivID, citationKey, retractionRaw sql.NullString
			var flagged, private int
			if err := rows.Scan(
				&p.ID, &p.Seq, &rev, &p.Status, &p.Type, &p.Title,
				&year, &p.Venue, &p.VenueShort,
				&doi, &arxivID, &citationKey,
				&p.Rating, &flagged, &private, &p.ReadStatus,
				&p.AddedAt, &p.UpdatedAt, &deletedAt,
				&retractionRaw,
				&score,
			); err != nil {
				_ = rows.Close()
				return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "scan paper row", err)
			}
			if year.Valid {
				y := int(year.Int64)
				p.Year = &y
			}
			p.DOI = doi.String
			p.ArXivID = arxivID.String
			p.CitationKey = citationKey.String
			if retractionRaw.Valid && retractionRaw.String != "" {
				var raw any
				if json.Unmarshal([]byte(retractionRaw.String), &raw) == nil {
					p.Extra = map[string]any{retraction.ExtraKeyRetraction: raw}
				}
			}
			p.Flagged = flagged != 0
			p.Private = private != 0
			if deletedAt.Valid {
				d := deletedAt.Int64
				p.DeletedAt = &d
			}
			// End-of-handler visibility guard (M-A-08).
			if p.Private && !caller.CanSeePrivate() {
				continue
			}
			rawPapers = append(rawPapers, paperRecord{paper: p, revision: rev})
			paperIDs = append(paperIDs, p.ID)
			lastScoreByID[p.ID] = score
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "iterate paper rows", err)
		}
		_ = rows.Close()

		hasMore := len(rawPapers) > limit
		if hasMore {
			rawPapers = rawPapers[:limit]
			paperIDs = paperIDs[:limit]
		}

		if len(rawPapers) == 0 {
			return finalizePage(nil, total, false)
		}

		creatorsMap, err := loadCreatorsMap(ctx, tx, paperIDs)
		if err != nil {
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "load creators", err)
		}
		tagsMap, err := loadTagsMap(ctx, tx, paperIDs)
		if err != nil {
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "load tags", err)
		}
		colsMap, err := loadCollectionsMap(ctx, tx, paperIDs)
		if err != nil {
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "load collections", err)
		}
		attsMap, err := loadAttachmentsMap(ctx, tx, paperIDs)
		if err != nil {
			return op.PageResult[PaperSummaryView]{}, errs.Wrap(errs.CodeInternal, "load attachments", err)
		}

		libDir := deps.libraryDir(ctx)
		views := make([]PaperSummaryView, len(rawPapers))
		for i, rec := range rawPapers {
			views[i] = projectPaperSummary(
				rec,
				creatorsMap[rec.paper.ID],
				tagsMap[rec.paper.ID],
				colsMap[rec.paper.ID],
				attsMap[rec.paper.ID],
				caller,
				libDir,
			)
		}

		return finalizePage(views, total, hasMore)
	})
}

type paperSortSpec struct {
	orderBy      string
	cursorValues func(p PaperSummaryView) []any
	keysetWhere  func(vals []any) (string, []any, error)
}

var paperSortSpecs = map[string]paperSortSpec{
	"addedDesc": {
		orderBy: `papers.added_at DESC, papers.seq DESC`,
		cursorValues: func(p PaperSummaryView) []any {
			return []any{p.AddedAt, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid addedDesc cursor")
			}
			addedAt, ok1 := asInt64(vals[0])
			seq, ok2 := asInt64(vals[1])
			if !ok1 || !ok2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid addedDesc cursor types")
			}
			return `(papers.added_at < ? OR (papers.added_at = ? AND papers.seq < ?))`, []any{addedAt, addedAt, seq}, nil
		},
	},
	"addedAsc": {
		orderBy: `papers.added_at ASC, papers.seq ASC`,
		cursorValues: func(p PaperSummaryView) []any {
			return []any{p.AddedAt, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid addedAsc cursor")
			}
			addedAt, ok1 := asInt64(vals[0])
			seq, ok2 := asInt64(vals[1])
			if !ok1 || !ok2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid addedAsc cursor types")
			}
			return `(papers.added_at > ? OR (papers.added_at = ? AND papers.seq > ?))`, []any{addedAt, addedAt, seq}, nil
		},
	},
	"updatedDesc": {
		orderBy: `papers.updated_at DESC, papers.seq DESC`,
		cursorValues: func(p PaperSummaryView) []any {
			return []any{p.UpdatedAt, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid updatedDesc cursor")
			}
			updatedAt, ok1 := asInt64(vals[0])
			seq, ok2 := asInt64(vals[1])
			if !ok1 || !ok2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid updatedDesc cursor types")
			}
			return `(papers.updated_at < ? OR (papers.updated_at = ? AND papers.seq < ?))`, []any{updatedAt, updatedAt, seq}, nil
		},
	},
	"yearDesc": {
		orderBy: `(papers.year IS NULL) ASC, papers.year DESC, papers.added_at DESC, papers.seq DESC`,
		cursorValues: func(p PaperSummaryView) []any {
			if p.Year == nil {
				return []any{1, 0, p.AddedAt, p.Seq}
			}
			return []any{0, *p.Year, p.AddedAt, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 4 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid yearDesc cursor")
			}
			isNull, ok0 := asInt64(vals[0])
			yr, ok1 := asInt64(vals[1])
			addedAt, ok2 := asInt64(vals[2])
			seq, ok3 := asInt64(vals[3])
			if !ok0 || !ok1 || !ok2 || !ok3 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid yearDesc cursor types")
			}
			if isNull != 0 {
				return `(papers.year IS NULL AND (papers.added_at < ? OR (papers.added_at = ? AND papers.seq < ?)))`,
					[]any{addedAt, addedAt, seq}, nil
			}
			return `(papers.year IS NULL OR papers.year < ? OR (papers.year = ? AND (papers.added_at < ? OR (papers.added_at = ? AND papers.seq < ?))))`,
				[]any{yr, yr, addedAt, addedAt, seq}, nil
		},
	},
	"yearAsc": {
		orderBy: `(papers.year IS NULL) ASC, papers.year ASC, papers.added_at DESC, papers.seq DESC`,
		cursorValues: func(p PaperSummaryView) []any {
			if p.Year == nil {
				return []any{1, 0, p.AddedAt, p.Seq}
			}
			return []any{0, *p.Year, p.AddedAt, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 4 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid yearAsc cursor")
			}
			isNull, ok0 := asInt64(vals[0])
			yr, ok1 := asInt64(vals[1])
			addedAt, ok2 := asInt64(vals[2])
			seq, ok3 := asInt64(vals[3])
			if !ok0 || !ok1 || !ok2 || !ok3 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid yearAsc cursor types")
			}
			if isNull != 0 {
				return `(papers.year IS NULL AND (papers.added_at < ? OR (papers.added_at = ? AND papers.seq < ?)))`,
					[]any{addedAt, addedAt, seq}, nil
			}
			return `(papers.year IS NULL OR papers.year > ? OR (papers.year = ? AND (papers.added_at < ? OR (papers.added_at = ? AND papers.seq < ?))))`,
				[]any{yr, yr, addedAt, addedAt, seq}, nil
		},
	},
	"titleAsc": {
		orderBy: `papers.title COLLATE NOCASE ASC, papers.seq ASC`,
		cursorValues: func(p PaperSummaryView) []any {
			return []any{p.Title, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid titleAsc cursor")
			}
			title, ok1 := vals[0].(string)
			seq, ok2 := asInt64(vals[1])
			if !ok1 || !ok2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid titleAsc cursor types")
			}
			return `(papers.title COLLATE NOCASE > ? OR (papers.title COLLATE NOCASE = ? AND papers.seq > ?))`,
				[]any{title, title, seq}, nil
		},
	},
	"titleDesc": {
		orderBy: `papers.title COLLATE NOCASE DESC, papers.seq DESC`,
		cursorValues: func(p PaperSummaryView) []any {
			return []any{p.Title, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid titleDesc cursor")
			}
			title, ok1 := vals[0].(string)
			seq, ok2 := asInt64(vals[1])
			if !ok1 || !ok2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid titleDesc cursor types")
			}
			return `(papers.title COLLATE NOCASE < ? OR (papers.title COLLATE NOCASE = ? AND papers.seq < ?))`,
				[]any{title, title, seq}, nil
		},
	},
	"ratingDesc": {
		orderBy: `papers.rating DESC, papers.added_at DESC, papers.seq DESC`,
		cursorValues: func(p PaperSummaryView) []any {
			return []any{p.Rating, p.AddedAt, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 3 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid ratingDesc cursor")
			}
			rating, ok0 := asInt64(vals[0])
			addedAt, ok1 := asInt64(vals[1])
			seq, ok2 := asInt64(vals[2])
			if !ok0 || !ok1 || !ok2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid ratingDesc cursor types")
			}
			return `(papers.rating < ? OR (papers.rating = ? AND (papers.added_at < ? OR (papers.added_at = ? AND papers.seq < ?))))`,
				[]any{rating, rating, addedAt, addedAt, seq}, nil
		},
	},
	"relevance": {
		orderBy: `bm25(paper_fts) ASC, papers.added_at DESC, papers.seq DESC`,
		cursorValues: func(p PaperSummaryView) []any {
			return []any{p.AddedAt, p.Seq}
		},
		keysetWhere: func(vals []any) (string, []any, error) {
			if len(vals) != 3 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid relevance cursor")
			}
			score, ok0 := vals[0].(float64)
			addedAt, ok1 := asInt64(vals[1])
			seq, ok2 := asInt64(vals[2])
			if !ok0 || !ok1 || !ok2 {
				return "", nil, errs.New(errs.CodeInvalidArgument, "invalid relevance cursor types")
			}
			return `(bm25(paper_fts) > ? OR (bm25(paper_fts) = ? AND (papers.added_at < ? OR (papers.added_at = ? AND papers.seq < ?))))`,
				[]any{score, score, addedAt, addedAt, seq}, nil
		},
	},
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	default:
		return 0, false
	}
}

func projectPaperGet(rec paperRecord, noteViews []NoteView, hasFulltext bool, caller op.Caller, libDir string) PaperGetOut {
	p := rec.paper
	creators := make([]CreatorView, 0, len(p.Creators))
	for _, c := range p.Creators {
		creators = append(creators, CreatorView{
			ID:      c.ID,
			Family:  c.Family,
			Given:   c.Given,
			Literal: c.Literal,
			ORCID:   c.ORCID,
			Role:    c.Role,
		})
	}
	tags := make([]TagView, 0, len(p.Tags))
	for _, t := range p.Tags {
		tags = append(tags, TagView{
			ID:     t.ID,
			Name:   t.Name,
			Color:  t.Color,
			Source: t.Source,
		})
	}
	cols := append([]string{}, p.Collections...)
	if cols == nil {
		cols = []string{}
	}
	atts := make([]AttachmentView, 0, len(p.Attachments))
	for _, a := range p.Attachments {
		atts = append(atts, projectAttachment(a, caller, libDir))
	}
	if noteViews == nil {
		noteViews = []NoteView{}
	}
	out := PaperGetOut{
		ID:          p.ID,
		Seq:         p.Seq,
		Revision:    rec.revision,
		Status:      p.Status,
		Type:        p.Type,
		Title:       p.Title,
		Abstract:    p.Abstract,
		Year:        p.Year,
		Date:        p.Date,
		Venue:       p.Venue,
		VenueShort:  p.VenueShort,
		Volume:      p.Volume,
		Issue:       p.Issue,
		Pages:       p.Pages,
		Publisher:   p.Publisher,
		DOI:         p.DOI,
		ArXivID:     p.ArXivID,
		PMID:        p.PMID,
		URL:         p.URL,
		Language:    p.Language,
		CitationKey: p.CitationKey,
		Rating:      p.Rating,
		Flagged:     p.Flagged,
		Private:     p.Private,
		ReadStatus:  p.ReadStatus,
		AddedAt:     p.AddedAt,
		UpdatedAt:   p.UpdatedAt,
		DeletedAt:   p.DeletedAt,
		Creators:    creators,
		Tags:        tags,
		Collections: cols,
		Attachments: atts,
		Notes:       noteViews,
		HasFulltext: hasFulltext,
		Retraction:  retractionViewFromExtra(p.Extra, p.DOI),
	}
	if !caller.IsRemote() {
		if len(p.Extra) > 0 {
			out.Extra = p.Extra
		}
		if len(p.FieldSources) > 0 {
			out.FieldSources = p.FieldSources
		}
	}
	if ev, ok := model.VerifiedPaperOpenAccessEvidence(p); ok {
		out.OpenAccessEvidence = &ev
	}
	return out
}

func projectPaperSummary(
	rec paperRecord,
	creatorsIn []model.Creator,
	tagsIn []model.Tag,
	colsIn []string,
	attsIn []model.Attachment,
	caller op.Caller,
	libDir string,
) PaperSummaryView {
	p := rec.paper
	creators := make([]CreatorView, 0, len(creatorsIn))
	for _, c := range creatorsIn {
		creators = append(creators, CreatorView{
			ID:      c.ID,
			Family:  c.Family,
			Given:   c.Given,
			Literal: c.Literal,
			ORCID:   c.ORCID,
			Role:    c.Role,
		})
	}
	tags := make([]TagView, 0, len(tagsIn))
	for _, t := range tagsIn {
		tags = append(tags, TagView{
			ID:     t.ID,
			Name:   t.Name,
			Color:  t.Color,
			Source: t.Source,
		})
	}
	cols := append([]string{}, colsIn...)
	if cols == nil {
		cols = []string{}
	}
	var mainFile *AttachmentView
	hasPDF := false
	for _, a := range attsIn {
		if a.ContentType == "application/pdf" {
			hasPDF = true
		}
		if a.Role == files.RoleMain && mainFile == nil {
			v := projectAttachment(a, caller, libDir)
			mainFile = &v
		}
	}
	return PaperSummaryView{
		ID:          p.ID,
		Seq:         p.Seq,
		Revision:    rec.revision,
		Status:      p.Status,
		Type:        p.Type,
		Title:       p.Title,
		Year:        p.Year,
		Venue:       p.Venue,
		VenueShort:  p.VenueShort,
		DOI:         p.DOI,
		ArXivID:     p.ArXivID,
		CitationKey: p.CitationKey,
		Rating:      p.Rating,
		Flagged:     p.Flagged,
		Private:     p.Private,
		ReadStatus:  p.ReadStatus,
		AddedAt:     p.AddedAt,
		UpdatedAt:   p.UpdatedAt,
		DeletedAt:   p.DeletedAt,
		Creators:    creators,
		Tags:        tags,
		Collections: cols,
		MainFile:    mainFile,
		HasPDF:      hasPDF,
		Retraction:  retractionViewFromExtra(p.Extra, p.DOI),
	}
}

func projectAttachment(a model.Attachment, caller op.Caller, libDir string) AttachmentView {
	v := AttachmentView{
		ID:           a.ID,
		Role:         a.Role,
		LinkMode:     a.LinkMode,
		ContentType:  a.ContentType,
		SHA256:       a.SHA256,
		Size:         a.Size,
		PageCount:    a.PageCount,
		HasTextLayer: a.HasTextLayer,
		State:        a.State,
		AddedAt:      a.AddedAt,
	}
	// Never expose local filesystem paths when Caller lacks Host.Paths (M-A-08, M-R-10).
	if caller.CanExposePaths() && libDir != "" {
		if abs, err := files.ResolvePath(a, libDir); err == nil {
			v.Path = abs
		}
	}
	return v
}

func loadPaperRecordInTx(ctx context.Context, q rowQueryer, paperID string) (paperRecord, error) {
	var p model.Paper
	var rev int64
	var year, deletedAt sql.NullInt64
	var date, volume, issue, pages, publisher, doi, arxivID, pmid, urlStr, lang, citationKey sql.NullString
	var extraRaw, fsRaw sql.NullString
	var flagged, private int
	err := q.QueryRowContext(ctx, `
		SELECT
			id, seq, revision, status, type, title, abstract,
			year, date, venue, venue_short, volume, issue, pages, publisher,
			doi, arxiv_id, pmid, url, language, citation_key,
			rating, flagged, private, read_status,
			extra, field_sources,
			added_at, updated_at, deleted_at
		FROM papers
		WHERE id = ?`, paperID).Scan(
		&p.ID, &p.Seq, &rev, &p.Status, &p.Type, &p.Title, &p.Abstract,
		&year, &date, &p.Venue, &p.VenueShort, &volume, &issue, &pages, &publisher,
		&doi, &arxivID, &pmid, &urlStr, &lang, &citationKey,
		&p.Rating, &flagged, &private, &p.ReadStatus,
		&extraRaw, &fsRaw,
		&p.AddedAt, &p.UpdatedAt, &deletedAt,
	)
	if err != nil {
		return paperRecord{}, err
	}
	if extraRaw.Valid && extraRaw.String != "" && extraRaw.String != "{}" {
		if err := json.Unmarshal([]byte(extraRaw.String), &p.Extra); err != nil {
			return paperRecord{}, fmt.Errorf("decode paper extra json: %w", err)
		}
	}
	if fsRaw.Valid && fsRaw.String != "" && fsRaw.String != "{}" {
		if err := json.Unmarshal([]byte(fsRaw.String), &p.FieldSources); err != nil {
			return paperRecord{}, fmt.Errorf("decode paper field_sources json: %w", err)
		}
	}
	if year.Valid {
		y := int(year.Int64)
		p.Year = &y
	}
	p.Date = date.String
	p.Volume = volume.String
	p.Issue = issue.String
	p.Pages = pages.String
	p.Publisher = publisher.String
	p.DOI = doi.String
	p.ArXivID = arxivID.String
	p.PMID = pmid.String
	p.URL = urlStr.String
	p.Language = lang.String
	p.CitationKey = citationKey.String
	p.Flagged = flagged != 0
	p.Private = private != 0
	if deletedAt.Valid {
		d := deletedAt.Int64
		p.DeletedAt = &d
	}

	ids := []string{paperID}
	creatorsMap, err := loadCreatorsMap(ctx, q, ids)
	if err != nil {
		return paperRecord{}, err
	}
	tagsMap, err := loadTagsMap(ctx, q, ids)
	if err != nil {
		return paperRecord{}, err
	}
	colsMap, err := loadCollectionsMap(ctx, q, ids)
	if err != nil {
		return paperRecord{}, err
	}
	attsMap, err := loadAttachmentsMap(ctx, q, ids)
	if err != nil {
		return paperRecord{}, err
	}
	p.Creators = creatorsMap[paperID]
	p.Tags = tagsMap[paperID]
	p.Collections = colsMap[paperID]
	p.Attachments = attsMap[paperID]
	return paperRecord{paper: p, revision: rev}, nil
}

func loadNotesInTx(ctx context.Context, q rowQueryer, paperID string) ([]NoteView, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, body_md, revision, created_at, updated_at
		FROM notes
		WHERE paper_id = ?
		ORDER BY created_at ASC, id ASC`, paperID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	notes := make([]NoteView, 0)
	for rows.Next() {
		var n NoteView
		if err := rows.Scan(&n.ID, &n.BodyMD, &n.Revision, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, err
		}
		notes = append(notes, n)
	}
	return notes, rows.Err()
}

func loadCreatorsMap(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]model.Creator, error) {
	res := make(map[string][]model.Creator, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := library.IDInClause("pc.paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT pc.paper_id, c.id, c.family, c.given, c.literal, c.orcid, pc.role
		FROM paper_creators pc
		JOIN creators c ON c.id = pc.creator_id
		WHERE `+inClause+`
		ORDER BY pc.paper_id,
			CASE pc.role WHEN 'author' THEN 0 WHEN 'editor' THEN 1 WHEN 'translator' THEN 2 ELSE 3 END,
			pc.position ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var paperID string
		var c model.Creator
		var lit, orcid sql.NullString
		if err := rows.Scan(&paperID, &c.ID, &c.Family, &c.Given, &lit, &orcid, &c.Role); err != nil {
			return nil, err
		}
		c.Literal = lit.String
		c.ORCID = orcid.String
		res[paperID] = append(res[paperID], c)
	}
	return res, rows.Err()
}

func loadTagsMap(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]model.Tag, error) {
	res := make(map[string][]model.Tag, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := library.IDInClause("pt.paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT pt.paper_id, t.id, t.name, t.color, pt.source
		FROM paper_tags pt
		JOIN tags t ON t.id = pt.tag_id
		WHERE `+inClause+`
		ORDER BY t.name COLLATE NOCASE ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var paperID string
		var t model.Tag
		var color sql.NullString
		if err := rows.Scan(&paperID, &t.ID, &t.Name, &color, &t.Source); err != nil {
			return nil, err
		}
		t.Color = color.String
		res[paperID] = append(res[paperID], t)
	}
	return res, rows.Err()
}

func loadCollectionsMap(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]string, error) {
	res := make(map[string][]string, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := library.IDInClause("cp.paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT cp.paper_id, cp.collection_id
		FROM collection_papers cp
		JOIN collections c ON c.id = cp.collection_id
		WHERE `+inClause+`
		ORDER BY c.position ASC, c.name COLLATE NOCASE ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var paperID, colID string
		if err := rows.Scan(&paperID, &colID); err != nil {
			return nil, err
		}
		res[paperID] = append(res[paperID], colID)
	}
	return res, rows.Err()
}

func loadAttachmentsMap(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]model.Attachment, error) {
	res := make(map[string][]model.Attachment, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := library.IDInClause("paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT id, paper_id, role, link_mode, path, content_type, sha256,
		       size, mtime, page_count, has_text_layer, state, added_at
		FROM attachments
		WHERE `+inClause+`
		ORDER BY CASE role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END, added_at ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a model.Attachment
		var pageCount, hasText sql.NullInt64
		if err := rows.Scan(
			&a.ID, &a.PaperID, &a.Role, &a.LinkMode, &a.Path, &a.ContentType,
			&a.SHA256, &a.Size, &a.MTime, &pageCount, &hasText, &a.State, &a.AddedAt,
		); err != nil {
			return nil, err
		}
		if pageCount.Valid {
			pc := int(pageCount.Int64)
			a.PageCount = &pc
		}
		if hasText.Valid {
			ht := hasText.Int64 != 0
			a.HasTextLayer = &ht
		}
		res[a.PaperID] = append(res[a.PaperID], a)
	}
	return res, rows.Err()
}

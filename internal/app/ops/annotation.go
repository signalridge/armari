package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdfannot"
	"github.com/signalridge/armari/internal/platform/errs"
)

// AnnotationDeps configures annotation.* and annotation-template.* operation dependencies.
type AnnotationDeps struct {
	CommonDeps
	AllowedImportDirs []string
	PDFAnnotFn        func(context.Context) (*pdfannot.Engine, error)
}

// AnnotationView represents a PDF annotation in camelCase JSON with 1-based page
// and optimistic revision (M-I-17, M-I-22). OpenURL is suppressed for remote callers.
type AnnotationView struct {
	ID           string       `json:"id"`
	PaperID      string       `json:"paperId,omitzero"`
	AttachmentID string       `json:"attachmentId"`
	Type         string       `json:"type"`
	Text         string       `json:"text,omitzero"`
	Comment      string       `json:"comment,omitzero"`
	Color        string       `json:"color"`
	Page         int          `json:"page"`
	PageLabel    string       `json:"pageLabel,omitzero"`
	Rects        []model.Rect `json:"rects"`
	SortIndex    string       `json:"sortIndex"`
	Revision     int64        `json:"revision"`
	CreatedAt    int64        `json:"createdAt"`
	UpdatedAt    int64        `json:"updatedAt"`
	Locator      LocatorView  `json:"locator"`
	OpenURL      string       `json:"openUrl,omitzero"`
}

// AnnotationListIn lists annotations by attachment ID or visible paper selector
// with optional 1-based page filter, keyset pagination, and byte budget.
type AnnotationListIn struct {
	Selector     *op.Selector `json:"selector,omitzero" jsonschema:"Paper selector (when attachmentId is omitted)"`
	AttachmentID string       `json:"attachmentId,omitzero" jsonschema:"Filter by attachment ID"`
	Page         *int         `json:"page,omitzero" jsonschema:"Filter by 1-based PDF page number (>= 1)"`
	Type         string       `json:"type,omitzero" jsonschema:"Filter by annotation type (highlight, underline, note, image)"`
	Paging       op.Page      `json:"paging,omitzero" jsonschema:"Keyset pagination parameters"`
	Budget       op.Budget    `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// AnnotationGetIn fetches a single annotation by ID.
type AnnotationGetIn struct {
	ID string `json:"id" jsonschema:"Annotation ID"`
}

// AnnotationExportIn exports annotations for an attachment as Markdown.
type AnnotationExportIn struct {
	AttachmentID string `json:"attachmentId" jsonschema:"Attachment ID"`
	Title        string `json:"title,omitzero" jsonschema:"Optional header title override"`
	CitationKey  string `json:"citationKey,omitzero" jsonschema:"Optional citation key override"`
	Template     string `json:"template,omitzero" jsonschema:"Optional one-off header template override"`
}

// AnnotationExportOut contains the rendered Markdown document.
type AnnotationExportOut struct {
	AttachmentID string `json:"attachmentId"`
	Markdown     string `json:"markdown"`
}

// AnnotationCreateIn creates an annotation on an attachment with a 1-based page number.
type AnnotationCreateIn struct {
	WriteOpts
	AttachmentID string       `json:"attachmentId" jsonschema:"Target attachment ID"`
	Type         string       `json:"type" jsonschema:"Annotation type: highlight, underline, note, or image"`
	Text         string       `json:"text,omitzero" jsonschema:"Quoted highlighted text"`
	Comment      string       `json:"comment,omitzero" jsonschema:"User comment"`
	Color        string       `json:"color,omitzero" jsonschema:"Color identifier (default yellow)"`
	Page         int          `json:"page" jsonschema:"1-based PDF page number (>= 1)"`
	PageLabel    string       `json:"pageLabel,omitzero" jsonschema:"Logical page label"`
	Rects        []model.Rect `json:"rects,omitzero" jsonschema:"Page boxes [x1,y1,x2,y2] in PDF points, top-left origin (spec 5.6); each must have x2>x1, y2>y1, no negatives. Not checked against the page text"`
	SortIndex    string       `json:"sortIndex,omitzero" jsonschema:"Optional explicit sort index"`
}

// AnnotationUpdateIn updates editable annotation fields using optimistic locking
// and JSON Merge Patch semantics (M-I-16, M-I-17, M-I-22).
type AnnotationUpdateIn struct {
	op.WriteMeta
	ID        string                      `json:"id" jsonschema:"Annotation ID"`
	Text      op.PatchField[string]       `json:"text,omitzero" jsonschema:"Updated quoted text (null clears)"`
	Comment   op.PatchField[string]       `json:"comment,omitzero" jsonschema:"Updated comment (null clears)"`
	Color     op.PatchField[string]       `json:"color,omitzero" jsonschema:"Updated color (null clears)"`
	Page      op.PatchField[int]          `json:"page,omitzero" jsonschema:"Updated 1-based PDF page number (>= 1)"`
	PageLabel op.PatchField[string]       `json:"pageLabel,omitzero" jsonschema:"Updated logical page label (null clears)"`
	Rects     op.PatchField[[]model.Rect] `json:"rects,omitzero" jsonschema:"Updated page boxes [x1,y1,x2,y2] in PDF points, top-left origin; same rules as create (null clears)"`
	SortIndex op.PatchField[string]       `json:"sortIndex,omitzero" jsonschema:"Updated sort index (null recomputes)"`
}

// AnnotationDeleteIn deletes a single annotation.
type AnnotationDeleteIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"Annotation ID"`
}

// AnnotationDeleteOut reports annotation deletion or dry-run preview.
type AnnotationDeleteOut struct {
	Deleted   bool              `json:"deleted"`
	PaperID   string            `json:"paperId,omitzero"`
	DryRun    bool              `json:"dryRun,omitzero"`
	PlanToken string            `json:"planToken,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// AnnotationTemplateGetIn gets the configured Markdown export template.
type AnnotationTemplateGetIn struct{}

// AnnotationTemplateView returns the Markdown export header template.
type AnnotationTemplateView struct {
	Template string `json:"template"`
}

// AnnotationTemplateSetIn updates or clears the Markdown export template.
type AnnotationTemplateSetIn struct {
	WriteOpts
	Template string `json:"template" jsonschema:"Markdown header template (empty clears)"`
}

// RegisterAnnotation registers annotation.* and annotation-template.* operations on r.
func RegisterAnnotation(r *op.Registry, deps AnnotationDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "annotation.list",
		Description: "List PDF annotations for an attachment or visible paper with optional page and type filters.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool:        "list_annotations",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in AnnotationListIn) (op.PageResult[AnnotationView], error) {
		return handleAnnotationList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation.get",
		Description: "Get a single PDF annotation by ID.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in AnnotationGetIn) (AnnotationView, error) {
		return handleAnnotationGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation.export",
		Description: "Export all annotations on a visible attachment as formatted Markdown.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in AnnotationExportIn) (AnnotationExportOut, error) {
		return handleAnnotationExport(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation.create",
		Description: "Create an annotation and synchronize annotation chunks and embed jobs in one transaction.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AnnotationCreateIn) (AnnotationView, error) {
		return handleAnnotationCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation.update",
		Description: "Update an annotation and synchronize annotation chunks and embed jobs in one transaction.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AnnotationUpdateIn) (AnnotationView, error) {
		return handleAnnotationUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation.delete",
		Description: "Delete an annotation and synchronize annotation chunks and embed jobs in one transaction.",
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
	}, func(ctx context.Context, caller op.Caller, in AnnotationDeleteIn) (AnnotationDeleteOut, error) {
		return handleAnnotationDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation-template.get",
		Description: "Get the configured Markdown export header template for annotations.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, _ op.Caller, _ AnnotationTemplateGetIn) (AnnotationTemplateView, error) {
		return handleAnnotationTemplateGet(ctx, deps)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation.import-pdf",
		Description: "Extract embedded PDF annotations from an attachment PDF and import new deduplicated records.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "import_pdf_annotations",
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in AnnotationImportPDFIn) (AnnotationImportPDFOut, error) {
		return handleAnnotationImportPDF(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "annotation.export-pdf",
		Description: "Write an attachment's annotations onto a new PDF copy without overwriting the source PDF unless explicitly confirmed.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "export_pdf_annotations",
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in AnnotationExportPDFIn) (AnnotationExportPDFOut, error) {
		return handleAnnotationExportPDF(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "annotation-template.set",
		Description: "Set or clear the configured Markdown export header template for annotations.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AnnotationTemplateSetIn) (AnnotationTemplateView, error) {
		return handleAnnotationTemplateSet(ctx, deps, caller, in)
	})
}

func projectAnnotationRecordView(rec library.AnnotationRecord, paperID, attSHA string, caller op.Caller) AnnotationView {
	a := rec.Annotation
	rects := a.Rects
	if rects == nil {
		rects = []model.Rect{}
	}
	pageOneBased := a.PageIndex + 1
	v := AnnotationView{
		ID:           a.ID,
		PaperID:      paperID,
		AttachmentID: a.AttachmentID,
		Type:         a.Type,
		Text:         a.Text,
		Comment:      a.Comment,
		Color:        a.Color,
		Page:         pageOneBased,
		PageLabel:    a.PageLabel,
		Rects:        rects,
		SortIndex:    a.SortIndex,
		Revision:     rec.Revision,
		CreatedAt:    a.CreatedAt,
		UpdatedAt:    a.UpdatedAt,
		Locator: LocatorView{
			AttachmentID: a.AttachmentID,
			SHA256:       attSHA,
			Page:         pageOneBased,
			PageLabel:    a.PageLabel,
			Rects:        rects,
			Quote:        a.Text,
		},
	}
	if !caller.IsRemote() {
		v.OpenURL = buildAnnotationOpenURL(a.AttachmentID, attSHA, a.PageIndex, rects, a.Text)
	}
	return v
}

func syncAttachmentAnnotationsTx(ctx context.Context, common CommonDeps, tx *sql.Tx, attachmentID, paperID string) ([]int64, error) {
	all, err := library.ListAnnotationsByAttachmentQuery(ctx, tx, attachmentID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	beforeIDs, _ := collectChunkIDsWhereTx(ctx, tx, `attachment_id = ? AND kind = ?`, attachmentID, chunk.KindAnnotation)
	if _, err := chunk.ReplaceAttachmentAnnotationsTx(ctx, tx, attachmentID, all, chunk.Options{}); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "sync annotation chunks", err)
	}
	if err := enqueuePaperEmbedTx(ctx, common, tx, paperID); err != nil {
		return nil, err
	}
	return beforeIDs, nil
}

func handleAnnotationList(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationListIn) (op.PageResult[AnnotationView], error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return op.PageResult[AnnotationView]{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return op.PageResult[AnnotationView]{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	limit, err := in.Paging.Normalize()
	if err != nil {
		return op.PageResult[AnnotationView]{}, err
	}
	attID := strings.TrimSpace(in.AttachmentID)
	if attID == "" && in.Selector == nil {
		return op.PageResult[AnnotationView]{}, errs.New(errs.CodeInvalidArgument, "provide attachmentId or selector")
	}
	if typ := strings.TrimSpace(in.Type); typ != "" && !library.ValidAnnotationType(typ) {
		return op.PageResult[AnnotationView]{}, errs.New(errs.CodeInvalidArgument, "invalid annotation type")
	}
	var pageIndexFilter *int
	if in.Page != nil {
		if *in.Page < 1 {
			return op.PageResult[AnnotationView]{}, errs.New(errs.CodeInvalidArgument, "page must be >= 1")
		}
		pIdx := *in.Page - 1
		pageIndexFilter = &pIdx
	}

	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (op.PageResult[AnnotationView], error) {
		var (
			whereParts []string
			args       []any
			attSHA     = make(map[string]string)
			attPap     = make(map[string]string)
			joinAtt    string
			targetID   string
		)
		if attID != "" {
			att, err := loadVisibleAttachmentInTx(ctx, tx, attID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return op.PageResult[AnnotationView]{}, err
			}
			attSHA[att.ID] = att.SHA256
			attPap[att.ID] = att.PaperID
			whereParts = append(whereParts, `a.attachment_id = ?`)
			args = append(args, attID)
			targetID = att.ID
		} else {
			paperID, err := resolveVisiblePaperSelectorInput(ctx, tx, *in.Selector, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return op.PageResult[AnnotationView]{}, err
			}
			rows, err := tx.QueryContext(ctx, `SELECT id, sha256 FROM attachments WHERE paper_id = ?`, paperID)
			if err != nil {
				return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "load paper attachments", err)
			}
			for rows.Next() {
				var id, sha string
				if err := rows.Scan(&id, &sha); err != nil {
					_ = rows.Close()
					return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "scan attachment sha", err)
				}
				attSHA[id] = sha
				attPap[id] = paperID
			}
			_ = rows.Close()
			joinAtt = `JOIN attachments att ON att.id = a.attachment_id`
			whereParts = append(whereParts, `att.paper_id = ?`)
			args = append(args, paperID)
			targetID = paperID
		}

		typeFilter := strings.TrimSpace(in.Type)
		if typeFilter != "" {
			whereParts = append(whereParts, `a.type = ?`)
			args = append(args, typeFilter)
		}
		if pageIndexFilter != nil {
			whereParts = append(whereParts, `a.page_index = ?`)
			args = append(args, *pageIndexFilter)
		}

		fp, err := op.CanonicalHash(struct {
			LibraryID string `json:"libraryId"`
			AttID     string `json:"attId,omitempty"`
			TargetID  string `json:"targetId"`
			Page      *int   `json:"page,omitempty"`
			Type      string `json:"type,omitempty"`
			IsRemote  bool   `json:"isRemote"`
		}{
			LibraryID: caller.LibraryID,
			AttID:     attID,
			TargetID:  targetID,
			Page:      in.Page,
			Type:      typeFilter,
			IsRemote:  caller.IsRemote(),
		})
		if err != nil {
			return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "fingerprint annotation list", err)
		}

		const sortKey = "sortIndexAsc"
		var cur op.Cursor
		hasCursor := in.Paging.Cursor != ""
		if hasCursor {
			cur, err = op.DecodeCursor(in.Paging.Cursor, "annotation.list", fp, sortKey)
			if err != nil {
				return op.PageResult[AnnotationView]{}, err
			}
		}

		baseWhereSQL := strings.Join(whereParts, " AND ")
		var total int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM annotations a `+joinAtt+` WHERE `+baseWhereSQL, args...).Scan(&total); err != nil {
			return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "count annotations", err)
		}

		pageWhereParts := append([]string{}, whereParts...)
		pageArgs := append([]any{}, args...)
		if hasCursor {
			if len(cur.Values) != 3 {
				return op.PageResult[AnnotationView]{}, errs.New(errs.CodeInvalidArgument, "invalid annotation cursor")
			}
			sortIdx, ok0 := cur.Values[0].(string)
			createdAt, ok1 := asInt64(cur.Values[1])
			cid, ok2 := cur.Values[2].(string)
			if !ok0 || !ok1 || !ok2 {
				return op.PageResult[AnnotationView]{}, errs.New(errs.CodeInvalidArgument, "invalid annotation cursor types")
			}
			pageWhereParts = append(pageWhereParts, `(a.sort_index > ? OR (a.sort_index = ? AND (a.created_at > ? OR (a.created_at = ? AND a.id > ?))))`)
			pageArgs = append(pageArgs, sortIdx, sortIdx, createdAt, createdAt, cid)
		}
		pageArgs = append(pageArgs, limit+1)

		rows, err := tx.QueryContext(ctx, `
			SELECT a.id, a.attachment_id, a.type, a.text, a.comment, a.color,
			       a.page_index, a.page_label, a.rects, a.sort_index, a.created_at, a.updated_at, a.revision
			FROM annotations a `+joinAtt+`
			WHERE `+strings.Join(pageWhereParts, " AND ")+`
			ORDER BY a.sort_index ASC, a.created_at ASC, a.id ASC
			LIMIT ?
		`, pageArgs...)
		if err != nil {
			return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "query annotations", err)
		}
		defer rows.Close()

		var recs []library.AnnotationRecord
		for rows.Next() {
			var rec library.AnnotationRecord
			var a model.Annotation
			var text, comment, color, pageLabel sql.NullString
			var rectsRaw string
			if err := rows.Scan(
				&a.ID, &a.AttachmentID, &a.Type, &text, &comment, &color,
				&a.PageIndex, &pageLabel, &rectsRaw, &a.SortIndex, &a.CreatedAt, &a.UpdatedAt, &rec.Revision,
			); err != nil {
				return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "scan annotation", err)
			}
			a.Text = text.String
			a.Comment = comment.String
			a.Color = color.String
			a.PageLabel = pageLabel.String
			if rectsRaw != "" {
				if err := json.Unmarshal([]byte(rectsRaw), &a.Rects); err != nil {
					return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "decode annotation rects", err)
				}
			}
			if a.Rects == nil {
				a.Rects = []model.Rect{}
			}
			rec.Annotation = a
			recs = append(recs, rec)
		}
		if err := rows.Err(); err != nil {
			return op.PageResult[AnnotationView]{}, errs.Wrap(errs.CodeInternal, "iterate annotations", err)
		}

		hasMore := len(recs) > limit
		if hasMore {
			recs = recs[:limit]
		}
		views := make([]AnnotationView, 0, len(recs))
		for _, rec := range recs {
			views = append(views, projectAnnotationRecordView(rec, attPap[rec.Annotation.AttachmentID], attSHA[rec.Annotation.AttachmentID], caller))
		}

		buildPage := func(prefix []AnnotationView, truncatedByBudget bool) (op.PageResult[AnnotationView], error) {
			if prefix == nil {
				prefix = []AnnotationView{}
			}
			t := total
			res := op.PageResult[AnnotationView]{
				Data:  prefix,
				Total: &t,
			}
			if truncatedByBudget {
				res.Warnings = append(res.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
			}
			if (hasMore || truncatedByBudget) && len(prefix) > 0 {
				last := prefix[len(prefix)-1]
				nextCur, err := op.EncodeCursor(op.Cursor{
					Op:          "annotation.list",
					Fingerprint: fp,
					Sort:        sortKey,
					Values:      []any{last.SortIndex, last.CreatedAt, last.ID},
				})
				if err != nil {
					return op.PageResult[AnnotationView]{}, err
				}
				res.NextCursor = nextCur
			}
			return res, nil
		}

		if in.Budget.MaxBytes > 0 {
			packed, encoded, truncated, err := op.PackWithinBudget(views, in.Budget.MaxBytes, func(prefix []AnnotationView, trunc bool) (any, error) {
				return buildPage(prefix, trunc)
			})
			if err != nil {
				return op.PageResult[AnnotationView]{}, err
			}
			out, err := buildPage(packed, truncated)
			if err != nil {
				return op.PageResult[AnnotationView]{}, err
			}
			return out.WithEncodedBytes(encoded), nil
		}
		return buildPage(views, false)
	})
}

func loadVisibleAnnotationInQuery(ctx context.Context, q rowQueryer, id string, caller op.Caller) (AnnotationView, error) {
	if strings.TrimSpace(id) == "" {
		return AnnotationView{}, errs.New(errs.CodeInvalidArgument, "annotation id is required")
	}
	txq, ok := q.(interface {
		QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	})
	if !ok {
		return AnnotationView{}, errs.New(errs.CodeInternal, "invalid querier")
	}
	rec, err := library.GetAnnotationRecordQuery(ctx, txq, id)
	if err != nil {
		return AnnotationView{}, mapDomainError(err)
	}
	att, err := loadVisibleAttachmentInTx(ctx, q, rec.Annotation.AttachmentID, caller.CanSeePrivate(), caller.CanSeeTrash())
	if err != nil {
		return AnnotationView{}, errs.New(errs.CodeNotFound, "annotation not found")
	}
	return projectAnnotationRecordView(rec, att.PaperID, att.SHA256, caller), nil
}

func handleAnnotationGet(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationGetIn) (AnnotationView, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AnnotationView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AnnotationView, error) {
		return loadVisibleAnnotationInQuery(ctx, tx, in.ID, caller)
	})
}

func handleAnnotationExport(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationExportIn) (AnnotationExportOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AnnotationExportOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AnnotationExportOut, error) {
		att, err := loadVisibleAttachmentInTx(ctx, tx, in.AttachmentID, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return AnnotationExportOut{}, err
		}
		md, err := library.ExportAnnotationsMarkdownQuery(ctx, tx, att.ID, model.AnnotationExportOptions{
			Title:       in.Title,
			CitationKey: in.CitationKey,
			Template:    in.Template,
		})
		if err != nil {
			return AnnotationExportOut{}, mapDomainError(err)
		}
		return AnnotationExportOut{
			AttachmentID: att.ID,
			Markdown:     md,
		}, nil
	})
}

func handleAnnotationCreate(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationCreateIn) (AnnotationView, error) {
	if in.Page < 1 {
		return AnnotationView{}, errs.New(errs.CodeInvalidArgument, "page must be >= 1").WithCommitState(errs.CommitNotCommitted)
	}
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type createRef struct {
		AnnotationID string `json:"annotationId"`
		PaperID      string `json:"paperId"`
	}

	var removedCreateChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "annotation.create", in.RequestID, hashIn,
		func(tx *sql.Tx) (createRef, error) {
			att, err := loadVisibleAttachmentInTx(ctx, tx, in.AttachmentID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return createRef{}, err
			}
			rec, paperID, err := library.CreateAnnotationTx(ctx, tx, deps.nowMilli(), model.CreateAnnotationInput{
				AttachmentID: att.ID,
				Type:         in.Type,
				Text:         in.Text,
				Comment:      in.Comment,
				Color:        in.Color,
				PageIndex:    in.Page - 1,
				PageLabel:    in.PageLabel,
				Rects:        in.Rects,
				SortIndex:    in.SortIndex,
			})
			if err != nil {
				return createRef{}, mapDomainError(err)
			}
			removedCreateChunkIDs, err = syncAttachmentAnnotationsTx(ctx, deps.CommonDeps, tx, att.ID, paperID)
			if err != nil {
				return createRef{}, err
			}
			return createRef{AnnotationID: rec.ID, PaperID: paperID}, nil
		},
		func(ctx context.Context, ref createRef, replayed bool) (AnnotationView, error) {
			if !replayed {
				deps.deleteVectors(removedCreateChunkIDs)
				deps.publishPaper(ref.PaperID)
			}
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AnnotationView, error) {
				return loadVisibleAnnotationInQuery(ctx, tx, ref.AnnotationID, caller)
			})
		},
	)
}

func handleAnnotationUpdate(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationUpdateIn) (AnnotationView, error) {
	if strings.TrimSpace(in.ID) == "" {
		return AnnotationView{}, errs.New(errs.CodeInvalidArgument, "annotation id is required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.Page.Set {
		if in.Page.Clear || in.Page.Value < 1 {
			return AnnotationView{}, errs.New(errs.CodeInvalidArgument, "page must be >= 1").WithCommitState(errs.CommitNotCommitted)
		}
	}
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type updateRef struct {
		AnnotationID string `json:"annotationId"`
		PaperID      string `json:"paperId"`
	}

	var removedUpdateChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "annotation.update", in.RequestID, hashIn,
		func(tx *sql.Tx) (updateRef, error) {
			if _, err := loadVisibleAnnotationInQuery(ctx, tx, in.ID, caller); err != nil {
				return updateRef{}, err
			}
			var patch library.AnnotationPatch
			if in.Text.Set {
				if in.Text.Clear {
					patch.ClearText = true
				} else {
					v := in.Text.Value
					patch.Text = &v
				}
			}
			if in.Comment.Set {
				if in.Comment.Clear {
					patch.ClearComment = true
				} else {
					v := in.Comment.Value
					patch.Comment = &v
				}
			}
			if in.Color.Set {
				if in.Color.Clear {
					patch.ClearColor = true
				} else {
					v := in.Color.Value
					patch.Color = &v
				}
			}
			if in.Page.Set {
				pIdx := in.Page.Value - 1
				patch.PageIndex = &pIdx
			}
			if in.PageLabel.Set {
				if in.PageLabel.Clear {
					patch.ClearPageLabel = true
				} else {
					v := in.PageLabel.Value
					patch.PageLabel = &v
				}
			}
			if in.Rects.Set {
				if in.Rects.Clear {
					empty := []model.Rect{}
					patch.Rects = &empty
				} else {
					v := in.Rects.Value
					patch.Rects = &v
				}
			}
			if in.SortIndex.Set {
				if in.SortIndex.Clear {
					patch.ClearSortIndex = true
				} else {
					v := in.SortIndex.Value
					patch.SortIndex = &v
				}
			}

			updated, paperID, err := library.PatchAnnotationTx(ctx, tx, deps.nowMilli(), in.ID, in.ExpectedRevision, patch)
			if err != nil {
				return updateRef{}, mapDomainError(err)
			}
			removedUpdateChunkIDs, err = syncAttachmentAnnotationsTx(ctx, deps.CommonDeps, tx, updated.Annotation.AttachmentID, paperID)
			if err != nil {
				return updateRef{}, err
			}
			return updateRef{AnnotationID: updated.Annotation.ID, PaperID: paperID}, nil
		},
		func(ctx context.Context, ref updateRef, replayed bool) (AnnotationView, error) {
			if !replayed {
				deps.deleteVectors(removedUpdateChunkIDs)
				deps.publishPaper(ref.PaperID)
			}
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AnnotationView, error) {
				return loadVisibleAnnotationInQuery(ctx, tx, ref.AnnotationID, caller)
			})
		},
	)
}

func handleAnnotationDelete(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationDeleteIn) (AnnotationDeleteOut, error) {
	if strings.TrimSpace(in.ID) == "" {
		return AnnotationDeleteOut{}, errs.New(errs.CodeInvalidArgument, "annotation id is required").WithCommitState(errs.CommitNotCommitted)
	}
	buildDeletePlan := func(cur AnnotationView) any {
		return struct {
			ID       string `json:"id"`
			PaperID  string `json:"paperId"`
			Revision int64  `json:"revision"`
		}{ID: cur.ID, PaperID: cur.PaperID, Revision: cur.Revision}
	}
	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AnnotationDeleteOut, error) {
			cur, err := loadVisibleAnnotationInQuery(ctx, tx, in.ID, caller)
			if err != nil {
				return AnnotationDeleteOut{}, err
			}
			token, err := computePlanToken("annotation.delete", buildDeletePlan(cur))
			if err != nil {
				return AnnotationDeleteOut{}, err
			}
			return AnnotationDeleteOut{
				Deleted:   false,
				PaperID:   cur.PaperID,
				DryRun:    true,
				PlanToken: token,
				Changes:   []op.DryRunChange{{Kind: "deleteAnnotation", Target: cur.ID, Detail: cur.AttachmentID}},
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	var removedChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "annotation.delete", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			cur, err := loadVisibleAnnotationInQuery(ctx, tx, in.ID, caller)
			if err != nil {
				return "", err
			}
			if err := verifyPlanToken("annotation.delete", in.PlanToken, buildDeletePlan(cur)); err != nil {
				return "", err
			}
			attID, paperID, err := library.DeleteAnnotationTx(ctx, tx, in.ID)
			if err != nil {
				return "", mapDomainError(err)
			}
			removedChunkIDs, err = syncAttachmentAnnotationsTx(ctx, deps.CommonDeps, tx, attID, paperID)
			if err != nil {
				return "", err
			}
			return paperID, nil
		},
		func(_ context.Context, paperID string, replayed bool) (AnnotationDeleteOut, error) {
			if !replayed {
				deps.deleteVectors(removedChunkIDs)
				deps.publishPaper(paperID)
			}
			return AnnotationDeleteOut{Deleted: true, PaperID: paperID}, nil
		},
	)
}

func handleAnnotationTemplateGet(ctx context.Context, deps AnnotationDeps) (AnnotationTemplateView, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AnnotationTemplateView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AnnotationTemplateView, error) {
		tpl, err := library.GetAnnotationExportTemplateQuery(ctx, tx)
		if err != nil {
			return AnnotationTemplateView{}, mapDomainError(err)
		}
		return AnnotationTemplateView{Template: tpl}, nil
	})
}

func handleAnnotationTemplateSet(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationTemplateSetIn) (AnnotationTemplateView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "annotation-template.set", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			if err := library.SetAnnotationExportTemplateTx(ctx, tx, in.Template); err != nil {
				return "", mapDomainError(err)
			}
			return strings.TrimSpace(in.Template), nil
		},
		func(ctx context.Context, _ string, _ bool) (AnnotationTemplateView, error) {
			return handleAnnotationTemplateGet(ctx, deps)
		},
	)
}

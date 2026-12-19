package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/platform/errs"
)

// RenderCropIn specifies an optional crop rectangle in top-left PDF points
// (origin at top-left, Y increasing downward, matching Locator.Rects).
type RenderCropIn struct {
	X1 float64 `json:"x1" jsonschema:"Left X coordinate in top-left PDF points"`
	Y1 float64 `json:"y1" jsonschema:"Top Y coordinate in top-left PDF points"`
	X2 float64 `json:"x2" jsonschema:"Right X coordinate in top-left PDF points"`
	Y2 float64 `json:"y2" jsonschema:"Bottom Y coordinate in top-left PDF points"`
}

// PaperRenderIn is the input for paper.render (MCP render_paper_page).
type PaperRenderIn struct {
	Paper        op.Selector   `json:"paper" jsonschema:"Paper selector (id, citationKey, doi, or arxiv)"`
	AttachmentID string        `json:"attachmentId,omitzero" jsonschema:"Optional PDF attachment ID; defaults to main PDF"`
	Page         int           `json:"page" jsonschema:"1-based physical page number to render"`
	MaxEdge      int           `json:"maxEdge,omitzero" jsonschema:"Longest output edge in pixels (default 1568, max 2048)"`
	Crop         *RenderCropIn `json:"crop,omitzero" jsonschema:"Optional crop rectangle in top-left PDF point coordinates"`
}

// PaperRenderOut is the metadata + out-of-band PNG attachment output for paper.render.
type PaperRenderOut struct {
	PaperID      string  `json:"paperId"`
	AttachmentID string  `json:"attachmentId"`
	SHA256       string  `json:"sha256,omitzero"`
	Page         int     `json:"page"` // 1-based physical page
	PageLabel    string  `json:"pageLabel,omitzero"`
	Width        int     `json:"width"`
	Height       int     `json:"height"`
	PageWidth    float64 `json:"pageWidth"`
	PageHeight   float64 `json:"pageHeight"`
	MIME         string  `json:"mime"`
	Bytes        int     `json:"bytes"`

	attachment *op.Attachment
}

// OpAttachment implements op.AttachmentCarrier so the op registry forwards the
// rendered PNG bytes out-of-band via InvokeResult.Attachment.
func (o PaperRenderOut) OpAttachment() *op.Attachment {
	return o.attachment
}

func registerPaperRenderOp(r *op.Registry, deps SearchDeps) error {
	return op.Register(r, op.Spec{
		Name:           "paper.render",
		Description:    "Render a single PDF page (or top-left crop) to PNG via the dedicated interactive PDFium worker.",
		Surfaces:       op.Surfaces{Desktop: op.Off(op.ReasonProtocolOnly), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "render_paper_page",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in PaperRenderIn) (PaperRenderOut, error) {
		return handlePaperRender(ctx, deps, caller, in)
	})
}

func handlePaperRender(ctx context.Context, deps SearchDeps, caller op.Caller, in PaperRenderIn) (PaperRenderOut, error) {
	if deps.DB == nil {
		return PaperRenderOut{}, errs.New(errs.CodeUnavailable, "database is not configured")
	}
	if deps.PageRenderer == nil {
		return PaperRenderOut{}, errs.New(errs.CodeUnavailable, "PDF page renderer is not configured")
	}
	if in.Page < 1 {
		return PaperRenderOut{}, errs.New(errs.CodeInvalidArgument, "page must be >= 1")
	}
	if in.MaxEdge < 0 {
		return PaperRenderOut{}, errs.New(errs.CodeInvalidArgument, "maxEdge must be >= 0")
	}

	var crop *pdftext.RenderCrop
	if in.Crop != nil {
		if in.Crop.X1 < 0 || in.Crop.Y1 < 0 || in.Crop.X2 <= in.Crop.X1 || in.Crop.Y2 <= in.Crop.Y1 {
			return PaperRenderOut{}, errs.New(errs.CodeInvalidArgument, "crop must satisfy 0 <= x1 < x2 and 0 <= y1 < y2")
		}
		if in.Crop.X2-in.Crop.X1 < 1.0 || in.Crop.Y2-in.Crop.Y1 < 1.0 {
			return PaperRenderOut{}, errs.New(errs.CodeInvalidArgument, "crop width and height must be at least 1 PDF point")
		}
		crop = &pdftext.RenderCrop{
			X1: in.Crop.X1,
			Y1: in.Crop.Y1,
			X2: in.Crop.X2,
			Y2: in.Crop.Y2,
		}
	}

	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return PaperRenderOut{}, err
	}

	att, err := lookupRenderableAttachment(ctx, deps.DB.Reader(), paperID, strings.TrimSpace(in.AttachmentID))
	if err != nil {
		return PaperRenderOut{}, err
	}

	pdfPath, err := resolveRenderPDFPath(ctx, deps, caller, att)
	if err != nil {
		return PaperRenderOut{}, err
	}

	maxEdge := in.MaxEdge
	if maxEdge == 0 {
		maxEdge = pdftext.DefaultRenderMaxEdge
	}
	if maxEdge > pdftext.MaxRenderMaxEdge {
		maxEdge = pdftext.MaxRenderMaxEdge
	}

	rr, err := deps.PageRenderer.RenderPagePNG(ctx, pdfPath, pdftext.RenderOptions{
		Page:    in.Page,
		MaxEdge: maxEdge,
		Crop:    crop,
	})
	if err != nil {
		return PaperRenderOut{}, mapRenderError(err)
	}
	if len(rr.PNG) == 0 {
		return PaperRenderOut{}, errs.New(errs.CodeInternal, "PDF renderer returned empty PNG image")
	}

	return PaperRenderOut{
		PaperID:      paperID,
		AttachmentID: att.id,
		SHA256:       att.sha256,
		Page:         rr.Page,
		PageLabel:    rr.PageLabel,
		Width:        rr.Width,
		Height:       rr.Height,
		PageWidth:    rr.PageWidth,
		PageHeight:   rr.PageHeight,
		MIME:         "image/png",
		Bytes:        len(rr.PNG),
		attachment: &op.Attachment{
			MIME: "image/png",
			Data: rr.PNG,
		},
	}, nil
}

type renderAttachmentRow struct {
	id          string
	linkMode    string
	path        string
	contentType string
	sha256      string
	state       string
}

func lookupRenderableAttachment(ctx context.Context, db *sql.DB, paperID, attachmentID string) (renderAttachmentRow, error) {
	var row renderAttachmentRow
	var err error
	if attachmentID != "" {
		err = db.QueryRowContext(ctx, `
			SELECT id, link_mode, path, content_type, sha256, state
			FROM attachments
			WHERE id = ? AND paper_id = ?
		`, attachmentID, paperID).Scan(&row.id, &row.linkMode, &row.path, &row.contentType, &row.sha256, &row.state)
	} else {
		err = db.QueryRowContext(ctx, `
			SELECT id, link_mode, path, content_type, sha256, state
			FROM attachments
			WHERE paper_id = ? AND lower(content_type) = 'application/pdf'
			ORDER BY CASE role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END, added_at ASC
			LIMIT 1
		`, paperID).Scan(&row.id, &row.linkMode, &row.path, &row.contentType, &row.sha256, &row.state)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return renderAttachmentRow{}, errs.New(errs.CodeNotFound, "PDF attachment not found for paper")
	}
	if err != nil {
		return renderAttachmentRow{}, errs.Wrap(errs.CodeInternal, "lookup attachment for render", err)
	}
	if !strings.EqualFold(strings.TrimSpace(row.contentType), "application/pdf") {
		return renderAttachmentRow{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("attachment %q is not a PDF (%s)", row.id, row.contentType))
	}
	return row, nil
}

func resolveRenderPDFPath(ctx context.Context, deps SearchDeps, caller op.Caller, att renderAttachmentRow) (string, error) {
	switch strings.ToLower(strings.TrimSpace(att.state)) {
	case "remote":
		return "", errs.New(errs.CodeConflict, "attachment is stored remotely and has not been downloaded locally")
	case "missing":
		return "", errs.New(errs.CodeNotFound, "attachment file is missing on disk")
	}

	linkMode := strings.ToLower(strings.TrimSpace(att.linkMode))
	if linkMode != "managed" {
		if caller.IsRemote() {
			return "", errs.New(errs.CodeConflict, "linked attachments cannot be rendered remotely")
		}
		absPath := strings.TrimSpace(att.path)
		if absPath == "" {
			return "", errs.New(errs.CodeNotFound, "linked attachment path is empty")
		}
		st, err := os.Stat(absPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", errs.New(errs.CodeNotFound, "linked attachment file not found on disk")
			}
			return "", errs.Wrap(errs.CodeInternal, "stat linked attachment", err)
		}
		if !st.Mode().IsRegular() {
			return "", errs.New(errs.CodeConflict, "linked attachment path is not a regular file")
		}
		return absPath, nil
	}

	libDir := deps.libraryDir(ctx)
	if libDir == "" {
		return "", errs.New(errs.CodeUnavailable, "library directory is not configured")
	}
	evalRoot, err := filepath.EvalSymlinks(libDir)
	if err != nil {
		return "", errs.Wrap(errs.CodeNotFound, "library directory is not accessible", err)
	}

	rel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(att.path)))
	if rel == "" || rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errs.New(errs.CodeConflict, "managed attachment path escapes library directory")
	}

	root, err := os.OpenRoot(evalRoot)
	if err != nil {
		return "", errs.Wrap(errs.CodeInternal, "open library root", err)
	}
	defer root.Close()

	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errs.New(errs.CodeNotFound, "managed attachment file not found on disk")
		}
		return "", errs.New(errs.CodeConflict, fmt.Sprintf("managed attachment cannot be opened inside library root: %v", err))
	}
	st, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil {
		return "", errs.Wrap(errs.CodeInternal, "stat managed attachment", statErr)
	}
	if !st.Mode().IsRegular() {
		return "", errs.New(errs.CodeConflict, "managed attachment is not a regular file")
	}

	evalTarget, err := filepath.EvalSymlinks(filepath.Join(evalRoot, rel))
	if err != nil {
		return "", errs.Wrap(errs.CodeNotFound, "resolve managed attachment path", err)
	}
	evalRel, err := filepath.Rel(evalRoot, evalTarget)
	if err != nil || evalRel == "." || evalRel == ".." || strings.HasPrefix(evalRel, ".."+string(filepath.Separator)) {
		return "", errs.New(errs.CodeConflict, "managed attachment symlink escapes library directory")
	}
	return evalTarget, nil
}

func mapRenderError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, pdftext.ErrInvalidPage) || errors.Is(err, pdftext.ErrInvalidCrop):
		return errs.New(errs.CodeInvalidArgument, err.Error())
	case errors.Is(err, os.ErrNotExist):
		return errs.New(errs.CodeNotFound, "PDF file not found")
	default:
		return errs.Wrap(errs.CodeInternal, "render PDF page", err)
	}
}

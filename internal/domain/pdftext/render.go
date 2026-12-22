package pdftext

import (
	"context"
	"errors"
)

const (
	// DefaultRenderMaxEdge is the default longest output edge in pixels for
	// rendered PDF page PNGs (matching modern VLM input resolution budgets).
	DefaultRenderMaxEdge = 1568

	// MaxRenderMaxEdge is the hard upper bound on rendered longest edge pixels.
	MaxRenderMaxEdge = 2048

	// MinRenderMaxEdge is the minimum rendered longest edge when positive.
	MinRenderMaxEdge = 64
)

// RenderCrop defines a crop rectangle in top-left PDF point coordinates
// (origin at top-left, Y increasing downward, matching docjson / Locator.Rects).
type RenderCrop struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

// RenderOptions configures PDF page rendering to PNG.
type RenderOptions struct {
	Page    int         `json:"page"`              // 1-based page number.
	MaxEdge int         `json:"maxEdge,omitempty"` // Longest edge in pixels (default 1568, capped at 2048).
	Crop    *RenderCrop `json:"crop,omitempty"`    // Optional crop rectangle in top-left PDF points.
}

// RenderResult holds the rendered PNG bytes and page geometry metadata.
type RenderResult struct {
	PNG        []byte  `json:"png"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	Page       int     `json:"page"`
	PageLabel  string  `json:"pageLabel,omitempty"`
	PageWidth  float64 `json:"pageWidth"`
	PageHeight float64 `json:"pageHeight"`
}

// PageRenderer renders a single PDF page (or top-left crop) to PNG.
type PageRenderer interface {
	RenderPagePNG(ctx context.Context, path string, opts RenderOptions) (RenderResult, error)
}

// ExtractLayout opens the PDF once in a worker process and extracts full
// structured layout information (bookmarks, page labels, worker-aggregated
// words, rules, figure boxes, and tagged structure trees).
func (e *PDFiumExtractor) ExtractLayout(ctx context.Context, path string, maxPages int) (LayoutResult, error) {
	if err := validatePathSyntax(path); err != nil {
		return LayoutResult{}, err
	}
	slot, err := e.acquireSlot(ctx)
	if err != nil {
		return LayoutResult{}, err
	}
	defer e.releaseSlot(slot)

	callCtx, cancel := e.withExtractTimeout(ctx, maxPages)
	defer cancel()

	resp, err := e.callSlot(callCtx, slot, workerRequest{
		Op:       "extract_layout_path",
		Path:     path,
		MaxPages: maxPages,
	})
	if err != nil {
		return LayoutResult{}, err
	}
	if resp.Layout == nil {
		return LayoutResult{}, errors.New("pdfium worker returned empty layout result")
	}
	return *resp.Layout, nil
}

// RenderPagePNG renders a single 1-based page (or optional top-left crop) of
// the PDF at path into PNG bytes using an isolated PDFium worker process.
func (e *PDFiumExtractor) RenderPagePNG(ctx context.Context, path string, opts RenderOptions) (RenderResult, error) {
	if err := validatePathSyntax(path); err != nil {
		return RenderResult{}, err
	}
	if opts.Page <= 0 {
		return RenderResult{}, errors.New("render page: page must be >= 1")
	}
	slot, err := e.acquireSlot(ctx)
	if err != nil {
		return RenderResult{}, err
	}
	defer e.releaseSlot(slot)

	callCtx, cancel := e.withCallTimeout(ctx)
	defer cancel()

	reqOpts := opts
	resp, err := e.callSlot(callCtx, slot, workerRequest{
		Op:     "render_page_png",
		Path:   path,
		Render: &reqOpts,
	})
	if err != nil {
		return RenderResult{}, err
	}
	if resp.Render == nil {
		return RenderResult{}, errors.New("pdfium worker returned empty render result")
	}
	return *resp.Render, nil
}

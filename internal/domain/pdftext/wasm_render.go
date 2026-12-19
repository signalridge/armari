package pdftext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
)

const (
	pdfiumBitmapBGRA  = 4
	pdfiumRenderAnnot = 0x01
	minRenderCropPts  = 1.0
)

// Sentinel errors returned by RenderPagePNG for invalid caller arguments so
// callers can classify 400 InvalidArgument without fragile substring matching (P2-24).
var (
	ErrInvalidPage = errors.New("pdftext: invalid page")
	ErrInvalidCrop = errors.New("pdftext: invalid crop")
)

// RenderPagePNG renders a single 1-based page (or optional top-left crop) to
// PNG bytes using PDFium WASM bitmap rendering.
func (e *inProcessPDFium) RenderPagePNG(ctx context.Context, path string, opts RenderOptions) (RenderResult, error) {
	if opts.Page <= 0 {
		return RenderResult{}, fmt.Errorf("%w: page must be >= 1", ErrInvalidPage)
	}
	doc, err := e.open(ctx, path)
	if err != nil {
		return RenderResult{}, err
	}
	defer doc.Close()

	return doc.renderPagePNG(ctx, opts)
}

func (d *inProcessDocument) renderPagePNG(ctx context.Context, opts RenderOptions) (RenderResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RenderResult{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.eng == nil || d.docPtr == 0 {
		return RenderResult{}, errors.New("pdfium document is closed")
	}
	d.eng.mu.Lock()
	defer d.eng.mu.Unlock()
	if !d.eng.isAliveLocked() {
		return RenderResult{}, errors.New("pdfium extractor is closed")
	}

	ext := &d.eng.ext
	if ext.fnRenderPageBitmap == nil || ext.fnBitmapCreateEx == nil ||
		ext.fnBitmapFillRect == nil || ext.fnBitmapGetBuffer == nil ||
		ext.fnBitmapGetStride == nil || ext.fnBitmapDestroy == nil {
		return RenderResult{}, errors.New("pdfium wasm missing bitmap render exports")
	}

	cntRes, err := d.eng.fnGetPageCount.Call(ctx, uint64(d.docPtr))
	if err != nil {
		return RenderResult{}, fmt.Errorf("get page count: %w", err)
	}
	pageCount := int(int32(cntRes[0]))
	pageIdx := opts.Page - 1
	if pageIdx < 0 || pageIdx >= pageCount {
		return RenderResult{}, fmt.Errorf("%w: page %d out of range (1..%d)", ErrInvalidPage, opts.Page, pageCount)
	}

	sizePtr, err := d.eng.alloc(ctx, 8)
	if err != nil {
		return RenderResult{}, err
	}
	defer d.eng.free(ctx, sizePtr)

	mem := d.eng.mod.Memory()
	var pageW, pageH float64
	if szRes, err := d.eng.fnGetPageSizeF.Call(ctx, uint64(d.docPtr), uint64(pageIdx), uint64(sizePtr)); err == nil && szRes[0] != 0 {
		if wBits, ok := mem.ReadUint32Le(sizePtr); ok {
			pageW = float64(math.Float32frombits(wBits))
		}
		if hBits, ok := mem.ReadUint32Le(sizePtr + 4); ok {
			pageH = float64(math.Float32frombits(hBits))
		}
	}
	if pageW <= 0 || pageH <= 0 {
		return RenderResult{}, fmt.Errorf("render page %d: invalid page dimensions %.1fx%.1f", opts.Page, pageW, pageH)
	}

	pageLabel := d.readPageLabelLocked(ctx, pageIdx)

	maxEdge := opts.MaxEdge
	if maxEdge <= 0 {
		maxEdge = DefaultRenderMaxEdge
	} else if maxEdge > MaxRenderMaxEdge {
		maxEdge = MaxRenderMaxEdge
	} else if maxEdge < MinRenderMaxEdge {
		maxEdge = MinRenderMaxEdge
	}

	// Crop is in top-left PDF points (origin top-left, Y downward), matching
	// docjson / Locator.Rects. FPDF_RenderPageBitmap natively draws page top-left
	// at (startX, startY) in bitmap top-left pixel space.
	cropX1, cropY1, cropX2, cropY2 := 0.0, 0.0, pageW, pageH
	if opts.Crop != nil {
		cropX1 = clampFloat(opts.Crop.X1, 0, pageW)
		cropY1 = clampFloat(opts.Crop.Y1, 0, pageH)
		cropX2 = clampFloat(opts.Crop.X2, 0, pageW)
		cropY2 = clampFloat(opts.Crop.Y2, 0, pageH)
		if cropX2-cropX1 < minRenderCropPts || cropY2-cropY1 < minRenderCropPts {
			return RenderResult{}, fmt.Errorf("%w: page %d crop [%.2f,%.2f,%.2f,%.2f] must be at least %.0fpt x %.0fpt",
				ErrInvalidCrop, opts.Page, opts.Crop.X1, opts.Crop.Y1, opts.Crop.X2, opts.Crop.Y2, minRenderCropPts, minRenderCropPts)
		}
	}

	cropW := cropX2 - cropX1
	cropH := cropY2 - cropY1
	scale := float64(maxEdge) / math.Max(cropW, cropH)
	outW := int(math.Round(cropW * scale))
	outH := int(math.Round(cropH * scale))
	if outW < 1 {
		outW = 1
	}
	if outH < 1 {
		outH = 1
	}
	sizeX := int(math.Round(pageW * scale))
	sizeY := int(math.Round(pageH * scale))
	if sizeX < 1 {
		sizeX = 1
	}
	if sizeY < 1 {
		sizeY = 1
	}
	startX := -int(math.Round(cropX1 * scale))
	startY := -int(math.Round(cropY1 * scale))

	pageRes, err := d.eng.fnLoadPage.Call(ctx, uint64(d.docPtr), uint64(pageIdx))
	if err != nil {
		return RenderResult{}, fmt.Errorf("load page %d: %w", opts.Page, err)
	}
	pagePtr := uint32(pageRes[0])
	if pagePtr == 0 {
		return RenderResult{}, fmt.Errorf("load page %d: null page handle", opts.Page)
	}
	defer func() {
		if d.eng.isAliveLocked() {
			_, _ = d.eng.fnClosePage.Call(ctx, uint64(pagePtr))
		}
	}()

	bmpRes, err := ext.fnBitmapCreateEx.Call(ctx, uint64(outW), uint64(outH), pdfiumBitmapBGRA, 0, 0)
	if err != nil {
		return RenderResult{}, fmt.Errorf("create pdfium bitmap: %w", err)
	}
	bmpPtr := uint32(bmpRes[0])
	if bmpPtr == 0 {
		return RenderResult{}, fmt.Errorf("create pdfium bitmap %dx%d: null handle", outW, outH)
	}
	defer func() {
		if d.eng.isAliveLocked() {
			_, _ = ext.fnBitmapDestroy.Call(ctx, uint64(bmpPtr))
		}
	}()

	// White opaque background (0xFFFFFFFF = AARRGGBB).
	if _, err := ext.fnBitmapFillRect.Call(ctx, uint64(bmpPtr), 0, 0, uint64(outW), uint64(outH), 0xFFFFFFFF); err != nil {
		return RenderResult{}, fmt.Errorf("fill pdfium bitmap: %w", err)
	}

	// Render page bitmap; startX/startY may be negative ints encoded as uint64(int32).
	if _, err := ext.fnRenderPageBitmap.Call(
		ctx,
		uint64(bmpPtr),
		uint64(pagePtr),
		uint64(uint32(int32(startX))),
		uint64(uint32(int32(startY))),
		uint64(sizeX),
		uint64(sizeY),
		0,
		pdfiumRenderAnnot,
	); err != nil {
		return RenderResult{}, fmt.Errorf("render page %d bitmap: %w", opts.Page, err)
	}

	bufRes, err := ext.fnBitmapGetBuffer.Call(ctx, uint64(bmpPtr))
	if err != nil || bufRes[0] == 0 {
		return RenderResult{}, fmt.Errorf("get bitmap buffer: %w", err)
	}
	strideRes, err := ext.fnBitmapGetStride.Call(ctx, uint64(bmpPtr))
	if err != nil {
		return RenderResult{}, fmt.Errorf("get bitmap stride: %w", err)
	}
	bufPtr := uint32(bufRes[0])
	stride := int(int32(strideRes[0]))
	if stride < outW*4 {
		return RenderResult{}, fmt.Errorf("invalid bitmap stride %d for width %d", stride, outW)
	}

	rawLen := uint32(stride * outH)
	rawBGRA, ok := mem.Read(bufPtr, rawLen)
	if !ok {
		return RenderResult{}, errors.New("read rendered bitmap buffer from wasm memory failed")
	}

	img := image.NewNRGBA(image.Rect(0, 0, outW, outH))
	for y := 0; y < outH; y++ {
		srcRow := rawBGRA[y*stride : y*stride+outW*4]
		dstRow := img.Pix[y*img.Stride : y*img.Stride+outW*4]
		for x := 0; x < outW*4; x += 4 {
			dstRow[x+0] = srcRow[x+2] // R
			dstRow[x+1] = srcRow[x+1] // G
			dstRow[x+2] = srcRow[x+0] // B
			dstRow[x+3] = srcRow[x+3] // A
		}
	}

	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return RenderResult{}, fmt.Errorf("encode rendered png: %w", err)
	}
	return RenderResult{
		PNG:        out.Bytes(),
		Width:      outW,
		Height:     outH,
		Page:       opts.Page,
		PageLabel:  pageLabel,
		PageWidth:  pageW,
		PageHeight: pageH,
	}, nil
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

package pdfannot

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	pdfiumhost "github.com/signalridge/armari/internal/platform/pdfiumwasm/host"
)

// ReadPageBoxes is a convenience wrapper that opens a temporary Engine, reads
// MediaBox, CropBox, Rotate, display dimensions, and PageLabel for every page
// of pdfPath, and closes the Engine before returning.
func ReadPageBoxes(ctx context.Context, pdfPath string) ([]PageBox, error) {
	eng, err := NewEngine(ctx)
	if err != nil {
		return nil, err
	}
	defer eng.Close()
	return eng.ReadPageBoxes(ctx, pdfPath)
}

// ImportFile is a convenience wrapper that opens a temporary Engine, extracts
// supported PDF annotations from pdfPath in §5.6 coordinates, and closes the Engine.
func ImportFile(ctx context.Context, pdfPath string, opts ImportOptions) ([]ImportedAnnotation, error) {
	eng, err := NewEngine(ctx)
	if err != nil {
		return nil, err
	}
	defer eng.Close()
	return eng.ImportFile(ctx, pdfPath, opts)
}

func (e *Engine) ReadPageBoxes(ctx context.Context, pdfPath string) ([]PageBox, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	doc, cleanup, err := e.openDocLocked(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	count, err := e.pageCountLocked(ctx, doc)
	if err != nil {
		return nil, err
	}
	boxes := make([]PageBox, 0, count)
	for i := 0; i < count; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pb, err := e.readPageBoxLocked(ctx, doc, i)
		if err != nil {
			return nil, err
		}
		boxes = append(boxes, pb)
	}
	return boxes, nil
}

// ImportFile extracts all supported PDF annotations (/Highlight, /Underline,
// /Squiggly, /Text, /FreeText, /Square) from pdfPath and converts their
// coordinates into armari §5.6 page coordinates (CropBox top-left origin,
// after clockwise rotation, PDF points).
func (e *Engine) ImportFile(ctx context.Context, pdfPath string, opts ImportOptions) ([]ImportedAnnotation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	doc, cleanup, err := e.openDocLocked(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	count, err := e.pageCountLocked(ctx, doc)
	if err != nil {
		return nil, err
	}

	var out []ImportedAnnotation
	for pageIdx := 0; pageIdx < count; pageIdx++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pb, err := e.readPageBoxLocked(ctx, doc, pageIdx)
		if err != nil {
			return nil, err
		}

		pagePtr, err := e.loadPageLocked(ctx, doc, pageIdx)
		if err != nil {
			return nil, err
		}

		pageAnnots, extractErr := e.extractPageAnnotsLocked(ctx, pagePtr, pb, opts)
		if e.isAliveLocked() {
			_, _ = e.fnClosePage.Call(context.Background(), uint64(pagePtr))
		}
		if extractErr != nil {
			return nil, fmt.Errorf("pdfannot: page %d: %w", pageIdx+1, extractErr)
		}
		out = append(out, pageAnnots...)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Annotation.SortIndex != out[j].Annotation.SortIndex {
			return out[i].Annotation.SortIndex < out[j].Annotation.SortIndex
		}
		return out[i].Annotation.PageIndex < out[j].Annotation.PageIndex
	})
	return out, nil
}

func (e *Engine) openDocLocked(ctx context.Context, path string) (uint32, func(), error) {
	if !e.isAliveLocked() {
		return 0, nil, ErrEngineClosed
	}

	f, err := os.Open(path)
	if err != nil {
		return 0, nil, fmt.Errorf("pdfannot: open pdf %q: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return 0, nil, fmt.Errorf("pdfannot: stat pdf %q: %w", path, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() || info.Size() <= 0 {
		_ = f.Close()
		return 0, nil, fmt.Errorf("%w: %q", ErrInvalidPDF, path)
	}
	return e.openDocReaderLocked(ctx, f, info.Size(), f, path)
}

// openDocReaderLocked loads a PDF document from an already-opened ReaderAt.
// If ownedFile is non-nil, cleanup closes ownedFile; otherwise the caller retains
// ownership of closing r.
func (e *Engine) openDocReaderLocked(ctx context.Context, r io.ReaderAt, size int64, ownedFile *os.File, label string) (uint32, func(), error) {
	if !e.isAliveLocked() {
		if ownedFile != nil {
			_ = ownedFile.Close()
		}
		return 0, nil, ErrEngineClosed
	}
	if r == nil || size <= 0 {
		if ownedFile != nil {
			_ = ownedFile.Close()
		}
		return 0, nil, fmt.Errorf("%w: %q", ErrInvalidPDF, label)
	}
	if size > math.MaxUint32 {
		if ownedFile != nil {
			_ = ownedFile.Close()
		}
		return 0, nil, fmt.Errorf("pdfannot: pdf %q exceeds 4 GiB limit", label)
	}

	var header [5]byte
	n, _ := r.ReadAt(header[:], 0)
	if n < 5 || !bytes.Equal(header[:], []byte("%PDF-")) {
		if ownedFile != nil {
			_ = ownedFile.Close()
		}
		return 0, nil, fmt.Errorf("%w: missing %%PDF- header in %q", ErrInvalidPDF, label)
	}

	readerID := e.registerReaderAt(r, ownedFile, size)
	faPtr, err := e.alloc(ctx, 12)
	if err != nil {
		e.unregisterReader(readerID)
		return 0, nil, err
	}
	mem := e.mod.Memory()
	mem.WriteUint32Le(faPtr+0, uint32(size))
	mem.WriteUint32Le(faPtr+4, e.getBlockFnPtr)
	mem.WriteUint32Le(faPtr+8, readerID)

	res, err := e.fnLoadCustomDoc.Call(ctx, uint64(faPtr), 0)
	if err != nil {
		e.free(faPtr)
		e.unregisterReader(readerID)
		if !e.isAliveLocked() {
			return 0, nil, fmt.Errorf("%w: load pdf %q: %v", ErrEngineClosed, label, err)
		}
		return 0, nil, fmt.Errorf("pdfannot: load pdf %q: %w", label, err)
	}
	docPtr := uint32(res[0])
	if docPtr == 0 {
		e.free(faPtr)
		e.unregisterReader(readerID)
		var code uint64
		if e.isAliveLocked() && e.fnGetLastError != nil {
			if errRes, gerr := e.fnGetLastError.Call(context.Background()); gerr == nil && len(errRes) > 0 {
				code = errRes[0]
			}
		}
		return 0, nil, fmt.Errorf("%w: %s (code %d)", ErrInvalidPDF, pdfiumhost.ErrorString(code), code)
	}

	cleanup := func() {
		if e.isAliveLocked() {
			_, _ = e.fnCloseDoc.Call(context.Background(), uint64(docPtr))
			e.free(faPtr)
		}
		e.unregisterReader(readerID)
	}
	return docPtr, cleanup, nil
}

func (e *Engine) pageCountLocked(ctx context.Context, docPtr uint32) (int, error) {
	res, err := e.fnGetPageCount.Call(ctx, uint64(docPtr))
	if err != nil {
		return 0, fmt.Errorf("pdfannot: get page count: %w", err)
	}
	return int(int32(res[0])), nil
}

func (e *Engine) loadPageLocked(ctx context.Context, docPtr uint32, pageIdx int) (uint32, error) {
	res, err := e.fnLoadPage.Call(ctx, uint64(docPtr), uint64(pageIdx))
	if err != nil {
		return 0, fmt.Errorf("pdfannot: load page %d: %w", pageIdx+1, err)
	}
	pagePtr := uint32(res[0])
	if pagePtr == 0 {
		return 0, fmt.Errorf("pdfannot: load page %d returned null handle", pageIdx+1)
	}
	return pagePtr, nil
}

func (e *Engine) readPageBoxLocked(ctx context.Context, docPtr uint32, pageIdx int) (PageBox, error) {
	pagePtr, err := e.loadPageLocked(ctx, docPtr, pageIdx)
	if err != nil {
		return PageBox{}, err
	}
	defer func() {
		if e.isAliveLocked() {
			_, _ = e.fnClosePage.Call(context.Background(), uint64(pagePtr))
		}
	}()

	rotRes, err := e.fnPageGetRotation.Call(ctx, uint64(pagePtr))
	if err != nil {
		if !e.isAliveLocked() {
			return PageBox{}, fmt.Errorf("%w: get page %d rotation: %v", ErrEngineClosed, pageIdx+1, err)
		}
		return PageBox{}, fmt.Errorf("pdfannot: get page %d rotation: %w", pageIdx+1, err)
	}
	rotSteps := int(int32(rotRes[0]))
	if rotSteps < 0 || rotSteps > 3 {
		rotSteps = 0
	}
	rotateDeg := rotSteps * 90

	boxPtr, err := e.alloc(ctx, 16)
	if err != nil {
		return PageBox{}, err
	}
	defer e.free(boxPtr)

	readBox := func(fn func(context.Context, ...uint64) ([]uint64, error)) ([4]float64, bool) {
		res, callErr := fn(ctx, uint64(pagePtr), uint64(boxPtr), uint64(boxPtr+4), uint64(boxPtr+8), uint64(boxPtr+12))
		if callErr != nil || len(res) == 0 || res[0] == 0 {
			return [4]float64{}, false
		}
		mem := e.mod.Memory()
		lBits, ok1 := mem.ReadUint32Le(boxPtr)
		bBits, ok2 := mem.ReadUint32Le(boxPtr + 4)
		rBits, ok3 := mem.ReadUint32Le(boxPtr + 8)
		tBits, ok4 := mem.ReadUint32Le(boxPtr + 12)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return [4]float64{}, false
		}
		l := float64(math.Float32frombits(lBits))
		b := float64(math.Float32frombits(bBits))
		r := float64(math.Float32frombits(rBits))
		t := float64(math.Float32frombits(tBits))
		if l > r {
			l, r = r, l
		}
		if b > t {
			b, t = t, b
		}
		if r-l <= 0 || t-b <= 0 {
			return [4]float64{}, false
		}
		return [4]float64{l, b, r, t}, true
	}

	// FPDF_GetPageBoundingBox walks /Pages parent inheritance and returns the
	// effective CropBox ∩ MediaBox as FS_RECTF (left +0, top +4, right +8, bottom +12).
	readEffectiveBox := func() ([4]float64, bool) {
		if e.fnGetPageBoundingBox == nil {
			return [4]float64{}, false
		}
		res, callErr := e.fnGetPageBoundingBox.Call(ctx, uint64(pagePtr), uint64(boxPtr))
		if callErr != nil || len(res) == 0 || res[0] == 0 {
			return [4]float64{}, false
		}
		mem := e.mod.Memory()
		lBits, ok1 := mem.ReadUint32Le(boxPtr)
		tBits, ok2 := mem.ReadUint32Le(boxPtr + 4)
		rBits, ok3 := mem.ReadUint32Le(boxPtr + 8)
		bBits, ok4 := mem.ReadUint32Le(boxPtr + 12)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return [4]float64{}, false
		}
		l := float64(math.Float32frombits(lBits))
		t := float64(math.Float32frombits(tBits))
		r := float64(math.Float32frombits(rBits))
		b := float64(math.Float32frombits(bBits))
		if l > r {
			l, r = r, l
		}
		if b > t {
			b, t = t, b
		}
		if r-l <= 0 || t-b <= 0 {
			return [4]float64{}, false
		}
		return [4]float64{l, b, r, t}, true
	}

	mediaBox, hasMedia := readBox(e.fnPageGetMediaBox.Call)
	cropBox, hasCrop := readBox(e.fnPageGetCropBox.Call)

	if !hasMedia || !hasCrop {
		if effBox, hasEff := readEffectiveBox(); hasEff {
			if !hasCrop {
				cropBox = effBox
				hasCrop = true
			}
			if !hasMedia {
				mediaBox = effBox
				hasMedia = true
			}
		}
	}

	if !hasMedia && hasCrop {
		mediaBox = cropBox
		hasMedia = true
	}
	if !hasMedia {
		// Fall back to display page size from FPDF_GetPageSizeByIndexF.
		var w, h float64
		if e.fnGetPageSizeF != nil {
			if szRes, serr := e.fnGetPageSizeF.Call(ctx, uint64(docPtr), uint64(pageIdx), uint64(boxPtr)); serr == nil && szRes[0] != 0 {
				mem := e.mod.Memory()
				if wBits, ok := mem.ReadUint32Le(boxPtr); ok {
					w = float64(math.Float32frombits(wBits))
				}
				if hBits, ok := mem.ReadUint32Le(boxPtr + 4); ok {
					h = float64(math.Float32frombits(hBits))
				}
			}
		}
		if w <= 0 || h <= 0 {
			w, h = 612, 792
		}
		if rotateDeg == 90 || rotateDeg == 270 {
			w, h = h, w
		}
		mediaBox = [4]float64{0, 0, w, h}
	}
	if !hasCrop {
		cropBox = mediaBox
	} else {
		// Intersect CropBox with MediaBox per PDF spec ISO 32000-1 §14.11.2.
		ix1 := math.Max(cropBox[0], mediaBox[0])
		iy1 := math.Max(cropBox[1], mediaBox[1])
		ix2 := math.Min(cropBox[2], mediaBox[2])
		iy2 := math.Min(cropBox[3], mediaBox[3])
		if ix2 > ix1 && iy2 > iy1 {
			cropBox = [4]float64{ix1, iy1, ix2, iy2}
		}
	}

	rotW, rotH, err := docjson.RotatedPageSize(cropBox, rotateDeg)
	if err != nil {
		return PageBox{}, err
	}

	pageLabel := e.readPageLabelLocked(ctx, docPtr, pageIdx)
	return PageBox{
		PageIndex:     pageIdx,
		MediaBox:      mediaBox,
		CropBox:       cropBox,
		Rotate:        rotateDeg,
		RotatedWidth:  rotW,
		RotatedHeight: rotH,
		PageLabel:     pageLabel,
	}, nil
}

func (e *Engine) readPageLabelLocked(ctx context.Context, docPtr uint32, pageIdx int) string {
	if e.fnGetPageLabel == nil {
		return ""
	}
	lenRes, err := e.fnGetPageLabel.Call(ctx, uint64(docPtr), uint64(pageIdx), 0, 0)
	if err != nil || len(lenRes) == 0 {
		return ""
	}
	byteLen := uint32(lenRes[0])
	if byteLen <= 2 {
		return ""
	}
	bufPtr, err := e.alloc(ctx, byteLen)
	if err != nil {
		return ""
	}
	defer e.free(bufPtr)
	if _, err := e.fnGetPageLabel.Call(ctx, uint64(docPtr), uint64(pageIdx), uint64(bufPtr), uint64(byteLen)); err != nil {
		return ""
	}
	raw, ok := e.mod.Memory().Read(bufPtr, byteLen)
	if !ok {
		return ""
	}
	return strings.TrimSpace(pdfiumhost.DecodeUTF16LE(raw))
}

func (e *Engine) extractPageAnnotsLocked(
	ctx context.Context,
	pagePtr uint32,
	pb PageBox,
	opts ImportOptions,
) ([]ImportedAnnotation, error) {
	cntRes, err := e.fnPageGetAnnotCount.Call(ctx, uint64(pagePtr))
	if err != nil {
		return nil, fmt.Errorf("get annotation count: %w", err)
	}
	count := int(int32(cntRes[0]))
	if count <= 0 {
		return nil, nil
	}

	// Lazily load FPDFText page only if needed to extract underlying text for highlights/underlines.
	var textPagePtr uint32
	defer func() {
		if textPagePtr != 0 && e.isAliveLocked() && e.fnTextClosePage != nil {
			_, _ = e.fnTextClosePage.Call(context.Background(), uint64(textPagePtr))
		}
	}()
	ensureTextPage := func() uint32 {
		if opts.SkipTextExtraction || e.fnTextLoadPage == nil || e.fnTextGetBoundedText == nil {
			return 0
		}
		if textPagePtr != 0 {
			return textPagePtr
		}
		tpRes, err := e.fnTextLoadPage.Call(ctx, uint64(pagePtr))
		if err == nil && len(tpRes) > 0 {
			textPagePtr = uint32(tpRes[0])
		}
		return textPagePtr
	}

	// Scratch buffers: 16 bytes for FS_RECTF, 32 bytes for FS_QUADPOINTSF, 16 bytes for RGBA uint32s.
	scratchPtr, err := e.alloc(ctx, 64)
	if err != nil {
		return nil, err
	}
	defer e.free(scratchPtr)
	rectBufPtr := scratchPtr
	quadBufPtr := scratchPtr + 16
	colorBufPtr := scratchPtr + 48

	var out []ImportedAnnotation
	for i := 0; i < count; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		aRes, err := e.fnPageGetAnnot.Call(ctx, uint64(pagePtr), uint64(i))
		if err != nil || len(aRes) == 0 || aRes[0] == 0 {
			continue
		}
		annotPtr := uint32(aRes[0])

		imp, ok, parseErr := e.readSingleAnnotLocked(ctx, annotPtr, pb, opts, rectBufPtr, quadBufPtr, colorBufPtr, ensureTextPage)
		if e.isAliveLocked() {
			_, _ = e.fnPageCloseAnnot.Call(context.Background(), uint64(annotPtr))
		}
		if parseErr != nil {
			return nil, parseErr
		}
		if ok {
			out = append(out, imp)
		}
	}
	return out, nil
}

func (e *Engine) readSingleAnnotLocked(
	ctx context.Context,
	annotPtr uint32,
	pb PageBox,
	opts ImportOptions,
	rectBufPtr, quadBufPtr, colorBufPtr uint32,
	ensureTextPage func() uint32,
) (ImportedAnnotation, bool, error) {
	subRes, err := e.fnAnnotGetSubtype.Call(ctx, uint64(annotPtr))
	if err != nil || len(subRes) == 0 {
		return ImportedAnnotation{}, false, nil
	}
	subtype := int(int32(subRes[0]))
	armariType, subtypeName, supported := mapPDFSubtype(subtype)
	if !supported {
		return ImportedAnnotation{}, false, nil
	}

	mem := e.mod.Memory()

	// Extract quads when present (Highlight / Underline / Squiggly), otherwise fall back to /Rect.
	var rects []model.Rect
	var pdfBoxes [][4]float64

	if armariType == "highlight" || armariType == "underline" {
		if qcRes, qerr := e.fnAnnotCountAttachPts.Call(ctx, uint64(annotPtr)); qerr == nil && len(qcRes) > 0 {
			quadCount := int(int32(qcRes[0]))
			for q := 0; q < quadCount; q++ {
				okRes, gerr := e.fnAnnotGetAttachPts.Call(ctx, uint64(annotPtr), uint64(q), uint64(quadBufPtr))
				if gerr != nil || len(okRes) == 0 || okRes[0] == 0 {
					continue
				}
				var quad [8]float64
				rawQuad, ok := mem.Read(quadBufPtr, 32)
				if !ok {
					continue
				}
				minX, maxX := math.Inf(1), math.Inf(-1)
				minY, maxY := math.Inf(1), math.Inf(-1)
				for k := 0; k < 8; k++ {
					v := float64(math.Float32frombits(binary.LittleEndian.Uint32(rawQuad[k*4 : k*4+4])))
					quad[k] = v
					if k%2 == 0 {
						minX = math.Min(minX, v)
						maxX = math.Max(maxX, v)
					} else {
						minY = math.Min(minY, v)
						maxY = math.Max(maxY, v)
					}
				}
				r, rerr := QuadPointsToRect(quad, pb.CropBox, pb.Rotate)
				if rerr == nil {
					rects = append(rects, r)
					pdfBoxes = append(pdfBoxes, [4]float64{minX, minY, maxX, maxY})
				}
			}
		}
	}

	if len(rects) == 0 {
		okRes, rerr := e.fnAnnotGetRect.Call(ctx, uint64(annotPtr), uint64(rectBufPtr))
		if rerr == nil && len(okRes) > 0 && okRes[0] != 0 {
			rawRect, ok := mem.Read(rectBufPtr, 16)
			if ok {
				// FS_RECTF layout: left (+0), top (+4), right (+8), bottom (+12).
				left := float64(math.Float32frombits(binary.LittleEndian.Uint32(rawRect[0:4])))
				top := float64(math.Float32frombits(binary.LittleEndian.Uint32(rawRect[4:8])))
				right := float64(math.Float32frombits(binary.LittleEndian.Uint32(rawRect[8:12])))
				bottom := float64(math.Float32frombits(binary.LittleEndian.Uint32(rawRect[12:16])))
				pdfRect := [4]float64{
					math.Min(left, right),
					math.Min(bottom, top),
					math.Max(left, right),
					math.Max(bottom, top),
				}
				r, ferr := FromPDFRect(pdfRect, pb.CropBox, pb.Rotate)
				if ferr == nil {
					rects = append(rects, r)
					pdfBoxes = append(pdfBoxes, pdfRect)
				}
			}
		}
	}

	contents := strings.TrimSpace(e.readAnnotStringLocked(ctx, annotPtr, "Contents"))
	if contents == "" && e.fnAnnotGetLinkedAnnot != nil {
		if keyPtr, kerr := e.allocCString(ctx, "Popup"); kerr == nil {
			pRes, perr := e.fnAnnotGetLinkedAnnot.Call(ctx, uint64(annotPtr), uint64(keyPtr))
			e.free(keyPtr)
			if perr == nil && len(pRes) > 0 && pRes[0] != 0 {
				popupPtr := uint32(pRes[0])
				contents = strings.TrimSpace(e.readAnnotStringLocked(ctx, popupPtr, "Contents"))
				if e.isAliveLocked() {
					_, _ = e.fnPageCloseAnnot.Call(context.Background(), uint64(popupPtr))
				}
			}
		}
	}

	author := strings.TrimSpace(e.readAnnotStringLocked(ctx, annotPtr, "T"))
	pdfName := strings.TrimSpace(e.readAnnotStringLocked(ctx, annotPtr, "NM"))
	createdAt := parsePDFDate(e.readAnnotStringLocked(ctx, annotPtr, "CreationDate"))
	updatedAt := parsePDFDate(e.readAnnotStringLocked(ctx, annotPtr, "M"))
	if updatedAt == 0 {
		updatedAt = createdAt
	}
	if createdAt == 0 {
		createdAt = updatedAt
	}

	colorName := "yellow"
	rawColorHex := ""
	if rgb, ok := e.readAnnotColorLocked(ctx, annotPtr, colorBufPtr); ok {
		rawColorHex = rgb.Hex()
		colorName = RGBToColorName(rgb)
	}

	var quotedText string
	if (armariType == "highlight" || armariType == "underline") && len(pdfBoxes) > 0 {
		if tp := ensureTextPage(); tp != 0 {
			quotedText = e.extractBoundedTextLocked(ctx, tp, pdfBoxes)
		}
	}

	ann := model.Annotation{
		AttachmentID: opts.AttachmentID,
		Type:         armariType,
		Text:         quotedText,
		Comment:      contents,
		Color:        colorName,
		PageIndex:    pb.PageIndex,
		PageLabel:    pb.PageLabel,
		Rects:        rects,
		SortIndex:    BuildSortIndex(pb.PageIndex, rects),
		CreatedAt:    createdAt,
		UpdatedAt:    updatedAt,
	}

	return ImportedAnnotation{
		Annotation:  ann,
		Subtype:     subtypeName,
		Author:      author,
		PDFName:     pdfName,
		RawColorHex: rawColorHex,
		Fingerprint: AnnotationFingerprint(ann),
	}, true, nil
}

func (e *Engine) extractBoundedTextLocked(ctx context.Context, textPagePtr uint32, pdfBoxes [][4]float64) string {
	var parts []string
	for _, b := range pdfBoxes {
		// Expand slightly by 1 pt to capture edge glyphs whose tight bounds touch quad borders.
		left := b[0] - 1.0
		bottom := b[1] - 1.0
		right := b[2] + 1.0
		top := b[3] + 1.0

		cntRes, err := e.fnTextGetBoundedText.Call(
			ctx,
			uint64(textPagePtr),
			math.Float64bits(left),
			math.Float64bits(top),
			math.Float64bits(right),
			math.Float64bits(bottom),
			0,
			0,
		)
		if err != nil || len(cntRes) == 0 {
			continue
		}
		u16Count := int(int32(cntRes[0]))
		if u16Count <= 0 {
			continue
		}
		bufChars := uint32(u16Count + 1)
		bufPtr, err := e.alloc(ctx, bufChars*2)
		if err != nil {
			continue
		}
		_, err = e.fnTextGetBoundedText.Call(
			ctx,
			uint64(textPagePtr),
			math.Float64bits(left),
			math.Float64bits(top),
			math.Float64bits(right),
			math.Float64bits(bottom),
			uint64(bufPtr),
			uint64(bufChars),
		)
		if err == nil {
			if raw, ok := e.mod.Memory().Read(bufPtr, bufChars*2); ok {
				s := strings.Join(strings.Fields(pdfiumhost.DecodeUTF16LE(raw)), " ")
				if s != "" {
					parts = append(parts, s)
				}
			}
		}
		e.free(bufPtr)
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func (e *Engine) readAnnotStringLocked(ctx context.Context, annotPtr uint32, key string) string {
	keyPtr, err := e.allocCString(ctx, key)
	if err != nil {
		return ""
	}
	defer e.free(keyPtr)

	lenRes, err := e.fnAnnotGetStringValue.Call(ctx, uint64(annotPtr), uint64(keyPtr), 0, 0)
	if err != nil || len(lenRes) == 0 {
		return ""
	}
	byteLen := uint32(lenRes[0])
	if byteLen <= 2 {
		return ""
	}
	bufPtr, err := e.alloc(ctx, byteLen)
	if err != nil {
		return ""
	}
	defer e.free(bufPtr)

	if _, err := e.fnAnnotGetStringValue.Call(ctx, uint64(annotPtr), uint64(keyPtr), uint64(bufPtr), uint64(byteLen)); err != nil {
		return ""
	}
	raw, ok := e.mod.Memory().Read(bufPtr, byteLen)
	if !ok {
		return ""
	}
	return pdfiumhost.DecodeUTF16LE(raw)
}

func (e *Engine) readAnnotColorLocked(ctx context.Context, annotPtr, colorBufPtr uint32) (RGB, bool) {
	mem := e.mod.Memory()
	for _, colorType := range []uint64{fpdfAnnotColorTypeColor, fpdfAnnotColorTypeInteriorColor} {
		res, err := e.fnAnnotGetColor.Call(
			ctx,
			uint64(annotPtr),
			colorType,
			uint64(colorBufPtr),
			uint64(colorBufPtr+4),
			uint64(colorBufPtr+8),
			uint64(colorBufPtr+12),
		)
		if err != nil || len(res) == 0 || res[0] == 0 {
			continue
		}
		r, ok1 := mem.ReadUint32Le(colorBufPtr)
		g, ok2 := mem.ReadUint32Le(colorBufPtr + 4)
		b, ok3 := mem.ReadUint32Le(colorBufPtr + 8)
		if ok1 && ok2 && ok3 {
			return RGB{R: uint8(r), G: uint8(g), B: uint8(b)}, true
		}
	}
	return RGB{}, false
}

func mapPDFSubtype(subtype int) (armariType, subtypeName string, supported bool) {
	switch subtype {
	case fpdfAnnotHighlight:
		return "highlight", "Highlight", true
	case fpdfAnnotUnderline:
		return "underline", "Underline", true
	case fpdfAnnotSquiggly:
		return "underline", "Squiggly", true
	case fpdfAnnotText:
		return "note", "Text", true
	case fpdfAnnotFreeText:
		return "note", "FreeText", true
	case fpdfAnnotSquare:
		return "image", "Square", true
	default:
		return "", "", false
	}
}

func parsePDFDate(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	s = strings.TrimPrefix(s, "D:")
	if len(s) < 4 {
		return 0
	}

	// Split date/time digits from optional timezone suffix ('Z', '+', or '-')
	// so minute-precision dates like D:202403151020+09'00' keep their offset.
	datePart := s
	tzPart := ""
	if tzIdx := strings.IndexAny(s[4:], "+-Zz"); tzIdx >= 0 {
		datePart = s[:4+tzIdx]
		tzPart = s[4+tzIdx:]
	}

	parse2 := func(idx, def int) int {
		if len(datePart) < idx+2 {
			return def
		}
		v, err := strconv.Atoi(datePart[idx : idx+2])
		if err != nil {
			return def
		}
		return v
	}
	year, err := strconv.Atoi(datePart[0:4])
	if err != nil || year < 1970 || year > 9999 {
		return 0
	}
	month := parse2(4, 1)
	day := parse2(6, 1)
	hour := parse2(8, 0)
	minute := parse2(10, 0)
	sec := parse2(12, 0)

	loc := time.UTC
	if len(tzPart) > 0 && (tzPart[0] == '+' || tzPart[0] == '-') {
		sign := 1
		if tzPart[0] == '-' {
			sign = -1
		}
		digits := strings.ReplaceAll(tzPart[1:], "'", "")
		var offH, offM int
		if len(digits) >= 2 {
			offH, _ = strconv.Atoi(digits[0:2])
		}
		if len(digits) >= 4 {
			offM, _ = strconv.Atoi(digits[2:4])
		}
		loc = time.FixedZone("", sign*(offH*3600+offM*60))
	}
	t := time.Date(year, time.Month(month), day, hour, minute, sec, 0, loc)
	return t.UnixMilli()
}

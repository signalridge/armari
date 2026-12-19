package pdftext

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf16"

	wazeroapi "github.com/tetratelabs/wazero/api"

	pdfiumhost "github.com/signalridge/armari/internal/platform/pdfiumwasm/host"
)

const (
	pdfiumPageObjText    = 1
	pdfiumPageObjPath    = 2
	pdfiumPageObjImage   = 3
	pdfiumPageObjShading = 4
	pdfiumPageObjForm    = 5

	pdfiumFontFlagItalic    = 1 << 6  // PDF descriptor Italic flag.
	pdfiumFontFlagForceBold = 1 << 18 // PDF descriptor ForceBold flag.

	maxBookmarkDepth      = 8
	maxBookmarkNodes      = 2000
	maxStructTreeDepth    = 24
	maxStructTreeNodes    = 4000
	maxPageObjectsPerPage = 8000
)

type wasmExtFuncs struct {
	fnTextFontWeight      wazeroapi.Function
	fnTextLooseCharBox    wazeroapi.Function
	fnTextHasUnicodeError wazeroapi.Function
	fnTextIsGenerated     wazeroapi.Function
	fnTextGetTextObj      wazeroapi.Function

	fnGetPageLabel     wazeroapi.Function
	fnBookmarkFirst    wazeroapi.Function
	fnBookmarkNext     wazeroapi.Function
	fnBookmarkTitle    wazeroapi.Function
	fnBookmarkDest     wazeroapi.Function
	fnBookmarkAction   wazeroapi.Function
	fnActionGetDest    wazeroapi.Function
	fnDestGetPageIndex wazeroapi.Function

	fnStructTreeGet         wazeroapi.Function
	fnStructTreeClose       wazeroapi.Function
	fnStructTreeCount       wazeroapi.Function
	fnStructTreeChild       wazeroapi.Function
	fnStructElemType        wazeroapi.Function
	fnStructElemActualText  wazeroapi.Function
	fnStructElemAltText     wazeroapi.Function
	fnStructElemMCID        wazeroapi.Function
	fnStructElemMCIDCount   wazeroapi.Function
	fnStructElemMCIDAtIndex wazeroapi.Function
	fnStructElemCount       wazeroapi.Function
	fnStructElemChild       wazeroapi.Function

	fnPageCountObjects wazeroapi.Function
	fnPageGetObject    wazeroapi.Function
	fnPageObjType      wazeroapi.Function
	fnPageObjBounds    wazeroapi.Function
	fnPageObjGetMCID   wazeroapi.Function
	fnFormObjCount     wazeroapi.Function
	fnFormObjGet       wazeroapi.Function

	fnRenderPageBitmap wazeroapi.Function
	fnBitmapCreateEx   wazeroapi.Function
	fnBitmapFillRect   wazeroapi.Function
	fnBitmapGetBuffer  wazeroapi.Function
	fnBitmapGetStride  wazeroapi.Function
	fnBitmapDestroy    wazeroapi.Function
}

func (f *wasmExtFuncs) bind(mod wazeroapi.Module) {
	f.fnTextFontWeight = mod.ExportedFunction("FPDFText_GetFontWeight")
	f.fnTextLooseCharBox = mod.ExportedFunction("FPDFText_GetLooseCharBox")
	f.fnTextHasUnicodeError = mod.ExportedFunction("FPDFText_HasUnicodeMapError")
	f.fnTextIsGenerated = mod.ExportedFunction("FPDFText_IsGenerated")
	f.fnTextGetTextObj = mod.ExportedFunction("FPDFText_GetTextObject")

	f.fnGetPageLabel = mod.ExportedFunction("FPDF_GetPageLabel")
	f.fnBookmarkFirst = mod.ExportedFunction("FPDFBookmark_GetFirstChild")
	f.fnBookmarkNext = mod.ExportedFunction("FPDFBookmark_GetNextSibling")
	f.fnBookmarkTitle = mod.ExportedFunction("FPDFBookmark_GetTitle")
	f.fnBookmarkDest = mod.ExportedFunction("FPDFBookmark_GetDest")
	f.fnBookmarkAction = mod.ExportedFunction("FPDFBookmark_GetAction")
	f.fnActionGetDest = mod.ExportedFunction("FPDFAction_GetDest")
	f.fnDestGetPageIndex = mod.ExportedFunction("FPDFDest_GetDestPageIndex")

	f.fnStructTreeGet = mod.ExportedFunction("FPDF_StructTree_GetForPage")
	f.fnStructTreeClose = mod.ExportedFunction("FPDF_StructTree_Close")
	f.fnStructTreeCount = mod.ExportedFunction("FPDF_StructTree_CountChildren")
	f.fnStructTreeChild = mod.ExportedFunction("FPDF_StructTree_GetChildAtIndex")
	f.fnStructElemType = mod.ExportedFunction("FPDF_StructElement_GetType")
	f.fnStructElemActualText = mod.ExportedFunction("FPDF_StructElement_GetActualText")
	f.fnStructElemAltText = mod.ExportedFunction("FPDF_StructElement_GetAltText")
	f.fnStructElemMCID = mod.ExportedFunction("FPDF_StructElement_GetMarkedContentID")
	f.fnStructElemMCIDCount = mod.ExportedFunction("FPDF_StructElement_GetMarkedContentIdCount")
	f.fnStructElemMCIDAtIndex = mod.ExportedFunction("FPDF_StructElement_GetMarkedContentIdAtIndex")
	f.fnStructElemCount = mod.ExportedFunction("FPDF_StructElement_CountChildren")
	f.fnStructElemChild = mod.ExportedFunction("FPDF_StructElement_GetChildAtIndex")

	f.fnPageCountObjects = mod.ExportedFunction("FPDFPage_CountObjects")
	f.fnPageGetObject = mod.ExportedFunction("FPDFPage_GetObject")
	f.fnPageObjType = mod.ExportedFunction("FPDFPageObj_GetType")
	f.fnPageObjBounds = mod.ExportedFunction("FPDFPageObj_GetBounds")
	f.fnPageObjGetMCID = mod.ExportedFunction("FPDFPageObj_GetMarkedContentID")
	f.fnFormObjCount = mod.ExportedFunction("FPDFFormObj_CountObjects")
	f.fnFormObjGet = mod.ExportedFunction("FPDFFormObj_GetObject")

	f.fnRenderPageBitmap = mod.ExportedFunction("FPDF_RenderPageBitmap")
	f.fnBitmapCreateEx = mod.ExportedFunction("FPDFBitmap_CreateEx")
	f.fnBitmapFillRect = mod.ExportedFunction("FPDFBitmap_FillRect")
	f.fnBitmapGetBuffer = mod.ExportedFunction("FPDFBitmap_GetBuffer")
	f.fnBitmapGetStride = mod.ExportedFunction("FPDFBitmap_GetStride")
	f.fnBitmapDestroy = mod.ExportedFunction("FPDFBitmap_Destroy")
}

// ExtractLayout opens path once and returns full document layout information
// including embedded bookmarks, page labels, worker-aggregated words, vector
// rules, figure boxes, and tagged PDF structure trees.
func (e *inProcessPDFium) ExtractLayout(ctx context.Context, path string, maxPages int) (LayoutResult, error) {
	doc, err := e.open(ctx, path)
	if err != nil {
		return LayoutResult{}, err
	}
	defer doc.Close()

	count, err := doc.PageCount(ctx)
	if err != nil {
		return LayoutResult{}, err
	}
	meta, err := doc.ExtractMetadata(ctx)
	if err != nil {
		return LayoutResult{}, err
	}
	bookmarks, pages, err := doc.extractLayoutPages(ctx, maxPages)
	if err != nil {
		return LayoutResult{}, err
	}
	return LayoutResult{
		PageCount: count,
		Metadata:  meta,
		Bookmarks: bookmarks,
		Pages:     pages,
	}, nil
}

func (d *inProcessDocument) readUTF16LELocked(ctx context.Context, call func(bufPtr, bufLen uint32) (uint32, error)) string {
	byteLen, err := call(0, 0)
	if err != nil || byteLen <= 2 || byteLen > 1<<20 {
		return ""
	}
	bufPtr, err := d.eng.alloc(ctx, byteLen)
	if err != nil {
		return ""
	}
	defer d.eng.free(ctx, bufPtr)

	written, err := call(bufPtr, byteLen)
	if err != nil || written <= 2 {
		return ""
	}
	if written > byteLen {
		written = byteLen
	}
	raw, ok := d.eng.mod.Memory().Read(bufPtr, written)
	if !ok {
		return ""
	}
	return strings.TrimSpace(pdfiumhost.DecodeUTF16LE(raw))
}

func (d *inProcessDocument) readPageLabelLocked(ctx context.Context, pageIdx int) string {
	fn := d.eng.ext.fnGetPageLabel
	if fn == nil {
		return ""
	}
	return d.readUTF16LELocked(ctx, func(bufPtr, bufLen uint32) (uint32, error) {
		res, err := fn.Call(ctx, uint64(d.docPtr), uint64(pageIdx), uint64(bufPtr), uint64(bufLen))
		if err != nil {
			return 0, err
		}
		return uint32(res[0]), nil
	})
}

func (d *inProcessDocument) extractBookmarksLocked(ctx context.Context) []Bookmark {
	ext := &d.eng.ext
	if ext.fnBookmarkFirst == nil || ext.fnBookmarkNext == nil || ext.fnBookmarkTitle == nil {
		return nil
	}
	visited := make(map[uint32]struct{})
	total := 0

	var walk func(parent uint32, level int) []Bookmark
	walk = func(parent uint32, level int) []Bookmark {
		if level > maxBookmarkDepth || total >= maxBookmarkNodes {
			return nil
		}
		res, err := ext.fnBookmarkFirst.Call(ctx, uint64(d.docPtr), uint64(parent))
		if err != nil {
			return nil
		}
		cur := uint32(res[0])
		var out []Bookmark
		for cur != 0 && total < maxBookmarkNodes {
			if _, seen := visited[cur]; seen {
				break
			}
			visited[cur] = struct{}{}
			total++

			title := d.readUTF16LELocked(ctx, func(bufPtr, bufLen uint32) (uint32, error) {
				r, e := ext.fnBookmarkTitle.Call(ctx, uint64(cur), uint64(bufPtr), uint64(bufLen))
				if e != nil {
					return 0, e
				}
				return uint32(r[0]), nil
			})
			page := d.resolveBookmarkPageLocked(ctx, cur)
			var children []Bookmark
			if level < maxBookmarkDepth {
				children = walk(cur, level+1)
			}
			if title != "" || len(children) > 0 {
				out = append(out, Bookmark{
					Title:    title,
					Page:     page,
					Level:    level,
					Children: children,
				})
			}

			nRes, nErr := ext.fnBookmarkNext.Call(ctx, uint64(d.docPtr), uint64(cur))
			if nErr != nil {
				break
			}
			cur = uint32(nRes[0])
		}
		return out
	}

	return walk(0, 1)
}

func (d *inProcessDocument) resolveBookmarkPageLocked(ctx context.Context, bmPtr uint32) int {
	ext := &d.eng.ext
	if ext.fnDestGetPageIndex == nil {
		return 0
	}
	var dest uint32
	if ext.fnBookmarkDest != nil {
		if r, err := ext.fnBookmarkDest.Call(ctx, uint64(d.docPtr), uint64(bmPtr)); err == nil {
			dest = uint32(r[0])
		}
	}
	if dest == 0 && ext.fnBookmarkAction != nil && ext.fnActionGetDest != nil {
		if ar, err := ext.fnBookmarkAction.Call(ctx, uint64(bmPtr)); err == nil && ar[0] != 0 {
			if dr, err2 := ext.fnActionGetDest.Call(ctx, uint64(d.docPtr), ar[0]); err2 == nil {
				dest = uint32(dr[0])
			}
		}
	}
	if dest == 0 {
		return 0
	}
	pr, err := ext.fnDestGetPageIndex.Call(ctx, uint64(d.docPtr), uint64(dest))
	if err != nil {
		return 0
	}
	idx := int(int32(pr[0]))
	if idx < 0 {
		return 0
	}
	return idx + 1
}

func (d *inProcessDocument) extractStructTreeLocked(ctx context.Context, pagePtr uint32) []StructNode {
	ext := &d.eng.ext
	if ext.fnStructTreeGet == nil || ext.fnStructTreeClose == nil || ext.fnStructTreeCount == nil || ext.fnStructTreeChild == nil {
		return nil
	}
	tr, err := ext.fnStructTreeGet.Call(ctx, uint64(pagePtr))
	if err != nil || tr[0] == 0 {
		return nil
	}
	treePtr := uint32(tr[0])
	defer func() {
		if d.eng.isAliveLocked() {
			_, _ = ext.fnStructTreeClose.Call(ctx, uint64(treePtr))
		}
	}()

	cr, err := ext.fnStructTreeCount.Call(ctx, uint64(treePtr))
	if err != nil {
		return nil
	}
	rootCount := int(int32(cr[0]))
	if rootCount <= 0 {
		return nil
	}

	visited := make(map[uint32]struct{})
	total := 0

	var readElem func(elemPtr uint32, depth int) (StructNode, bool)
	readElem = func(elemPtr uint32, depth int) (StructNode, bool) {
		if elemPtr == 0 || depth > maxStructTreeDepth || total >= maxStructTreeNodes {
			return StructNode{}, false
		}
		if _, seen := visited[elemPtr]; seen {
			return StructNode{}, false
		}
		visited[elemPtr] = struct{}{}
		total++

		node := StructNode{}
		if ext.fnStructElemType != nil {
			node.Type = d.readUTF16LELocked(ctx, func(bufPtr, bufLen uint32) (uint32, error) {
				r, e := ext.fnStructElemType.Call(ctx, uint64(elemPtr), uint64(bufPtr), uint64(bufLen))
				if e != nil {
					return 0, e
				}
				return uint32(r[0]), nil
			})
		}
		if ext.fnStructElemActualText != nil {
			node.ActualText = d.readUTF16LELocked(ctx, func(bufPtr, bufLen uint32) (uint32, error) {
				r, e := ext.fnStructElemActualText.Call(ctx, uint64(elemPtr), uint64(bufPtr), uint64(bufLen))
				if e != nil {
					return 0, e
				}
				return uint32(r[0]), nil
			})
		}
		if ext.fnStructElemAltText != nil {
			node.AltText = d.readUTF16LELocked(ctx, func(bufPtr, bufLen uint32) (uint32, error) {
				r, e := ext.fnStructElemAltText.Call(ctx, uint64(elemPtr), uint64(bufPtr), uint64(bufLen))
				if e != nil {
					return 0, e
				}
				return uint32(r[0]), nil
			})
		}
		if ext.fnStructElemMCIDCount != nil && ext.fnStructElemMCIDAtIndex != nil {
			if mr, err := ext.fnStructElemMCIDCount.Call(ctx, uint64(elemPtr)); err == nil {
				mc := int(int32(mr[0]))
				for mi := 0; mi < mc && mi < 128; mi++ {
					if vr, err2 := ext.fnStructElemMCIDAtIndex.Call(ctx, uint64(elemPtr), uint64(mi)); err2 == nil {
						if id := int(int32(vr[0])); id >= 0 {
							node.MCIDs = append(node.MCIDs, id)
						}
					}
				}
			}
		}
		if len(node.MCIDs) == 0 && ext.fnStructElemMCID != nil {
			if vr, err := ext.fnStructElemMCID.Call(ctx, uint64(elemPtr)); err == nil {
				if id := int(int32(vr[0])); id >= 0 {
					node.MCIDs = append(node.MCIDs, id)
				}
			}
		}
		if ext.fnStructElemCount != nil && ext.fnStructElemChild != nil && depth < maxStructTreeDepth {
			if ccRes, err := ext.fnStructElemCount.Call(ctx, uint64(elemPtr)); err == nil {
				cc := int(int32(ccRes[0]))
				for ci := 0; ci < cc && total < maxStructTreeNodes; ci++ {
					chRes, err2 := ext.fnStructElemChild.Call(ctx, uint64(elemPtr), uint64(ci))
					if err2 != nil || chRes[0] == 0 {
						continue
					}
					if child, ok := readElem(uint32(chRes[0]), depth+1); ok {
						node.Children = append(node.Children, child)
					}
				}
			}
		}
		if node.Type == "" && len(node.MCIDs) == 0 && len(node.Children) == 0 && node.ActualText == "" {
			return StructNode{}, false
		}
		return node, true
	}

	var roots []StructNode
	for i := 0; i < rootCount && total < maxStructTreeNodes; i++ {
		chRes, err := ext.fnStructTreeChild.Call(ctx, uint64(treePtr), uint64(i))
		if err != nil || chRes[0] == 0 {
			continue
		}
		if node, ok := readElem(uint32(chRes[0]), 1); ok {
			roots = append(roots, node)
		}
	}
	return roots
}

func (d *inProcessDocument) extractPageObjectsLocked(
	ctx context.Context,
	pagePtr uint32,
	pageW, pageH float64,
	boundsPtr uint32,
) ([]Rule, []Rect) {
	ext := &d.eng.ext
	if ext.fnPageCountObjects == nil || ext.fnPageGetObject == nil || ext.fnPageObjType == nil || ext.fnPageObjBounds == nil {
		return nil, nil
	}
	cntRes, err := ext.fnPageCountObjects.Call(ctx, uint64(pagePtr))
	if err != nil {
		return nil, nil
	}
	objCount := int(int32(cntRes[0]))
	if objCount <= 0 {
		return nil, nil
	}
	if objCount > maxPageObjectsPerPage {
		objCount = maxPageObjectsPerPage
	}

	mem := d.eng.mod.Memory()
	pageArea := pageW * pageH
	var rules []Rule
	var figures []Rect
	var graphicPaths []Rect
	var stack [5]uint64

	readBounds := func(objPtr uint32) (Rect, bool) {
		stack[0] = uint64(objPtr)
		stack[1] = uint64(boundsPtr)
		stack[2] = uint64(boundsPtr + 4)
		stack[3] = uint64(boundsPtr + 8)
		stack[4] = uint64(boundsPtr + 12)
		if err := ext.fnPageObjBounds.CallWithStack(ctx, stack[:]); err != nil || stack[0] == 0 {
			return Rect{}, false
		}
		lb, _ := mem.ReadUint32Le(boundsPtr)
		bb, _ := mem.ReadUint32Le(boundsPtr + 4)
		rb, _ := mem.ReadUint32Le(boundsPtr + 8)
		tb, _ := mem.ReadUint32Le(boundsPtr + 12)
		r := normalizePDFiumRect(
			float64(math.Float32frombits(lb)),
			float64(math.Float32frombits(bb)),
			float64(math.Float32frombits(rb)),
			float64(math.Float32frombits(tb)),
		)
		return r, true
	}

	for i := 0; i < objCount; i++ {
		stack[0] = uint64(pagePtr)
		stack[1] = uint64(i)
		if err := ext.fnPageGetObject.CallWithStack(ctx, stack[:2]); err != nil || stack[0] == 0 {
			continue
		}
		objPtr := uint32(stack[0])
		stack[0] = uint64(objPtr)
		if err := ext.fnPageObjType.CallWithStack(ctx, stack[:1]); err != nil {
			continue
		}
		objType := int(int32(stack[0]))
		if objType == pdfiumPageObjText {
			continue
		}
		r, ok := readBounds(objPtr)
		if !ok {
			continue
		}
		w := r.Right - r.Left
		h := r.Top - r.Bottom
		if w <= 0 && h <= 0 {
			continue
		}

		switch objType {
		case pdfiumPageObjImage:
			if w >= 24 && h >= 24 && (pageArea <= 0 || w*h < 0.90*pageArea) {
				figures = append(figures, r)
			}
		case pdfiumPageObjPath:
			if w >= 24 && h <= 3.0 && w >= 8*math.Max(h, 0.5) {
				rules = append(rules, Rule{Rect: r, Horizontal: true})
			} else if h >= 24 && w <= 3.0 && h >= 8*math.Max(w, 0.5) {
				rules = append(rules, Rule{Rect: r, Horizontal: false})
			} else if w >= 4 && h >= 4 && (pageArea <= 0 || w*h < 0.70*pageArea) {
				graphicPaths = append(graphicPaths, r)
			}
		case pdfiumPageObjForm:
			if w >= 60 && h >= 45 && (pageArea <= 0 || w*h < 0.85*pageArea) {
				if d.formLooksLikeFigureLocked(ctx, objPtr) {
					figures = append(figures, r)
				}
			}
		}
	}

	if len(graphicPaths) >= 6 {
		figures = append(figures, clusterGraphicBoxes(graphicPaths, pageArea)...)
	}
	return rules, figures
}

func (d *inProcessDocument) formLooksLikeFigureLocked(ctx context.Context, formObj uint32) bool {
	ext := &d.eng.ext
	if ext.fnFormObjCount == nil || ext.fnFormObjGet == nil || ext.fnPageObjType == nil {
		return false
	}
	cr, err := ext.fnFormObjCount.Call(ctx, uint64(formObj))
	if err != nil {
		return false
	}
	n := int(int32(cr[0]))
	if n <= 0 {
		return false
	}
	if n > 200 {
		n = 200
	}
	graphics, texts := 0, 0
	for i := 0; i < n; i++ {
		or, err := ext.fnFormObjGet.Call(ctx, uint64(formObj), uint64(i))
		if err != nil || or[0] == 0 {
			continue
		}
		tr, err := ext.fnPageObjType.Call(ctx, or[0])
		if err != nil {
			continue
		}
		switch int(int32(tr[0])) {
		case pdfiumPageObjImage, pdfiumPageObjPath, pdfiumPageObjShading:
			graphics++
		case pdfiumPageObjText:
			texts++
		}
	}
	return graphics >= 3 && graphics >= texts
}

func clusterGraphicBoxes(boxes []Rect, pageArea float64) []Rect {
	const pad = 8.0
	type cluster struct {
		rect  Rect
		count int
	}
	var clusters []cluster
	for _, b := range boxes {
		merged := false
		for i := range clusters {
			c := &clusters[i]
			if b.Left <= c.rect.Right+pad && b.Right >= c.rect.Left-pad &&
				b.Bottom <= c.rect.Top+pad && b.Top >= c.rect.Bottom-pad {
				c.rect = unionRect(c.rect, b)
				c.count++
				merged = true
				break
			}
		}
		if !merged {
			clusters = append(clusters, cluster{rect: b, count: 1})
		}
	}
	var out []Rect
	for _, c := range clusters {
		w := c.rect.Right - c.rect.Left
		h := c.rect.Top - c.rect.Bottom
		if c.count >= 6 && w >= 60 && h >= 45 && (pageArea <= 0 || w*h < 0.75*pageArea) {
			out = append(out, c.rect)
		}
	}
	return out
}

func unionRect(a, b Rect) Rect {
	return Rect{
		Left:   math.Min(a.Left, b.Left),
		Bottom: math.Min(a.Bottom, b.Bottom),
		Right:  math.Max(a.Right, b.Right),
		Top:    math.Max(a.Top, b.Top),
	}
}

func (d *inProcessDocument) extractLayoutPages(ctx context.Context, maxPages int) ([]Bookmark, []Page, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.eng == nil || d.docPtr == 0 {
		return nil, nil, errors.New("pdfium document is closed")
	}
	d.eng.mu.Lock()
	defer d.eng.mu.Unlock()
	if !d.eng.isAliveLocked() {
		return nil, nil, errors.New("pdfium extractor is closed")
	}

	cntRes, err := d.eng.fnGetPageCount.Call(ctx, uint64(d.docPtr))
	if err != nil {
		return nil, nil, fmt.Errorf("get page count: %w", err)
	}
	limit := int(int32(cntRes[0]))
	if limit < 0 {
		return nil, nil, fmt.Errorf("invalid page count %d", limit)
	}
	if limit == 0 {
		return nil, nil, nil
	}
	if maxPages > 0 && maxPages < limit {
		limit = maxPages
	}

	bookmarks := d.extractBookmarksLocked(ctx)

	// Shared scratch allocation for per-page/per-word out-params:
	// sizePtr(8) + boxPtr(32) + matrixPtr(24) + flagsPtr(4) + fontBuf(256) + looseBox/bounds(16).
	const fontNameCap = 256
	const scratchBytes = 8 + 32 + 24 + 4 + fontNameCap + 16
	scratchBase, err := d.eng.alloc(ctx, scratchBytes)
	if err != nil {
		return nil, nil, err
	}
	defer d.eng.free(ctx, scratchBase)

	sc := pageScratch{
		sizePtr:     scratchBase,
		boxPtr:      scratchBase + 8,
		matrixPtr:   scratchBase + 40,
		flagsPtr:    scratchBase + 64,
		fontBufPtr:  scratchBase + 68,
		fontNameCap: fontNameCap,
	}
	boundsPtr := scratchBase + 68 + fontNameCap

	// Bold/italic caches keyed strictly by font name (never by weight) so fonts
	// like Times-Bold and Times-Roman never alias even if PDFium reports equal weights.
	boldByFont := make(map[string]bool)
	italicByFont := make(map[string]bool)

	mem := d.eng.mod.Memory()
	pages := make([]Page, 0, limit)
	for i := 0; i < limit; i++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		var width, height float64
		if szRes, err := d.eng.fnGetPageSizeF.Call(ctx, uint64(d.docPtr), uint64(i), uint64(sc.sizePtr)); err == nil && szRes[0] != 0 {
			if wBits, ok := mem.ReadUint32Le(sc.sizePtr); ok {
				width = float64(math.Float32frombits(wBits))
			}
			if hBits, ok := mem.ReadUint32Le(sc.sizePtr + 4); ok {
				height = float64(math.Float32frombits(hBits))
			}
		}

		label := d.readPageLabelLocked(ctx, i)

		pageRes, err := d.eng.fnLoadPage.Call(ctx, uint64(d.docPtr), uint64(i))
		if err != nil {
			return nil, nil, fmt.Errorf("load page %d: %w", i+1, err)
		}
		pagePtr := uint32(pageRes[0])
		if pagePtr == 0 {
			return nil, nil, fmt.Errorf("load page %d: null page handle", i+1)
		}

		structTree := d.extractStructTreeLocked(ctx, pagePtr)
		rules, figures := d.extractPageObjectsLocked(ctx, pagePtr, width, height, boundsPtr)
		plainText, words, garbled, extractErr := d.extractPageWordsLocked(
			ctx, pagePtr, sc, boundsPtr, len(structTree) > 0, boldByFont, italicByFont,
		)
		if d.eng.isAliveLocked() {
			_, _ = d.eng.fnClosePage.Call(ctx, uint64(pagePtr))
		}
		if extractErr != nil {
			return nil, nil, fmt.Errorf("extract layout page %d: %w", i+1, extractErr)
		}

		lines := wordsToLines(words)
		if plainText == "" && len(lines) > 0 {
			plainText = linesToPlainText(lines)
		}
		pages = append(pages, Page{
			Number:     i + 1,
			Label:      label,
			Width:      width,
			Height:     height,
			Text:       plainText,
			Lines:      lines,
			Words:      words,
			Rules:      rules,
			Figures:    figures,
			StructTree: structTree,
			Garbled:    garbled,
		})
	}
	return bookmarks, pages, nil
}

const (
	maxExtractPageChars = 500_000
	maxExtractPageWords = 100_000
)

func clampPageCharCount(raw int32) int {
	if raw <= 0 {
		return 0
	}
	if int(raw) > maxExtractPageChars {
		return maxExtractPageChars
	}
	return int(raw)
}

// sanitizeExtractedPlainText maps PDFium U+0002 soft-hyphen markers to U+FFFE
// and strips stray C0 control characters (except \t and \n) and U+FFFF (P1-5).
func sanitizeExtractedPlainText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\x02' {
			return '\ufffe'
		}
		if r == '\uffff' || (r < 32 && r != '\t' && r != '\n') {
			return -1
		}
		return r
	}, s)
}

func (d *inProcessDocument) extractPageWordsLocked(
	ctx context.Context,
	pagePtr uint32,
	sc pageScratch,
	looseBoxPtr uint32,
	hasStructTree bool,
	boldByFont map[string]bool,
	italicByFont map[string]bool,
) (string, []Word, bool, error) {
	tpRes, err := d.eng.fnTextLoadPage.Call(ctx, uint64(pagePtr))
	if err != nil {
		return "", nil, false, err
	}
	tpPtr := uint32(tpRes[0])
	if tpPtr == 0 {
		return "", nil, false, nil
	}
	defer func() {
		if d.eng.isAliveLocked() {
			_, _ = d.eng.fnTextClosePage.Call(ctx, uint64(tpPtr))
		}
	}()

	cntRes, err := d.eng.fnTextCountChars.Call(ctx, uint64(tpPtr))
	if err != nil {
		return "", nil, false, err
	}
	charCount := clampPageCharCount(int32(cntRes[0]))
	if charCount <= 0 {
		return "", nil, false, nil
	}

	mem := d.eng.mod.Memory()
	// Safe from uint32 wrap because charCount <= maxExtractPageChars (500,000).
	textByteLen := uint32((charCount + 1) * 2)
	textBufPtr, err := d.eng.alloc(ctx, textByteLen)
	if err != nil {
		return "", nil, false, err
	}
	defer d.eng.free(ctx, textBufPtr)

	if _, err := d.eng.fnTextGetText.Call(ctx, uint64(tpPtr), 0, uint64(charCount), uint64(textBufPtr)); err != nil {
		return "", nil, false, err
	}
	rawTextBytes, ok := mem.Read(textBufPtr, textByteLen)
	if !ok {
		return "", nil, false, errors.New("read FPDFText_GetText buffer failed")
	}
	plainText := pdfiumhost.DecodeUTF16LE(rawTextBytes)
	plainText = strings.ReplaceAll(plainText, "\r\n", "\n")
	plainText = strings.ReplaceAll(plainText, "\r", "\n")
	plainText = sanitizeExtractedPlainText(plainText)

	ext := &d.eng.ext
	var stack [6]uint64

	type wordAccum struct {
		u16      []uint16
		box      Rect
		hasBox   bool
		fontSize float64
		fontName string
		bold     bool
		italic   bool
		mcid     *int
		lastR    float64
		lastMidY float64
	}
	var words []Word
	var cur wordAccum

	flush := func() {
		if len(cur.u16) == 0 {
			return
		}
		txt := strings.TrimSpace(string(utf16.Decode(cur.u16)))
		if txt != "" {
			fs := cur.fontSize
			if fs <= 0 && cur.hasBox {
				fs = math.Abs(cur.box.Top - cur.box.Bottom)
			}
			words = append(words, Word{
				Text:     txt,
				Rect:     cur.box,
				FontSize: fs,
				FontName: cur.fontName,
				Bold:     cur.bold,
				Italic:   cur.italic,
				MCID:     cur.mcid,
			})
		}
		cur = wordAccum{}
	}

	appendCodePoint := func(dst []uint16, u uint32) []uint16 {
		if u <= 0xFFFF {
			return append(dst, uint16(u))
		}
		r1, r2 := utf16.EncodeRune(rune(u))
		return append(dst, uint16(r1), uint16(r2))
	}

	readMCID := func(charIdx int) *int {
		if !hasStructTree || ext.fnTextGetTextObj == nil || ext.fnPageObjGetMCID == nil {
			return nil
		}
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(charIdx)
		if err := ext.fnTextGetTextObj.CallWithStack(ctx, stack[:2]); err != nil || stack[0] == 0 {
			return nil
		}
		objPtr := stack[0]
		stack[0] = objPtr
		if err := ext.fnPageObjGetMCID.CallWithStack(ctx, stack[:1]); err != nil {
			return nil
		}
		id := int(int32(stack[0]))
		if id < 0 {
			return nil
		}
		return &id
	}

	nonSpaceChars := 0
	garbledChars := 0

	for i := 0; i < charCount; i++ {
		if len(words) >= maxExtractPageWords {
			break
		}
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(i)
		if err := d.eng.fnTextGetUnicode.CallWithStack(ctx, stack[:2]); err != nil {
			return plainText, nil, false, err
		}
		u := uint32(stack[0])
		if u == 0 {
			continue
		}

		// P1-5: map PDFium's U+0002 (STX) soft-hyphen break marker to U+FFFE so
		// downstream line-joining and evidence-based dehyphenation reconstruct
		// split words cleanly; drop other C0 control chars and U+FFFF.
		if u == 0x0002 {
			u = 0xFFFE
		} else if u == 0xFFFF || (u < 32 && u != '\t' && u != '\r' && u != '\n') {
			flush()
			continue
		}

		// Skip whitespace and split words cleanly.
		if u == ' ' || u == '\t' || u == '\r' || u == '\n' || u == '\u00a0' || unicode.IsSpace(rune(u)) {
			flush()
			continue
		}

		// Drop 90°/270° rotated non-CJK characters (e.g. arXiv vertical left-margin
		// watermarks like "arXiv:2305.11255v4 [cs.CL] 9 Jun 2023" or rotated y-axis
		// labels) using FPDFText_GetMatrix (|b| > |a|), while allowing genuine
		// vertical CJK text runs.
		if d.isRotatedCharLocked(ctx, tpPtr, i, sc, &stack) {
			if !isVerticalCJKRune(rune(u)) {
				flush()
				continue
			}
		}
		nonSpaceChars++

		if ext.fnTextHasUnicodeError != nil {
			stack[0] = uint64(tpPtr)
			stack[1] = uint64(i)
			if err := ext.fnTextHasUnicodeError.CallWithStack(ctx, stack[:2]); err == nil && int32(stack[0]) == 1 {
				garbledChars++
			}
		}

		// Read tight char box; fall back to loose char box / char origin when empty.
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(i)
		stack[2] = uint64(sc.boxPtr)
		stack[3] = uint64(sc.boxPtr + 8)
		stack[4] = uint64(sc.boxPtr + 16)
		stack[5] = uint64(sc.boxPtr + 24)
		if err := d.eng.fnTextGetCharBox.CallWithStack(ctx, stack[:]); err != nil {
			return plainText, nil, false, err
		}
		var cL, cR, cB, cT float64
		hasBox := false
		if stack[0] != 0 {
			lBits, _ := mem.ReadUint64Le(sc.boxPtr)
			rBits, _ := mem.ReadUint64Le(sc.boxPtr + 8)
			bBits, _ := mem.ReadUint64Le(sc.boxPtr + 16)
			tBits, _ := mem.ReadUint64Le(sc.boxPtr + 24)
			cL = math.Float64frombits(lBits)
			cR = math.Float64frombits(rBits)
			cB = math.Float64frombits(bBits)
			cT = math.Float64frombits(tBits)
			if cR > cL || cT > cB {
				hasBox = true
			}
		}
		if !hasBox && ext.fnTextLooseCharBox != nil {
			stack[0] = uint64(tpPtr)
			stack[1] = uint64(i)
			stack[2] = uint64(looseBoxPtr)
			if err := ext.fnTextLooseCharBox.CallWithStack(ctx, stack[:3]); err == nil && stack[0] != 0 {
				// FS_RECTF layout: left, top, right, bottom (4 x float32).
				lb, _ := mem.ReadUint32Le(looseBoxPtr)
				tb, _ := mem.ReadUint32Le(looseBoxPtr + 4)
				rb, _ := mem.ReadUint32Le(looseBoxPtr + 8)
				bb, _ := mem.ReadUint32Le(looseBoxPtr + 12)
				nr := normalizePDFiumRect(
					float64(math.Float32frombits(lb)),
					float64(math.Float32frombits(bb)),
					float64(math.Float32frombits(rb)),
					float64(math.Float32frombits(tb)),
				)
				if nr.Right > nr.Left || nr.Top > nr.Bottom {
					cL, cB, cR, cT = nr.Left, nr.Bottom, nr.Right, nr.Top
					hasBox = true
				}
			}
		}
		if !hasBox {
			continue
		}
		if cL > cR {
			cL, cR = cR, cL
		}
		if cB > cT {
			cB, cT = cT, cB
		}

		midY := (cB + cT) * 0.5
		if len(cur.u16) > 0 && cur.hasBox {
			fs := cur.fontSize
			if fs <= 0 {
				fs = math.Max(1, cur.box.Top-cur.box.Bottom)
			}
			dy := math.Abs(midY - cur.lastMidY)
			dx := cL - cur.lastR
			if dy > math.Max(3.0, 0.55*fs) || dx > math.Max(1.8, 0.22*fs) || cR < cur.box.Left-0.5*fs {
				flush()
			}
		}

		// Populate font metadata once at word start (and check MCID when StructTree exists).
		if len(cur.u16) == 0 {
			fs, fontName, flags := d.readCharFontWithFlagsLocked(ctx, tpPtr, i, sc, &stack)
			bold, italic := d.resolveFontStyleLocked(ctx, tpPtr, i, fontName, flags, boldByFont, italicByFont, &stack)
			cur.fontSize = fs
			cur.fontName = fontName
			cur.bold = bold
			cur.italic = italic
			cur.mcid = readMCID(i)
		}

		cur.u16 = appendCodePoint(cur.u16, u)
		if !cur.hasBox {
			cur.box = Rect{Left: cL, Bottom: cB, Right: cR, Top: cT}
			cur.hasBox = true
		} else {
			cur.box = unionRect(cur.box, Rect{Left: cL, Bottom: cB, Right: cR, Top: cT})
		}
		cur.lastR = cR
		cur.lastMidY = midY
	}
	flush()

	garbled := false
	if nonSpaceChars > 0 && garbledChars > 0 {
		ratio := float64(garbledChars) / float64(nonSpaceChars)
		if (garbledChars >= 8 && ratio >= 0.10) || ratio >= 0.30 {
			garbled = true
		}
	}
	return plainText, words, garbled, nil
}

func (d *inProcessDocument) isRotatedCharLocked(
	ctx context.Context,
	tpPtr uint32,
	charIdx int,
	sc pageScratch,
	stack *[6]uint64,
) bool {
	if d.eng.fnTextGetMatrix == nil || sc.matrixPtr == 0 {
		return false
	}
	mem := d.eng.mod.Memory()
	stack[0] = uint64(tpPtr)
	stack[1] = uint64(charIdx)
	stack[2] = uint64(sc.matrixPtr)
	if err := d.eng.fnTextGetMatrix.CallWithStack(ctx, stack[:3]); err != nil || stack[0] == 0 {
		return false
	}
	aBits, okA := mem.ReadUint32Le(sc.matrixPtr)
	bBits, okB := mem.ReadUint32Le(sc.matrixPtr + 4)
	if !okA || !okB {
		return false
	}
	a := math.Abs(float64(math.Float32frombits(aBits)))
	b := math.Abs(float64(math.Float32frombits(bBits)))
	return b > a && b > 1e-4
}

func isVerticalCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func (d *inProcessDocument) readCharFontWithFlagsLocked(
	ctx context.Context,
	tpPtr uint32,
	charIdx int,
	sc pageScratch,
	stack *[6]uint64,
) (float64, string, int32) {
	fs, fontName := d.readCharFontLocked(ctx, tpPtr, charIdx, sc, stack)
	var flags int32
	if bits, ok := d.eng.mod.Memory().ReadUint32Le(sc.flagsPtr); ok {
		flags = int32(bits)
	}
	return fs, fontName, flags
}

func (d *inProcessDocument) resolveFontStyleLocked(
	ctx context.Context,
	tpPtr uint32,
	charIdx int,
	fontName string,
	flags int32,
	boldByFont map[string]bool,
	italicByFont map[string]bool,
	stack *[6]uint64,
) (bool, bool) {
	if fontName != "" {
		if b, ok := boldByFont[fontName]; ok {
			return b, italicByFont[fontName]
		}
	}

	bold := (flags & pdfiumFontFlagForceBold) != 0
	italic := (flags & pdfiumFontFlagItalic) != 0

	if !bold && d.eng.ext.fnTextFontWeight != nil {
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(charIdx)
		if err := d.eng.ext.fnTextFontWeight.CallWithStack(ctx, stack[:2]); err == nil {
			if w := int(int32(stack[0])); w >= 600 {
				bold = true
			}
		}
	}
	if !bold && fontNameLooksBold(fontName) {
		bold = true
	}
	if !italic && fontNameLooksItalic(fontName) {
		italic = true
	}
	if fontName != "" {
		boldByFont[fontName] = bold
		italicByFont[fontName] = italic
	}
	return bold, italic
}

func fontNameLooksBold(name string) bool {
	if name == "" {
		return false
	}
	if idx := strings.IndexByte(name, '+'); idx >= 0 {
		name = name[idx+1:]
	}
	low := strings.ToLower(name)
	for _, tok := range []string{
		"bold", "black", "heavy", "demi", "semibold", "extrabold", "ultrabold",
		"-bd", "_bd", "cmbx", "cmssbx", "cmb10", "nimbusromno9l-medi",
		"simhei", "stheiti", "heiti", "pingfangsc-semibold", "sourcehansanscn-bold",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return strings.HasSuffix(low, "-b") || strings.HasSuffix(low, "_b")
}

func fontNameLooksItalic(name string) bool {
	if name == "" {
		return false
	}
	if idx := strings.IndexByte(name, '+'); idx >= 0 {
		name = name[idx+1:]
	}
	low := strings.ToLower(name)
	for _, tok := range []string{"italic", "oblique", "slant", "cmti", "cmsl", "-it", "_it"} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

func wordsToLines(words []Word) []Line {
	if len(words) == 0 {
		return nil
	}
	spans := make([]extractedSpan, 0, len(words))
	for i, w := range words {
		spans = append(spans, extractedSpan{
			Line: Line{
				Text:     w.Text,
				FontSize: w.FontSize,
				FontName: w.FontName,
				Rect:     w.Rect,
			},
			SpaceBefore:  i > 0,
			HasSpaceInfo: true,
		})
	}
	return mergeExtractedSpans(spans)
}

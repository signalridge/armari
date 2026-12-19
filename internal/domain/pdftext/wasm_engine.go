package pdftext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"

	"github.com/tetratelabs/wazero"
	wazeroapi "github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"github.com/signalridge/armari/internal/platform/pdfiumwasm"
	pdfiumhost "github.com/signalridge/armari/internal/platform/pdfiumwasm/host"
)

// customReader holds an active random-access PDF source backing FPDF_LoadCustomDocument.
type customReader struct {
	r    io.ReaderAt
	f    *os.File
	size int64
}

// buildGetBlockBridgeWasm constructs a minimal 123-byte WebAssembly module that
// imports pdfium_cb.get_block and pdfium.__indirect_function_table, then exports
// register() -> i32 which appends get_block to the indirect function table via
// table.grow and returns its function pointer index for FPDF_FILEACCESS.m_GetBlock.
func buildGetBlockBridgeWasm() []byte {
	uleb := func(n int) []byte {
		var out []byte
		for {
			b := byte(n & 0x7f)
			n >>= 7
			if n != 0 {
				b |= 0x80
			}
			out = append(out, b)
			if n == 0 {
				return out
			}
		}
	}
	wstr := func(s string) []byte {
		return append(uleb(len(s)), []byte(s)...)
	}
	sec := func(id byte, body []byte) []byte {
		out := []byte{id}
		out = append(out, uleb(len(body))...)
		return append(out, body...)
	}

	typeSec := sec(1, []byte{
		2,
		0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 0: (i32,i32,i32,i32) -> i32
		0x60, 0, 1, 0x7f, // type 1: () -> i32
	})

	var impBody []byte
	impBody = append(impBody, 2)
	impBody = append(impBody, wstr("pdfium_cb")...)
	impBody = append(impBody, wstr("get_block")...)
	impBody = append(impBody, 0x00, 0) // func 0: type 0
	impBody = append(impBody, wstr("pdfium")...)
	impBody = append(impBody, wstr("__indirect_function_table")...)
	impBody = append(impBody, 0x01, 0x70, 0x00, 0) // table 0: funcref, min=0
	importSec := sec(2, impBody)

	funcSec := sec(3, []byte{1, 1}) // func 1: type 1

	var expBody []byte
	expBody = append(expBody, 1)
	expBody = append(expBody, wstr("register")...)
	expBody = append(expBody, 0x00, 1) // export func 1
	exportSec := sec(7, expBody)

	// Declarative element segment so ref.func 0 is valid under WebAssembly 2.0.
	elemSec := sec(9, []byte{1, 0x03, 0x00, 1, 0})

	fnBody := []byte{
		0x00,       // 0 locals
		0xd2, 0x00, // ref.func 0
		0x41, 0x01, // i32.const 1
		0xfc, 0x0f, 0x00, // table.grow 0
		0x0b, // end
	}
	var codeBody []byte
	codeBody = append(codeBody, 1)
	codeBody = append(codeBody, uleb(len(fnBody))...)
	codeBody = append(codeBody, fnBody...)
	codeSec := sec(10, codeBody)

	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	out = append(out, typeSec...)
	out = append(out, importSec...)
	out = append(out, funcSec...)
	out = append(out, exportSec...)
	out = append(out, elemSec...)
	out = append(out, codeSec...)
	return out
}

type inProcessPDFium struct {
	mu            sync.Mutex
	rt            wazero.Runtime
	cache         wazero.CompilationCache
	mod           wazeroapi.Module
	closed        bool
	getBlockFnPtr uint32

	readersMu    sync.Mutex
	nextReaderID uint32
	readers      map[uint32]customReader

	fnMalloc wazeroapi.Function
	fnFree   wazeroapi.Function

	fnDestroyLib     wazeroapi.Function
	fnLoadCustomDoc  wazeroapi.Function
	fnCloseDoc       wazeroapi.Function
	fnGetLastError   wazeroapi.Function
	fnGetPageCount   wazeroapi.Function
	fnGetMetaText    wazeroapi.Function
	fnGetPageSizeF   wazeroapi.Function
	fnLoadPage       wazeroapi.Function
	fnClosePage      wazeroapi.Function
	fnTextLoadPage   wazeroapi.Function
	fnTextClosePage  wazeroapi.Function
	fnTextCountChars wazeroapi.Function
	fnTextGetText    wazeroapi.Function
	fnTextCountRects wazeroapi.Function
	fnTextGetRect    wazeroapi.Function
	fnTextGetUnicode wazeroapi.Function
	fnTextGetCharBox wazeroapi.Function
	fnTextCharOrigin wazeroapi.Function
	fnTextFontSize   wazeroapi.Function
	fnTextGetMatrix  wazeroapi.Function
	fnTextFontInfo   wazeroapi.Function

	ext wasmExtFuncs
}

func newInProcessPDFium(ctx context.Context) (*inProcessPDFium, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	wasmBytes, err := pdfiumwasm.Bytes()
	if err != nil {
		return nil, fmt.Errorf("init pdfium wasm bytes: %w", err)
	}

	rtCfg := wazero.NewRuntimeConfigCompiler().WithCoreFeatures(
		wazeroapi.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling,
	)
	var cache wazero.CompilationCache
	if cdir := pdfiumhost.CacheDir(); cdir != "" {
		if c, cerr := wazero.NewCompilationCacheWithDir(cdir); cerr == nil {
			cache = c
			rtCfg = rtCfg.WithCompilationCache(c)
		}
	}

	rt := wazero.NewRuntimeWithConfig(ctx, rtCfg)
	cleanupOnErr := func() {
		_ = rt.Close(context.Background())
		if cache != nil {
			_ = cache.Close(context.Background())
		}
	}

	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("compile pdfium wasm: %w", err)
	}

	eng := &inProcessPDFium{
		rt:      rt,
		cache:   cache,
		readers: make(map[uint32]customReader),
	}

	if err := pdfiumhost.InstantiateWASIStubs(ctx, rt); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("instantiate pdfium wasi host: %w", err)
	}
	if err := pdfiumhost.InstantiateEmscriptenEnvHost(ctx, rt, compiled, 0); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("instantiate pdfium env host: %w", err)
	}
	if err := instantiateGetBlockHost(ctx, rt, eng); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("instantiate pdfium callback host: %w", err)
	}

	mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("pdfium").WithStartFunctions())
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("instantiate pdfium wasm: %w", err)
	}
	eng.mod = mod

	bridgeMod, err := rt.InstantiateWithConfig(ctx, buildGetBlockBridgeWasm(), wazero.NewModuleConfig().WithName("pdfium_bridge"))
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("instantiate pdfium callback bridge: %w", err)
	}
	regFn := bridgeMod.ExportedFunction("register")
	if regFn == nil {
		cleanupOnErr()
		return nil, errors.New("pdfium callback bridge missing register export")
	}
	regRes, err := regFn.Call(ctx)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("register pdfium get_block callback: %w", err)
	}
	fnIdx := int32(regRes[0])
	if fnIdx < 0 {
		cleanupOnErr()
		return nil, errors.New("failed to grow pdfium indirect function table for get_block callback")
	}
	eng.getBlockFnPtr = uint32(fnIdx)

	if ctors := mod.ExportedFunction("__wasm_call_ctors"); ctors != nil {
		if _, err := ctors.Call(ctx); err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("pdfium __wasm_call_ctors: %w", err)
		}
	}
	if initFn := mod.ExportedFunction("FPDF_InitLibrary"); initFn != nil {
		if _, err := initFn.Call(ctx); err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("pdfium FPDF_InitLibrary: %w", err)
		}
	} else {
		cleanupOnErr()
		return nil, errors.New("pdfium wasm missing FPDF_InitLibrary export")
	}

	eng.fnMalloc = mod.ExportedFunction("malloc")
	eng.fnFree = mod.ExportedFunction("free")
	eng.fnDestroyLib = mod.ExportedFunction("FPDF_DestroyLibrary")
	eng.fnLoadCustomDoc = mod.ExportedFunction("FPDF_LoadCustomDocument")
	eng.fnCloseDoc = mod.ExportedFunction("FPDF_CloseDocument")
	eng.fnGetLastError = mod.ExportedFunction("FPDF_GetLastError")
	eng.fnGetPageCount = mod.ExportedFunction("FPDF_GetPageCount")
	eng.fnGetMetaText = mod.ExportedFunction("FPDF_GetMetaText")
	eng.fnGetPageSizeF = mod.ExportedFunction("FPDF_GetPageSizeByIndexF")
	eng.fnLoadPage = mod.ExportedFunction("FPDF_LoadPage")
	eng.fnClosePage = mod.ExportedFunction("FPDF_ClosePage")
	eng.fnTextLoadPage = mod.ExportedFunction("FPDFText_LoadPage")
	eng.fnTextClosePage = mod.ExportedFunction("FPDFText_ClosePage")
	eng.fnTextCountChars = mod.ExportedFunction("FPDFText_CountChars")
	eng.fnTextGetText = mod.ExportedFunction("FPDFText_GetText")
	eng.fnTextCountRects = mod.ExportedFunction("FPDFText_CountRects")
	eng.fnTextGetRect = mod.ExportedFunction("FPDFText_GetRect")
	eng.fnTextGetUnicode = mod.ExportedFunction("FPDFText_GetUnicode")
	eng.fnTextGetCharBox = mod.ExportedFunction("FPDFText_GetCharBox")
	eng.fnTextCharOrigin = mod.ExportedFunction("FPDFText_GetCharOrigin")
	eng.fnTextFontSize = mod.ExportedFunction("FPDFText_GetFontSize")
	eng.fnTextGetMatrix = mod.ExportedFunction("FPDFText_GetMatrix")
	eng.fnTextFontInfo = mod.ExportedFunction("FPDFText_GetFontInfo")
	eng.ext.bind(mod)

	if eng.fnLoadCustomDoc == nil || eng.fnTextGetCharBox == nil || eng.fnTextGetMatrix == nil {
		cleanupOnErr()
		return nil, errors.New("pdfium wasm missing required FPDF_LoadCustomDocument/FPDFText exports")
	}
	return eng, nil
}

func instantiateGetBlockHost(ctx context.Context, rt wazero.Runtime, eng *inProcessPDFium) error {
	b := rt.NewHostModuleBuilder("pdfium_cb")
	b.NewFunctionBuilder().WithFunc(func(_ context.Context, param, position, pBuf, size uint32) int32 {
		if size == 0 {
			return 1
		}
		eng.readersMu.Lock()
		cr, ok := eng.readers[param]
		eng.readersMu.Unlock()
		if !ok || cr.r == nil || eng.mod == nil {
			return 0
		}
		if int64(position)+int64(size) > cr.size {
			return 0
		}
		dst, ok := eng.mod.Memory().Read(pBuf, size)
		if !ok {
			return 0
		}
		n, err := cr.r.ReadAt(dst, int64(position))
		if n == int(size) && (err == nil || errors.Is(err, io.EOF)) {
			return 1
		}
		return 0
	}).Export("get_block")
	_, err := b.Instantiate(ctx)
	return err
}

func (e *inProcessPDFium) registerReader(f *os.File, size int64) uint32 {
	e.readersMu.Lock()
	defer e.readersMu.Unlock()
	e.nextReaderID++
	id := e.nextReaderID
	e.readers[id] = customReader{r: f, f: f, size: size}
	return id
}

func (e *inProcessPDFium) unregisterReader(id uint32) {
	if id == 0 {
		return
	}
	e.readersMu.Lock()
	cr, ok := e.readers[id]
	delete(e.readers, id)
	e.readersMu.Unlock()
	if ok && cr.f != nil {
		_ = cr.f.Close()
	}
}

func (e *inProcessPDFium) closeAllReaders() {
	e.readersMu.Lock()
	readers := e.readers
	e.readers = make(map[uint32]customReader)
	e.readersMu.Unlock()
	for _, cr := range readers {
		if cr.f != nil {
			_ = cr.f.Close()
		}
	}
}

func (e *inProcessPDFium) isAliveLocked() bool {
	return !e.closed && e.mod != nil && !e.mod.IsClosed()
}

func (e *inProcessPDFium) isAlive() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isAliveLocked()
}

func (e *inProcessPDFium) memoryBytes() uint32 {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.isAliveLocked() {
		return 0
	}
	mem := e.mod.Memory()
	if mem == nil {
		return 0
	}
	return mem.Size()
}

func (e *inProcessPDFium) alloc(ctx context.Context, n uint32) (uint32, error) {
	return pdfiumhost.Alloc(ctx, e.fnMalloc, n)
}

func (e *inProcessPDFium) free(ctx context.Context, ptr uint32) {
	if e.isAliveLocked() {
		pdfiumhost.Free(ctx, e.mod, e.fnFree, ptr)
	}
}

func (e *inProcessPDFium) allocCString(ctx context.Context, s string) (uint32, error) {
	return pdfiumhost.AllocCString(ctx, e.mod, e.fnMalloc, s)
}

func (e *inProcessPDFium) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	if e.fnDestroyLib != nil && e.mod != nil && !e.mod.IsClosed() {
		_, _ = e.fnDestroyLib.Call(context.Background())
	}
	e.closeAllReaders()
	var err error
	if e.rt != nil {
		err = e.rt.Close(context.Background())
	}
	if e.cache != nil {
		if cerr := e.cache.Close(context.Background()); err == nil {
			err = cerr
		}
	}
	return err
}

func (e *inProcessPDFium) open(ctx context.Context, path string) (*inProcessDocument, error) {
	if e == nil {
		return nil, errors.New("pdfium extractor is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open pdf %q: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat pdf %q: %w", path, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("open pdf %q: not a regular file", path)
	}
	if info.Size() <= 0 {
		_ = f.Close()
		return nil, fmt.Errorf("open pdf %q: empty file", path)
	}
	if info.Size() > math.MaxUint32 {
		_ = f.Close()
		return nil, fmt.Errorf("open pdf %q: file size %d exceeds 4 GiB pdfium wasm limit", path, info.Size())
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.isAliveLocked() {
		_ = f.Close()
		return nil, errors.New("pdfium extractor is closed")
	}

	readerID := e.registerReader(f, info.Size())
	faPtr, err := e.alloc(ctx, 12)
	if err != nil {
		e.unregisterReader(readerID)
		return nil, err
	}
	mem := e.mod.Memory()
	mem.WriteUint32Le(faPtr+0, uint32(info.Size()))
	mem.WriteUint32Le(faPtr+4, e.getBlockFnPtr)
	mem.WriteUint32Le(faPtr+8, readerID)

	res, err := e.fnLoadCustomDoc.Call(ctx, uint64(faPtr), 0)
	if err != nil {
		e.free(ctx, faPtr)
		e.unregisterReader(readerID)
		return nil, fmt.Errorf("open pdf %q with pdfium: %w", path, err)
	}
	docPtr := uint32(res[0])
	if docPtr == 0 {
		e.free(ctx, faPtr)
		e.unregisterReader(readerID)
		var code uint64
		if e.isAliveLocked() {
			if errRes, gerr := e.fnGetLastError.Call(ctx); gerr == nil && len(errRes) > 0 {
				code = errRes[0]
			}
		}
		return nil, fmt.Errorf("open pdf %q with pdfium: %s (code %d)", path, pdfiumhost.ErrorString(code), code)
	}

	return &inProcessDocument{
		eng:      e,
		path:     path,
		docPtr:   docPtr,
		faPtr:    faPtr,
		readerID: readerID,
	}, nil
}

func (e *inProcessPDFium) Inspect(ctx context.Context, path string, maxPages int) (InspectResult, error) {
	doc, err := e.open(ctx, path)
	if err != nil {
		return InspectResult{}, err
	}
	defer doc.Close()

	pages, err := doc.ExtractPages(ctx, maxPages)
	if err != nil {
		return InspectResult{}, err
	}
	count, err := doc.PageCount(ctx)
	if err != nil {
		return InspectResult{}, err
	}
	meta, err := doc.ExtractMetadata(ctx)
	if err != nil {
		return InspectResult{}, err
	}
	return InspectResult{
		PageCount: count,
		Metadata:  meta,
		Pages:     pages,
	}, nil
}

type inProcessDocument struct {
	mu       sync.Mutex
	eng      *inProcessPDFium
	path     string
	docPtr   uint32
	faPtr    uint32
	readerID uint32
	closed   bool
}

func (d *inProcessDocument) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	if d.eng != nil {
		d.eng.mu.Lock()
		if d.eng.isAliveLocked() {
			if d.docPtr != 0 {
				_, _ = d.eng.fnCloseDoc.Call(context.Background(), uint64(d.docPtr))
			}
			if d.faPtr != 0 {
				d.eng.free(context.Background(), d.faPtr)
			}
		}
		if d.readerID != 0 {
			d.eng.unregisterReader(d.readerID)
		}
		d.eng.mu.Unlock()
	}
	d.docPtr = 0
	d.faPtr = 0
	d.readerID = 0
	d.eng = nil
	return nil
}

func (d *inProcessDocument) PageCount(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.eng == nil || d.docPtr == 0 {
		return 0, errors.New("pdfium document is closed")
	}
	d.eng.mu.Lock()
	defer d.eng.mu.Unlock()
	if !d.eng.isAliveLocked() {
		return 0, errors.New("pdfium extractor is closed")
	}
	res, err := d.eng.fnGetPageCount.Call(ctx, uint64(d.docPtr))
	if err != nil {
		return 0, fmt.Errorf("get page count: %w", err)
	}
	return int(int32(res[0])), nil
}

func (d *inProcessDocument) ExtractMetadata(ctx context.Context) (DocumentMetadata, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return DocumentMetadata{}, err
	}
	d.mu.Lock()
	if d.closed || d.eng == nil || d.docPtr == 0 {
		d.mu.Unlock()
		return DocumentMetadata{}, errors.New("pdfium document is closed")
	}
	eng := d.eng
	docPtr := d.docPtr
	docPath := d.path

	eng.mu.Lock()
	if !eng.isAliveLocked() {
		eng.mu.Unlock()
		d.mu.Unlock()
		return DocumentMetadata{}, errors.New("pdfium extractor is closed")
	}

	readTag := func(tag string) string {
		tagPtr, err := eng.allocCString(ctx, tag)
		if err != nil {
			return ""
		}
		defer eng.free(ctx, tagPtr)

		lenRes, err := eng.fnGetMetaText.Call(ctx, uint64(docPtr), uint64(tagPtr), 0, 0)
		if err != nil {
			return ""
		}
		byteLen := uint32(lenRes[0])
		if byteLen <= 2 || byteLen > 1<<20 {
			return ""
		}
		bufPtr, err := eng.alloc(ctx, byteLen)
		if err != nil {
			return ""
		}
		defer eng.free(ctx, bufPtr)

		if _, err := eng.fnGetMetaText.Call(ctx, uint64(docPtr), uint64(tagPtr), uint64(bufPtr), uint64(byteLen)); err != nil {
			return ""
		}
		raw, ok := eng.mod.Memory().Read(bufPtr, byteLen)
		if !ok {
			return ""
		}
		return strings.TrimSpace(pdfiumhost.DecodeUTF16LE(raw))
	}

	meta := DocumentMetadata{
		Title:    readTag("Title"),
		Subject:  readTag("Subject"),
		Keywords: readTag("Keywords"),
		Author:   readTag("Author"),
		Creator:  readTag("Creator"),
	}
	eng.mu.Unlock()
	d.mu.Unlock()

	meta.XMP = extractCatalogXMP(docPath)
	return meta, nil
}

type pageScratch struct {
	sizePtr     uint32 // 8 bytes (2x float32)
	boxPtr      uint32 // 32 bytes (4x float64)
	matrixPtr   uint32 // 24 bytes (6x float32 FS_MATRIX)
	flagsPtr    uint32 // 4 bytes (int32)
	fontBufPtr  uint32 // 256 bytes
	fontNameCap uint32
}

func (d *inProcessDocument) ExtractPages(ctx context.Context, maxPages int) ([]Page, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.eng == nil || d.docPtr == 0 {
		return nil, errors.New("pdfium document is closed")
	}
	d.eng.mu.Lock()
	defer d.eng.mu.Unlock()
	if !d.eng.isAliveLocked() {
		return nil, errors.New("pdfium extractor is closed")
	}

	cntRes, err := d.eng.fnGetPageCount.Call(ctx, uint64(d.docPtr))
	if err != nil {
		return nil, fmt.Errorf("get page count: %w", err)
	}
	limit := int(int32(cntRes[0]))
	if limit < 0 {
		return nil, fmt.Errorf("invalid page count %d", limit)
	}
	if limit == 0 {
		return nil, nil
	}
	if maxPages > 0 && maxPages < limit {
		limit = maxPages
	}

	// Single contiguous scratch allocation for all per-page/per-char out-params.
	const fontNameCap = 256
	const scratchBytes = 8 + 32 + 24 + 4 + fontNameCap
	scratchBase, err := d.eng.alloc(ctx, scratchBytes)
	if err != nil {
		return nil, err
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

	mem := d.eng.mod.Memory()
	pages := make([]Page, 0, limit)
	for i := 0; i < limit; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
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

		pageRes, err := d.eng.fnLoadPage.Call(ctx, uint64(d.docPtr), uint64(i))
		if err != nil {
			return nil, fmt.Errorf("load page %d: %w", i+1, err)
		}
		pagePtr := uint32(pageRes[0])
		if pagePtr == 0 {
			return nil, fmt.Errorf("load page %d: null page handle", i+1)
		}

		plainText, spans, extractErr := d.extractPageLocked(ctx, pagePtr, sc)
		if d.eng.isAliveLocked() {
			_, _ = d.eng.fnClosePage.Call(ctx, uint64(pagePtr))
		}
		if extractErr != nil {
			return nil, fmt.Errorf("extract page %d: %w", i+1, extractErr)
		}

		lines := mergeExtractedSpans(spans)
		if plainText == "" && len(lines) > 0 {
			plainText = linesToPlainText(lines)
		}
		pages = append(pages, Page{
			Number: i + 1,
			Width:  width,
			Height: height,
			Text:   plainText,
			Lines:  lines,
		})
	}
	return pages, nil
}

type rectSegment struct {
	u16         []uint16
	box         Rect
	hasBox      bool
	hasFont     bool
	fontSize    float64
	fontName    string
	firstChar   int
	lastRight   float64
	lastMidY    float64
	hasLastChar bool
	spaceBefore bool
}

type rectAccum struct {
	rect Rect
	area float64
	segs []rectSegment
}

func (d *inProcessDocument) extractPageLocked(
	ctx context.Context,
	pagePtr uint32,
	sc pageScratch,
) (string, []extractedSpan, error) {
	tpRes, err := d.eng.fnTextLoadPage.Call(ctx, uint64(pagePtr))
	if err != nil {
		return "", nil, err
	}
	tpPtr := uint32(tpRes[0])
	if tpPtr == 0 {
		return "", nil, nil
	}
	defer func() {
		if d.eng.isAliveLocked() {
			_, _ = d.eng.fnTextClosePage.Call(ctx, uint64(tpPtr))
		}
	}()

	cntRes, err := d.eng.fnTextCountChars.Call(ctx, uint64(tpPtr))
	if err != nil {
		return "", nil, err
	}
	charCount := clampPageCharCount(int32(cntRes[0]))
	if charCount <= 0 {
		return "", nil, nil
	}

	mem := d.eng.mod.Memory()

	// Plain text via a single FPDFText_GetText call.
	textByteLen := uint32((charCount + 1) * 2)
	textBufPtr, err := d.eng.alloc(ctx, textByteLen)
	if err != nil {
		return "", nil, err
	}
	defer d.eng.free(ctx, textBufPtr)

	if _, err := d.eng.fnTextGetText.Call(ctx, uint64(tpPtr), 0, uint64(charCount), uint64(textBufPtr)); err != nil {
		return "", nil, err
	}
	rawTextBytes, ok := mem.Read(textBufPtr, textByteLen)
	if !ok {
		return "", nil, errors.New("read FPDFText_GetText buffer failed")
	}
	plainText := sanitizeExtractedPlainText(pdfiumhost.DecodeUTF16LE(rawTextBytes))
	plainText = strings.ReplaceAll(plainText, "\r\n", "\n")
	plainText = strings.ReplaceAll(plainText, "\r", "\n")

	// Collect all PDFium text rects in O(rects) and index them into Y-buckets.
	rcRes, err := d.eng.fnTextCountRects.Call(ctx, uint64(tpPtr), 0, uint64(charCount))
	if err != nil {
		return plainText, nil, err
	}
	rectCount := int(int32(rcRes[0]))
	if rectCount <= 0 {
		return plainText, nil, nil
	}

	const yBucketSize = 8.0
	rects := make([]rectAccum, 0, rectCount)
	yBuckets := make(map[int][]int, rectCount)
	var stack [6]uint64

	for r := 0; r < rectCount; r++ {
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(r)
		stack[2] = uint64(sc.boxPtr)
		stack[3] = uint64(sc.boxPtr + 8)
		stack[4] = uint64(sc.boxPtr + 16)
		stack[5] = uint64(sc.boxPtr + 24)
		if err := d.eng.fnTextGetRect.CallWithStack(ctx, stack[:]); err != nil || stack[0] == 0 {
			continue
		}
		lBits, _ := mem.ReadUint64Le(sc.boxPtr)
		tBits, _ := mem.ReadUint64Le(sc.boxPtr + 8)
		rBits, _ := mem.ReadUint64Le(sc.boxPtr + 16)
		bBits, _ := mem.ReadUint64Le(sc.boxPtr + 24)
		nr := normalizePDFiumRect(
			math.Float64frombits(lBits),
			math.Float64frombits(bBits),
			math.Float64frombits(rBits),
			math.Float64frombits(tBits),
		)
		idx := len(rects)
		area := (nr.Right - nr.Left) * (nr.Top - nr.Bottom)
		if area < 0 {
			area = 0
		}
		rects = append(rects, rectAccum{
			rect: nr,
			area: area,
		})
		bMin := int(math.Floor(nr.Bottom / yBucketSize))
		bMax := int(math.Floor(nr.Top / yBucketSize))
		// Clamp pathological huge rects so bucket registration stays O(1).
		if bMax-bMin > 256 {
			bMax = bMin + 256
		}
		for b := bMin; b <= bMax; b++ {
			yBuckets[b] = append(yBuckets[b], idx)
		}
	}
	if len(rects) == 0 {
		return plainText, nil, nil
	}

	// findRect locates the tightest rect containing (cx, cy), preferring the
	// smallest-area containing rect so a small superscript/label does not steal
	// or get absorbed by a larger overlapping title rect.
	findRect := func(cx, cy float64, lastRect int) int {
		b := int(math.Floor(cy / yBucketSize))
		best := -1
		bestArea := math.Inf(1)
		bestDist := math.MaxInt

		const tightEps = 0.25
		for _, idx := range yBuckets[b] {
			rr := rects[idx].rect
			if cx >= rr.Left-tightEps && cx <= rr.Right+tightEps &&
				cy >= rr.Bottom-tightEps && cy <= rr.Top+tightEps {
				dist := idx - lastRect
				if dist < 0 {
					dist = -dist
				}
				if rects[idx].area < bestArea-1e-6 || (math.Abs(rects[idx].area-bestArea) <= 1e-6 && dist < bestDist) {
					best = idx
					bestArea = rects[idx].area
					bestDist = dist
				}
			}
		}
		if best >= 0 {
			return best
		}

		// Wider fallback for slight glyph overhang or bucket-boundary rounding.
		const looseEps = 2.5
		bestMetric := math.Inf(1)
		for db := -1; db <= 1; db++ {
			for _, idx := range yBuckets[b+db] {
				rr := rects[idx].rect
				if cx < rr.Left-looseEps || cx > rr.Right+looseEps ||
					cy < rr.Bottom-looseEps || cy > rr.Top+looseEps {
					continue
				}
				dx := 0.0
				if cx < rr.Left {
					dx = rr.Left - cx
				} else if cx > rr.Right {
					dx = cx - rr.Right
				}
				dy := 0.0
				if cy < rr.Bottom {
					dy = rr.Bottom - cy
				} else if cy > rr.Top {
					dy = cy - rr.Top
				}
				metric := dx*dx + dy*dy
				if metric < bestMetric-1e-9 || (math.Abs(metric-bestMetric) <= 1e-9 && rects[idx].area < bestArea) {
					best = idx
					bestMetric = metric
					bestArea = rects[idx].area
				}
			}
		}
		return best
	}

	appendCodePoint := func(dst []uint16, u uint32) []uint16 {
		if u <= 0xFFFF {
			return append(dst, uint16(u))
		}
		r1, r2 := utf16.EncodeRune(rune(u))
		return append(dst, uint16(r1), uint16(r2))
	}

	// Single linear pass over all characters on the page: O(chars).
	lastRect := -1
	pendingSpace := false
	pendingSpaceRect := -1
	pendingNewlineRect := -1

	for i := 0; i < charCount; i++ {
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(i)
		if err := d.eng.fnTextGetUnicode.CallWithStack(ctx, stack[:2]); err != nil {
			return plainText, nil, err
		}
		u := uint32(stack[0])
		if u == 0 {
			continue
		}

		// FPDFText_GetCharBox parameter order is (left, right, bottom, top).
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(i)
		stack[2] = uint64(sc.boxPtr)
		stack[3] = uint64(sc.boxPtr + 8)
		stack[4] = uint64(sc.boxPtr + 16)
		stack[5] = uint64(sc.boxPtr + 24)
		if err := d.eng.fnTextGetCharBox.CallWithStack(ctx, stack[:]); err != nil {
			return plainText, nil, err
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

		if !hasBox {
			// Generated spaces and newlines typically have zero char boxes.
			// Track spaces both within the same rect and across rect boundaries.
			if u == ' ' || u == '\t' || u == '\u00a0' {
				if lastRect >= 0 {
					pendingSpace = true
					pendingSpaceRect = lastRect
				}
				continue
			}
			if u == '\r' || u == '\n' {
				pendingSpace = false
				pendingSpaceRect = -1
				if lastRect >= 0 {
					pendingNewlineRect = lastRect
				}
				continue
			}
			if d.eng.fnTextCharOrigin != nil {
				stack[0] = uint64(tpPtr)
				stack[1] = uint64(i)
				stack[2] = uint64(sc.boxPtr)
				stack[3] = uint64(sc.boxPtr + 8)
				if oerr := d.eng.fnTextCharOrigin.CallWithStack(ctx, stack[:4]); oerr == nil && stack[0] != 0 {
					xBits, _ := mem.ReadUint64Le(sc.boxPtr)
					yBits, _ := mem.ReadUint64Le(sc.boxPtr + 8)
					ox := math.Float64frombits(xBits)
					oy := math.Float64frombits(yBits)
					if ox != 0 || oy != 0 {
						cL, cR = ox, ox
						cB, cT = oy, oy
						hasBox = true
					}
				}
			}
			if !hasBox {
				continue
			}
		}

		cx := (cL + cR) * 0.5
		cy := (cB + cT) * 0.5
		rIdx := findRect(cx, cy, lastRect)
		if rIdx < 0 {
			continue
		}

		ra := &rects[rIdx]
		isVert := (ra.rect.Top-ra.rect.Bottom) > (ra.rect.Right-ra.rect.Left)*1.5 && (ra.rect.Top-ra.rect.Bottom) > 20.0
		if len(ra.segs) == 0 {
			ra.segs = append(ra.segs, rectSegment{
				firstChar:   -1,
				spaceBefore: pendingSpace && lastRect >= 0 && lastRect != rIdx,
			})
		}
		seg := &ra.segs[len(ra.segs)-1]
		if len(seg.u16) > 0 {
			if pendingNewlineRect == rIdx {
				seg.u16 = append(seg.u16, '\n')
				seg.hasLastChar = false
			} else if !isVert && hasBox && seg.hasLastChar {
				segFS := seg.fontSize
				if segFS <= 0 && seg.firstChar >= 0 {
					seg.fontSize, seg.fontName = d.readCharFontLocked(ctx, tpPtr, seg.firstChar, sc, &stack)
					segFS = seg.fontSize
				}
				if segFS <= 0 {
					segFS = math.Abs(ra.rect.Top - ra.rect.Bottom)
				}
				if segFS <= 0 {
					segFS = 10
				}
				sameBaseline := math.Abs(cy-seg.lastMidY) <= math.Max(3.0, 0.55*segFS)
				wideGap := cL-seg.lastRight > math.Max(9.0, 0.80*segFS)
				if sameBaseline && wideGap {
					ra.segs = append(ra.segs, rectSegment{
						firstChar:   -1,
						spaceBefore: false,
					})
					seg = &ra.segs[len(ra.segs)-1]
				} else if pendingSpaceRect == rIdx && u != ' ' && u != '\t' && u != '\u00a0' {
					seg.u16 = append(seg.u16, ' ')
				}
			} else if pendingSpaceRect == rIdx && u != ' ' && u != '\t' && u != '\u00a0' {
				seg.u16 = append(seg.u16, ' ')
			}
		}
		pendingSpace = false
		pendingSpaceRect = -1
		pendingNewlineRect = -1

		seg.u16 = appendCodePoint(seg.u16, u)
		if hasBox {
			if !seg.hasBox {
				seg.box = Rect{Left: cL, Bottom: cB, Right: cR, Top: cT}
				seg.hasBox = true
			} else {
				if cL < seg.box.Left {
					seg.box.Left = cL
				}
				if cB < seg.box.Bottom {
					seg.box.Bottom = cB
				}
				if cR > seg.box.Right {
					seg.box.Right = cR
				}
				if cT > seg.box.Top {
					seg.box.Top = cT
				}
			}
			seg.lastRight = cR
			seg.lastMidY = cy
			seg.hasLastChar = true
		}
		if !seg.hasFont && !unicode.IsSpace(rune(u)) {
			seg.hasFont = true
			seg.firstChar = i
		}
		lastRect = rIdx
	}

	// Sample font size (with FPDFText_GetMatrix scaling) and font name once per segment.
	spans := make([]extractedSpan, 0, len(rects))
	for i := range rects {
		ra := &rects[i]
		for si := range ra.segs {
			seg := &ra.segs[si]
			if len(seg.u16) == 0 {
				continue
			}
			rectText := string(utf16.Decode(seg.u16))
			fontSize := seg.fontSize
			fontName := seg.fontName
			if fontSize <= 0 && seg.firstChar >= 0 {
				fontSize, fontName = d.readCharFontLocked(ctx, tpPtr, seg.firstChar, sc, &stack)
			}
			segRect := ra.rect
			if len(ra.segs) > 1 && seg.hasBox {
				segRect = seg.box
				if segRect.Bottom == segRect.Top {
					segRect.Bottom = ra.rect.Bottom
					segRect.Top = ra.rect.Top
				}
			}
			if fontSize <= 0 {
				fontSize = math.Abs(segRect.Top - segRect.Bottom)
			}

			rawText := strings.ReplaceAll(rectText, "\r\n", "\n")
			rawText = strings.ReplaceAll(rawText, "\r", "\n")
			parts := strings.Split(rawText, "\n")
			if len(parts) <= 1 {
				spans = append(spans, extractedSpan{
					Line: Line{
						Text:     rawText,
						FontSize: fontSize,
						FontName: fontName,
						Rect:     segRect,
					},
					SpaceBefore:  seg.spaceBefore,
					HasSpaceInfo: true,
				})
				continue
			}
			step := (segRect.Top - segRect.Bottom) / float64(len(parts))
			for idx, part := range parts {
				pTop := segRect.Top - float64(idx)*step
				pBottom := pTop - step
				spans = append(spans, extractedSpan{
					Line: Line{
						Text:     part,
						FontSize: fontSize,
						FontName: fontName,
						Rect: Rect{
							Left:   segRect.Left,
							Bottom: pBottom,
							Right:  segRect.Right,
							Top:    pTop,
						},
					},
					SpaceBefore:  idx == 0 && seg.spaceBefore,
					HasSpaceInfo: true,
				})
			}
		}
	}

	return plainText, spans, nil
}

func (d *inProcessDocument) readCharFontLocked(
	ctx context.Context,
	tpPtr uint32,
	charIdx int,
	sc pageScratch,
	stack *[6]uint64,
) (float64, string) {
	mem := d.eng.mod.Memory()

	var fontSize float64
	stack[0] = uint64(tpPtr)
	stack[1] = uint64(charIdx)
	if err := d.eng.fnTextFontSize.CallWithStack(ctx, stack[:2]); err == nil {
		fontSize = math.Float64frombits(stack[0])
	}

	// Compute rendered font size = FPDFText_GetFontSize * hypot(matrix.C, matrix.D),
	// matching go-pdfium's RenderedSize so /Tf 1 scaled by Tm/CTM and downscaled
	// embedded figure labels report true visual point sizes.
	if fontSize > 0 && d.eng.fnTextGetMatrix != nil {
		stack[0] = uint64(tpPtr)
		stack[1] = uint64(charIdx)
		stack[2] = uint64(sc.matrixPtr)
		if err := d.eng.fnTextGetMatrix.CallWithStack(ctx, stack[:3]); err == nil && stack[0] != 0 {
			cBits, okC := mem.ReadUint32Le(sc.matrixPtr + 8)
			dBits, okD := mem.ReadUint32Le(sc.matrixPtr + 12)
			if okC && okD {
				c := float64(math.Float32frombits(cBits))
				dv := float64(math.Float32frombits(dBits))
				if scale := math.Hypot(c, dv); scale > 0 {
					fontSize *= scale
				}
			}
		}
	}

	var fontName string
	// Zero flagsPtr before FPDFText_GetFontInfo so a failed/no-op call never
	// leaks the previous character's font flags into bold/italic detection.
	mem.WriteUint32Le(sc.flagsPtr, 0)
	stack[0] = uint64(tpPtr)
	stack[1] = uint64(charIdx)
	stack[2] = uint64(sc.fontBufPtr)
	stack[3] = uint64(sc.fontNameCap)
	stack[4] = uint64(sc.flagsPtr)
	if err := d.eng.fnTextFontInfo.CallWithStack(ctx, stack[:5]); err == nil {
		n := uint32(stack[0])
		if n > 0 && n <= sc.fontNameCap {
			if raw, ok := mem.Read(sc.fontBufPtr, n); ok {
				fontName = strings.TrimRight(string(raw), "\x00")
			}
		} else if n > sc.fontNameCap && n <= 65536 {
			// FPDFText_GetFontInfo leaves the buffer untouched when required size exceeds
			// buflen; allocate an exact-sized buffer and re-query instead of reading stale memory.
			if dynPtr, aerr := d.eng.alloc(ctx, n); aerr == nil {
				stack[0] = uint64(tpPtr)
				stack[1] = uint64(charIdx)
				stack[2] = uint64(dynPtr)
				stack[3] = uint64(n)
				stack[4] = uint64(sc.flagsPtr)
				if err2 := d.eng.fnTextFontInfo.CallWithStack(ctx, stack[:5]); err2 == nil {
					n2 := uint32(stack[0])
					if n2 > n {
						n2 = n
					}
					if n2 > 0 {
						if raw, ok := mem.Read(dynPtr, n2); ok {
							fontName = strings.TrimRight(string(raw), "\x00")
						}
					}
				}
				d.eng.free(ctx, dynPtr)
			}
		}
	}
	return fontSize, fontName
}

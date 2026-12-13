package pdfannot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/tetratelabs/wazero"
	wazeroapi "github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"github.com/signalridge/armari/internal/platform/pdfiumwasm"
	pdfiumhost "github.com/signalridge/armari/internal/platform/pdfiumwasm/host"
)

const (
	// Cap in-process WASM linear memory to 512 MiB (8192 x 64 KiB pages) so
	// pathological PDFs cannot grow linear memory unboundedly.
	maxWasmMemoryPages = 8192
	maxWasmMemoryBytes = uint64(maxWasmMemoryPages) * 65536
)

// PDFium FPDF_ANNOTATION_SUBTYPE constants (from fpdf_annot.h).
const (
	fpdfAnnotUnknown   = 0
	fpdfAnnotText      = 1
	fpdfAnnotLink      = 2
	fpdfAnnotFreeText  = 3
	fpdfAnnotSquare    = 5
	fpdfAnnotHighlight = 9
	fpdfAnnotUnderline = 10
	fpdfAnnotSquiggly  = 11
	fpdfAnnotPopup     = 16
)

// PDFium FPDFANNOT_COLORTYPE constants (from fpdf_annot.h).
const (
	fpdfAnnotColorTypeColor         = 0
	fpdfAnnotColorTypeInteriorColor = 1
)

// PDFium FPDF_ANNOT_FLAG constants.
const fpdfAnnotFlagPrint = 1 << 2

// PDFium FPDF_SaveAsCopy flags.
const fpdfSaveNoIncremental = 2

type customReader struct {
	r    io.ReaderAt
	f    *os.File
	size int64
}

type customWriter struct {
	w   io.Writer
	err error
}

// buildCallbackBridgeWasm constructs a small WebAssembly module that imports
// pdfannot_cb.get_block, pdfannot_cb.write_block, and pdfium.__indirect_function_table,
// and exports register_read() -> i32 and register_write() -> i32 to append the host
// callbacks to PDFium's indirect function table.
func buildCallbackBridgeWasm() []byte {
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
		3,
		0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 0: (i32,i32,i32,i32) -> i32
		0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 1: (i32,i32,i32) -> i32
		0x60, 0, 1, 0x7f, // type 2: () -> i32
	})

	var impBody []byte
	impBody = append(impBody, 3)
	impBody = append(impBody, wstr("pdfannot_cb")...)
	impBody = append(impBody, wstr("get_block")...)
	impBody = append(impBody, 0x00, 0) // func 0: type 0
	impBody = append(impBody, wstr("pdfannot_cb")...)
	impBody = append(impBody, wstr("write_block")...)
	impBody = append(impBody, 0x00, 1) // func 1: type 1
	impBody = append(impBody, wstr("pdfium")...)
	impBody = append(impBody, wstr("__indirect_function_table")...)
	impBody = append(impBody, 0x01, 0x70, 0x00, 0) // table 0: funcref, min=0
	importSec := sec(2, impBody)

	funcSec := sec(3, []byte{2, 2, 2}) // func 2: type 2, func 3: type 2

	var expBody []byte
	expBody = append(expBody, 2)
	expBody = append(expBody, wstr("register_read")...)
	expBody = append(expBody, 0x00, 2)
	expBody = append(expBody, wstr("register_write")...)
	expBody = append(expBody, 0x00, 3)
	exportSec := sec(7, expBody)

	// Declarative element segment listing func 0 and func 1 for ref.func under WASM 2.0.
	elemSec := sec(9, []byte{1, 0x03, 0x00, 2, 0, 1})

	fnRead := []byte{
		0x00,       // 0 locals
		0xd2, 0x00, // ref.func 0
		0x41, 0x01, // i32.const 1
		0xfc, 0x0f, 0x00, // table.grow 0
		0x0b, // end
	}
	fnWrite := []byte{
		0x00,       // 0 locals
		0xd2, 0x01, // ref.func 1
		0x41, 0x01, // i32.const 1
		0xfc, 0x0f, 0x00, // table.grow 0
		0x0b, // end
	}
	var codeBody []byte
	codeBody = append(codeBody, 2)
	codeBody = append(codeBody, uleb(len(fnRead))...)
	codeBody = append(codeBody, fnRead...)
	codeBody = append(codeBody, uleb(len(fnWrite))...)
	codeBody = append(codeBody, fnWrite...)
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

// Engine owns a reusable in-process PDFium WebAssembly instance for reading
// page geometry, importing PDF annotations, and exporting annotated PDF copies.
// Engine is safe for concurrent use; operations serialize cleanly on the WASM
// runtime mutex. Callers should call Close when done.
type Engine struct {
	mu              sync.Mutex
	rt              wazero.Runtime
	cache           wazero.CompilationCache
	mod             wazeroapi.Module
	closed          bool
	getBlockFnPtr   uint32
	writeBlockFnPtr uint32

	ioMu         sync.Mutex
	nextReaderID uint32
	readers      map[uint32]customReader
	nextWriterID uint32
	writers      map[uint32]*customWriter

	fnMalloc               wazeroapi.Function
	fnFree                 wazeroapi.Function
	fnDestroyLib           wazeroapi.Function
	fnLoadCustomDoc        wazeroapi.Function
	fnCloseDoc             wazeroapi.Function
	fnGetLastError         wazeroapi.Function
	fnGetPageCount         wazeroapi.Function
	fnGetPageSizeF         wazeroapi.Function
	fnGetPageLabel         wazeroapi.Function
	fnLoadPage             wazeroapi.Function
	fnClosePage            wazeroapi.Function
	fnPageGetRotation      wazeroapi.Function
	fnPageGetCropBox       wazeroapi.Function
	fnPageGetMediaBox      wazeroapi.Function
	fnGetPageBoundingBox   wazeroapi.Function
	fnPageGetAnnotCount    wazeroapi.Function
	fnPageGetAnnot         wazeroapi.Function
	fnPageCloseAnnot       wazeroapi.Function
	fnPageCreateAnnot      wazeroapi.Function
	fnAnnotGetSubtype      wazeroapi.Function
	fnAnnotGetRect         wazeroapi.Function
	fnAnnotSetRect         wazeroapi.Function
	fnAnnotHasAttachPts    wazeroapi.Function
	fnAnnotCountAttachPts  wazeroapi.Function
	fnAnnotGetAttachPts    wazeroapi.Function
	fnAnnotAppendAttachPts wazeroapi.Function
	fnAnnotGetColor        wazeroapi.Function
	fnAnnotSetColor        wazeroapi.Function
	fnAnnotSetFlags        wazeroapi.Function
	fnAnnotSetBorder       wazeroapi.Function
	fnAnnotGetStringValue  wazeroapi.Function
	fnAnnotSetStringValue  wazeroapi.Function
	fnAnnotGetLinkedAnnot  wazeroapi.Function
	fnTextLoadPage         wazeroapi.Function
	fnTextClosePage        wazeroapi.Function
	fnTextGetBoundedText   wazeroapi.Function
	fnSaveAsCopy           wazeroapi.Function
}

// NewEngine initializes a pure-Go wazero PDFium WASM engine for annotation
// import/export and page-box inspection.
func NewEngine(ctx context.Context) (*Engine, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	wasmBytes, err := pdfiumwasm.Bytes()
	if err != nil {
		return nil, fmt.Errorf("pdfannot: init pdfium wasm bytes: %w", err)
	}

	rtCfg := wazero.NewRuntimeConfigCompiler().
		WithCoreFeatures(wazeroapi.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
		WithMemoryLimitPages(maxWasmMemoryPages)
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
		return nil, fmt.Errorf("pdfannot: compile pdfium wasm: %w", err)
	}

	eng := &Engine{
		rt:      rt,
		cache:   cache,
		readers: make(map[uint32]customReader),
		writers: make(map[uint32]*customWriter),
	}

	if err := pdfiumhost.InstantiateWASIStubs(ctx, rt); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: instantiate wasi host: %w", err)
	}
	if err := pdfiumhost.InstantiateEmscriptenEnvHost(ctx, rt, compiled, maxWasmMemoryBytes); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: instantiate emscripten host: %w", err)
	}
	if err := instantiateCallbackHost(ctx, rt, eng); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: instantiate callback host: %w", err)
	}

	mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("pdfium").WithStartFunctions())
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: instantiate pdfium wasm: %w", err)
	}
	eng.mod = mod

	bridgeMod, err := rt.InstantiateWithConfig(ctx, buildCallbackBridgeWasm(), wazero.NewModuleConfig().WithName("pdfannot_bridge"))
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: instantiate callback bridge: %w", err)
	}

	regRead := bridgeMod.ExportedFunction("register_read")
	regWrite := bridgeMod.ExportedFunction("register_write")
	if regRead == nil || regWrite == nil {
		cleanupOnErr()
		return nil, errors.New("pdfannot: callback bridge missing register exports")
	}
	rRes, err := regRead.Call(ctx)
	if err != nil || int32(rRes[0]) < 0 {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: register get_block callback: %w", err)
	}
	wRes, err := regWrite.Call(ctx)
	if err != nil || int32(wRes[0]) < 0 {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: register write_block callback: %w", err)
	}
	eng.getBlockFnPtr = uint32(rRes[0])
	eng.writeBlockFnPtr = uint32(wRes[0])

	if ctors := mod.ExportedFunction("__wasm_call_ctors"); ctors != nil {
		if _, err := ctors.Call(ctx); err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("pdfannot: __wasm_call_ctors: %w", err)
		}
	}
	initFn := mod.ExportedFunction("FPDF_InitLibrary")
	if initFn == nil {
		cleanupOnErr()
		return nil, errors.New("pdfannot: pdfium wasm missing FPDF_InitLibrary")
	}
	if _, err := initFn.Call(ctx); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pdfannot: FPDF_InitLibrary: %w", err)
	}

	eng.bindExports(mod)
	if err := eng.validateExports(); err != nil {
		cleanupOnErr()
		return nil, err
	}
	return eng, nil
}

func (e *Engine) bindExports(mod wazeroapi.Module) {
	e.fnMalloc = mod.ExportedFunction("malloc")
	e.fnFree = mod.ExportedFunction("free")
	e.fnDestroyLib = mod.ExportedFunction("FPDF_DestroyLibrary")
	e.fnLoadCustomDoc = mod.ExportedFunction("FPDF_LoadCustomDocument")
	e.fnCloseDoc = mod.ExportedFunction("FPDF_CloseDocument")
	e.fnGetLastError = mod.ExportedFunction("FPDF_GetLastError")
	e.fnGetPageCount = mod.ExportedFunction("FPDF_GetPageCount")
	e.fnGetPageSizeF = mod.ExportedFunction("FPDF_GetPageSizeByIndexF")
	e.fnGetPageLabel = mod.ExportedFunction("FPDF_GetPageLabel")
	e.fnLoadPage = mod.ExportedFunction("FPDF_LoadPage")
	e.fnClosePage = mod.ExportedFunction("FPDF_ClosePage")
	e.fnPageGetRotation = mod.ExportedFunction("FPDFPage_GetRotation")
	e.fnPageGetCropBox = mod.ExportedFunction("FPDFPage_GetCropBox")
	e.fnPageGetMediaBox = mod.ExportedFunction("FPDFPage_GetMediaBox")
	e.fnGetPageBoundingBox = mod.ExportedFunction("FPDF_GetPageBoundingBox")
	e.fnPageGetAnnotCount = mod.ExportedFunction("FPDFPage_GetAnnotCount")
	e.fnPageGetAnnot = mod.ExportedFunction("FPDFPage_GetAnnot")
	e.fnPageCloseAnnot = mod.ExportedFunction("FPDFPage_CloseAnnot")
	e.fnPageCreateAnnot = mod.ExportedFunction("FPDFPage_CreateAnnot")
	e.fnAnnotGetSubtype = mod.ExportedFunction("FPDFAnnot_GetSubtype")
	e.fnAnnotGetRect = mod.ExportedFunction("FPDFAnnot_GetRect")
	e.fnAnnotSetRect = mod.ExportedFunction("FPDFAnnot_SetRect")
	e.fnAnnotHasAttachPts = mod.ExportedFunction("FPDFAnnot_HasAttachmentPoints")
	e.fnAnnotCountAttachPts = mod.ExportedFunction("FPDFAnnot_CountAttachmentPoints")
	e.fnAnnotGetAttachPts = mod.ExportedFunction("FPDFAnnot_GetAttachmentPoints")
	e.fnAnnotAppendAttachPts = mod.ExportedFunction("FPDFAnnot_AppendAttachmentPoints")
	e.fnAnnotGetColor = mod.ExportedFunction("FPDFAnnot_GetColor")
	e.fnAnnotSetColor = mod.ExportedFunction("FPDFAnnot_SetColor")
	e.fnAnnotSetFlags = mod.ExportedFunction("FPDFAnnot_SetFlags")
	e.fnAnnotSetBorder = mod.ExportedFunction("FPDFAnnot_SetBorder")
	e.fnAnnotGetStringValue = mod.ExportedFunction("FPDFAnnot_GetStringValue")
	e.fnAnnotSetStringValue = mod.ExportedFunction("FPDFAnnot_SetStringValue")
	e.fnAnnotGetLinkedAnnot = mod.ExportedFunction("FPDFAnnot_GetLinkedAnnot")
	e.fnTextLoadPage = mod.ExportedFunction("FPDFText_LoadPage")
	e.fnTextClosePage = mod.ExportedFunction("FPDFText_ClosePage")
	e.fnTextGetBoundedText = mod.ExportedFunction("FPDFText_GetBoundedText")
	e.fnSaveAsCopy = mod.ExportedFunction("FPDF_SaveAsCopy")
}

func (e *Engine) validateExports() error {
	required := []struct {
		name string
		fn   wazeroapi.Function
	}{
		{"malloc", e.fnMalloc},
		{"free", e.fnFree},
		{"FPDF_LoadCustomDocument", e.fnLoadCustomDoc},
		{"FPDF_CloseDocument", e.fnCloseDoc},
		{"FPDF_GetPageCount", e.fnGetPageCount},
		{"FPDF_LoadPage", e.fnLoadPage},
		{"FPDF_ClosePage", e.fnClosePage},
		{"FPDFPage_GetRotation", e.fnPageGetRotation},
		{"FPDFPage_GetCropBox", e.fnPageGetCropBox},
		{"FPDFPage_GetMediaBox", e.fnPageGetMediaBox},
		{"FPDF_GetPageBoundingBox", e.fnGetPageBoundingBox},
		{"FPDFPage_GetAnnotCount", e.fnPageGetAnnotCount},
		{"FPDFPage_GetAnnot", e.fnPageGetAnnot},
		{"FPDFPage_CloseAnnot", e.fnPageCloseAnnot},
		{"FPDFPage_CreateAnnot", e.fnPageCreateAnnot},
		{"FPDFAnnot_GetSubtype", e.fnAnnotGetSubtype},
		{"FPDFAnnot_GetRect", e.fnAnnotGetRect},
		{"FPDFAnnot_SetRect", e.fnAnnotSetRect},
		{"FPDFAnnot_CountAttachmentPoints", e.fnAnnotCountAttachPts},
		{"FPDFAnnot_GetAttachmentPoints", e.fnAnnotGetAttachPts},
		{"FPDFAnnot_AppendAttachmentPoints", e.fnAnnotAppendAttachPts},
		{"FPDFAnnot_GetColor", e.fnAnnotGetColor},
		{"FPDFAnnot_SetColor", e.fnAnnotSetColor},
		{"FPDFAnnot_GetStringValue", e.fnAnnotGetStringValue},
		{"FPDFAnnot_SetStringValue", e.fnAnnotSetStringValue},
		{"FPDF_SaveAsCopy", e.fnSaveAsCopy},
	}
	for _, r := range required {
		if r.fn == nil {
			return fmt.Errorf("pdfannot: pdfium wasm missing required export %s", r.name)
		}
	}
	return nil
}

// Close releases all PDFium and wazero resources owned by the Engine.
func (e *Engine) Close() error {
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
	e.closeAllIO()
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

// IsAlive reports whether the engine is open and its WASM module has not aborted.
func (e *Engine) IsAlive() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isAliveLocked()
}

func (e *Engine) isAliveLocked() bool {
	return !e.closed && e.mod != nil && !e.mod.IsClosed()
}

func (e *Engine) registerReaderAt(r io.ReaderAt, f *os.File, size int64) uint32 {
	e.ioMu.Lock()
	defer e.ioMu.Unlock()
	e.nextReaderID++
	id := e.nextReaderID
	e.readers[id] = customReader{r: r, f: f, size: size}
	return id
}

func (e *Engine) unregisterReader(id uint32) {
	if id == 0 {
		return
	}
	e.ioMu.Lock()
	cr, ok := e.readers[id]
	delete(e.readers, id)
	e.ioMu.Unlock()
	if ok && cr.f != nil {
		_ = cr.f.Close()
	}
}

func (e *Engine) registerWriter(w io.Writer) (uint32, *customWriter) {
	e.ioMu.Lock()
	defer e.ioMu.Unlock()
	e.nextWriterID++
	id := e.nextWriterID
	cw := &customWriter{w: w}
	e.writers[id] = cw
	return id, cw
}

func (e *Engine) unregisterWriter(id uint32) {
	if id == 0 {
		return
	}
	e.ioMu.Lock()
	delete(e.writers, id)
	e.ioMu.Unlock()
}

func (e *Engine) closeAllIO() {
	e.ioMu.Lock()
	readers := e.readers
	e.readers = make(map[uint32]customReader)
	e.writers = make(map[uint32]*customWriter)
	e.ioMu.Unlock()
	for _, cr := range readers {
		if cr.f != nil {
			_ = cr.f.Close()
		}
	}
}

func (e *Engine) alloc(ctx context.Context, n uint32) (uint32, error) {
	return pdfiumhost.Alloc(ctx, e.fnMalloc, n)
}

func (e *Engine) free(ptr uint32) {
	if e.isAliveLocked() {
		pdfiumhost.Free(context.Background(), e.mod, e.fnFree, ptr)
	}
}

func (e *Engine) allocCString(ctx context.Context, s string) (uint32, error) {
	return pdfiumhost.AllocCString(ctx, e.mod, e.fnMalloc, s)
}

func (e *Engine) allocUTF16LE(ctx context.Context, s string) (uint32, error) {
	return pdfiumhost.AllocUTF16LE(ctx, e.mod, e.fnMalloc, s)
}

func instantiateCallbackHost(ctx context.Context, rt wazero.Runtime, eng *Engine) error {
	b := rt.NewHostModuleBuilder("pdfannot_cb")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, param, position, pBuf, size uint32) int32 {
		if size == 0 {
			return 1
		}
		eng.ioMu.Lock()
		cr, ok := eng.readers[param]
		eng.ioMu.Unlock()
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

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, pThis, pData, size uint32) int32 {
		if size == 0 {
			return 1
		}
		if eng.mod == nil {
			return 0
		}
		mem := eng.mod.Memory()
		writerID, ok := mem.ReadUint32Le(pThis + 8)
		if !ok {
			return 0
		}
		eng.ioMu.Lock()
		cw, ok := eng.writers[writerID]
		eng.ioMu.Unlock()
		if !ok || cw == nil || cw.w == nil {
			return 0
		}
		src, ok := mem.Read(pData, size)
		if !ok {
			cw.err = errors.New("pdfannot: read wasm write buffer failed")
			return 0
		}
		// Copy out of WASM linear memory before passing to io.Writer.
		chunk := make([]byte, len(src))
		copy(chunk, src)
		if _, err := cw.w.Write(chunk); err != nil {
			cw.err = err
			return 0
		}
		return 1
	}).Export("write_block")

	_, err := b.Instantiate(ctx)
	return err
}

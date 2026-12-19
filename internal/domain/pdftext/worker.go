package pdftext

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// WorkerSubcommand is the hidden CLI subcommand used when re-executing a
// binary as an isolated PDFium worker child process (X-01).
const WorkerSubcommand = "__pdfium-worker"

const envTestWorker = "ARMARI_PDFIUM_TEST_WORKER"

func init() {
	// Only active when a go test binary re-execs itself as a PDFium worker.
	// Standalone binaries must call MaybeRunWorker() at the top of main().
	if os.Getenv(envTestWorker) == "1" && len(os.Args) > 1 && os.Args[1] == WorkerSubcommand {
		_ = os.Unsetenv(envTestWorker)
		os.Exit(MainWorker(os.Args[2:]))
	}
}

// MaybeRunWorker checks whether the current process was launched with the hidden
// PDFium worker subcommand; if so, it runs the worker loop and exits.
// Every binary entrypoint using PDFiumExtractor should call MaybeRunWorker at
// the start of main().
func MaybeRunWorker() {
	if len(os.Args) > 1 && os.Args[1] == WorkerSubcommand {
		os.Exit(MainWorker(os.Args[2:]))
	}
}

// MainWorker runs the PDFium child-process worker loop using stdin/stdout for
// framed JSON-line RPC messages and returns a process exit code.
func MainWorker(_ []string) int {
	protoOut := os.Stdout
	// Redirect os.Stdout to os.Stderr so accidental stdout writes inside
	// third-party packages cannot corrupt the JSON-line RPC stream.
	os.Stdout = os.Stderr
	if err := RunWorker(context.Background(), os.Stdin, protoOut); err != nil {
		fmt.Fprintf(os.Stderr, "armari pdfium worker: %v\n", err)
		return 1
	}
	return 0
}

type workerRequest struct {
	ID       uint64         `json:"id"`
	Op       string         `json:"op"`
	Path     string         `json:"path,omitempty"`
	MaxPages int            `json:"maxPages,omitempty"`
	Render   *RenderOptions `json:"render,omitempty"`
}

type workerResponse struct {
	ID         uint64            `json:"id"`
	Error      string            `json:"error,omitempty"`
	ErrNotFnd  bool              `json:"errNotFound,omitempty"`
	ErrCode    string            `json:"errCode,omitempty"`
	WorkerDead bool              `json:"workerDead,omitempty"`
	PageCount  int               `json:"pageCount,omitempty"`
	Metadata   *DocumentMetadata `json:"metadata,omitempty"`
	Pages      []Page            `json:"pages,omitempty"`
	Inspect    *InspectResult    `json:"inspect,omitempty"`
	Layout     *LayoutResult     `json:"layout,omitempty"`
	Render     *RenderResult     `json:"render,omitempty"`
}

// maxWorkerWasmMemoryBytes caps linear WASM memory growth for a long-lived
// worker child process (half of the 2 GiB WASM32 ceiling). Once exceeded, the
// worker finishes its current response with WorkerDead=true and exits cleanly
// so the pool respawns a fresh instance before subsequent PDFs hit WASM OOM.
const maxWorkerWasmMemoryBytes uint32 = 1 << 30

func isFatalWorkerError(errMsg string) bool {
	if errMsg == "" {
		return false
	}
	return strings.Contains(errMsg, "wasm error:") ||
		strings.Contains(errMsg, "pdfium extractor is closed") ||
		strings.Contains(errMsg, "pdfium wasm malloc(")
}

func shouldRecycleWorker(eng *inProcessPDFium, resp workerResponse) bool {
	if eng == nil || !eng.isAlive() {
		return true
	}
	if isFatalWorkerError(resp.Error) {
		return true
	}
	return eng.memoryBytes() >= maxWorkerWasmMemoryBytes
}

// RunWorker reads newline-delimited JSON requests from r, executes them using an
// in-process go-pdfium WebAssembly runtime, and writes responses to w until EOF
// or ctx cancellation.
func RunWorker(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = eng.Close()
	}()

	reader := bufio.NewReader(r)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var req workerRequest
			if uerr := json.Unmarshal(line, &req); uerr != nil {
				if eerr := enc.Encode(workerResponse{
					ID:    req.ID,
					Error: fmt.Sprintf("decode request: %v", uerr),
				}); eerr != nil {
					return fmt.Errorf("write response: %w", eerr)
				}
			} else {
				resp := handleWorkerRequest(ctx, eng, req)
				recycle := shouldRecycleWorker(eng, resp)
				if recycle {
					resp.WorkerDead = true
				}
				if eerr := enc.Encode(resp); eerr != nil {
					return fmt.Errorf("write response: %w", eerr)
				}
				if recycle {
					return nil
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read request: %w", err)
		}
	}
}

func handleWorkerRequest(
	ctx context.Context,
	eng *inProcessPDFium,
	req workerRequest,
) workerResponse {
	resp := workerResponse{ID: req.ID}
	switch req.Op {
	case "ping":
		return resp
	case "inspect":
		res, err := eng.Inspect(ctx, req.Path, req.MaxPages)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		resp.Inspect = &res
		return resp
	case "page_count_path":
		doc, err := eng.open(ctx, req.Path)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		defer doc.Close()
		n, err := doc.PageCount(ctx)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		resp.PageCount = n
		return resp
	case "metadata_path":
		doc, err := eng.open(ctx, req.Path)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		defer doc.Close()
		meta, err := doc.ExtractMetadata(ctx)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		resp.Metadata = &meta
		return resp
	case "extract_pages_path":
		doc, err := eng.open(ctx, req.Path)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		defer doc.Close()
		pages, err := doc.ExtractPages(ctx, req.MaxPages)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		resp.Pages = pages
		return resp
	case "extract_layout_path":
		res, err := eng.ExtractLayout(ctx, req.Path, req.MaxPages)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		resp.Layout = &res
		return resp
	case "render_page_png":
		if req.Render == nil {
			resp.Error = "missing render options"
			return resp
		}
		res, err := eng.RenderPagePNG(ctx, req.Path, *req.Render)
		if err != nil {
			return errorResponse(req.ID, err)
		}
		resp.Render = &res
		return resp
	default:
		resp.Error = fmt.Sprintf("unknown worker op %q", req.Op)
		return resp
	}
}

func errorResponse(id uint64, err error) workerResponse {
	code := ""
	switch {
	case errors.Is(err, ErrInvalidPage):
		code = "invalid_page"
	case errors.Is(err, ErrInvalidCrop):
		code = "invalid_crop"
	}
	return workerResponse{
		ID:        id,
		Error:     err.Error(),
		ErrNotFnd: errors.Is(err, os.ErrNotExist),
		ErrCode:   code,
	}
}

func normalizePDFiumRect(left, bottom, right, top float64) Rect {
	if left > right {
		left, right = right, left
	}
	if bottom > top {
		bottom, top = top, bottom
	}
	return Rect{
		Left:   left,
		Bottom: bottom,
		Right:  right,
		Top:    top,
	}
}

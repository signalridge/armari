package pdftext

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxPDFiumWorkers       = 2
	defaultPDFiumCallTimeout      = 60 * time.Second
	defaultPDFiumExtractTimeout   = 5 * time.Minute
	defaultMaxWorkerResponseBytes = 64 << 20 // 64 MiB cap on single JSON-line RPC response.
)

var errWorkerResponseTooLarge = errors.New("pdfium worker response exceeds size limit")

// PDFiumOption configures a child-process PDFiumExtractor pool.
type PDFiumOption func(*pdfiumConfig)

type pdfiumConfig struct {
	maxWorkers     int
	callTimeout    time.Duration
	extractTimeout time.Duration
	maxRespBytes   int
	cmdFactory     func(ctx context.Context) (*exec.Cmd, error)
	testBeforeRead func(exitedCh <-chan struct{})
}

// WithMaxWorkers sets the bounded child-process pool size (default 2).
func WithMaxWorkers(n int) PDFiumOption {
	return func(c *pdfiumConfig) {
		if n > 0 {
			c.maxWorkers = n
		}
	}
}

// WithCallTimeout sets the per-call RPC timeout applied after acquiring a
// PDFium worker slot.
func WithCallTimeout(d time.Duration) PDFiumOption {
	return func(c *pdfiumConfig) {
		if d > 0 {
			c.callTimeout = d
		}
	}
}

// WithExtractTimeout sets the per-call RPC timeout for full-document
// ExtractLayout and ExtractPages calls after acquiring a worker slot.
func WithExtractTimeout(d time.Duration) PDFiumOption {
	return func(c *pdfiumConfig) {
		if d > 0 {
			c.extractTimeout = d
		}
	}
}

// WithWorkerCmdFactory overrides how PDFium worker child processes are spawned.
// Intended for tests injecting deliberately hanging or crashing children.
func WithWorkerCmdFactory(fn func(ctx context.Context) (*exec.Cmd, error)) PDFiumOption {
	return func(c *pdfiumConfig) {
		c.cmdFactory = fn
	}
}

// WithMaxResponseBytes sets the upper bound in bytes for a single JSON-line
// response read from a PDFium worker child process (defaults to 64 MiB).
func WithMaxResponseBytes(n int) PDFiumOption {
	return func(c *pdfiumConfig) {
		if n > 0 {
			c.maxRespBytes = n
		}
	}
}

// PDFiumExtractor extracts PDF text and layout lines by dispatching requests to
// a bounded pool of isolated go-pdfium child processes (X-01). Each worker is
// re-execed from the current binary using WorkerSubcommand. Call Close when
// finished to terminate all child processes.
type PDFiumExtractor struct {
	cfg     pdfiumConfig
	slots   chan *workerSlot
	nextSeq atomic.Uint64

	lifeMu   sync.Mutex
	closed   bool
	closedCh chan struct{}
	procs    map[*workerProc]struct{}

	wg sync.WaitGroup
}

type workerSlot struct {
	mu   sync.Mutex
	proc *workerProc
}

type workerProc struct {
	cmd      *exec.Cmd
	pid      int
	stdin    io.WriteCloser
	stdoutR  *os.File
	stdout   *bufio.Reader
	exitedCh chan struct{}

	killOnce        sync.Once
	stdoutCloseOnce sync.Once
	mu              sync.Mutex
	waitErr         error
}

// NewPDFiumExtractor initializes a bounded pool of isolated PDFium child
// processes. Call Close when finished to terminate child processes.
func NewPDFiumExtractor(ctx context.Context) (*PDFiumExtractor, error) {
	return NewPDFiumExtractorWithOptions(ctx)
}

// NewPDFiumExtractorWithOptions initializes a child-process PDFiumExtractor
// pool with custom options.
func NewPDFiumExtractorWithOptions(ctx context.Context, opts ...PDFiumOption) (*PDFiumExtractor, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cfg := pdfiumConfig{
		maxWorkers:  defaultMaxPDFiumWorkers,
		callTimeout: defaultPDFiumCallTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.cmdFactory == nil {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable for pdfium worker: %w", err)
		}
		isTestBin := flag.Lookup("test.v") != nil
		cfg.cmdFactory = func(_ context.Context) (*exec.Cmd, error) {
			cmd := exec.Command(exe, WorkerSubcommand)
			if isTestBin {
				cmd.Env = append(os.Environ(), envTestWorker+"=1")
			}
			return cmd, nil
		}
	}

	e := &PDFiumExtractor{
		cfg:      cfg,
		slots:    make(chan *workerSlot, cfg.maxWorkers),
		closedCh: make(chan struct{}),
		procs:    make(map[*workerProc]struct{}),
	}
	for range cfg.maxWorkers {
		e.slots <- &workerSlot{}
	}
	return e, nil
}

func (e *PDFiumExtractor) isClosed() bool {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	return e.closed
}

func (e *PDFiumExtractor) withCallTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.cfg.callTimeout > 0 {
		return context.WithTimeout(ctx, e.cfg.callTimeout)
	}
	return ctx, func() {}
}

func (e *PDFiumExtractor) withExtractTimeout(ctx context.Context, maxPages int) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout := e.extractBudget(maxPages); timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

func (e *PDFiumExtractor) extractBudget(maxPages int) time.Duration {
	if e.cfg.extractTimeout > 0 {
		return e.cfg.extractTimeout
	}
	base := e.cfg.callTimeout
	if base <= 0 {
		return 0
	}
	fullBudget := base * 5
	if base == defaultPDFiumCallTimeout && defaultPDFiumExtractTimeout > fullBudget {
		fullBudget = defaultPDFiumExtractTimeout
	}
	if maxPages <= 0 {
		return fullBudget
	}
	perPage := base / 60
	if perPage < time.Millisecond {
		perPage = time.Millisecond
	}
	scaled := base + time.Duration(maxPages)*perPage
	if scaled > fullBudget {
		return fullBudget
	}
	return scaled
}

// Close shuts down all worker child processes, waits for any in-flight process
// launches and child exits, and prevents new processes from starting.
func (e *PDFiumExtractor) Close() error {
	if e == nil {
		return nil
	}
	e.lifeMu.Lock()
	if e.closed {
		e.lifeMu.Unlock()
		e.wg.Wait()
		return nil
	}
	e.closed = true
	close(e.closedCh)
	active := make([]*workerProc, 0, len(e.procs))
	for p := range e.procs {
		active = append(active, p)
	}
	e.lifeMu.Unlock()

	for _, p := range active {
		p.kill()
	}
	e.wg.Wait()
	for _, p := range active {
		p.closeStdout()
	}
	return nil
}

// WorkerPIDs returns the OS process IDs of currently running child workers.
func (e *PDFiumExtractor) WorkerPIDs() []int {
	if e == nil {
		return nil
	}
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	pids := make([]int, 0, len(e.procs))
	for p := range e.procs {
		if p.alive() && p.pid > 0 {
			pids = append(pids, p.pid)
		}
	}
	return pids
}

func (e *PDFiumExtractor) acquireSlot(ctx context.Context) (*workerSlot, error) {
	if e == nil || e.slots == nil {
		return nil, errors.New("pdfium extractor is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.isClosed() {
		return nil, errors.New("pdfium extractor is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	select {
	case <-e.closedCh:
		return nil, errors.New("pdfium extractor is closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	case slot := <-e.slots:
		if e.isClosed() {
			e.slots <- slot
			return nil, errors.New("pdfium extractor is closed")
		}
		return slot, nil
	}
}

func (e *PDFiumExtractor) releaseSlot(slot *workerSlot) {
	if e == nil || slot == nil {
		return
	}
	e.slots <- slot
}

func (e *PDFiumExtractor) ensureProc(ctx context.Context, slot *workerSlot) (*workerProc, error) {
	slot.mu.Lock()
	defer slot.mu.Unlock()

	if slot.proc != nil && slot.proc.alive() {
		return slot.proc, nil
	}
	if slot.proc != nil {
		slot.proc.kill()
		<-slot.proc.exitedCh
		slot.proc.closeStdout()
		slot.proc = nil
	}

	// Reserve lifecycle wg count under lifeMu before spawning so Close() cannot
	// return while a worker launch is in flight.
	e.lifeMu.Lock()
	if e.closed {
		e.lifeMu.Unlock()
		return nil, errors.New("pdfium extractor is closed")
	}
	e.wg.Add(1)
	e.lifeMu.Unlock()

	waitTracked := false
	defer func() {
		if !waitTracked {
			e.wg.Done()
		}
	}()

	cmd, err := e.cfg.cmdFactory(ctx)
	if err != nil {
		return nil, fmt.Errorf("create pdfium worker command: %w", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pdfium worker stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("pdfium worker stdout pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	if cmd.Stderr == nil {
		cmd.Stderr = io.Discard
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("start pdfium worker: %w", err)
	}
	// Close the parent's copy of the write end right after Start so reads on
	// stdoutR see EOF when the child exits, while cmd.Wait never closes stdoutR
	// out from under an in-flight readLineBounded.
	_ = stdoutW.Close()

	proc := &workerProc{
		cmd:      cmd,
		pid:      cmd.Process.Pid,
		stdin:    stdin,
		stdoutR:  stdoutR,
		stdout:   bufio.NewReader(stdoutR),
		exitedCh: make(chan struct{}),
	}

	e.lifeMu.Lock()
	if e.closed {
		e.lifeMu.Unlock()
		proc.kill()
		_ = cmd.Wait()
		proc.closeStdout()
		close(proc.exitedCh)
		return nil, errors.New("pdfium extractor is closed")
	}
	e.procs[proc] = struct{}{}
	e.lifeMu.Unlock()

	waitTracked = true
	go func() {
		defer e.wg.Done()
		waitErr := cmd.Wait()
		proc.mu.Lock()
		proc.waitErr = waitErr
		proc.mu.Unlock()
		close(proc.exitedCh)

		e.lifeMu.Lock()
		delete(e.procs, proc)
		e.lifeMu.Unlock()
	}()

	slot.proc = proc
	return proc, nil
}

func (e *PDFiumExtractor) dropSlotProc(slot *workerSlot, proc *workerProc) {
	slot.mu.Lock()
	if slot.proc == proc {
		slot.proc = nil
	}
	slot.mu.Unlock()
	if proc != nil {
		proc.kill()
		<-proc.exitedCh
		proc.closeStdout()
	}
}

func (p *workerProc) closeStdout() {
	p.stdoutCloseOnce.Do(func() {
		if p.stdoutR != nil {
			_ = p.stdoutR.Close()
		}
	})
}

func (p *workerProc) alive() bool {
	select {
	case <-p.exitedCh:
		return false
	default:
		return true
	}
}

func (p *workerProc) kill() {
	p.killOnce.Do(func() {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	})
}

func (p *workerProc) exitError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

func (e *PDFiumExtractor) callSlot(callCtx context.Context, slot *workerSlot, req workerRequest) (workerResponse, error) {
	if callCtx == nil {
		callCtx = context.Background()
	}
	proc, err := e.ensureProc(callCtx, slot)
	if err != nil {
		return workerResponse{}, err
	}

	req.ID = e.nextSeq.Add(1)
	payload, err := json.Marshal(req)
	if err != nil {
		return workerResponse{}, fmt.Errorf("encode pdfium request: %w", err)
	}
	payload = append(payload, '\n')

	type ioResult struct {
		resp workerResponse
		err  error
	}
	maxResp := e.cfg.maxRespBytes
	if maxResp <= 0 {
		maxResp = defaultMaxWorkerResponseBytes
	}
	resCh := make(chan ioResult, 1)
	go func() {
		if _, werr := proc.stdin.Write(payload); werr != nil {
			resCh <- ioResult{err: fmt.Errorf("write to pdfium worker: %w", werr)}
			return
		}
		if e.cfg.testBeforeRead != nil {
			e.cfg.testBeforeRead(proc.exitedCh)
		}
		line, rerr := readLineBounded(proc.stdout, maxResp)
		if rerr != nil {
			resCh <- ioResult{err: fmt.Errorf("read from pdfium worker: %w", rerr)}
			return
		}
		var resp workerResponse
		if uerr := json.Unmarshal(line, &resp); uerr != nil {
			resCh <- ioResult{err: fmt.Errorf("decode pdfium worker response: %w", uerr)}
			return
		}
		resCh <- ioResult{resp: resp}
	}()

	select {
	case res := <-resCh:
		if res.err != nil {
			e.dropSlotProc(slot, proc)
			if werr := proc.exitError(); werr != nil {
				return workerResponse{}, fmt.Errorf("pdfium worker crashed (%v): %w", werr, res.err)
			}
			return workerResponse{}, res.err
		}
		if res.resp.ID != req.ID {
			e.dropSlotProc(slot, proc)
			return workerResponse{}, fmt.Errorf("pdfium worker response id mismatch: got %d want %d", res.resp.ID, req.ID)
		}
		if res.resp.WorkerDead || isFatalWorkerError(res.resp.Error) {
			e.dropSlotProc(slot, proc)
		}
		if res.resp.Error != "" {
			if res.resp.ErrNotFnd {
				return workerResponse{}, fmt.Errorf("%s: %w", res.resp.Error, os.ErrNotExist)
			}
			switch res.resp.ErrCode {
			case "invalid_page":
				return workerResponse{}, fmt.Errorf("%s: %w", res.resp.Error, ErrInvalidPage)
			case "invalid_crop":
				return workerResponse{}, fmt.Errorf("%s: %w", res.resp.Error, ErrInvalidCrop)
			}
			return workerResponse{}, errors.New(res.resp.Error)
		}
		return res.resp, nil

	case <-callCtx.Done():
		e.dropSlotProc(slot, proc)
		<-resCh
		return workerResponse{}, fmt.Errorf("pdfium %s: %w", req.Op, callCtx.Err())

	case <-e.closedCh:
		e.dropSlotProc(slot, proc)
		<-resCh
		return workerResponse{}, errors.New("pdfium extractor is closed")
	}
}

func readLineBounded(r *bufio.Reader, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxWorkerResponseBytes
	}
	var out []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(out)+len(frag) > maxBytes {
			return nil, fmt.Errorf("%w (%d bytes limit)", errWorkerResponseTooLarge, maxBytes)
		}
		out = append(out, frag...)
		if err == nil {
			return out, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(out) > 0 {
			return out, nil
		}
		return nil, err
	}
}

func validatePathSyntax(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("open pdf: empty path")
	}
	if strings.ContainsRune(path, 0) {
		return errors.New("open pdf: invalid NUL byte in path")
	}
	return nil
}

// Inspect opens the PDF once in a worker process and extracts page count,
// document metadata, and up to maxPages pages.
func (e *PDFiumExtractor) Inspect(ctx context.Context, path string, maxPages int) (InspectResult, error) {
	if err := validatePathSyntax(path); err != nil {
		return InspectResult{}, err
	}
	slot, err := e.acquireSlot(ctx)
	if err != nil {
		return InspectResult{}, err
	}
	defer e.releaseSlot(slot)

	callCtx, cancel := e.withCallTimeout(ctx)
	defer cancel()

	resp, err := e.callSlot(callCtx, slot, workerRequest{
		Op:       "inspect",
		Path:     path,
		MaxPages: maxPages,
	})
	if err != nil {
		return InspectResult{}, err
	}
	if resp.Inspect == nil {
		return InspectResult{}, errors.New("pdfium worker returned empty inspect result")
	}
	return *resp.Inspect, nil
}

// PageCount returns the total number of pages in the PDF at path.
func (e *PDFiumExtractor) PageCount(ctx context.Context, path string) (int, error) {
	if err := validatePathSyntax(path); err != nil {
		return 0, err
	}
	slot, err := e.acquireSlot(ctx)
	if err != nil {
		return 0, err
	}
	defer e.releaseSlot(slot)

	callCtx, cancel := e.withCallTimeout(ctx)
	defer cancel()

	resp, err := e.callSlot(callCtx, slot, workerRequest{
		Op:   "page_count_path",
		Path: path,
	})
	if err != nil {
		return 0, err
	}
	return resp.PageCount, nil
}

// ExtractMetadata reads document info dictionary strings from the PDF at path.
func (e *PDFiumExtractor) ExtractMetadata(ctx context.Context, path string) (DocumentMetadata, error) {
	if err := validatePathSyntax(path); err != nil {
		return DocumentMetadata{}, err
	}
	slot, err := e.acquireSlot(ctx)
	if err != nil {
		return DocumentMetadata{}, err
	}
	defer e.releaseSlot(slot)

	callCtx, cancel := e.withCallTimeout(ctx)
	defer cancel()

	resp, err := e.callSlot(callCtx, slot, workerRequest{
		Op:   "metadata_path",
		Path: path,
	})
	if err != nil {
		return DocumentMetadata{}, err
	}
	if resp.Metadata == nil {
		return DocumentMetadata{}, nil
	}
	return *resp.Metadata, nil
}

// ExtractPages extracts up to maxPages pages starting from page 1.
// If maxPages <= 0, all pages in the document are extracted.
func (e *PDFiumExtractor) ExtractPages(ctx context.Context, path string, maxPages int) ([]Page, error) {
	if err := validatePathSyntax(path); err != nil {
		return nil, err
	}
	slot, err := e.acquireSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer e.releaseSlot(slot)

	callCtx, cancel := e.withExtractTimeout(ctx, maxPages)
	defer cancel()

	resp, err := e.callSlot(callCtx, slot, workerRequest{
		Op:       "extract_pages_path",
		Path:     path,
		MaxPages: maxPages,
	})
	if err != nil {
		return nil, err
	}
	return resp.Pages, nil
}

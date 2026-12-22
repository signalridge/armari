package pdftext

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	envHelperMode      = "ARMARI_PDFIUM_TEST_HELPER_MODE"
	envHelperStateFile = "ARMARI_PDFIUM_TEST_HELPER_STATE"
)

// TestPDFiumHelperProcess is a subprocess helper used by child-pool isolation
// tests to simulate hanging and crashing PDFium worker children.
func TestPDFiumHelperProcess(t *testing.T) {
	mode := os.Getenv(envHelperMode)
	if mode == "" {
		return
	}
	stateFile := os.Getenv(envHelperStateFile)

	reader := bufio.NewReader(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	calls := 0
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			calls++
			var req workerRequest
			if uerr := json.Unmarshal(line, &req); uerr != nil {
				_ = enc.Encode(workerResponse{ID: req.ID, Error: uerr.Error()})
				continue
			}

			switch mode {
			case "hang-first":
				if firstAttempt(stateFile) {
					time.Sleep(time.Hour)
				}
			case "crash-first":
				if firstAttempt(stateFile) {
					os.Exit(42)
				}
			case "crash-on-second-op":
				if calls == 2 && firstAttempt(stateFile) {
					os.Exit(43)
				}
			case "wasm-trap-first":
				if calls == 1 && firstAttempt(stateFile) {
					if eerr := enc.Encode(workerResponse{
						ID:    req.ID,
						Error: "load page 47: wasm error: unreachable",
					}); eerr != nil {
						os.Exit(2)
					}
					continue
				}
				if calls > 1 {
					// Simulates a zombie worker whose wazero module is closed
					// after trapping on call 1.
					if eerr := enc.Encode(workerResponse{
						ID:    req.ID,
						Error: "pdfium extractor is closed",
					}); eerr != nil {
						os.Exit(2)
					}
					continue
				}
			case "recycle-after-ok":
				if firstAttempt(stateFile) {
					if eerr := enc.Encode(workerResponse{
						ID:         req.ID,
						PageCount:  7,
						WorkerDead: true,
					}); eerr != nil {
						os.Exit(2)
					}
					os.Exit(0)
				}
			case "recycle-exit-immediate":
				if eerr := enc.Encode(workerResponse{
					ID:         req.ID,
					Pages:      []Page{{Number: 1, Text: strings.Repeat("x", 1024)}},
					WorkerDead: true,
				}); eerr != nil {
					os.Exit(2)
				}
				os.Exit(0)
			case "sleep-100ms":
				time.Sleep(100 * time.Millisecond)
			case "sleep-200ms":
				time.Sleep(200 * time.Millisecond)
			case "gate-extract":
				if req.Op == "extract_pages_path" {
					f, ferr := os.OpenFile(stateFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
					if ferr == nil {
						_, _ = f.WriteString(req.Op + "\n")
						_ = f.Close()
					}
					deadline := time.Now().Add(10 * time.Second)
					for time.Now().Before(deadline) {
						if _, serr := os.Stat(stateFile + ".go"); serr == nil {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
			}

			resp := workerResponse{ID: req.ID}
			switch req.Op {
			case "page_count_path":
				resp.PageCount = 7
			case "extract_pages_path":
				resp.Pages = []Page{{Number: 1, Text: "helper"}}
			case "extract_layout_path":
				resp.Layout = &LayoutResult{
					PageCount: 1,
					Pages:     []Page{{Number: 1, Text: "helper-layout"}},
				}
			default:
				resp.Error = fmt.Sprintf("unexpected helper op %q", req.Op)
			}
			if eerr := enc.Encode(resp); eerr != nil {
				os.Exit(2)
			}
		}
		if err != nil {
			os.Exit(0)
		}
	}
}

func firstAttempt(stateFile string) bool {
	f, err := os.OpenFile(stateFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func helperCmdFactory(t *testing.T, mode, stateFile string) func(context.Context) (*exec.Cmd, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return func(_ context.Context) (*exec.Cmd, error) {
		cmd := exec.Command(exe, "-test.run=^TestPDFiumHelperProcess$")
		cmd.Env = append(os.Environ(),
			envHelperMode+"="+mode,
			envHelperStateFile+"="+stateFile,
		)
		return cmd, nil
	}
}

func TestPDFiumQuotaAcquiredBeforeWorkerCall(t *testing.T) {
	ctx := context.Background()
	logFile := filepath.Join(t.TempDir(), "ops.log")
	sample := samplePDFPath(t)

	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(2),
		WithCallTimeout(5*time.Second),
		WithWorkerCmdFactory(helperCmdFactory(t, "gate-extract", logFile)),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	countRecorded := func() int {
		b, err := os.ReadFile(logFile)
		if err != nil {
			return 0
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			return 0
		}
		return len(strings.Split(s, "\n"))
	}

	errCh := make(chan error, 2)
	for range 2 {
		go func() {
			_, callErr := ext.ExtractPages(ctx, sample, 1)
			errCh <- callErr
		}()
	}

	waitDeadline := time.Now().Add(5 * time.Second)
	for countRecorded() < 2 && time.Now().Before(waitDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := countRecorded(); got != 2 {
		t.Fatalf("recorded worker calls = %d, want 2 before saturation check", got)
	}
	before := countRecorded()

	// Pool MaxWorkers=2 is exhausted; a queued call must fail waiting for the
	// worker quota without dispatching to any worker.
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	_, err = ext.ExtractPages(waitCtx, filepath.Join(t.TempDir(), "nonexistent.pdf"), 1)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued ExtractPages err = %v, want context.DeadlineExceeded", err)
	}
	if after := countRecorded(); after != before {
		t.Fatalf("worker handled %d extra ops before acquiring quota", after-before)
	}

	// Releasing the gated workers allows a queued request to proceed.
	go func() {
		time.Sleep(25 * time.Millisecond)
		_ = os.WriteFile(logFile+".go", nil, 0o600)
	}()
	reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
	defer reqCancel()
	pages, err := ext.ExtractPages(reqCtx, sample, 1)
	if err != nil {
		t.Fatalf("ExtractPages after quota release: %v", err)
	}
	for range 2 {
		if gerr := <-errCh; gerr != nil {
			t.Fatalf("gated ExtractPages: %v", gerr)
		}
	}
	if len(pages) != 1 || countRecorded() != before+1 {
		t.Fatalf("pages=%d recorded=%d (want %d)", len(pages), countRecorded(), before+1)
	}
}

func TestPDFiumHangingChildTimeoutKillAndRestart(t *testing.T) {
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "hang-state")
	sample := samplePDFPath(t)

	var spawns atomic.Int32
	baseFactory := helperCmdFactory(t, "hang-first", stateFile)
	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		WithCallTimeout(120*time.Millisecond),
		WithWorkerCmdFactory(func(c context.Context) (*exec.Cmd, error) {
			spawns.Add(1)
			return baseFactory(c)
		}),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	start := time.Now()
	_, err = ext.PageCount(ctx, sample)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PageCount on hanging child err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
	if pids := ext.WorkerPIDs(); len(pids) != 0 {
		t.Fatalf("expected dead hung worker to be reaped, remaining PIDs=%v", pids)
	}

	cnt, err := ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("PageCount after restart failed: %v", err)
	}
	if cnt != 7 {
		t.Fatalf("PageCount = %d, want 7", cnt)
	}
	if got := spawns.Load(); got != 2 {
		t.Fatalf("worker spawn count = %d, want 2", got)
	}
	if pids := ext.WorkerPIDs(); len(pids) != 1 {
		t.Fatalf("expected 1 active worker PID after restart, got %v", pids)
	}
}

func TestPDFiumCrashingChildIsolatedAndRestarted(t *testing.T) {
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "crash-state")
	sample := samplePDFPath(t)

	var spawns atomic.Int32
	baseFactory := helperCmdFactory(t, "crash-first", stateFile)
	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		WithCallTimeout(5*time.Second),
		WithWorkerCmdFactory(func(c context.Context) (*exec.Cmd, error) {
			spawns.Add(1)
			return baseFactory(c)
		}),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	if _, err := ext.PageCount(ctx, sample); err == nil {
		t.Fatal("expected error when child crashed")
	}
	if pids := ext.WorkerPIDs(); len(pids) != 0 {
		t.Fatalf("expected crashed worker to be reaped, got %v", pids)
	}

	cnt, err := ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("PageCount after crash recovery failed: %v", err)
	}
	if cnt != 7 {
		t.Fatalf("PageCount = %d, want 7", cnt)
	}
	if got := spawns.Load(); got != 2 {
		t.Fatalf("worker spawn count = %d, want 2", got)
	}
}

func TestPDFiumSecondCallCrashReleasesSlotAndRecovers(t *testing.T) {
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "second-op-crash-state")
	sample := samplePDFPath(t)

	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		WithCallTimeout(5*time.Second),
		WithWorkerCmdFactory(helperCmdFactory(t, "crash-on-second-op", stateFile)),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	cnt, err := ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("first PageCount: %v", err)
	}
	if cnt != 7 {
		t.Fatalf("first PageCount = %d, want 7", cnt)
	}
	if _, err := ext.PageCount(ctx, sample); err == nil {
		t.Fatal("expected error when child crashed on second op")
	}

	cnt, err = ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("PageCount after crash failed: %v", err)
	}
	if cnt != 7 {
		t.Fatalf("PageCount = %d, want 7", cnt)
	}
}

func TestPDFiumRunWorkerDirectProtocol(t *testing.T) {
	sample := samplePDFPath(t)
	in := strings.NewReader(
		fmt.Sprintf(`{"id":1,"op":"ping"}`+"\n"+
			`{"id":2,"op":"page_count_path","path":%s}`+"\n",
			strconv.Quote(sample)),
	)
	var out strings.Builder
	if err := RunWorker(context.Background(), in, &out); err != nil {
		t.Fatalf("RunWorker: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d response lines, want 2: %q", len(lines), out.String())
	}
	var r1, r2 workerResponse
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil || r1.ID != 1 || r1.Error != "" {
		t.Fatalf("unexpected r1: %+v err=%v", r1, err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &r2); err != nil || r2.ID != 2 || r2.Error != "" || r2.PageCount != 2 {
		t.Fatalf("unexpected r2: %+v err=%v", r2, err)
	}
}

func TestPDFiumWasmTrapRecyclesWorkerAndRecovers(t *testing.T) {
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "wasm-trap-state")
	sample := samplePDFPath(t)

	var spawns atomic.Int32
	baseFactory := helperCmdFactory(t, "wasm-trap-first", stateFile)
	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		WithCallTimeout(5*time.Second),
		WithWorkerCmdFactory(func(c context.Context) (*exec.Cmd, error) {
			spawns.Add(1)
			return baseFactory(c)
		}),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	_, err = ext.PageCount(ctx, sample)
	if err == nil || !strings.Contains(err.Error(), "wasm error: unreachable") {
		t.Fatalf("first PageCount err = %v, want wasm error: unreachable", err)
	}
	if pids := ext.WorkerPIDs(); len(pids) != 0 {
		t.Fatalf("expected trapped worker to be dropped and reaped, remaining PIDs=%v", pids)
	}

	cnt, err := ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("second PageCount after wasm trap failed: %v", err)
	}
	if cnt != 7 {
		t.Fatalf("second PageCount = %d, want 7", cnt)
	}
	if got := spawns.Load(); got != 2 {
		t.Fatalf("worker spawn count = %d, want 2", got)
	}
}

func TestPDFiumWorkerRecycleAfterSuccessfulResponse(t *testing.T) {
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "recycle-ok-state")
	sample := samplePDFPath(t)

	var spawns atomic.Int32
	baseFactory := helperCmdFactory(t, "recycle-after-ok", stateFile)
	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		WithCallTimeout(5*time.Second),
		WithWorkerCmdFactory(func(c context.Context) (*exec.Cmd, error) {
			spawns.Add(1)
			return baseFactory(c)
		}),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	cnt, err := ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("first PageCount: %v", err)
	}
	if cnt != 7 {
		t.Fatalf("first PageCount = %d, want 7", cnt)
	}
	if pids := ext.WorkerPIDs(); len(pids) != 0 {
		t.Fatalf("expected recycled worker to be reaped immediately, remaining PIDs=%v", pids)
	}

	cnt, err = ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("second PageCount after recycle: %v", err)
	}
	if cnt != 7 {
		t.Fatalf("second PageCount = %d, want 7", cnt)
	}
	if got := spawns.Load(); got != 2 {
		t.Fatalf("worker spawn count = %d, want 2", got)
	}
}

func TestPDFiumShouldRecycleWorkerChecks(t *testing.T) {
	if !isFatalWorkerError("load page 47: wasm error: unreachable") {
		t.Fatal("expected wasm error to be fatal")
	}
	if !isFatalWorkerError("pdfium extractor is closed") {
		t.Fatal("expected closed extractor error to be fatal")
	}
	if !isFatalWorkerError("pdfium wasm malloc(4096) failed") {
		t.Fatal("expected wasm malloc failure to be fatal")
	}
	if isFatalWorkerError("") || isFatalWorkerError("load page 25: null page handle") || isFatalWorkerError("open pdf: invalid format") {
		t.Fatal("non-fatal PDF errors must not recycle healthy workers")
	}

	eng, err := newInProcessPDFium(context.Background())
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	if !eng.isAlive() {
		t.Fatal("fresh engine should report alive")
	}
	if shouldRecycleWorker(eng, workerResponse{Error: "load page 25: null page handle"}) {
		t.Fatal("healthy engine with ordinary PDF error should not recycle")
	}
	if !shouldRecycleWorker(eng, workerResponse{Error: "load page 47: wasm error: unreachable"}) {
		t.Fatal("wasm error must trigger worker recycle")
	}
	_ = eng.Close()
	if eng.isAlive() {
		t.Fatal("closed engine must not report alive")
	}
	if !shouldRecycleWorker(eng, workerResponse{}) {
		t.Fatal("closed engine must trigger worker recycle even without error text")
	}
}

func TestPDFiumWorkerRecycleDeliversFinalResponseOnImmediateExit(t *testing.T) {
	ctx := context.Background()
	sample := samplePDFPath(t)

	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		WithCallTimeout(5*time.Second),
		WithWorkerCmdFactory(helperCmdFactory(t, "recycle-exit-immediate", filepath.Join(t.TempDir(), "state"))),
		func(c *pdfiumConfig) {
			// Force cmd.Wait() to complete before the parent reads stdout, reproducing
			// the race where StdoutPipe is closed out from under readLineBounded.
			c.testBeforeRead = func(exitedCh <-chan struct{}) {
				select {
				case <-exitedCh:
				case <-time.After(5 * time.Second):
				}
			}
		},
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	for i := range 5 {
		pages, err := ext.ExtractPages(ctx, sample, 1)
		if err != nil {
			t.Fatalf("iter %d: ExtractPages failed when worker exited right after response: %v", i, err)
		}
		if len(pages) != 1 || len(pages[0].Text) != 1024 {
			t.Fatalf("iter %d: unexpected pages len=%d textLen=%d", i, len(pages), len(pages[0].Text))
		}
	}
}

func TestPDFiumCallDeadlineStartsAfterSlotAcquire(t *testing.T) {
	ctx := context.Background()
	sample := samplePDFPath(t)

	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		// Fits one 500ms call with room to spare, but not two queued ones.
		WithCallTimeout(900*time.Millisecond),
		WithWorkerCmdFactory(helperCmdFactory(t, "sleep-500ms", filepath.Join(t.TempDir(), "state"))),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	// Warm the single worker so spawn time does not skew the first call.
	if _, err := ext.PageCount(ctx, sample); err != nil {
		t.Fatalf("warm PageCount: %v", err)
	}

	errCh := make(chan error, 2)
	for range 2 {
		go func() {
			_, callErr := ext.PageCount(ctx, sample)
			errCh <- callErr
		}()
	}
	for range 2 {
		if callErr := <-errCh; callErr != nil {
			t.Fatalf("queued PageCount failed despite per-call execution fitting budget: %v", callErr)
		}
	}
}

func TestPDFiumExtractBudgetExceedsBaseCallTimeout(t *testing.T) {
	ctx := context.Background()
	sample := samplePDFPath(t)

	ext, err := NewPDFiumExtractorWithOptions(
		ctx,
		WithMaxWorkers(1),
		WithCallTimeout(120*time.Millisecond),
		WithWorkerCmdFactory(helperCmdFactory(t, "sleep-200ms", filepath.Join(t.TempDir(), "state"))),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	if _, err := ext.PageCount(ctx, sample); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PageCount err = %v, want context.DeadlineExceeded", err)
	}

	layout, err := ext.ExtractLayout(ctx, sample, 0)
	if err != nil {
		t.Fatalf("ExtractLayout(all pages) should use larger extract budget, got err: %v", err)
	}
	if len(layout.Pages) != 1 {
		t.Fatalf("ExtractLayout pages = %d, want 1", len(layout.Pages))
	}

	pages, err := ext.ExtractPages(ctx, sample, 0)
	if err != nil {
		t.Fatalf("ExtractPages(all pages) should use larger extract budget, got err: %v", err)
	}
	if len(pages) != 1 {
		t.Fatalf("ExtractPages pages = %d, want 1", len(pages))
	}
}

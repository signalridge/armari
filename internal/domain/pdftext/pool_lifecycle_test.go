package pdftext

import (
	"context"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Overlapping first PageCount and Close must be race-free and Close
// must wait for any in-progress child launch.
func TestRepro_5_OverlappingStartAndCloseRaceFree(t *testing.T) {
	sample := samplePDFPath(t)
	stateFile := filepath.Join(t.TempDir(), "state")

	for range 50 {
		ext, err := NewPDFiumExtractorWithOptions(
			context.Background(),
			WithMaxWorkers(1),
			WithCallTimeout(2*time.Second),
			WithWorkerCmdFactory(helperCmdFactory(t, "normal", stateFile)),
		)
		if err != nil {
			t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = ext.PageCount(context.Background(), sample)
		}()
		go func() {
			defer wg.Done()
			_ = ext.Close()
		}()
		wg.Wait()

		if pids := ext.WorkerPIDs(); len(pids) != 0 {
			t.Fatalf("worker leaked after Close: %v", pids)
		}
	}
}

// Standalone binary hosts (eval/perf/sizeprobe) must dispatch PDFium worker cleanly.
func TestRepro_6_SizeprobeBinaryPDFiumWorks(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "probe_pdfium")
	build := exec.Command("go", "build", "-tags", "probe_pdfium", "-o", bin, "github.com/signalridge/armari/eval/perf/sizeprobe")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe_pdfium: %v\n%s", err, out)
	}
	sample := samplePDFPath(t)
	out, err := exec.Command(bin, sample).CombinedOutput()
	if err != nil {
		t.Fatalf("run probe_pdfium: %v\n%s", err, out)
	}
	if string(out) != "1 <nil>\n" {
		t.Fatalf("probe_pdfium output = %q, want %q", string(out), "1 <nil>\n")
	}
}

//go:build integration

package pdftext

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeLargeValidPDF(t *testing.T, path string, minBytes int) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var offsets [7]int64
	pos := int64(0)
	writeStr := func(s string) {
		n, err := f.WriteString(s)
		if err != nil {
			t.Fatal(err)
		}
		pos += int64(n)
	}

	writeStr("%PDF-1.4\n")
	offsets[1] = pos
	writeStr("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	offsets[2] = pos
	writeStr("2 0 obj\n<< /Type /Pages /Kids [3 0 R 5 0 R] /Count 2 >>\nendobj\n")
	offsets[3] = pos
	writeStr("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 6 0 R >>\nendobj\n")
	offsets[4] = pos
	writeStr("4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
	offsets[5] = pos
	writeStr("5 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>\nendobj\n")
	offsets[6] = pos

	p1Stream := "BT\n/F1 14 Tf\n72 720 Td\n(Large PDF First Page Test) Tj\n0 -20 Td\n(DOI: 10.1145/3442188.3445922) Tj\nET\n"
	writeStr(fmt.Sprintf("6 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(p1Stream), p1Stream))

	if pos < int64(minBytes) {
		padLen := int64(minBytes) - pos
		writeStr("%")
		chunk := bytes.Repeat([]byte("P"), 64<<10)
		for written := int64(0); written < padLen; {
			toWrite := min(int64(len(chunk)), padLen-written)
			n, err := f.Write(chunk[:toWrite])
			if err != nil {
				t.Fatal(err)
			}
			pos += int64(n)
			written += int64(n)
		}
		writeStr("\n")
	}

	xrefPos := pos
	writeStr("xref\n0 7\n0000000000 65535 f \n")
	for i := 1; i <= 6; i++ {
		writeStr(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
	}
	writeStr(fmt.Sprintf("trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefPos))
}

func TestPDFiumRealChildProcessKillAndRestart(t *testing.T) {
	ctx := context.Background()
	sample := samplePDFPath(t)

	ext, err := NewPDFiumExtractorWithOptions(ctx, WithMaxWorkers(1), WithCallTimeout(45*time.Second))
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	cnt1, err := ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("PageCount 1: %v", err)
	}
	if cnt1 != 2 {
		t.Fatalf("PageCount 1 = %d, want 2", cnt1)
	}
	pids1 := ext.WorkerPIDs()
	if len(pids1) != 1 {
		t.Fatalf("expected 1 worker PID, got %v", pids1)
	}

	p, err := os.FindProcess(pids1[0])
	if err != nil {
		t.Fatalf("FindProcess(%d): %v", pids1[0], err)
	}
	if err := p.Kill(); err != nil {
		t.Fatalf("Kill(%d): %v", pids1[0], err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for len(ext.WorkerPIDs()) > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}

	cnt2, err := ext.PageCount(ctx, sample)
	if err != nil {
		t.Fatalf("PageCount 2 after kill: %v", err)
	}
	if cnt2 != 2 {
		t.Fatalf("PageCount 2 = %d, want 2", cnt2)
	}
	pids2 := ext.WorkerPIDs()
	if len(pids2) != 1 || pids2[0] == pids1[0] {
		t.Fatalf("expected new worker PID != %d, got %v", pids1[0], pids2)
	}
}

// Measures allocations directly inside the in-process PDFium engine doing the read.
func TestPDFiumRandomReadLargePDF(t *testing.T) {
	ctx := context.Background()
	const fileSize = 32 << 20 // 32 MiB
	bigPDF := filepath.Join(t.TempDir(), "large.pdf")
	writeLargeValidPDF(t, bigPDF, fileSize)

	eng, err := newInProcessPDFium(ctx)
	if err != nil {
		t.Fatalf("newInProcessPDFium: %v", err)
	}
	defer eng.Close()

	if _, err := eng.Inspect(ctx, samplePDFPath(t), 1); err != nil {
		t.Fatalf("warmup: %v", err)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	res, err := eng.Inspect(ctx, bigPDF, 1)
	if err != nil {
		t.Fatalf("Inspect large PDF: %v", err)
	}

	runtime.ReadMemStats(&after)
	allocDelta := after.TotalAlloc - before.TotalAlloc
	if allocDelta >= fileSize/2 {
		t.Fatalf("TotalAlloc delta = %d bytes for %d-byte PDF; appears to read whole file into memory", allocDelta, fileSize)
	}
	if res.PageCount != 2 || len(res.Pages) != 1 {
		t.Fatalf("large PDF PageCount=%d len(Pages)=%d, want 2 and 1", res.PageCount, len(res.Pages))
	}
	if !strings.Contains(res.Pages[0].Text, "Large PDF First Page Test") {
		t.Fatalf("page 1 text missing expected title: %q", res.Pages[0].Text)
	}
}

func TestPDFiumConcurrentLargePDFsFirstPage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	numFiles := 4
	sizeMB := 16
	if v, err := strconv.Atoi(os.Getenv("ARMARI_PDFTEXT_CONCURRENT_FILES")); err == nil && v > 0 {
		numFiles = v
	}
	if v, err := strconv.Atoi(os.Getenv("ARMARI_PDFTEXT_CONCURRENT_MB")); err == nil && v > 0 {
		sizeMB = v
	}
	paths := make([]string, numFiles)
	for i := range paths {
		p := filepath.Join(dir, fmt.Sprintf("large-%d.pdf", i))
		writeLargeValidPDF(t, p, sizeMB<<20)
		paths[i] = p
	}

	ext, err := NewPDFiumExtractor(ctx)
	if err != nil {
		t.Fatalf("NewPDFiumExtractor: %v", err)
	}
	defer ext.Close()

	var wg sync.WaitGroup
	errs := make(chan error, numFiles)
	for _, p := range paths {
		wg.Add(1)
		go func(pdfPath string) {
			defer wg.Done()
			res, err := ext.Inspect(ctx, pdfPath, 1)
			if err != nil {
				errs <- err
				return
			}
			if res.PageCount != 2 || len(res.Pages) != 1 || !strings.Contains(res.Pages[0].Text, "Large PDF First Page Test") {
				errs <- fmt.Errorf("unexpected inspect result on %s: pages=%d count=%d", pdfPath, len(res.Pages), res.PageCount)
			}
		}(p)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

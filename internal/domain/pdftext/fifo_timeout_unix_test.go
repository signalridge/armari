//go:build !windows

package pdftext

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO with no writer must never block the parent in os.Open;
// the child opens it and is killed when the per-call timeout expires.
func TestRepro_7_FIFOOpenTimeoutKillsChildWithoutBlockingParent(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "blocked.pdf")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	ext, err := NewPDFiumExtractorWithOptions(
		context.Background(),
		WithMaxWorkers(1),
		WithCallTimeout(100*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	defer ext.Close()

	start := time.Now()
	_, err = ext.PageCount(context.Background(), fifo)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PageCount(fifo) err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("FIFO call blocked parent too long: %v", elapsed)
	}
}

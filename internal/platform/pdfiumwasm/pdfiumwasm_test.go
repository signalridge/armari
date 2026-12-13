package pdfiumwasm

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestGzippedAndBytes(t *testing.T) {
	gz := Gzipped()
	if len(gz) < 100_000 {
		t.Fatalf("unexpectedly small gzipped pdfium.wasm: %d bytes", len(gz))
	}
	if gz[0] != 0x1f || gz[1] != 0x8b {
		t.Fatalf("missing gzip magic header: %x %x", gz[0], gz[1])
	}

	// Verify deterministic gzip header (zero mtime, no filename, portable OS=255).
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	_ = zr.Close()
	if !zr.ModTime.IsZero() || zr.Name != "" {
		t.Errorf("non-deterministic gzip header: ModTime=%v Name=%q", zr.ModTime, zr.Name)
	}

	raw, err := Bytes()
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	if !bytes.HasPrefix(raw, []byte{0x00, 'a', 's', 'm'}) {
		t.Fatalf("missing WASM magic header: %x", raw[:min(4, len(raw))])
	}

	// When node_modules is installed, verify embedded pdfium.wasm.gz matches the pinned npm package.
	srcPath := filepath.Join("..", "..", "..", "node_modules", "@embedpdf", "pdfium", "dist", "pdfium.wasm")
	diskBytes, err := os.ReadFile(srcPath)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read %s: %v", srcPath, err)
	}
	if !bytes.Equal(raw, diskBytes) {
		t.Fatalf("embedded pdfium.wasm.gz (%d bytes) drifted from %s (%d bytes); run 'make assets'", len(raw), srcPath, len(diskBytes))
	}
}

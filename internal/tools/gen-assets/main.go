package main

import (
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	pdfiumSrcPath = "node_modules/@embedpdf/pdfium/dist/pdfium.wasm"
	pdfiumOutPath = "internal/platform/pdfiumwasm/pdfium.wasm.gz"
)

func main() {
	check := flag.Bool("check", false, "verify committed compressed assets match deterministic outputs without modifying files")
	flag.Parse()

	if err := run(*check); err != nil {
		fmt.Fprintf(os.Stderr, "gen-assets: %v\n", err)
		os.Exit(1)
	}
}

func run(check bool) error {
	pdfiumGZ, err := buildPDFiumGzip(pdfiumSrcPath)
	if err != nil {
		return err
	}

	if check {
		cur, err := os.ReadFile(pdfiumOutPath)
		if err != nil {
			return fmt.Errorf("read %s: %w (run 'make assets')", pdfiumOutPath, err)
		}
		if !bytes.Equal(cur, pdfiumGZ) {
			return fmt.Errorf("%s is out of date with %s (run 'make assets')", pdfiumOutPath, pdfiumSrcPath)
		}
		return nil
	}

	cur, err := os.ReadFile(pdfiumOutPath)
	if err == nil && bytes.Equal(cur, pdfiumGZ) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(pdfiumOutPath), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(pdfiumOutPath), err)
	}
	if err := os.WriteFile(pdfiumOutPath, pdfiumGZ, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", pdfiumOutPath, err)
	}
	return nil
}

func buildPDFiumGzip(srcPath string) ([]byte, error) {
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w (ensure bun install has been run)", srcPath, err)
	}
	if !bytes.HasPrefix(raw, []byte{0x00, 'a', 's', 'm'}) {
		return nil, fmt.Errorf("%s is not a valid WebAssembly binary", srcPath)
	}
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, fmt.Errorf("create gzip writer: %w", err)
	}
	gw.Header = gzip.Header{
		ModTime: time.Time{},
		OS:      255, // unknown OS, portable deterministic header
	}
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return nil, fmt.Errorf("compress %s: %w", srcPath, err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("close gzip writer for %s: %w", srcPath, err)
	}
	return buf.Bytes(), nil
}

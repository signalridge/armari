// Package pdfiumwasm embeds a single gzip-compressed copy of pdfium.wasm
// shared by both the server-side pdftext extractor (wazero) and the headless
// Web UI reader (/ui/assets/pdfium-*.wasm), avoiding duplicate WASM payloads
// in the product binary.
//
// Provenance: pdfium.wasm.gz is a deterministic gzip of
// node_modules/@embedpdf/pdfium/dist/pdfium.wasm from the npm package
// @embedpdf/pdfium 2.15.1 (pinned in package.json and bun.lock). Reproduce it
// with `bun install --frozen-lockfile && make assets`; `make assets-check`
// verifies that the committed file equals the regenerated one. The module is a
// PDFium build that statically links FreeType, libjpeg-turbo, OpenJPEG, Little
// CMS, zlib and other libraries; their licences are listed in NOTICE and
// THIRD_PARTY_NOTICES.md.
package pdfiumwasm

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
)

//go:embed pdfium.wasm.gz
var pdfiumWasmGZ []byte

// Gzipped returns the embedded gzip-compressed pdfium.wasm payload.
// Callers must not mutate the returned slice.
func Gzipped() []byte {
	return pdfiumWasmGZ
}

// Bytes decompresses and returns the raw pdfium.wasm module bytes.
func Bytes() ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(pdfiumWasmGZ))
	if err != nil {
		return nil, fmt.Errorf("pdfiumwasm: open gzip reader: %w", err)
	}
	defer func() { _ = zr.Close() }()
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("pdfiumwasm: decompress pdfium.wasm: %w", err)
	}
	return raw, nil
}

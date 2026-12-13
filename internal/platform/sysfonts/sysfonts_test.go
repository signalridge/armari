package sysfonts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"
)

func writeFakeFont(t *testing.T, dir, name string, magic []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 64)
	copy(payload, magic)
	if err := os.WriteFile(p, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHandlerDiscoversAndServesCJKFonts(t *testing.T) {
	dir := t.TempDir()
	// PingFang.ttc covers both gb2312 and chinesebig5 and must share ID/URL.
	writeFakeFont(t, dir, "PingFang.ttc", []byte("ttcf\x00\x01\x00\x00"))
	// Simulate macOS APFS NFD filename for ヒラギノ角ゴシック W3.ttc (e.g. ゴ -> コ + \u3099).
	nfdJapanese := norm.NFD.String("ヒラギノ角ゴシック W3.ttc")
	writeFakeFont(t, dir, filepath.Join("nested", nfdJapanese), []byte("OTTO\x00\x0c\x00\x00"))
	// Non-font file named .ttf must be rejected by magic header check.
	writeFakeFont(t, dir, "Arial.ttf", []byte("<html>not a font"))

	h := NewHandler(Config{Dirs: []string{dir}})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-font://localhost/manifest", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /manifest status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if strings.Contains(rec.Body.String(), dir) {
		t.Fatalf("manifest JSON must not leak host directory paths: %s", rec.Body.String())
	}

	var manifest Manifest
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if !manifest.Available {
		t.Fatalf("expected manifest.Available = true, missing=%v", manifest.MissingCharsets)
	}
	if len(manifest.MissingCharsets) != 0 {
		t.Fatalf("expected no missing charsets, got %v", manifest.MissingCharsets)
	}

	byCharset := map[string]FontEntry{}
	for _, f := range manifest.Fonts {
		byCharset[f.CharsetName] = f
	}
	if byCharset["gb2312"].Format != "ttc" || byCharset["gb2312"].Charset != CharsetGB2312 {
		t.Errorf("unexpected gb2312 entry: %+v", byCharset["gb2312"])
	}
	if byCharset["gb2312"].ID != byCharset["chinesebig5"].ID || byCharset["gb2312"].URL != byCharset["chinesebig5"].URL {
		t.Errorf("expected identical path entries to share id and url: gb=%+v big5=%+v", byCharset["gb2312"], byCharset["chinesebig5"])
	}
	if byCharset["shiftjis"].Format != "otf" || byCharset["shiftjis"].Charset != CharsetShiftJIS {
		t.Errorf("unexpected shiftjis NFD match entry: %+v", byCharset["shiftjis"])
	}
	if _, hasAnsi := byCharset["ansi"]; hasAnsi {
		t.Errorf("expected no ansi entry in CJK manifest, got %+v", byCharset["ansi"])
	}

	// Serve font bytes with Range support via canonical font ID URL.
	req := httptest.NewRequest(http.MethodGet, "armari-font://localhost"+byCharset["shiftjis"].URL, nil)
	req.Header.Set("Range", "bytes=0-3")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("GET %s range status = %d, want 206", byCharset["shiftjis"].URL, rec.Code)
	}
	if rec.Body.String() != "OTTO" {
		t.Errorf("GET %s range body = %q, want OTTO", byCharset["shiftjis"].URL, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "font/otf" {
		t.Errorf("Content-Type = %q, want font/otf", got)
	}

	// Traversal, deprecated manifest.json alias, & unknown IDs return 404; POST returns 405.
	for _, bad := range []string{"/", "/manifest.json", "/..", "/../PingFang.ttc", "/unknown", "/a/b"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-font://localhost"+bad, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %q status = %d, want 404", bad, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "armari-font://localhost/manifest", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}

func TestHandlerReportsMissingFallbackFontsClearly(t *testing.T) {
	emptyDir := t.TempDir()
	h := NewHandler(Config{Dirs: []string{emptyDir}})
	manifest := h.Manifest()
	if manifest.Available {
		t.Fatalf("expected manifest.Available = false for empty font dir")
	}
	if len(manifest.MissingCharsets) != 2 {
		t.Fatalf("expected [gb2312 shiftjis] missing, got %v", manifest.MissingCharsets)
	}
}

func TestDarwinSystemShiftJISResolvesToJapaneseFont(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin system fonts check only runs on macOS")
	}
	manifest := NewHandler(Config{}).Manifest()
	var jpFont *FontEntry
	for i := range manifest.Fonts {
		if manifest.Fonts[i].Charset == CharsetShiftJIS {
			jpFont = &manifest.Fonts[i]
			break
		}
	}
	if jpFont == nil {
		t.Fatalf("expected shiftjis entry on macOS, missing=%v", manifest.MissingCharsets)
	}
	normFamily := norm.NFC.String(jpFont.Family)
	if !strings.Contains(normFamily, "ヒラギノ角ゴ") &&
		!strings.Contains(normFamily, "Hiragino Kaku") &&
		!strings.Contains(normFamily, "ヒラギノ明朝") &&
		!strings.Contains(normFamily, "Hiragino Mincho") {
		t.Fatalf("expected shiftjis on macOS to resolve to Hiragino Kaku/Mincho, got %q", jpFont.Family)
	}
}

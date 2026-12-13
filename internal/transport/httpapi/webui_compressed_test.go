package httpapi

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestWebUIHandlerServesPrecompressedAndSharedPDFiumWasm(t *testing.T) {
	indexHTML := []byte("<!doctype html><title>Armari</title>")
	bigJS := bytes.Repeat([]byte("export const x = 42;\n"), 4000) // ~84 KB raw
	webFS := fstest.MapFS{
		"index.html.gz":                      {Data: gzipBytes(t, indexHTML)},
		"assets/main-abc.js.gz":              {Data: gzipBytes(t, bigJS)},
		"assets/pdfium-BJ2Yip8Q.wasm.shared": {Data: nil},
	}
	h := (&apiHandler{}).newWebUIHandler(webFS)

	// 1. Pre-compressed index.html with Accept-Encoding: gzip serves gzip directly with ETag, Vary, Content-Length.
	req := httptest.NewRequest(http.MethodGet, "/ui/", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ui/ (gzip) status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("Content-Length = %q, want %d", got, rec.Body.Len())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	plain, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || !bytes.Equal(plain, indexHTML) {
		t.Fatalf("decompressed index mismatch: got %q err=%v", plain, err)
	}

	// 2. Distinct ETags per representation and If-None-Match 304 semantics.
	reqJSGZ := httptest.NewRequest(http.MethodGet, "/ui/assets/main-abc.js", nil)
	reqJSGZ.Header.Set("Accept-Encoding", "gzip")
	recJSGZ := httptest.NewRecorder()
	h.ServeHTTP(recJSGZ, reqJSGZ)
	etagGZ := recJSGZ.Header().Get("ETag")
	if etagGZ == "" {
		t.Fatal("missing ETag on gzip JS response")
	}

	reqJSPlain := httptest.NewRequest(http.MethodGet, "/ui/assets/main-abc.js", nil)
	recJSPlain := httptest.NewRecorder()
	h.ServeHTTP(recJSPlain, reqJSPlain)
	if recJSPlain.Code != http.StatusOK {
		t.Fatalf("GET /ui/assets/main-abc.js status = %d, want 200", recJSPlain.Code)
	}
	if got := recJSPlain.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("unexpected Content-Encoding = %q without Accept-Encoding", got)
	}
	if !bytes.Equal(recJSPlain.Body.Bytes(), bigJS) {
		t.Fatalf("plain JS body length = %d, want %d", recJSPlain.Body.Len(), len(bigJS))
	}
	etagID := recJSPlain.Header().Get("ETag")
	if etagID == "" || etagID == etagGZ {
		t.Fatalf("expected distinct ETags for gzip (%q) vs identity (%q)", etagGZ, etagID)
	}

	// Matching If-None-Match for gzip returns 304; identity ETag does NOT match gzip representation.
	req304 := httptest.NewRequest(http.MethodGet, "/ui/assets/main-abc.js", nil)
	req304.Header.Set("Accept-Encoding", "gzip")
	req304.Header.Set("If-None-Match", etagGZ)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match with gzip ETag status = %d, want 304", rec304.Code)
	}

	reqMismatch := httptest.NewRequest(http.MethodGet, "/ui/assets/main-abc.js", nil)
	reqMismatch.Header.Set("Accept-Encoding", "gzip")
	reqMismatch.Header.Set("If-None-Match", etagID)
	recMismatch := httptest.NewRecorder()
	h.ServeHTTP(recMismatch, reqMismatch)
	if recMismatch.Code != http.StatusOK {
		t.Fatalf("If-None-Match with identity ETag on gzip request status = %d, want 200", recMismatch.Code)
	}

	// 3. Accept-Encoding q=0 must NOT serve gzip (RFC 9110 §12.5.3).
	for _, ae := range []string{"gzip;q=0, identity;q=1", "gzip; q=0.000", "*;q=0"} {
		reqQ0 := httptest.NewRequest(http.MethodGet, "/ui/assets/main-abc.js", nil)
		reqQ0.Header.Set("Accept-Encoding", ae)
		recQ0 := httptest.NewRecorder()
		h.ServeHTTP(recQ0, reqQ0)
		if recQ0.Code != http.StatusOK {
			t.Fatalf("Accept-Encoding %q status = %d, want 200", ae, recQ0.Code)
		}
		if got := recQ0.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("Accept-Encoding %q returned Content-Encoding=%q, want empty", ae, got)
		}
		if !bytes.Equal(recQ0.Body.Bytes(), bigJS) {
			t.Fatalf("Accept-Encoding %q body mismatch", ae)
		}
	}

	// 4. Range requests with Accept-Encoding: gzip must serve uncompressed identity slices.
	reqRangeJS := httptest.NewRequest(http.MethodGet, "/ui/assets/main-abc.js", nil)
	reqRangeJS.Header.Set("Accept-Encoding", "gzip")
	reqRangeJS.Header.Set("Range", "bytes=10-50")
	recRangeJS := httptest.NewRecorder()
	h.ServeHTTP(recRangeJS, reqRangeJS)
	if recRangeJS.Code != http.StatusPartialContent {
		t.Fatalf("Range JS status = %d, want 206", recRangeJS.Code)
	}
	if got := recRangeJS.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Range JS Content-Encoding = %q, want empty (identity)", got)
	}
	if !bytes.Equal(recRangeJS.Body.Bytes(), bigJS[10:51]) {
		t.Fatalf("Range JS slice = %q, want %q", recRangeJS.Body.Bytes(), bigJS[10:51])
	}

	// 5. Shared pdfium-*.wasm served ONLY for exact Vite-emitted .shared marker;
	//    Range past compressed size (2.14 MB) within raw size (4.65 MB) returns 206, not 416.
	reqWasmGZ := httptest.NewRequest(http.MethodGet, "/ui/assets/pdfium-BJ2Yip8Q.wasm", nil)
	reqWasmGZ.Header.Set("Accept-Encoding", "gzip")
	recWasmGZ := httptest.NewRecorder()
	h.ServeHTTP(recWasmGZ, reqWasmGZ)
	if recWasmGZ.Code != http.StatusOK || recWasmGZ.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("GET pdfium wasm (gzip) status=%d ce=%q", recWasmGZ.Code, recWasmGZ.Header().Get("Content-Encoding"))
	}
	if recWasmGZ.Header().Get("Content-Type") != "application/wasm" {
		t.Fatalf("pdfium wasm Content-Type = %q", recWasmGZ.Header().Get("Content-Type"))
	}

	reqWasmRange := httptest.NewRequest(http.MethodGet, "/ui/assets/pdfium-BJ2Yip8Q.wasm", nil)
	reqWasmRange.Header.Set("Accept-Encoding", "gzip")
	reqWasmRange.Header.Set("Range", "bytes=3000000-3000100")
	recWasmRange := httptest.NewRecorder()
	h.ServeHTTP(recWasmRange, reqWasmRange)
	if recWasmRange.Code != http.StatusPartialContent {
		t.Fatalf("Range on pdfium.wasm status = %d, want 206 (Content-Range=%q)", recWasmRange.Code, recWasmRange.Header().Get("Content-Range"))
	}
	if recWasmRange.Header().Get("Content-Encoding") != "" || recWasmRange.Body.Len() != 101 {
		t.Fatalf("Range on pdfium.wasm ce=%q len=%d, want identity len=101", recWasmRange.Header().Get("Content-Encoding"), recWasmRange.Body.Len())
	}

	reqWasmRaw := httptest.NewRequest(http.MethodGet, "/ui/assets/pdfium-BJ2Yip8Q.wasm", nil)
	recWasmRaw := httptest.NewRecorder()
	h.ServeHTTP(recWasmRaw, reqWasmRaw)
	if recWasmRaw.Code != http.StatusOK || !bytes.HasPrefix(recWasmRaw.Body.Bytes(), []byte{0x00, 'a', 's', 'm'}) {
		t.Fatalf("GET pdfium wasm (raw) failed: status=%d", recWasmRaw.Code)
	}

	// 6. Unknown pdfium hash and direct .shared marker path must return 404.
	for _, badPath := range []string{"/ui/assets/pdfium-NONEXISTENT-HASH.wasm", "/ui/assets/pdfium-BJ2Yip8Q.wasm.shared"} {
		req404 := httptest.NewRequest(http.MethodGet, badPath, nil)
		rec404 := httptest.NewRecorder()
		h.ServeHTTP(rec404, req404)
		if rec404.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", badPath, rec404.Code)
		}
	}
}

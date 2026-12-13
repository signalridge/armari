package shell

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type mapResolver map[string]ResolvedAttachment

func (m mapResolver) Resolve(_ context.Context, id string) (ResolvedAttachment, error) {
	att, ok := m[id]
	if !ok {
		return ResolvedAttachment{}, os.ErrNotExist
	}
	return att, nil
}

func pdfMapResolver(paths map[string]string) mapResolver {
	out := make(mapResolver, len(paths))
	for id, p := range paths {
		out[id] = ResolvedAttachment{Path: p, ContentType: pdfMimeType}
	}
	return out
}

func writeTestPDF(t *testing.T, dir, name string, payload []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPDFHandlerFullAndRanges(t *testing.T) {
	dir := t.TempDir()
	content := []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n")
	pdfPath := writeTestPDF(t, dir, "sample.pdf", content)
	tracePath := filepath.Join(dir, "trace.jsonl")

	h := NewPDFHandler(pdfMapResolver(map[string]string{"att1": pdfPath}), PDFHandlerConfig{
		DataDir:   dir,
		TracePath: tracePath,
	})

	// Full GET
	req := httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/att1", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/pdf" {
		t.Errorf("Content-Type = %q, want application/pdf", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Errorf("body mismatch: got %d bytes, want %d", rec.Body.Len(), len(content))
	}

	// HEAD with Range
	req = httptest.NewRequest(http.MethodHead, "armari-pdf://localhost/att1", nil)
	req.Header.Set("Range", "bytes=0-9")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("HEAD Range status = %d, want 206", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD body len = %d, want 0", rec.Body.Len())
	}
	if got := rec.Header().Get("Content-Range"); got != fmt.Sprintf("bytes 0-9/%d", len(content)) {
		t.Errorf("Content-Range = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "10" {
		t.Errorf("Content-Length = %q, want 10", got)
	}

	// Range GET cases
	cases := []struct {
		name      string
		rangeHdr  string
		wantCode  int
		wantStart int
		wantEnd   int
		wantCR    string
	}{
		{"head-magic", "bytes=0-4", http.StatusPartialContent, 0, 5, fmt.Sprintf("bytes 0-4/%d", len(content))},
		{"middle", "bytes=5-15", http.StatusPartialContent, 5, 16, fmt.Sprintf("bytes 5-15/%d", len(content))},
		{"open-end", fmt.Sprintf("bytes=%d-", len(content)-6), http.StatusPartialContent, len(content) - 6, len(content), fmt.Sprintf("bytes %d-%d/%d", len(content)-6, len(content)-1, len(content))},
		{"suffix", "bytes=-6", http.StatusPartialContent, len(content) - 6, len(content), fmt.Sprintf("bytes %d-%d/%d", len(content)-6, len(content)-1, len(content))},
		{"clamped-end", "bytes=10-99999", http.StatusPartialContent, 10, len(content), fmt.Sprintf("bytes 10-%d/%d", len(content)-1, len(content))},
		{"multi-range", "bytes=0-3, 5-8", http.StatusRequestedRangeNotSatisfiable, 0, 0, fmt.Sprintf("bytes */%d", len(content))},
		{"out-of-bounds", "bytes=99999-", http.StatusRequestedRangeNotSatisfiable, 0, 0, fmt.Sprintf("bytes */%d", len(content))},
		{"inverted", "bytes=10-5", http.StatusRequestedRangeNotSatisfiable, 0, 0, fmt.Sprintf("bytes */%d", len(content))},
		{"bad-unit", "items=0-5", http.StatusRequestedRangeNotSatisfiable, 0, 0, fmt.Sprintf("bytes */%d", len(content))},
		{"malformed", "bytes=abc", http.StatusRequestedRangeNotSatisfiable, 0, 0, fmt.Sprintf("bytes */%d", len(content))},
		{"zero-suffix", "bytes=-0", http.StatusRequestedRangeNotSatisfiable, 0, 0, fmt.Sprintf("bytes */%d", len(content))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/att1", nil)
			r.Header.Set("Range", tc.rangeHdr)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantCode)
			}
			if got := w.Header().Get("Content-Range"); got != tc.wantCR {
				t.Errorf("Content-Range = %q, want %q", got, tc.wantCR)
			}
			if tc.wantCode == http.StatusPartialContent {
				if got := w.Header().Get("Content-Type"); got != "application/pdf" {
					t.Errorf("Content-Type = %q, want application/pdf", got)
				}
				if !bytes.Equal(w.Body.Bytes(), content[tc.wantStart:tc.wantEnd]) {
					t.Errorf("body = %q, want %q", w.Body.Bytes(), content[tc.wantStart:tc.wantEnd])
				}
			}
		})
	}

	// Verify trace JSON lines
	f, err := os.Open(tracePath)
	if err != nil {
		t.Fatalf("open trace: %v", err)
	}
	defer f.Close()
	var entries []PDFTraceEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e PDFTraceEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", sc.Text(), err)
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2+len(cases) {
		t.Fatalf("trace entries = %d, want %d", len(entries), 2+len(cases))
	}
	if entries[0].Method != http.MethodGet || entries[0].BytesSent != int64(len(content)) {
		t.Errorf("first trace entry unexpected: %+v", entries[0])
	}
	if entries[1].Method != http.MethodHead || entries[1].BytesSent != 0 {
		t.Errorf("HEAD trace entry unexpected: %+v", entries[1])
	}
}

func TestPDFHandlerSecurityBoundaries(t *testing.T) {
	dataDir := t.TempDir()
	outsideDir := t.TempDir()

	validPDF := writeTestPDF(t, dataDir, "valid.pdf", []byte("%PDF-1.5\nhello\n"))
	htmlFile := writeTestPDF(t, dataDir, "fake.pdf", []byte("<html><script>alert(1)</script></html>"))
	tinyFile := writeTestPDF(t, dataDir, "tiny.pdf", []byte("%PDF"))
	outsidePDF := writeTestPDF(t, outsideDir, "secret.pdf", []byte("%PDF-1.5\nsecret\n"))

	subDir := filepath.Join(dataDir, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	symlinkEscape := filepath.Join(dataDir, "escape.pdf")
	if err := os.Symlink(outsidePDF, symlinkEscape); err != nil {
		t.Fatal(err)
	}

	h := NewPDFHandler(pdfMapResolver(map[string]string{
		"valid":   validPDF,
		"html":    htmlFile,
		"tiny":    tinyFile,
		"dir":     subDir,
		"outside": outsidePDF,
		"escape":  symlinkEscape,
	}), PDFHandlerConfig{DataDir: dataDir})

	badURLs := []string{
		"armari-pdf://evil.com/valid",
		"armari-pdf://127.0.0.1/valid",
		"armari-pdf://localhost:8080/valid",
		"armari-pdf://user@localhost/valid",
		"armari-pdf:///valid",
		"armari-pdf://localhost/",
		"armari-pdf://localhost",
		"armari-pdf://localhost/valid/extra",
		"armari-pdf://localhost/..",
		"armari-pdf://localhost/.",
		"armari-pdf://localhost/a%2Fb",
		"armari-pdf://localhost/a%5Cb",
		"armari-pdf://localhost/html",
		"armari-pdf://localhost/tiny",
		"armari-pdf://localhost/dir",
		"armari-pdf://localhost/outside",
		"armari-pdf://localhost/escape",
		"armari-pdf://localhost/missing",
	}
	for _, raw := range badURLs {
		t.Run(raw, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, raw, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404", raw, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "alert(1)") || strings.Contains(rec.Body.String(), "secret") {
				t.Errorf("leaked forbidden file content for %s", raw)
			}
		})
	}

	// Backslash in URL path (escaped or raw)
	req := httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/valid", nil)
	req.URL.Path = `/a\b`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("backslash path = %d, want 404", rec.Code)
	}

	// Disallowed method
	req = httptest.NewRequest(http.MethodPost, "armari-pdf://localhost/valid", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", rec.Code)
	}
}

func TestEnvPDFResolver(t *testing.T) {
	dir := t.TempDir()
	pdfPath := writeTestPDF(t, dir, "v1.pdf", []byte("%PDF-1.7\nv1\n"))
	t.Setenv("ARMARI_V1_FILE", pdfPath)

	h := NewPDFHandler(envPDFResolver{}, PDFHandlerConfig{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/v1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1 = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/other", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /other = %d, want 404", rec.Code)
	}
}

func TestPDFHandlerHeadFullAndCanceledContext(t *testing.T) {
	dir := t.TempDir()
	payload := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("A"), 256<<10)...)
	pdfPath := writeTestPDF(t, dir, "large.pdf", payload)
	h := NewPDFHandler(pdfMapResolver(map[string]string{"large": pdfPath}), PDFHandlerConfig{DataDir: dir})

	// HEAD without Range
	headReq := httptest.NewRequest(http.MethodHead, "armari-pdf://localhost/large", nil)
	headRec := httptest.NewRecorder()
	h.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", headRec.Code)
	}
	if headRec.Body.Len() != 0 {
		t.Errorf("HEAD body len = %d, want 0", headRec.Body.Len())
	}
	if got := headRec.Header().Get("Content-Length"); got != fmt.Sprintf("%d", len(payload)) {
		t.Errorf("HEAD Content-Length = %q, want %d", got, len(payload))
	}
	if got := headRec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("HEAD Accept-Ranges = %q, want bytes", got)
	}

	// Pre-canceled context stops copyRange before writing body chunks
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/large", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Body.Len() != 0 {
		t.Errorf("canceled request wrote %d bytes, want 0", rec.Body.Len())
	}
}

func TestPDFHandlerDoubleValidation(t *testing.T) {
	dir := t.TempDir()
	validPayload := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")
	validPDF := writeTestPDF(t, dir, "valid.pdf", validPayload)
	htmlRenamedPDF := writeTestPDF(t, dir, "renamed-html.pdf", []byte("<html><script>alert(1)</script></html>"))

	h := NewPDFHandler(mapResolver{
		"valid":           {Path: validPDF, ContentType: "application/pdf"},
		"valid-case":      {Path: validPDF, ContentType: " APPLICATION/PDF "},
		"header-ok-html":  {Path: validPDF, ContentType: "text/html"},
		"header-ok-octet": {Path: validPDF, ContentType: "application/octet-stream"},
		"header-ok-xpdf":  {Path: validPDF, ContentType: "application/x-pdf"},
		"header-ok-empty": {Path: validPDF, ContentType: ""},
		"type-ok-html":    {Path: htmlRenamedPDF, ContentType: "application/pdf"},
	}, PDFHandlerConfig{DataDir: dir})

	for _, id := range []string{"valid", "valid-case"} {
		t.Run("accept/"+id, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/"+id, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /%s = %d, want 200", id, rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/pdf" {
				t.Errorf("Content-Type = %q, want application/pdf", got)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if !bytes.Equal(rec.Body.Bytes(), validPayload) {
				t.Errorf("body mismatch for /%s", id)
			}
		})
	}

	rejected := []string{
		"header-ok-html",
		"header-ok-octet",
		"header-ok-xpdf",
		"header-ok-empty",
		"type-ok-html",
	}
	for _, id := range rejected {
		t.Run("reject/"+id, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/"+id, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET /%s = %d, want 404", id, rec.Code)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if strings.Contains(rec.Body.String(), "%PDF-") || strings.Contains(rec.Body.String(), "alert(1)") {
				t.Errorf("GET /%s leaked attachment content", id)
			}
		})
	}
}

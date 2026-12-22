package pdfserve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestPDFServeInvalidMultiAndUnknownUnitRangeFallbackTo200(t *testing.T) {
	dir := t.TempDir()
	content := []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n")
	pdfPath := filepath.Join(dir, "sample.pdf")
	if err := os.WriteFile(pdfPath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(ResolverFunc(func(_ context.Context, id string) (ResolvedAttachment, error) {
		if id != "att1" {
			return ResolvedAttachment{}, os.ErrNotExist
		}
		return ResolvedAttachment{Path: pdfPath, ContentType: pdfMimeType}, nil
	}), Config{DataDir: dir}, func(r *http.Request) (string, bool) {
		return "att1", true
	})

	cases := []struct {
		name     string
		rangeHdr string
		wantCode int
		wantCR   string
	}{
		{"multi-range", "bytes=0-3, 5-8", http.StatusOK, ""},
		{"inverted", "bytes=10-5", http.StatusOK, ""},
		{"bad-unit", "items=0-5", http.StatusOK, ""},
		{"malformed", "bytes=abc", http.StatusOK, ""},
		{"out-of-bounds", "bytes=99999-", http.StatusRequestedRangeNotSatisfiable, fmt.Sprintf("bytes */%d", len(content))},
		{"zero-suffix", "bytes=-0", http.StatusRequestedRangeNotSatisfiable, fmt.Sprintf("bytes */%d", len(content))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/attachments/att1/pdf", nil)
			req.Header.Set("Range", tc.rangeHdr)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if got := rec.Header().Get("Content-Range"); got != tc.wantCR {
				t.Fatalf("Content-Range = %q, want %q", got, tc.wantCR)
			}
			if tc.wantCode == http.StatusOK && !bytes.Equal(rec.Body.Bytes(), content) {
				t.Fatalf("body mismatch: got %q, want %q", rec.Body.Bytes(), content)
			}
		})
	}
}

func TestDownloadRangeAndCheapHead(t *testing.T) {
	ctx := context.Background()
	libDir := t.TempDir()
	relPath := "papers/aa/p1/doc.pdf"
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n")
	if err := os.WriteFile(absPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256HexBytes(payload)

	att := DownloadAttachment{
		ID:          "att-dl",
		Path:        absPath,
		ContentType: "application/pdf",
		SHA256:      sum,
		Size:        int64(len(payload)),
		State:       "ok",
		LinkMode:    linkManaged,
		RootDir:     libDir,
		RelPath:     relPath,
		Filename:    "doc.pdf",
	}

	// 1. Valid single-byte Range on GET returns 206 + Content-Range + exact slice.
	f, info, err := VerifyAndOpenDownload(ctx, att)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attachments/att-dl/download", nil)
	req.Header.Set("Range", "bytes=0-9")
	if err := WriteVerifiedHTTPDownload(rec, req, f, info); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("GET Range status = %d, want 206", rec.Code)
	}
	if got := rec.Header().Get("Content-Range"); got != fmt.Sprintf("bytes 0-9/%d", len(payload)) {
		t.Fatalf("Content-Range = %q", got)
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), payload[:10]) {
		t.Fatalf("range body = %q, want %q", rec.Body.Bytes(), payload[:10])
	}

	// 2. Unsatisfiable Range returns 416; invalid/multi-range falls back to 200.
	for _, tc := range []struct {
		name     string
		hdr      string
		ifRange  string
		wantCode int
	}{
		{"unsatisfiable", "bytes=9999-", "", http.StatusRequestedRangeNotSatisfiable},
		{"multi-range", "bytes=0-3, 5-8", "", http.StatusOK},
		{"unknown-unit", "items=0-5", "", http.StatusOK},
		{"matching If-Range", "bytes=0-9", `"sha256-` + sum + `"`, http.StatusPartialContent},
		{"stale If-Range", "bytes=0-9", `"sha256-old"`, http.StatusOK},
		{"stale If-Range past end", "bytes=9999-", `"sha256-old"`, http.StatusOK},
	} {
		f2, info2, err := VerifyAndOpenDownload(ctx, att)
		if err != nil {
			t.Fatal(err)
		}
		r2 := httptest.NewRequest(http.MethodGet, "/api/v1/attachments/att-dl/download", nil)
		r2.Header.Set("Range", tc.hdr)
		if tc.ifRange != "" {
			r2.Header.Set("If-Range", tc.ifRange)
		}
		w2 := httptest.NewRecorder()
		if err := WriteVerifiedHTTPDownload(w2, r2, f2, info2); err != nil {
			_ = f2.Close()
			t.Fatal(err)
		}
		_ = f2.Close()
		if w2.Code != tc.wantCode {
			t.Fatalf("%s status = %d, want %d", tc.name, w2.Code, tc.wantCode)
		}
	}

	// 3. HEAD with Range returns 206 with empty body, and OpenDownloadHead does not re-hash bytes.
	sameSizeOther := bytes.Repeat([]byte("X"), len(payload))
	if err := os.WriteFile(absPath, sameSizeOther, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyAndOpenDownload(ctx, att); !errors.Is(err, ErrDownloadHashMismatch) {
		t.Fatalf("VerifyAndOpenDownload expected ErrDownloadHashMismatch, got %v", err)
	}
	headInfo, err := OpenDownloadHead(ctx, att)
	if err != nil {
		t.Fatalf("OpenDownloadHead failed: %v", err)
	}
	headReq := httptest.NewRequest(http.MethodHead, "/api/v1/attachments/att-dl/download", nil)
	headReq.Header.Set("Range", "bytes=5-15")
	headRec := httptest.NewRecorder()
	if err := WriteVerifiedHTTPDownload(headRec, headReq, nil, headInfo); err != nil {
		t.Fatal(err)
	}
	if headRec.Code != http.StatusPartialContent || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD Range code=%d bodyLen=%d", headRec.Code, headRec.Body.Len())
	}
	if got := headRec.Header().Get("Content-Range"); got != fmt.Sprintf("bytes 5-15/%d", len(payload)) {
		t.Fatalf("HEAD Content-Range = %q", got)
	}
	if got := headRec.Header().Get("Content-Length"); got != "11" {
		t.Fatalf("HEAD Content-Length = %q, want 11", got)
	}
}

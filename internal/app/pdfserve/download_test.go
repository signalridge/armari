package pdfserve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestVerifyAndOpenDownloadAndCopy(t *testing.T) {
	ctx := context.Background()
	libDir := t.TempDir()
	relPath := filepath.ToSlash(filepath.Join("papers", "aa", "paper-1", "Smith2024-Test.pdf"))
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n")
	if err := os.WriteFile(absPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256HexBytes(payload)

	resolved := DownloadAttachment{
		ID:          "att-1",
		Path:        absPath,
		ContentType: "application/pdf",
		SHA256:      sum,
		Size:        int64(len(payload)),
		State:       "ok",
		LinkMode:    linkManaged,
		RootDir:     libDir,
		RelPath:     relPath,
		Filename:    "Smith2024-Test.pdf",
	}

	f, info, err := VerifyAndOpenDownload(ctx, resolved)
	if err != nil {
		t.Fatalf("VerifyAndOpenDownload: %v", err)
	}
	defer f.Close()

	if info.Size != int64(len(payload)) || info.SHA256 != sum || info.Filename != "Smith2024-Test.pdf" {
		t.Fatalf("unexpected info: %+v", info)
	}

	// Refuse overwriting source file, library root, data dir, or symlink into either.
	dataDir := t.TempDir()
	if err := CopyVerifiedToPath(ctx, f, info, absPath, absPath, libDir, dataDir); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("expected ErrDownloadUnavailable overwriting source, got %v", err)
	}
	if err := CopyVerifiedToPath(ctx, f, info, absPath, filepath.Join(libDir, "papers", "other.pdf"), libDir, dataDir); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("expected ErrDownloadUnavailable inside libDir, got %v", err)
	}
	if err := CopyVerifiedToPath(ctx, f, info, absPath, filepath.Join(dataDir, "armari.db"), libDir, dataDir); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("expected ErrDownloadUnavailable inside dataDir, got %v", err)
	}
	symLinkParent := filepath.Join(t.TempDir(), "sym-data")
	if err := os.Symlink(dataDir, symLinkParent); err == nil {
		if err := CopyVerifiedToPath(ctx, f, info, absPath, filepath.Join(symLinkParent, "newsubdir", "armari.db"), libDir, dataDir); !errors.Is(err, ErrDownloadUnavailable) {
			t.Fatalf("expected ErrDownloadUnavailable through symlinked ancestor into dataDir, got %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dataDir, "newsubdir")); !os.IsNotExist(statErr) {
			t.Fatalf("must not create directories inside forbidden dir before rejecting")
		}
	}

	// Copy to valid export destination.
	destDir := t.TempDir()
	destPath := filepath.Join(destDir, "exported.pdf")
	if err := CopyVerifiedToPath(ctx, f, info, absPath, destPath, libDir, dataDir); err != nil {
		t.Fatalf("CopyVerifiedToPath: %v", err)
	}
	got, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("exported bytes mismatch: got %q", got)
	}
}

func TestVerifyAndOpenDownloadRejectsNonManagedTamperedRemoteUnverifiedAndSymlink(t *testing.T) {
	ctx := context.Background()
	libDir := t.TempDir()
	outsideDir := t.TempDir()

	relPath := "papers/aa/p1/doc.pdf"
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := []byte("%PDF-1.7\noriginal\n")
	if err := os.WriteFile(absPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	origSum := sha256HexBytes(orig)

	// 1. Linked (non-managed) attachment strictly rejected (#1).
	if _, _, err := VerifyAndOpenDownload(ctx, DownloadAttachment{
		ID: "att-linked", Path: absPath, SHA256: origSum, Size: int64(len(orig)), State: "ok",
		LinkMode: "linked",
	}); !errors.Is(err, ErrDownloadNotManaged) {
		t.Fatalf("linked link_mode err = %v, want ErrDownloadNotManaged", err)
	}

	// 2. Empty state rejected (#6 — no fallback of "" to "ok").
	if _, _, err := VerifyAndOpenDownload(ctx, DownloadAttachment{
		ID: "att-empty-state", Path: absPath, SHA256: origSum, Size: int64(len(orig)), State: "",
		LinkMode: linkManaged, RootDir: libDir, RelPath: relPath,
	}); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("empty state err = %v, want ErrDownloadUnavailable", err)
	}

	// 3. Zero/negative recorded size rejected against non-empty file (#6).
	if _, _, err := VerifyAndOpenDownload(ctx, DownloadAttachment{
		ID: "att-zero-size", Path: absPath, SHA256: origSum, Size: 0, State: "ok",
		LinkMode: linkManaged, RootDir: libDir, RelPath: relPath,
	}); !errors.Is(err, ErrDownloadHashMismatch) {
		t.Fatalf("zero size mismatch err = %v, want ErrDownloadHashMismatch", err)
	}

	// 4. Remote attachment refused.
	if _, _, err := VerifyAndOpenDownload(ctx, DownloadAttachment{
		ID: "att-remote", Path: absPath, SHA256: origSum, Size: int64(len(orig)), State: "remote",
		LinkMode: linkManaged, RootDir: libDir, RelPath: relPath,
	}); !errors.Is(err, ErrDownloadRemote) {
		t.Fatalf("remote state err = %v, want ErrDownloadRemote", err)
	}

	// 5. Missing SHA-256 refused.
	if _, _, err := VerifyAndOpenDownload(ctx, DownloadAttachment{
		ID: "att-unverified", Path: absPath, SHA256: "", Size: int64(len(orig)), State: "ok",
		LinkMode: linkManaged, RootDir: libDir, RelPath: relPath,
	}); !errors.Is(err, ErrDownloadUnverified) {
		t.Fatalf("empty hash err = %v, want ErrDownloadUnverified", err)
	}

	// 6. Tampered bytes with same length fail hash check.
	tampered := []byte("%PDF-1.7\ntampered\n")
	if err := os.WriteFile(absPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyAndOpenDownload(ctx, DownloadAttachment{
		ID: "att-tampered", Path: absPath, SHA256: origSum, Size: int64(len(tampered)), State: "ok",
		LinkMode: linkManaged, RootDir: libDir, RelPath: relPath,
	}); !errors.Is(err, ErrDownloadHashMismatch) {
		t.Fatalf("tampered same-len err = %v, want ErrDownloadHashMismatch", err)
	}

	// 7. Symlink escaping RootDir refused.
	outsideFile := filepath.Join(outsideDir, "secret.pdf")
	if err := os.WriteFile(outsideFile, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	symRel := "papers/aa/p1/escape.pdf"
	symAbs := filepath.Join(libDir, filepath.FromSlash(symRel))
	if err := os.Symlink(outsideFile, symAbs); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, _, err := VerifyAndOpenDownload(ctx, DownloadAttachment{
		ID: "att-sym", Path: symAbs, SHA256: origSum, Size: int64(len(orig)), State: "ok",
		LinkMode: linkManaged, RootDir: libDir, RelPath: symRel,
	}); err == nil {
		t.Fatal("expected symlink escape to be rejected")
	}
}

func TestSanitizeDownloadFilenameAndHTTPHeadersAndCSP(t *testing.T) {
	if got := SanitizeDownloadFilename(`../../evil";name.pdf`, "application/pdf", "att-1"); got != `evil__name.pdf` {
		t.Fatalf("SanitizeDownloadFilename traversal = %q", got)
	}
	if got := SanitizeDownloadFilename(`论文笔记`, "text/markdown", "att-2"); got != `论文笔记.md` {
		t.Fatalf("SanitizeDownloadFilename unicode = %q", got)
	}

	libDir := t.TempDir()
	relPath := "papers/aa/p1/payload.html"
	p := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("<html><script>alert(1)</script></html>")
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	f, info, err := VerifyAndOpenDownload(context.Background(), DownloadAttachment{
		ID:          "att-html",
		Path:        p,
		ContentType: "text/html; charset=utf-8",
		SHA256:      sha256HexBytes(content),
		Size:        int64(len(content)),
		State:       "ok",
		LinkMode:    linkManaged,
		RootDir:     libDir,
		RelPath:     relPath,
		Filename:    "论文笔记.html",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attachments/att-html/download", nil)
	if err := WriteVerifiedHTTPDownload(rec, req, f, info); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// Non-PDF (including HTML/SVG) forced to application/octet-stream + sandbox CSP (#3).
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type = %q, want application/octet-stream", ct)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); csp != "default-src 'none'; sandbox" {
		t.Fatalf("Content-Security-Policy = %q", csp)
	}
	cd := rec.Header().Get("Content-Disposition")
	if !strings.Contains(strings.ToLower(cd), "attachment;") || !strings.Contains(strings.ToLower(cd), "filename*=utf-8''") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("body = %q, want %q", rec.Body.Bytes(), content)
	}
}

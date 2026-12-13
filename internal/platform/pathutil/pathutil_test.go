package pathutil

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"
)

func TestCanonicalPathAndContainment(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	linkInside := filepath.Join(realDir, "escape")
	if err := os.Symlink(outside, linkInside); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	ok, err := IsWithinCanonicalDir(filepath.Join(realDir, "future", "file.pdf"), realDir)
	if err != nil || !ok {
		t.Fatalf("expected non-existent child inside dir to be contained: ok=%v err=%v", ok, err)
	}
	ok, err = IsWithinCanonicalDir(filepath.Join(linkInside, "secret.pdf"), realDir)
	if err != nil || ok {
		t.Fatalf("expected symlink escape to be outside dir: ok=%v err=%v", ok, err)
	}
	ok, err = IsWithinCanonicalDir(realDir, "   ")
	if err != nil || ok {
		t.Fatalf("empty dir should return false, nil: ok=%v err=%v", ok, err)
	}
}

func TestTruncateUTF8(t *testing.T) {
	if got := TruncateUTF8("hello", 0); got != "" {
		t.Errorf("TruncateUTF8(0) = %q, want empty", got)
	}
	if got := TruncateUTF8("hello", -5); got != "" {
		t.Errorf("TruncateUTF8(-5) = %q, want empty", got)
	}
	if got := TruncateUTF8("hello", 10); got != "hello" {
		t.Errorf("TruncateUTF8(10) = %q, want hello", got)
	}
	// Each CJK rune is 3 bytes; maxBytes=5 should keep only the first rune (3 bytes).
	if got := TruncateUTF8("论文测试", 5); got != "论" || !utf8.ValidString(got) {
		t.Errorf("TruncateUTF8(CJK, 5) = %q, want 论", got)
	}
	// Each emoji is 4 bytes; maxBytes=7 should keep 1 emoji (4 bytes).
	if got := TruncateUTF8("😀😀", 7); got != "😀" || !utf8.ValidString(got) {
		t.Errorf("TruncateUTF8(emoji, 7) = %q, want 😀", got)
	}
}

func TestSanitizeFilenameWindowsReservedAndControlChars(t *testing.T) {
	reserved := []string{"CON", "con.pdf", "PRN.txt", "AUX", "NUL.pdf", "COM1.pdf", "com9", "LPT1.pdf", "COM¹.pdf"}
	for _, raw := range reserved {
		got := SanitizeFilename(raw, MaxFilenameBytes)
		if IsWindowsReserved(got) {
			t.Errorf("SanitizeFilename(%q) = %q is still Windows-reserved", raw, got)
		}
		if len(got) == 0 || len(got) > MaxFilenameBytes {
			t.Errorf("SanitizeFilename(%q) = %q length out of bounds", raw, got)
		}
	}

	ctrl := SanitizeFilename("bad\x00\x07\x1fname.pdf", MaxFilenameBytes)
	for _, r := range ctrl {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("SanitizeFilename kept control rune %U in %q", r, ctrl)
		}
	}
	if !strings.HasSuffix(ctrl, ".pdf") {
		t.Fatalf("SanitizeFilename lost .pdf extension: %q", ctrl)
	}

	longCJK := SanitizeFilename(strings.Repeat("论", 60)+".pdf", 120)
	if !utf8.ValidString(longCJK) || len(longCJK) > 120 || !strings.HasSuffix(longCJK, ".pdf") {
		t.Fatalf("SanitizeFilename long CJK = %q (len %d)", longCJK, len(longCJK))
	}
}

func TestPaperShard(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{"0195a3f1-2b4c-7d8e-9f0a-1234567890AB", "ab"},
		{"paper-9", "e9"},
		{"xyz-9", "09"},
		{"zzz", "00"},
		{"a-b", "ab"},
	}
	for _, tc := range cases {
		if got := PaperShard(tc.id); got != tc.want {
			t.Errorf("PaperShard(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}

func TestVerifyFileInRootAndHardlinkErr(t *testing.T) {
	dir := t.TempDir()
	data := []byte("verified content")
	sum := sha256.Sum256(data)
	wantSHA := hex.EncodeToString(sum[:])

	if err := os.WriteFile(filepath.Join(dir, "doc.pdf"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := VerifyFileInRoot(root, "doc.pdf", wantSHA, int64(len(data))); err != nil {
		t.Fatalf("VerifyFileInRoot valid file: %v", err)
	}
	if err := VerifyFileInRoot(root, "doc.pdf", wantSHA, int64(len(data)+1)); err == nil {
		t.Fatal("VerifyFileInRoot expected size mismatch error")
	}
	if err := VerifyFileInRoot(root, "doc.pdf", "0000", int64(len(data))); err == nil {
		t.Fatal("VerifyFileInRoot expected sha256 mismatch error")
	}
	if err := VerifyFileInRoot(root, "doc.pdf", "", int64(len(data))); err == nil {
		t.Fatal("VerifyFileInRoot expected missing sha256 error")
	}

	if !IsHardlinkUnsupportedError(errors.ErrUnsupported) {
		t.Error("expected ErrUnsupported to match")
	}
	if !IsHardlinkUnsupportedError(syscall.EXDEV) {
		t.Error("expected EXDEV to match")
	}
	if IsHardlinkUnsupportedError(os.ErrExist) {
		t.Error("did not expect ErrExist to match")
	}
}

package host

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestErrorString(t *testing.T) {
	cases := []struct {
		code uint64
		want string
	}{
		{0, "success"},
		{1, "unknown error"},
		{2, "file not found or could not be opened"},
		{3, "file not in PDF format or corrupted"},
		{4, "password required or incorrect password"},
		{5, "unsupported security scheme"},
		{6, "page not found or content error"},
		{7, "XFA load error"},
		{8, "XFA layout error"},
		{99, "error 99"},
	}
	for _, tc := range cases {
		if got := ErrorString(tc.code); got != tc.want {
			t.Errorf("ErrorString(%d) = %q, want %q", tc.code, got, tc.want)
		}
	}
}

func TestDecodeUTF16LE(t *testing.T) {
	if got := DecodeUTF16LE(nil); got != "" {
		t.Errorf("DecodeUTF16LE(nil) = %q, want empty", got)
	}
	if got := DecodeUTF16LE([]byte{0x41}); got != "" {
		t.Errorf("DecodeUTF16LE(1 byte) = %q, want empty", got)
	}

	encode := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, (len(u)+1)*2)
		for i, c := range u {
			binary.LittleEndian.PutUint16(b[i*2:i*2+2], c)
		}
		return b
	}

	raw := append(encode("Hello 世界"), 0x42, 0x00) // trailing bytes after NUL must be ignored
	if got := DecodeUTF16LE(raw); got != "Hello 世界" {
		t.Errorf("DecodeUTF16LE = %q, want %q", got, "Hello 世界")
	}
}

func TestCacheDir(t *testing.T) {
	t.Setenv(EnvCacheDir, "")
	got := CacheDir()
	tmpAbs, err := filepath.Abs(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gotAbs, err := filepath.Abs(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotAbs, tmpAbs) {
		t.Fatalf("CacheDir() under go test = %q, want prefix %q", gotAbs, tmpAbs)
	}

	custom := filepath.Join(t.TempDir(), "custom-cache")
	t.Setenv(EnvCacheDir, custom)
	if got := CacheDir(); got != custom {
		t.Fatalf("CacheDir() with env override = %q, want %q", got, custom)
	}
	if info, err := os.Stat(custom); err != nil || !info.IsDir() {
		t.Fatalf("CacheDir() should create directory %q: err=%v", custom, err)
	}

	// If the target path is an existing regular file, MkdirAll fails and CacheDir falls back to "".
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvCacheDir, blocker)
	if got := CacheDir(); got != "" {
		t.Fatalf("CacheDir() on unwritable file path = %q, want empty fallback", got)
	}
}

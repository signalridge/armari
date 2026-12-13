package evalpaths

import (
	"path/filepath"
	"testing"
)

func TestEnvOverride(t *testing.T) {
	d := t.TempDir()
	t.Setenv(EnvModels, filepath.Join(d, "m"))
	t.Setenv(EnvPDFs, filepath.Join(d, "p"))
	if got := ModelsDir(); got != filepath.Join(d, "m") {
		t.Fatalf("ModelsDir = %q", got)
	}
	if got := PDFsDir(); got != filepath.Join(d, "p") {
		t.Fatalf("PDFsDir = %q", got)
	}
}

func TestDefaultUnderUserCache(t *testing.T) {
	t.Setenv(EnvModels, "")
	t.Setenv(EnvPDFs, "")
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("HOME", cache)
	base, err := userCacheDir()
	if err != nil {
		t.Skip("no user cache dir")
	}
	for _, leaf := range []string{"models", "pdfs-1k"} {
		mustMkdir(t, filepath.Join(base, "armari-eval", leaf))
	}
	if got, want := ModelsDir(), filepath.Join(base, "armari-eval", "models"); got != want {
		t.Fatalf("ModelsDir = %q, want %q", got, want)
	}
	if got, want := PDFsDir(), filepath.Join(base, "armari-eval", "pdfs-1k"); got != want {
		t.Fatalf("PDFsDir = %q, want %q", got, want)
	}
}

package testkit

import (
	"os"
	"path/filepath"
	"testing"
)

// RepoRoot walks up from the current working directory until go.mod is found.
func RepoRoot(tb testing.TB) string {
	tb.Helper()
	dir, err := os.Getwd()
	if err != nil {
		tb.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			tb.Fatal("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}

// Fixture returns the absolute path to a shared fixture under root testdata/.
func Fixture(tb testing.TB, rel string) string {
	tb.Helper()
	p := filepath.Join(RepoRoot(tb), "testdata", filepath.FromSlash(rel))
	if _, err := os.Stat(p); err != nil {
		tb.Fatalf("fixture %s: %v", p, err)
	}
	return p
}

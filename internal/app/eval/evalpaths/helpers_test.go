package evalpaths

import (
	"os"
	"testing"
)

func userCacheDir() (string, error) { return os.UserCacheDir() }

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

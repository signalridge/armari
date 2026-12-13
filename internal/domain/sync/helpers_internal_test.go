package sync

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func newUUIDv7(t *testing.T) string {
	t.Helper()
	u, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid.NewV7: %v", err)
	}
	return u.String()
}

// DirTreeReader implements TreeReader over a directory on disk, skipping .git and derived/.
// Kept in test files because production code only reads trees from git commits or in-memory maps.
type DirTreeReader struct {
	Root string
}

// ListFiles walks Root and returns slash-separated relative paths excluding .git/ and derived/.
func (d *DirTreeReader) ListFiles() ([]string, error) {
	if d == nil || d.Root == "" {
		return nil, nil
	}
	if _, err := os.Stat(d.Root); os.IsNotExist(err) {
		return nil, nil
	}
	var out []string
	err := filepath.WalkDir(d.Root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(d.Root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if entry.IsDir() {
			if slash == ".git" || slash == "derived" || strings.HasPrefix(slash, ".git/") || strings.HasPrefix(slash, "derived/") {
				return filepath.SkipDir
			}
			return nil
		}
		out = append(out, slash)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// ReadFile reads relPath under Root.
func (d *DirTreeReader) ReadFile(relPath string) ([]byte, bool, error) {
	if d == nil || d.Root == "" {
		return nil, false, nil
	}
	full, err := SafeJoinUnderRoot(d.Root, relPath)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

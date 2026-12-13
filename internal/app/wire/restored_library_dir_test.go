package wire

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/platform/store"
)

// settings.library_dir seeds a new binding unless it is relative or names a
// regular file; a directory that is missing right now is kept (volume offline).
func TestRestoredLibraryDirKeepsMissingAbsoluteDirectory(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	set := func(dir string) {
		t.Helper()
		raw, _ := json.Marshal(dir)
		if _, err := db.Writer().ExecContext(ctx,
			`INSERT INTO settings(key, value) VALUES('library_dir', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			string(raw)); err != nil {
			t.Fatalf("set library_dir: %v", err)
		}
	}

	existing := t.TempDir()
	set(existing)
	if got := restoredLibraryDir(ctx, db); got != existing {
		t.Fatalf("existing dir: got %q, want %q", got, existing)
	}
	// A missing directory (an unmounted volume) is kept, not replaced by the default.
	missing := filepath.Join(t.TempDir(), "unmounted-volume")
	set(missing)
	if got := restoredLibraryDir(ctx, db); got != missing {
		t.Fatalf("missing dir: got %q, want the restored path %q", got, missing)
	}
	set("relative/dir")
	if got := restoredLibraryDir(ctx, db); got != "" {
		t.Fatalf("relative path: got %q, want empty", got)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	set(file)
	if got := restoredLibraryDir(ctx, db); got != "" {
		t.Fatalf("regular file: got %q, want empty", got)
	}
}

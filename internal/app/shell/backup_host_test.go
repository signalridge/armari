package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

// The desktop backup and restore bindings run over a real runtime and real
// SQLite files in temp directories (spec §13.2): the backup carries a
// manifest, the restore lands in a new directory, and restoring into the
// active data directory is refused.
func TestContainerHostBackendBackupAndRestore(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := filepath.Join(t.TempDir(), "lib")
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)

	rt := NewDesktopRuntime(HostBridge{})
	rt.configPath = filepath.Join(t.TempDir(), "config.toml")
	rt.secrets = secret.NewStore(secret.NewMemoryBackend())
	if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}()

	b := containerHostBackend{d: rt}
	dest := filepath.Join(t.TempDir(), "backup")
	sum, err := b.BackupLibrary(ctx, dest, false)
	if err != nil {
		t.Fatalf("BackupLibrary: %v", err)
	}
	if sum.Verified != sum.Files {
		t.Fatalf("backup verified %d of %d files", sum.Verified, sum.Files)
	}
	if _, err := os.Stat(filepath.Join(dest, "manifest.json")); err != nil {
		t.Fatalf("backup has no manifest.json: %v", err)
	}

	newData := filepath.Join(t.TempDir(), "restored")
	res, err := b.RestoreBackup(ctx, dest, newData)
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	if res.DataDir != newData || res.LibraryDir == "" {
		t.Fatalf("unexpected restore result %+v", res)
	}
	if fi, err := os.Stat(filepath.Join(newData, "armari.db")); err != nil || fi.Size() == 0 {
		t.Fatalf("restored data dir has no database: %v", err)
	}

	if _, err := b.RestoreBackup(ctx, dest, dataDir); err == nil {
		t.Fatal("restoring into the active data directory must be refused")
	}
}

func TestRetryWhileLockBusy(t *testing.T) {
	calls := 0
	out, err := retryWhileLockBusy(context.Background(), 2*time.Second, func() ([]byte, error) {
		calls++
		if calls < 3 {
			return nil, errs.Wrap(errs.CodeConflict, "backup already active", store.ErrLockBusy)
		}
		return []byte("ok"), nil
	})
	if err != nil || string(out) != "ok" || calls != 3 {
		t.Fatalf("got (%q, %v) after %d calls, want ok after 3", out, err, calls)
	}

	calls = 0
	other := errors.New("boom")
	if _, err := retryWhileLockBusy(context.Background(), 2*time.Second, func() ([]byte, error) { calls++; return nil, other }); !errors.Is(err, other) || calls != 1 {
		t.Fatalf("a non-busy error must return at once, got %v after %d calls", err, calls)
	}

	calls = 0
	if _, err := retryWhileLockBusy(context.Background(), 250*time.Millisecond, func() ([]byte, error) {
		calls++
		return nil, store.ErrLockBusy
	}); !errors.Is(err, store.ErrLockBusy) || calls < 2 {
		t.Fatalf("a held lock must give up with the busy error after the bound, got %v after %d calls", err, calls)
	}
}

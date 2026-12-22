package shell

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/secret"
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

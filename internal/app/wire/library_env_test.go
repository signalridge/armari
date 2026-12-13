package wire_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/store"
)

// TestLibraryDirEnvSeedsDefaultLibraryOnly pins that ARMARI_LIBRARY_DIR seeds
// the default library's pairing and never redirects any other library.
func TestLibraryDirEnvSeedsDefaultLibraryOnly(t *testing.T) {
	ctx := context.Background()
	envDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARMARI_LIBRARY_DIR", envDir)

	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	open := func(dataDir string) *wire.Container {
		t.Helper()
		db, err := store.Open(ctx, dataDir, store.Options{})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		c, err := wire.Open(ctx, db, wire.ContainerOptions{Device: devStore})
		if err != nil {
			t.Fatalf("wire.Open: %v", err)
		}
		t.Cleanup(func() { _ = c.Close(ctx) })
		return c
	}

	first := open(t.TempDir())
	secondData, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second := open(secondData)

	gotFirst, err := first.LibraryDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotSecond, err := second.LibraryDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gotFirst != envDir {
		t.Fatalf("default library dir = %q, want env seed %q", gotFirst, envDir)
	}
	if gotSecond == envDir || gotSecond == gotFirst {
		t.Fatalf("second library dir = %q, must differ from env %q and first %q", gotSecond, envDir, gotFirst)
	}
	if want := filepath.Join(secondData, "library"); gotSecond != want {
		t.Fatalf("second library dir = %q, want %q", gotSecond, want)
	}
}

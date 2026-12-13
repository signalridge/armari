package wire_test

import (
	"context"
	"errors"
	"testing"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// Spec §20.3 / M-C-13: opening checks the database's library UUID against the
// device.db binding.
func TestOpenChecksLibraryUUIDAgainstBinding(t *testing.T) {
	ctx := context.Background()
	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	dbDir := t.TempDir()
	attDir := t.TempDir()
	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dbUUID, err := db.LibraryUUID(ctx)
	if err != nil {
		t.Fatalf("LibraryUUID: %v", err)
	}

	// A binding for the same path but another library's UUID is refused.
	bound, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name: "lib", LibraryUUID: "01950000-0000-7000-8000-00000000dead", DBPath: db.DBPath(), AttachmentDir: attDir,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	c, err := wire.Open(ctx, db, wire.ContainerOptions{Device: devStore, LibraryID: bound.ID, LibraryDir: attDir})
	if err == nil {
		_ = c.Close(ctx)
		t.Fatal("wire.Open accepted a database whose UUID differs from the binding")
	}
	var ee *errs.Error
	if !errors.As(err, &ee) || ee.Code != errs.CodeConflict || !errors.Is(err, store.ErrLibraryMismatch) {
		t.Fatalf("err = %v, want conflict wrapping ErrLibraryMismatch", err)
	}
	after, _ := devStore.GetLibrary(ctx, bound.ID)
	if after.LibraryUUID != bound.LibraryUUID {
		t.Fatalf("binding uuid changed to %q on a refused open", after.LibraryUUID)
	}
	if err := devStore.DeleteLibrary(ctx, bound.ID); err != nil {
		t.Fatalf("DeleteLibrary: %v", err)
	}

	// The binding that carries the database's UUID opens.
	good, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name: "lib", LibraryUUID: dbUUID, DBPath: db.DBPath(), AttachmentDir: attDir,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary good: %v", err)
	}
	c, err = wire.Open(ctx, db, wire.ContainerOptions{Device: devStore, LibraryID: good.ID, LibraryDir: attDir})
	if err != nil {
		t.Fatalf("wire.Open with matching uuid: %v", err)
	}
	_ = c.Close(ctx)
}

// First open of an unbound database registers a binding with the UUID the
// database carries, so a later open of the same file passes the check.
func TestOpenBindsTheDatabasesOwnUUID(t *testing.T) {
	ctx := context.Background()
	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dbUUID, _ := db.LibraryUUID(ctx)

	c, err := wire.Open(ctx, db, wire.ContainerOptions{Device: devStore, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	b, err := devStore.GetLibrary(ctx, c.LibraryID)
	_ = c.Close(ctx)
	if err != nil || b.LibraryUUID != dbUUID {
		t.Fatalf("binding uuid = %q (%v), want database uuid %q", b.LibraryUUID, err, dbUUID)
	}
}

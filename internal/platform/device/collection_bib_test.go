package device

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestCollectionBibBindingsCRUDAndIsolation(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dev, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer dev.Close()

	lib1, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "lib1",
		DBPath:        filepath.Join(t.TempDir(), "lib1.db"),
		AttachmentDir: t.TempDir(),
		NetworkMode:   NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary 1: %v", err)
	}
	lib2, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "lib2",
		DBPath:        filepath.Join(t.TempDir(), "lib2.db"),
		AttachmentDir: t.TempDir(),
		NetworkMode:   NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary 2: %v", err)
	}

	targetBib := filepath.Join(t.TempDir(), "folder.bib")
	created, err := dev.UpsertCollectionBib(ctx, UpsertCollectionBibInput{
		LibraryID:    lib1.ID,
		CollectionID: "col-1",
		TargetPath:   targetBib,
		LastSHA256:   "abc123",
	})
	if err != nil {
		t.Fatalf("UpsertCollectionBib: %v", err)
	}
	if created.CollectionID != "col-1" || created.LastSHA256 != "abc123" || created.Paused {
		t.Fatalf("unexpected created binding: %+v", created)
	}

	// Same target path cannot be claimed by another collection/library.
	if _, err := dev.UpsertCollectionBib(ctx, UpsertCollectionBibInput{
		LibraryID:    lib2.ID,
		CollectionID: "col-1",
		TargetPath:   targetBib,
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists for colliding target path, got %v", err)
	}

	// Library 2 has zero bindings (simulating restored copy registered independently).
	list2, err := dev.ListCollectionBibs(ctx, lib2.ID)
	if err != nil || len(list2) != 0 {
		t.Fatalf("expected 0 bindings for lib2, got %v (err=%v)", list2, err)
	}

	// Mark paused on external modification.
	if err := dev.UpdateCollectionBibState(ctx, lib1.ID, "col-1", "abc123", 1000, true, "external_modification"); err != nil {
		t.Fatalf("UpdateCollectionBibState pause: %v", err)
	}
	got, err := dev.GetCollectionBib(ctx, lib1.ID, "col-1")
	if err != nil {
		t.Fatalf("GetCollectionBib: %v", err)
	}
	if !got.Paused || got.PauseReason != "external_modification" {
		t.Fatalf("expected paused binding, got %+v", got)
	}

	// Explicit rebind clears pause state.
	rebound, err := dev.UpsertCollectionBib(ctx, UpsertCollectionBibInput{
		LibraryID:    lib1.ID,
		CollectionID: "col-1",
		TargetPath:   targetBib,
		LastSHA256:   "def456",
	})
	if err != nil {
		t.Fatalf("UpsertCollectionBib rebind: %v", err)
	}
	if rebound.Paused || rebound.PauseReason != "" || rebound.LastSHA256 != "def456" {
		t.Fatalf("expected unpaused rebound binding, got %+v", rebound)
	}

	if err := dev.DeleteCollectionBib(ctx, lib1.ID, "col-1"); err != nil {
		t.Fatalf("DeleteCollectionBib: %v", err)
	}
	if _, err := dev.GetCollectionBib(ctx, lib1.ID, "col-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

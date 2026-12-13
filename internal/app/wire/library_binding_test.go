package wire_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestEnsureDeviceLibraryBinding_NoDefaultHijackCustomFilenameAndFailClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("second_db_with_empty_requested_id_never_hijacks_default_binding", func(t *testing.T) {
		devDir := t.TempDir()
		devStore, err := device.Open(ctx, devDir, device.Options{})
		if err != nil {
			t.Fatalf("device.Open: %v", err)
		}
		t.Cleanup(func() { _ = devStore.Close() })

		dirA := t.TempDir()
		attA := t.TempDir()
		dbA, err := store.Open(ctx, dirA, store.Options{})
		if err != nil {
			t.Fatalf("store.Open A: %v", err)
		}
		t.Cleanup(func() { _ = dbA.Close() })

		cA, err := wire.Open(ctx, dbA, wire.ContainerOptions{
			Device:     devStore,
			LibraryDir: attA,
		})
		if err != nil {
			t.Fatalf("Open A: %v", err)
		}
		t.Cleanup(func() { _ = cA.Close(ctx) })

		// Open a completely separate SQLite database in dirB with empty LibraryID.
		dirB := t.TempDir()
		attB := t.TempDir()
		dbB, err := store.Open(ctx, dirB, store.Options{})
		if err != nil {
			t.Fatalf("store.Open B: %v", err)
		}
		t.Cleanup(func() { _ = dbB.Close() })

		cB, err := wire.Open(ctx, dbB, wire.ContainerOptions{
			Device:     devStore,
			LibraryDir: attB,
		})
		if err != nil {
			t.Fatalf("Open B: %v", err)
		}
		t.Cleanup(func() { _ = cB.Close(ctx) })
		if cB.LibraryID == "" || cB.LibraryID == cA.LibraryID {
			gotDir, _ := cB.LibraryDir(ctx)
			t.Fatalf("Open on dirB (%s) hijacked dirA's binding ID %q (LibraryDir=%q, want != %q)",
				dirB, cB.LibraryID, gotDir, attA)
		}
		lbB, err := devStore.GetLibrary(ctx, cB.LibraryID)
		if err != nil {
			t.Fatalf("GetLibrary(cB.LibraryID): %v", err)
		}
		canonB, _ := device.ResolveCanonicalPath(dbB.DBPath())
		if lbB.DBPath != canonB {
			t.Fatalf("libB DBPath = %q, want %q", lbB.DBPath, canonB)
		}
	})

	t.Run("custom_db_filename_matches_existing_binding_by_db_path", func(t *testing.T) {
		devDir := t.TempDir()
		devStore, err := device.Open(ctx, devDir, device.Options{})
		if err != nil {
			t.Fatalf("device.Open: %v", err)
		}
		t.Cleanup(func() { _ = devStore.Close() })

		customDir := t.TempDir()
		customAtt := t.TempDir()
		dbCustom, err := store.Open(ctx, customDir, store.Options{DBFileName: "research.sqlite"})
		if err != nil {
			t.Fatalf("store.Open custom: %v", err)
		}
		t.Cleanup(func() { _ = dbCustom.Close() })

		bound, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
			Name:          "research-custom",
			DBPath:        filepath.Join(customDir, "research.sqlite"),
			AttachmentDir: customAtt,
		})
		if err != nil {
			t.Fatalf("RegisterLibrary custom: %v", err)
		}

		cCustom, err := wire.Open(ctx, dbCustom, wire.ContainerOptions{
			Device: devStore,
		})
		if err != nil {
			t.Fatalf("Open custom: %v", err)
		}
		t.Cleanup(func() { _ = cCustom.Close(ctx) })
		if cCustom.LibraryID != bound.ID {
			t.Fatalf("Open for %s got LibraryID=%q, want bound ID %q",
				dbCustom.DBPath(), cCustom.LibraryID, bound.ID)
		}
	})

	t.Run("closed_device_store_fails_closed_instead_of_swallowing_error", func(t *testing.T) {
		devDir := t.TempDir()
		devStore, err := device.Open(ctx, devDir, device.Options{})
		if err != nil {
			t.Fatalf("device.Open: %v", err)
		}
		_ = devStore.Close()

		dbDir := t.TempDir()
		db, err := store.Open(ctx, dbDir, store.Options{})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })

		if c, err := wire.Open(ctx, db, wire.ContainerOptions{
			Device:     devStore,
			LibraryDir: t.TempDir(),
		}); err == nil {
			_ = c.Close(ctx)
			t.Fatal("expected Open with closed device.Store to fail closed")
		}
	})
}

// TestMCPClientListUsesDeviceRootForNonDefaultLibraryDB covers the stdio case: a library whose database lives outside the device root (as
// <root>/libraries/<name> does) must still get the device root as --data.
func TestMCPClientListUsesDeviceRootForNonDefaultLibraryDB(t *testing.T) {
	ctx := context.Background()
	devDir := t.TempDir()
	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	dbDir := filepath.Join(devDir, "libraries", "second")
	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c, err := wire.Open(ctx, db, wire.ContainerOptions{Device: devStore, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatalf("wire.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(ctx) })

	reg := op.NewRegistry()
	var got ops.MCPClientGenOptions
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{
		AppVersion: "1.0.0-test",
		MCPCLIPath: "armari",
		MCPConfigGen: func(opts ops.MCPClientGenOptions) []ops.MCPClientSnippetDTO {
			got = opts
			return nil
		},
	}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}
	caller := op.Caller{
		Transport: op.TransportDesktop, Locality: op.LocalityLocal, LibraryID: c.LibraryID,
		Principal: "owner", ClientID: "t",
		Scopes: op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:   op.HostCapabilities{Paths: true, ReadLocalFiles: true}, AllowPrivate: true, AllowTrash: true,
	}
	if _, err := reg.Invoke(ctx, caller, "mcp-client.list", []byte(`{}`)); err != nil {
		t.Fatalf("mcp-client.list: %v", err)
	}
	if got.DataDir != devStore.DataDir() {
		t.Fatalf("snippet DataDir = %q, want device root %q (not the library db dir %q)", got.DataDir, devStore.DataDir(), db.DataDir())
	}
	if got.Library == "" {
		t.Fatal("snippet does not name the library")
	}
}

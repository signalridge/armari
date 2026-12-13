package resident_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

func fileDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func bindingByName(t *testing.T, dataDir, name string) device.LibraryBinding {
	t.Helper()
	dev, err := device.OpenExisting(context.Background(), dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dev.Close() }()
	b, err := dev.GetLibrary(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Create then open: the binding carries the UUID the library database holds.
func TestHostOpensLibrariesWhoseUUIDMatchesTheBinding(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	bindTwoLibraries(t, dataDir)
	h := openTwoLibraryHost(t, dataDir)
	bs, err := h.Bindings(context.Background())
	if err != nil || len(bs) != 2 {
		t.Fatalf("bindings = %v, %v", bs, err)
	}
	for _, b := range bs {
		if b.LibraryUUID == "" {
			t.Errorf("binding %s has no library uuid", b.Name)
		}
	}
}

// A database file swapped under the default binding is refused with a conflict
// (CLI exit 5) before anything is written to it.
func TestHostRefusesSwappedDefaultLibraryDatabase(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	bindTwoLibraries(t, dataDir)

	defDB := filepath.Join(dataDir, "default", "armari.db")
	secondDB := filepath.Join(dataDir, "second", "armari.db")
	raw, err := os.ReadFile(secondDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defDB, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before := fileDigest(t, defDB)

	cfgMgr, secStore := newHostEnv(t)
	h, err := resident.NewHost(context.Background(), dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true,
	})
	if err == nil {
		h.CloseAll()
		t.Fatal("NewHost succeeded with a swapped default database")
	}
	if !errors.Is(err, store.ErrLibraryMismatch) {
		t.Errorf("err = %v, want store.ErrLibraryMismatch", err)
	}
	var ee *errs.Error
	if !errors.As(err, &ee) || ee.Code != errs.CodeConflict {
		t.Errorf("err code = %v, want conflict", err)
	}
	if after := fileDigest(t, defDB); after != before {
		t.Error("refused database was modified")
	}
}

// A swapped non-default library is skipped and reported, and the other library
// keeps working.
func TestHostSkipsSwappedNonDefaultLibraryAndReportsIt(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)

	raw, err := os.ReadFile(filepath.Join(dataDir, "default", "armari.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "second", "armari.db"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	h := openTwoLibraryHost(t, dataDir)
	list, _ := h.ExternalStatus(context.Background())["unavailableLibraries"].([]map[string]any)
	if len(list) != 1 || list[0]["id"] != ids["second"] {
		t.Fatalf("unavailableLibraries = %v, want second", list)
	}
	if list[0]["code"] != string(errs.CodeConflict) {
		t.Errorf("unavailable library code = %v, want conflict", list[0]["code"])
	}
	if _, err := h.Resolve(context.Background(), ids["second"]); err == nil {
		t.Fatal("Resolve(second) succeeded with a swapped database")
	}
	if _, err := h.Resolve(context.Background(), ids["default"]); err != nil {
		t.Fatalf("Resolve(default): %v", err)
	}
}

// A restored copy carries the UUID of the library it was backed up from and
// its first open binds exactly that UUID.
func TestHostRestoredCopyBindsTheUUIDItCarries(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)
	h := openTwoLibraryHost(t, dataDir)
	backup := backupLibrary(t, h, ids["second"])
	secondUUID := bindingByName(t, dataDir, "second").LibraryUUID

	newData := filepath.Join(t.TempDir(), "copy")
	rawReq, _ := json.Marshal(daemon.ResidentRestoreRequest{BackupDir: backup, NewDataDir: newData})
	if _, err := h.HandleResidentRestore(context.Background(), ids["default"], rawReq); err != nil {
		t.Fatalf("restore: %v", err)
	}

	cfgMgr, secStore := newHostEnv(t)
	h2, err := resident.NewHost(context.Background(), newData, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true,
	})
	if err != nil {
		t.Fatalf("open restored copy: %v", err)
	}
	defer h2.CloseAll()
	bs, err := h2.Bindings(context.Background())
	if err != nil || len(bs) != 1 {
		t.Fatalf("bindings = %v, %v", bs, err)
	}
	if bs[0].LibraryUUID != secondUUID {
		t.Fatalf("restored binding uuid = %q, want the backed-up library's %q", bs[0].LibraryUUID, secondUUID)
	}
}

// library init records the database's own UUID in the binding.
func TestInitLibraryBindingCarriesDatabaseUUID(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dev.Close() }()
	b, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{DataDir: dataDir, Name: "default"})
	if err != nil {
		t.Fatalf("InitLibrary: %v", err)
	}
	db, err := store.OpenExisting(ctx, filepath.Dir(b.DBPath), store.Options{DBFileName: filepath.Base(b.DBPath)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CheckLibraryUUID(ctx, b.LibraryUUID); err != nil {
		t.Fatalf("binding uuid %q does not match the database: %v", b.LibraryUUID, err)
	}
}

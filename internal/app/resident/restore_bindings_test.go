package resident_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

func openTwoLibraryHost(t *testing.T, dataDir string) *resident.Host {
	t.Helper()
	cfgMgr, secStore := newHostEnv(t)
	h, err := resident.NewHost(context.Background(), dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true,
	})
	if err != nil {
		t.Fatalf("resident.NewHost: %v", err)
	}
	t.Cleanup(h.CloseAll)
	return h
}

func backupLibrary(t *testing.T, h *resident.Host, sel string) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "backup")
	raw, _ := json.Marshal(daemon.ResidentBackupRequest{DestDir: dest, AppVersion: "1.0.0-test"})
	if _, err := h.HandleResidentBackup(context.Background(), sel, raw); err != nil {
		t.Fatalf("backup %s: %v", sel, err)
	}
	return dest
}

// A restored copy must not reuse the attachment or data directory of ANY
// library bound on this device, not only the selected one: purging the copy's
// trash would delete the other library's files.
func TestHostRestoreRejectsDirsOfOtherBoundLibraries(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)
	h := openTwoLibraryHost(t, dataDir)

	secondFiles := filepath.Join(dataDir, "second", "files")
	if err := os.MkdirAll(secondFiles, 0o755); err != nil {
		t.Fatal(err)
	}
	pdf := filepath.Join(secondFiles, "paper.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4 original"), 0o600); err != nil {
		t.Fatal(err)
	}
	backup := backupLibrary(t, h, ids["second"])

	// default is the selected library; second's directories must still be
	// refused. Each target is otherwise fresh and empty, so only the
	// directory-identity check can reject it.
	for name, req := range map[string]daemon.ResidentRestoreRequest{
		"other library attachment dir":             {BackupDir: backup, NewDataDir: filepath.Join(t.TempDir(), "copy"), LibraryDir: secondFiles},
		"other library data dir (as library dir)":  {BackupDir: backup, NewDataDir: filepath.Join(t.TempDir(), "copy"), LibraryDir: filepath.Join(dataDir, "second")},
		"other library data dir (as new data dir)": {BackupDir: backup, NewDataDir: filepath.Join(dataDir, "second"), LibraryDir: filepath.Join(t.TempDir(), "files")},
	} {
		raw, _ := json.Marshal(req)
		if _, err := h.HandleResidentRestore(context.Background(), ids["default"], raw); !errors.Is(err, store.ErrSameLibraryDir) {
			t.Fatalf("%s: err = %v, want store.ErrSameLibraryDir", name, err)
		}
	}
	if b, err := os.ReadFile(pdf); err != nil || string(b) != "%PDF-1.4 original" {
		t.Fatalf("second library file damaged: %q, %v", b, err)
	}

	// An unrelated target still works.
	ok, _ := json.Marshal(daemon.ResidentRestoreRequest{BackupDir: backup, NewDataDir: filepath.Join(t.TempDir(), "copy")})
	if _, err := h.HandleResidentRestore(context.Background(), ids["default"], ok); err != nil {
		t.Fatalf("restore into fresh dir: %v", err)
	}
}

// The first open of a restored (unbound) library binds the restored
// attachment directory, not the platform default.
func TestHostFirstOpenOfRestoredLibraryBindsRestoredAttachmentDir(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)
	h := openTwoLibraryHost(t, dataDir)
	backup := backupLibrary(t, h, ids["second"])

	newData := filepath.Join(t.TempDir(), "copy")
	raw, _ := json.Marshal(daemon.ResidentRestoreRequest{BackupDir: backup, NewDataDir: newData})
	if _, err := h.HandleResidentRestore(context.Background(), ids["default"], raw); err != nil {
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
	want, _ := filepath.EvalSymlinks(filepath.Join(newData, "library"))
	got, _ := filepath.EvalSymlinks(bs[0].AttachmentDir)
	if got != want {
		t.Fatalf("bound attachment dir = %q, want restored %q", bs[0].AttachmentDir, filepath.Join(newData, "library"))
	}
}

// Restoring into a directory another library uses must say which library and
// what to do, not just "restore".
func TestHostRestoreDirConflictNamesLibrary(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)
	h := openTwoLibraryHost(t, dataDir)
	secondFiles := filepath.Join(dataDir, "second", "files")
	if err := os.MkdirAll(secondFiles, 0o755); err != nil {
		t.Fatal(err)
	}
	backup := backupLibrary(t, h, ids["second"])
	raw, _ := json.Marshal(daemon.ResidentRestoreRequest{BackupDir: backup, NewDataDir: filepath.Join(t.TempDir(), "copy"), LibraryDir: secondFiles})
	_, err := h.HandleResidentRestore(context.Background(), ids["default"], raw)
	if !errors.Is(err, store.ErrSameLibraryDir) {
		t.Fatalf("err = %v, want store.ErrSameLibraryDir", err)
	}
	var e *errs.Error
	if !errors.As(err, &e) || e.Code != errs.CodeInvalidArgument || !strings.Contains(e.Message, `library "second"`) || !strings.Contains(e.Message, "choose a new directory") {
		t.Fatalf("err = %#v, want invalidArgument naming library second", err)
	}
}

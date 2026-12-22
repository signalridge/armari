package resident_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
)

// A managed file that is gone from disk is a warning: the backup succeeds and
// the manifest lists it. A changed file is reported too. A copy error is a
// real failure: the backup fails and removes the folder this run created.
func TestResidentBackupMissingFileWarnsAndCorruptionCleansUp(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)
	h := openTwoLibraryHost(t, dataDir)
	lib, err := h.Resolve(ctx, ids["default"])
	if err != nil {
		t.Fatal(err)
	}
	db := lib.Container.DB
	libDir, err := lib.Container.LibraryDir(ctx)
	if err != nil {
		t.Fatal(err)
	}

	seed := func(n int, rel, content string) string {
		abs := filepath.Join(libDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		pid := "0193a7c2-0000-7000-8000-00000000000" + string(rune('0'+n))
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, ?, 'P', 1000, 1000)`, pid, n); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`,
				"att-"+pid, pid, rel, hex.EncodeToString(sum[:]), len(content))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return abs
	}
	gone := seed(1, "papers/a/gone.pdf", "%PDF-1.4 gone")
	changed := seed(2, "papers/b/changed.pdf", "%PDF-1.4 changed")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	parent := t.TempDir()
	dest := filepath.Join(parent, "armari-backup-ok")
	raw, _ := json.Marshal(daemon.ResidentBackupRequest{DestDir: dest, AppVersion: "1.0.0-test"})
	out, err := h.HandleResidentBackup(ctx, ids["default"], raw)
	if err != nil {
		t.Fatalf("backup with a missing file must succeed: %v", err)
	}
	var m struct {
		Verification struct {
			OK      bool `json:"ok"`
			Missing int  `json:"missing"`
		} `json:"verification"`
	}
	if err := json.Unmarshal(out, &m); err != nil || !m.Verification.OK || m.Verification.Missing != 1 {
		t.Fatalf("manifest = %s (%v)", out, err)
	}

	// A file whose bytes changed on disk is reported, not fatal.
	if err := os.WriteFile(changed, []byte("%PDF-1.4 CHANGED"), 0o644); err != nil {
		t.Fatal(err)
	}
	chg := filepath.Join(parent, "armari-backup-changed")
	raw, _ = json.Marshal(daemon.ResidentBackupRequest{DestDir: chg, AppVersion: "1.0.0-test"})
	if _, err := h.HandleResidentBackup(ctx, ids["default"], raw); err != nil {
		t.Fatalf("backup with a changed file must succeed: %v", err)
	}

	// A real failure (unreadable source) fails and removes the new folder.
	if err := os.Remove(changed); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(changed, 0o755); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(parent, "armari-backup-bad")
	raw, _ = json.Marshal(daemon.ResidentBackupRequest{DestDir: bad, AppVersion: "1.0.0-test"})
	if _, err := h.HandleResidentBackup(ctx, ids["default"], raw); err == nil {
		t.Fatal("backup with an unreadable file must fail")
	}
	if _, err := os.Stat(bad); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed backup left its folder behind: %v", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("earlier good backup must be untouched: %v", err)
	}
}

// A trash purge that is running when the backup starts delays it instead of failing it.
func TestResidentBackupWaitsForTrashPurge(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	ids := bindTwoLibraries(t, dataDir)
	h := openTwoLibraryHost(t, dataDir)
	lib, err := h.Resolve(ctx, ids["default"])
	if err != nil {
		t.Fatal(err)
	}
	// The host's own startup purge may hold the lock for a moment.
	var purge io.Closer
	for i := 0; ; i++ {
		if purge, err = lib.Container.DB.AcquireTrashPurgeLock(); err == nil {
			break
		}
		if i == 50 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, _ := json.Marshal(daemon.ResidentBackupRequest{DestDir: filepath.Join(t.TempDir(), "out"), AppVersion: "1.0.0-test"})

	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := h.HandleResidentBackup(short, ids["default"], raw); err == nil {
		t.Fatal("backup ran during a trash purge")
	}

	time.AfterFunc(200*time.Millisecond, func() { _ = purge.Close() })
	if _, err := h.HandleResidentBackup(ctx, ids["default"], raw); err != nil {
		t.Fatalf("backup after the purge: %v", err)
	}
}

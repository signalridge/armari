package resident

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/migrations"
)

// newOldSchemaHost restarts a host whose non-default library "second" still has
// the first released schema, and holds its upgrade until release is closed.
func newOldSchemaHost(t *testing.T) (h *Host, second device.LibraryBinding, release chan struct{}) {
	t.Helper()
	ctx := context.Background()
	first, secondID := newResolveSingleflightHost(t)
	second, err := first.LookupBinding(ctx, secondID)
	if err != nil {
		t.Fatal(err)
	}
	opts := first.opts
	dataDir, libDir := first.dataDir, first.defaultLibDir
	first.CloseAll()

	init, err := migrations.FS.ReadFile("0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(second.DBPath + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	old, err := store.Open(ctx, filepath.Dir(second.DBPath), store.Options{
		DBFileName: filepath.Base(second.DBPath),
		Migrations: fstest.MapFS{"0001_init.sql": {Data: init}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Writer().ExecContext(ctx, `UPDATE meta SET value = ? WHERE key = 'library_uuid'`, second.LibraryUUID); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if needs, err := store.NeedsUpgrade(ctx, second.DBPath); err != nil || !needs {
		t.Fatalf("NeedsUpgrade(old) = %v, %v, want true", needs, err)
	}

	release = make(chan struct{})
	opts.testOpenHook = func(id string) {
		if id == secondID {
			<-release
		}
	}
	h, err = NewHost(ctx, dataDir, libDir, "1.0.0-test", opts)
	if err != nil {
		t.Fatalf("NewHost must not wait for the upgrade: %v", err)
	}
	t.Cleanup(h.CloseAll)
	return h, second, release
}

func catalogEntry(t *testing.T, h *Host, id string) (available, upgrading bool, reason string) {
	t.Helper()
	entries, err := hostLibraryCatalog{h}.Libraries(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.ID == id {
			return e.Available, e.Upgrading, e.Reason
		}
	}
	t.Fatalf("library %s is not listed", id)
	return false, false, ""
}

func TestHostUpgradesOtherLibrariesInBackground(t *testing.T) {
	ctx := context.Background()
	h, second, release := newOldSchemaHost(t)

	// The default library serves while the other one is upgraded.
	if _, err := h.Resolve(ctx, ""); err != nil {
		t.Fatalf("default library: %v", err)
	}
	if err := h.Ready(ctx); err != nil {
		t.Fatalf("Ready during upgrade: %v", err)
	}
	_, err := h.Resolve(ctx, "second")
	if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeUnavailable || !strings.Contains(coded.Message, "being upgraded") {
		t.Fatalf("Resolve during upgrade = %v, want an unavailable error naming the upgrade", err)
	}
	if available, upgrading, reason := catalogEntry(t, h, second.ID); available || !upgrading || reason == "" {
		t.Fatalf("listed during upgrade: available=%v upgrading=%v reason=%q", available, upgrading, reason)
	}
	if list, _ := h.ExternalStatus(ctx)["unavailableLibraries"].([]map[string]any); len(list) != 1 || list[0]["name"] != "second" {
		t.Fatalf("status during upgrade lists %v", list)
	}

	close(release)
	deadline := time.Now().Add(30 * time.Second)
	for h.isUpgrading(second.ID) {
		if time.Now().After(deadline) {
			t.Fatal("upgrade did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := h.Resolve(ctx, "second"); err != nil {
		t.Fatalf("Resolve after upgrade: %v", err)
	}
	if available, upgrading, _ := catalogEntry(t, h, second.ID); !available || upgrading {
		t.Fatalf("listed after upgrade: available=%v upgrading=%v", available, upgrading)
	}
	if needs, err := store.NeedsUpgrade(ctx, second.DBPath); err != nil || needs {
		t.Fatalf("NeedsUpgrade(upgraded) = %v, %v, want false", needs, err)
	}
}

func TestHostCloseAbortsBackgroundUpgrade(t *testing.T) {
	h, second, release := newOldSchemaHost(t)
	// Let the open run only once shutdown has canceled it.
	go func() {
		for {
			h.mu.Lock()
			closed := h.closed
			h.mu.Unlock()
			if closed {
				close(release)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	h.CloseAll()
	if needs, err := store.NeedsUpgrade(context.Background(), second.DBPath); err != nil || !needs {
		t.Fatalf("NeedsUpgrade after an aborted upgrade = %v, %v, want true", needs, err)
	}
}

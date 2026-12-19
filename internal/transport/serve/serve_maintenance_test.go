package serve_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/serve"
)

// TestServeRegistersPeriodicMaintenanceTasks proves `armari serve` runs the
// periodic maintenance scheduler (check_files, trash_purge, restore-rebuild
// and service-probe tasks) on its open libraries. Before the shared resident
// host owned maintenance, only the desktop composition root registered them.
func TestServeRegistersPeriodicMaintenanceTasks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	initDB, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := initDB.Close(); err != nil {
		t.Fatalf("initDB.Close: %v", err)
	}
	contractReg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	serveCtx, serveCancel := context.WithCancel(context.Background())
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- serve.Run(serveCtx, contractReg, &cli.GlobalFlags{
			DataDir:    dataDir,
			RuntimeDir: dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{Version: "1.0.0-test", DrainLinger: -1})
	}()
	t.Cleanup(func() {
		serveCancel()
		select {
		case <-serveErrCh:
		case <-time.After(10 * time.Second):
		}
	})

	want := []string{"check_files", "check_restore_rebuild", "probe_services", "purge_idempotency_receipts", "reconcile_paper_docs", "trash_purge"}
	var last []string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-serveErrCh:
			t.Fatalf("serve exited prematurely: %v", err)
		default:
		}
		c, _, derr := daemon.Discover(context.Background(), dataDir)
		if derr != nil {
			time.Sleep(30 * time.Millisecond)
			continue
		}
		st, serr := c.Status(context.Background())
		_ = c.Close()
		if serr == nil {
			raw, _ := st.External["periodicTasks"].([]any)
			last = last[:0]
			for _, v := range raw {
				if s, ok := v.(string); ok {
					last = append(last, s)
				}
			}
			if slices.Equal(last, want) {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("serve periodic tasks = %v, want %v", last, want)
}

// TestServeStartsWithUnavailableSecondLibrary: a bound-but-missing non-default
// library must not stop `armari serve`; daemon status lists it as unavailable
// while the default library keeps serving.
func TestServeStartsWithUnavailableSecondLibrary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	defDir := filepath.Join(dataDir, "default")
	db, err := store.Open(ctx, defDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defDB := db.DBPath()
	_ = db.Close()
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	for name, p := range map[string]string{
		"default": defDB,
		"gone":    filepath.Join(tmp, "unmounted", "armari.db"),
	} {
		if _, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
			Name: name, DBPath: p,
			AttachmentDir: filepath.Join(tmp, name+"-files"),
		}); err != nil {
			t.Fatalf("RegisterLibrary(%s): %v", name, err)
		}
	}
	_ = dev.Close()
	contractReg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	serveCtx, serveCancel := context.WithCancel(ctx)
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- serve.Run(serveCtx, contractReg, &cli.GlobalFlags{
			DataDir: dataDir, RuntimeDir: dataDir, LibraryDir: libDir, ConfigPath: cfgPath,
		}, serve.Options{Version: "1.0.0-test", DrainLinger: -1})
	}()
	t.Cleanup(func() {
		serveCancel()
		select {
		case <-serveErrCh:
		case <-time.After(10 * time.Second):
		}
	})

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-serveErrCh:
			t.Fatalf("serve exited prematurely: %v", err)
		default:
		}
		c, _, derr := daemon.Discover(ctx, dataDir)
		if derr != nil {
			time.Sleep(30 * time.Millisecond)
			continue
		}
		st, serr := c.Status(ctx)
		_ = c.Close()
		if serr == nil {
			if list, _ := st.External["unavailableLibraries"].([]any); len(list) == 1 {
				if m, _ := list[0].(map[string]any); m["name"] == "gone" && m["reason"] != "" {
					return
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("serve status never listed the unavailable library")
}

func TestServeLogsWhenRemoteListenerSkippedOffline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	cfg := `config_version = 1

[remote]
enabled = true
listen = "127.0.0.1:8443"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	initDB, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := initDB.Close(); err != nil {
		t.Fatalf("initDB.Close: %v", err)
	}
	contractReg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	serveCtx, serveCancel := context.WithCancel(ctx)
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- serve.Run(serveCtx, contractReg, &cli.GlobalFlags{
			DataDir:    dataDir,
			RuntimeDir: dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{Version: "1.0.0-test", DrainLinger: -1})
	}()

	ready := false
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-serveErrCh:
			t.Fatalf("serve exited prematurely: %v", err)
		default:
		}
		c, _, derr := daemon.Discover(ctx, dataDir)
		if derr == nil {
			_, serr := c.Status(ctx)
			_ = c.Close()
			if serr == nil {
				ready = true
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	serveCancel()
	select {
	case <-serveErrCh:
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after cancel")
	}
	if !ready {
		t.Fatal("serve never became ready")
	}

	logBytes, err := os.ReadFile(filepath.Join(dataDir, "logs", "daemon.log"))
	if err != nil {
		t.Fatalf("read daemon.log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "remote listener skipped") || !strings.Contains(logText, "offline") {
		t.Fatalf("expected daemon.log to explain remote listener was skipped in offline mode, got:\n%s", logText)
	}
}

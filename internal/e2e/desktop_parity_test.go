package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/desktop"
	"github.com/signalridge/armari/internal/transport/httpapi"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/serve"
)

func TestServeAndDesktopRegisterSamePeriodicTasks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	// 1. Desktop host periodic task set.
	deskTmp := t.TempDir()
	deskData := filepath.Join(deskTmp, "data")
	deskLib := filepath.Join(deskTmp, "lib")
	deskCfg := filepath.Join(deskTmp, "config.toml")
	if err := os.WriteFile(deskCfg, []byte(""), 0o600); err != nil {
		t.Fatalf("write desk config.toml: %v", err)
	}
	t.Setenv("ARMARI_DATA_DIR", deskData)
	t.Setenv("ARMARI_RUNTIME_DIR", deskData)
	t.Setenv("ARMARI_LIBRARY_DIR", deskLib)
	t.Setenv("ARMARI_CONFIG", deskCfg)

	deskRT := shell.NewDesktopRuntime()
	if err := deskRT.Start(context.Background(), "1.0.0-test", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeDesktopSetup(t, deskRT)
	deskSched := deskRT.Scheduler()
	if deskSched == nil {
		_ = deskRT.Stop(context.Background())
		t.Fatal("DesktopRuntime.Scheduler() is nil")
	}
	desktopTasks := deskSched.TaskNames()
	if err := deskRT.Stop(context.Background()); err != nil {
		t.Fatalf("DesktopRuntime.Stop: %v", err)
	}

	wantTasks := []string{"check_files", "check_restore_rebuild", "probe_services", "purge_idempotency_receipts", "reconcile_paper_docs", "trash_purge"}
	if !slices.Equal(desktopTasks, wantTasks) {
		t.Fatalf("desktop periodic tasks = %v, want %v", desktopTasks, wantTasks)
	}

	// 2. Headless serve host periodic task set (via resident.Host with startRuntime: true).
	serveTmp := t.TempDir()
	serveData := filepath.Join(serveTmp, "data")
	serveLib := filepath.Join(serveTmp, "lib")
	serveCfg := filepath.Join(serveTmp, "config.toml")
	if err := os.WriteFile(serveCfg, []byte(""), 0o600); err != nil {
		t.Fatalf("write serve config.toml: %v", err)
	}

	db, err := store.Open(context.Background(), serveData, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	// Seed restore.needs_rebuild so startup periodic catch-up must execute restore-rebuild too.
	if _, err := db.Writer().ExecContext(context.Background(), `INSERT INTO settings(key, value) VALUES ('restore.needs_rebuild', '1') ON CONFLICT(key) DO UPDATE SET value = excluded.value`); err != nil {
		_ = db.Close()
		t.Fatalf("seed restore.needs_rebuild: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	cfgMgr, err := config.Open(config.Options{ConfigPath: serveCfg})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = cfgMgr.Close() }()
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatalf("secret.Open: %v", err)
	}

	lr, err := resident.NewHost(context.Background(), serveData, serveLib, "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: true,
	})
	if err != nil {
		t.Fatalf("resident.NewHost: %v", err)
	}
	defer lr.CloseAll()

	open, err := lr.Resolve(context.Background(), "")
	if err != nil {
		t.Fatalf("lr.Resolve default: %v", err)
	}
	if open.Scheduler == nil {
		t.Fatal("headless serve openLib.scheduler is nil (periodic tasks not registered)")
	}
	serveTasks := open.Scheduler.TaskNames()
	if !slices.Equal(serveTasks, desktopTasks) {
		t.Fatalf("headless serve periodic tasks = %v, want desktop set %v", serveTasks, desktopTasks)
	}

	// Verify startup catch-up ran all periodic tasks (state recorded in settings and restore flag consumed).
	for _, taskName := range wantTasks {
		var val string
		if err := open.DB.Reader().QueryRow(`SELECT value FROM settings WHERE key = ?`, "scheduler.state."+taskName).Scan(&val); err != nil {
			t.Fatalf("expected periodic task %q state persisted in settings: %v", taskName, err)
		}
	}
	needs, err := open.Container.IsRestoreRebuildPending(context.Background())
	if err != nil {
		t.Fatalf("IsRestoreRebuildPending: %v", err)
	}
	if needs {
		t.Fatal("expected headless serve startup scheduler to consume restore.needs_rebuild")
	}
}

func TestTransportLibrarySelection_DesktopDaemonLoopbackMCPAndAttachments(t *testing.T) {
	ctx := context.Background()

	t.Run("desktop_daemon_resident_backup_and_restore_fail_closed_for_unopenable_library_selector", func(t *testing.T) {
		dataDir := t.TempDir()
		libDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("ARMARI_DATA_DIR", dataDir)
		t.Setenv("ARMARI_LIBRARY_DIR", libDir)
		t.Setenv("ARMARI_CONFIG", "")
		t.Setenv("ARMARI_SECRET_STORE", "memory")

		rt := shell.NewDesktopRuntime(desktop.NewHostBridge())
		if err := rt.Start(ctx, "0.1.0-test", false); err != nil {
			t.Fatalf("DesktopRuntime.Start: %v", err)
		}
		completeDesktopSetup(t, rt)
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = rt.Stop(stopCtx)
		})

		c := rt.Container()
		libBDir := t.TempDir()
		if _, err := c.Device.RegisterLibrary(ctx, device.RegisterLibraryInput{
			Name:          "research-b",
			DBPath:        filepath.Join(libBDir, "armari.db"),
			AttachmentDir: filepath.Join(libBDir, "attachments"),
			NetworkMode:   device.NetworkOffline,
		}); err != nil {
			t.Fatalf("RegisterLibrary(research-b): %v", err)
		}

		dClient, err := rt.DaemonServer().Client()
		if err != nil {
			t.Fatalf("DaemonServer.Client: %v", err)
		}
		defer dClient.Close()

		// The desktop serves every bound library through the shared host, so -L research-b
		// is routed to it; its database was never initialized, so it fails closed with
		// CodeUnavailable instead of touching the active library.
		backupDest := filepath.Join(t.TempDir(), "backup-b")
		backupPayload, _ := json.Marshal(daemon.ResidentBackupRequest{
			DestDir:    backupDest,
			AppVersion: "0.1.0-test",
		})
		if _, bErr := dClient.Invoke(ctx, daemon.Caller{
			Transport: string(op.TransportCLI),
			LibraryID: "research-b",
			Subject:   "local-owner",
			ClientID:  "armari-cli",
		}, "resident.backup", backupPayload); bErr == nil {
			t.Fatal("resident.backup with -L research-b succeeded instead of failing closed")
		} else if e, ok := errs.As(bErr); !ok || e.Code != errs.CodeUnavailable {
			t.Fatalf("resident.backup unopenable selector err = %v, want CodeUnavailable", bErr)
		}

		// Create a valid backup on active library, then verify resident.restore fails closed for -L research-b.
		validBackup := filepath.Join(t.TempDir(), "valid-backup")
		validPayload, _ := json.Marshal(daemon.ResidentBackupRequest{DestDir: validBackup, AppVersion: "0.1.0-test"})
		// The startup maintenance catch-up (trash purge) briefly holds the
		// exclusive backup lock, so a backup racing it reports a conflict;
		// retry until it clears.
		var seedErr error
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			_, seedErr = dClient.Invoke(ctx, daemon.Caller{Transport: "cli"}, "resident.backup", validPayload)
			if e, ok := errs.As(seedErr); seedErr == nil || !ok || e.Code != errs.CodeConflict {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if seedErr != nil {
			t.Fatalf("seed backup: %v", seedErr)
		}
		restoreTarget := filepath.Join(t.TempDir(), "restored")
		rPayload, _ := json.Marshal(daemon.ResidentRestoreRequest{BackupDir: validBackup, NewDataDir: restoreTarget})
		if _, rErr := dClient.Invoke(ctx, daemon.Caller{
			Transport: string(op.TransportCLI),
			LibraryID: "research-b",
			Subject:   "local-owner",
			ClientID:  "armari-cli",
		}, "resident.restore", rPayload); rErr == nil {
			t.Fatal("resident.restore with -L research-b succeeded instead of failing closed")
		} else if e, ok := errs.As(rErr); !ok || e.Code != errs.CodeUnavailable {
			t.Fatalf("resident.restore unopenable selector err = %v, want CodeUnavailable", rErr)
		}

		// Adversarial selectors (whitespace, CJK, NUL byte, 64 KiB string) must never panic.
		huge := strings.Repeat("a", 65536)
		for _, sel := range []string{"   ", "\t\n", "不存在的中文库", "bad\x00null", huge} {
			_, _ = dClient.Invoke(ctx, daemon.Caller{
				Transport: string(op.TransportCLI),
				LibraryID: sel,
				Subject:   "local-owner",
				ClientID:  "armari-cli",
			}, "app.get", []byte(`{}`))
		}
	})

	t.Run("loopback_mcp_and_http_attachments_honour_library_selector", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		libADir := filepath.Join(tmp, "libA")
		libBDataDir := filepath.Join(tmp, "dataB")
		libBDir := filepath.Join(tmp, "libB")
		cfgPath := filepath.Join(tmp, "config.toml")

		dbA, err := store.Open(ctx, dataDir, store.Options{})
		if err != nil {
			t.Fatalf("store.Open A: %v", err)
		}
		if _, err := testkit.SeedLibrary(ctx, dbA, libADir, testkit.LibraryConfig{
			NumPapers:           1,
			AttachmentsPerPaper: 1,
		}); err != nil {
			_ = dbA.Close()
			t.Fatalf("SeedLibrary A: %v", err)
		}
		_ = dbA.Close()

		dbB, err := store.Open(ctx, libBDataDir, store.Options{})
		if err != nil {
			t.Fatalf("store.Open B: %v", err)
		}
		seededB, err := testkit.SeedLibrary(ctx, dbB, libBDir, testkit.LibraryConfig{
			NumPapers:           1,
			AttachmentsPerPaper: 1,
		})
		if err != nil {
			_ = dbB.Close()
			t.Fatalf("SeedLibrary B: %v", err)
		}
		attBID := seededB.Papers[0].Attachments[0].ID
		_ = dbB.Close()

		dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "0.1.0-test"})
		if err != nil {
			t.Fatalf("device.Open: %v", err)
		}
		regA, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
			Name:          "default",
			DBPath:        filepath.Join(dataDir, "armari.db"),
			AttachmentDir: libADir,
		})
		if err != nil {
			_ = dev.Close()
			t.Fatalf("RegisterLibrary A: %v", err)
		}
		regB, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
			Name:          "research-b",
			DBPath:        filepath.Join(libBDataDir, "armari.db"),
			AttachmentDir: libBDir,
		})
		if err != nil {
			_ = dev.Close()
			t.Fatalf("RegisterLibrary B: %v", err)
		}
		_ = dev.Close()

		bus := event.NewBus(event.Options{})
		cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
		if err != nil {
			t.Fatalf("config.Open: %v", err)
		}
		t.Cleanup(func() { _ = cfgMgr.Close() })

		secStore := secret.NewStore(secret.NewMemoryBackend())
		_ = secStore.Set(ctx, secret.SlotMCPHTTPToken, "test-mcp-token")

		lr, err := resident.NewHost(ctx, dataDir, libADir, "0.1.0-test", resident.HostOptions{
			CfgMgr:       cfgMgr,
			SecStore:     secStore,
			Bus:          bus,
			MCPConfigGen: mcpserver.GenerateClientSnippetDTOs,
			Headless:     true,
			StartRuntime: false,
		})
		if err != nil {
			t.Fatalf("resident.NewHost: %v", err)
		}
		t.Cleanup(func() { lr.CloseAll() })

		mcpHandle, err := serve.StartLoopbackHTTPListener(serve.LoopbackHTTPConfig{
			Addr:     "127.0.0.1:0",
			Version:  "0.1.0-test",
			Registry: lr.DefaultRegistry(),
			Bus:      bus,
			Config:   cfgMgr,
			Secrets:  secStore,
			Invoke: func(mCtx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error) {
				target, rerr := lr.Resolve(mCtx, caller.LibraryID)
				if rerr != nil {
					return op.InvokeResult{}, rerr
				}
				caller.LibraryID = target.ID
				return target.Reg.Invoke(mCtx, caller, name, raw)
			},
			LiveMCPTools: func(context.Context, string) (map[string]bool, error) {
				return map[string]bool{"get_app_info": true}, nil
			},
			PDFResolver:      lr,
			DownloadResolver: lr,
		})
		if err != nil {
			t.Fatalf("startLoopbackHTTPListener: %v", err)
		}
		t.Cleanup(func() { _ = mcpHandle.Close(context.Background()) })

		hs, ok := mcpHandle.(*httpapi.Server)
		if !ok {
			t.Fatalf("expected *httpapi.Server, got %T", mcpHandle)
		}

		// 1. Loopback POST /mcp with X-Armari-Library: research-b must route to regB, not regA.
		mcpBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_app_info","arguments":{}}}`)
		reqMCP, _ := http.NewRequestWithContext(ctx, http.MethodPost, hs.URL()+"/mcp?library=research-b", bytes.NewReader(mcpBody))
		reqMCP.Header.Set("Authorization", "Bearer test-mcp-token")
		reqMCP.Header.Set("Content-Type", "application/json")
		reqMCP.Header.Set("Accept", "application/json, text/event-stream")
		reqMCP.Header.Set("X-Armari-Library", "research-b")
		respMCP, err := http.DefaultClient.Do(reqMCP)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		rawMCPResp, _ := io.ReadAll(respMCP.Body)
		_ = respMCP.Body.Close()
		if !bytes.Contains(rawMCPResp, []byte(regB.ID)) || bytes.Contains(rawMCPResp, []byte(regA.ID)) {
			t.Fatalf("loopback POST /mcp with research-b returned wrong library (want %s, not %s): %s", regB.ID, regA.ID, string(rawMCPResp))
		}

		// Conflicting ?library= and X-Armari-Library on /mcp must fail with 400.
		reqMCPConflict, _ := http.NewRequestWithContext(ctx, http.MethodPost, hs.URL()+"/mcp?library=default", bytes.NewReader(mcpBody))
		reqMCPConflict.Header.Set("Authorization", "Bearer test-mcp-token")
		reqMCPConflict.Header.Set("Content-Type", "application/json")
		reqMCPConflict.Header.Set("Accept", "application/json, text/event-stream")
		reqMCPConflict.Header.Set("X-Armari-Library", "research-b")
		respMCPConflict, err := http.DefaultClient.Do(reqMCPConflict)
		if err != nil {
			t.Fatalf("POST /mcp conflict: %v", err)
		}
		_ = respMCPConflict.Body.Close()
		if respMCPConflict.StatusCode != http.StatusBadRequest {
			t.Fatalf("conflicting /mcp library selector status = %d, want 400", respMCPConflict.StatusCode)
		}

		// 2. HTTP attachment PDF & download must honour X-Armari-Library / ?library=.
		ownerHS, err := httpapi.NewServer(httpapi.Config{
			Addr:     "127.0.0.1:0",
			Registry: lr.DefaultRegistry(),
			Token:    "owner-token",
			OpInvoker: func(mCtx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error) {
				target, rerr := lr.Resolve(mCtx, caller.LibraryID)
				if rerr != nil {
					return op.InvokeResult{}, rerr
				}
				caller.LibraryID = target.ID
				return target.Reg.Invoke(mCtx, caller, name, raw)
			},
			PDFResolver:      lr,
			DownloadResolver: lr,
		})
		if err != nil {
			t.Fatalf("httpapi.NewServer: %v", err)
		}
		ownerHS.Start()
		t.Cleanup(func() { _ = ownerHS.Close(context.Background()) })

		for _, suffix := range []string{"/pdf", "/download"} {
			reqAtt, _ := http.NewRequestWithContext(ctx, http.MethodGet, ownerHS.URL()+"/api/v1/attachments/"+attBID+suffix+"?library=research-b", nil)
			reqAtt.Header.Set("Authorization", "Bearer owner-token")
			reqAtt.Header.Set("X-Armari-Library", "research-b")
			respAtt, err := http.DefaultClient.Do(reqAtt)
			if err != nil {
				t.Fatalf("GET attachment%s: %v", suffix, err)
			}
			_ = respAtt.Body.Close()
			if respAtt.StatusCode != http.StatusOK {
				t.Fatalf("GET attachment%s with research-b status = %d, want 200", suffix, respAtt.StatusCode)
			}
		}

		// Remote caller must be rejected with 403 on attachment selector override.
		remoteHS, err := httpapi.NewServer(httpapi.Config{
			Addr:             "127.0.0.1:0",
			Registry:         lr.DefaultRegistry(),
			Token:            "remote-token",
			PDFResolver:      lr,
			DownloadResolver: lr,
			CallerBuilder: func(_ *http.Request) (op.Caller, error) {
				return op.Caller{
					Transport: op.TransportHTTP,
					Locality:  op.LocalityRemote,
					LibraryID: regA.ID,
					Principal: "pat:regA",
					Scopes:    op.NewScopes(op.ScopeRead, op.ScopeContent),
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("remote httpapi.NewServer: %v", err)
		}
		remoteHS.Start()
		t.Cleanup(func() { _ = remoteHS.Close(context.Background()) })

		for _, suffix := range []string{"/pdf", "/download"} {
			reqRem, _ := http.NewRequestWithContext(ctx, http.MethodGet, remoteHS.URL()+"/api/v1/attachments/"+attBID+suffix, nil)
			reqRem.Header.Set("Authorization", "Bearer remote-token")
			reqRem.Header.Set("X-Armari-Library", "research-b")
			respRem, err := http.DefaultClient.Do(reqRem)
			if err != nil {
				t.Fatalf("remote GET attachment %s: %v", suffix, err)
			}
			_ = respRem.Body.Close()
			if respRem.StatusCode != http.StatusForbidden {
				t.Fatalf("remote attachment %s with X-Armari-Library override status = %d, want 403", suffix, respRem.StatusCode)
			}
		}
	})
}

// completeDesktopSetup finishes the first-run wizard the way the desktop UI does
// when the runtime started on a fresh data directory.
func completeDesktopSetup(t *testing.T, rt *shell.DesktopRuntime) {
	t.Helper()
	ctx := context.Background()
	st, err := rt.SetupStatus(ctx)
	if err != nil {
		t.Fatalf("SetupStatus: %v", err)
	}
	if !st.Needed {
		return
	}
	if _, err := rt.CompleteSetup(ctx, shell.SetupInput{}); err != nil {
		t.Fatalf("CompleteSetup: %v", err)
	}
}

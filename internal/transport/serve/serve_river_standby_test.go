package serve_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/serve"
)

// TestReproR2D_1_4_ServeStartsRiverAndConfigReloadWithDefaultMCPToken verifies:
//   - Review #1: `armari serve` starts the River scheduler (import over UDS runs
//     identify + parse.builtin to done) and subscribes to event.DomainConfig so
//     enabling mcp.http_enabled dynamically starts the loopback HTTP/MCP server.
//   - Review #4: leaving mcp.http_token unset in config.toml falls back to the
//     default secret store slot (mcp_http_token), so rotating that slot via
//     secret.rotate immediately authenticates POST /mcp with Bearer <token>.
func TestReproR2D_1_4_ServeStartsRiverAndConfigReloadWithDefaultMCPToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write empty config.toml: %v", err)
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
		}, serve.Options{
			Version:     "1.0.0-test",
			DrainLinger: -1,
		})
	}()
	t.Cleanup(func() {
		serveCancel()
		select {
		case <-serveErrCh:
		case <-time.After(10 * time.Second):
		}
	})

	// Wait until serve UDS is live and ready.
	var client *daemon.Client
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, _, derr := daemon.Discover(context.Background(), dataDir)
		if derr == nil {
			if _, rerr := c.Ready(context.Background()); rerr == nil {
				client = c
				break
			}
			_ = c.Close()
		}
		select {
		case err := <-serveErrCh:
			t.Fatalf("runServe exited prematurely: %v", err)
		default:
		}
		time.Sleep(30 * time.Millisecond)
	}
	if client == nil {
		t.Fatal("timed out waiting for runServe to become ready")
	}
	defer client.Close()

	ownerCaller := daemon.Caller{
		Transport: string(op.TransportCLI),
		Subject:   "local-owner",
		ClientID:  "repro-r2d-cli",
	}

	// #1: Import real sample PDF over UDS and verify River runs identify + parse.builtin to done.
	samplePDF := testkit.Fixture(t, "pdf/sample_paper.pdf")
	impPayload, _ := json.Marshal(map[string]any{
		"paths":    []string{samplePDF},
		"linkMode": "managed",
	})
	impRaw, err := client.Invoke(context.Background(), ownerCaller, "import.file", impPayload)
	if err != nil {
		t.Fatalf("import.file over UDS: %v", err)
	}
	var impOut struct {
		Items []struct {
			PaperID string `json:"paperId"`
		} `json:"items"`
	}
	if err := json.Unmarshal(impRaw, &impOut); err != nil || len(impOut.Items) == 0 || impOut.Items[0].PaperID == "" {
		t.Fatalf("unexpected import.file output: %s (err=%v)", string(impRaw), err)
	}
	paperID := impOut.Items[0].PaperID

	jobDeadline := time.Now().Add(30 * time.Second)
	var sawIdentifyDone, sawParseDone bool
	var lastJobsJSON string
	for time.Now().Before(jobDeadline) {
		listRaw, lerr := client.Invoke(context.Background(), ownerCaller, "job.list", []byte(`{}`))
		if lerr != nil {
			t.Fatalf("job.list: %v", lerr)
		}
		lastJobsJSON = string(listRaw)
		var jl struct {
			Data []struct {
				Kind    string `json:"kind"`
				PaperID string `json:"paperId"`
				Status  string `json:"status"`
			} `json:"data"`
		}
		if uerr := json.Unmarshal(listRaw, &jl); uerr == nil {
			sawIdentifyDone = false
			sawParseDone = false
			for _, j := range jl.Data {
				if j.PaperID != paperID {
					continue
				}
				if j.Kind == "identify" && j.Status == "done" {
					sawIdentifyDone = true
				}
				if j.Kind == "parse.builtin" && j.Status == "done" {
					sawParseDone = true
				}
			}
			if sawIdentifyDone && sawParseDone {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawIdentifyDone || !sawParseDone {
		t.Fatalf("River jobs on serve did not reach done (identify=%v parse.builtin=%v): %s", sawIdentifyDone, sawParseDone, lastJobsJSON)
	}

	// #4 + #1 config reload: rotate default mcp_http_token slot (leaving mcp.http_token
	// unset in config.toml), enable mcp.http_enabled on a free loopback port via setting.apply,
	// and verify POST /mcp succeeds with HTTP 200 using Authorization: Bearer <token>.
	rotRaw, err := client.Invoke(context.Background(), ownerCaller, "secret.rotate", []byte(`{"slot":"mcp_http_token","generate":true}`))
	if err != nil {
		t.Fatalf("secret.rotate mcp_http_token: %v", err)
	}
	var rotOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rotRaw, &rotOut); err != nil || strings.TrimSpace(rotOut.Token) == "" {
		t.Fatalf("expected non-empty rotated token, got %s (err=%v)", string(rotRaw), err)
	}

	freeAddr := reserveLoopbackAddr(t)
	_, portStr, err := net.SplitHostPort(freeAddr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", freeAddr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", portStr, err)
	}

	getRaw, err := client.Invoke(context.Background(), ownerCaller, "setting.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("setting.get: %v", err)
	}
	var getOut struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(getRaw, &getOut); err != nil {
		t.Fatalf("unmarshal setting.get: %v", err)
	}

	applyPayload, _ := json.Marshal(map[string]any{
		"expectedRevision": getOut.Revision,
		"changes": map[string]any{
			"mcp.http_enabled": true,
			"mcp.http_host":    "127.0.0.1",
			"mcp.http_port":    port,
		},
	})
	if _, err := client.Invoke(context.Background(), ownerCaller, "setting.apply", applyPayload); err != nil {
		t.Fatalf("setting.apply mcp.http_enabled: %v", err)
	}

	mcpURL := "http://" + freeAddr + "/mcp"
	initReqBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"repro-test","version":"1.0"}}}`

	httpDeadline := time.Now().Add(5 * time.Second)
	var lastStatus int
	var lastErr error
	for time.Now().Before(httpDeadline) {
		req, _ := http.NewRequest(http.MethodPost, mcpURL, bytes.NewBufferString(initReqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+rotOut.Token)
		resp, derr := http.DefaultClient.Do(req)
		if derr != nil {
			lastErr = derr
			time.Sleep(40 * time.Millisecond)
			continue
		}
		lastStatus = resp.StatusCode
		_ = resp.Body.Close()
		lastErr = nil
		if resp.StatusCode == http.StatusOK {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if lastErr != nil || lastStatus != http.StatusOK {
		t.Fatalf("POST %s with default-slot rotated Bearer token failed: status=%d err=%v", mcpURL, lastStatus, lastErr)
	}

	// Clean shutdown.
	serveCancel()
	select {
	case err := <-serveErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("runServe returned unexpected error on cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for runServe shutdown")
	}
}

// TestReproR2D_2_ServeStandbyDoesNotOpenStoreUntilTakeover verifies review #2:
// `armari serve` waits for daemon/UDS ownership BEFORE opening the store/container.
// When a desktop daemon already owns the UDS on an uninitialized dataDir:
//   - canceling serve during standby exits cleanly without failing on missing DB
//   - once the desktop daemon exits and armari.db exists, standby serve takes over cleanly.
func TestReproR2D_2_ServeStandbyDoesNotOpenStoreUntilTakeover(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write empty config.toml: %v", err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Occupy the UDS socket as RoleDesktop.
	holder, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          dataDir,
		Version:             "1.0.0-test",
		Role:                daemon.RoleDesktop,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewServer holder: %v", err)
	}
	if err := holder.Start(context.Background()); err != nil {
		t.Fatalf("holder.Start: %v", err)
	}
	t.Cleanup(func() { _ = holder.Stop(context.Background()) })

	contractReg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	// Part A: serve in standby on uninitialized dataDir must NOT open armari.db,
	// and canceling during standby must exit cleanly.
	standbyCtx, standbyCancel := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		errChA <- serve.Run(standbyCtx, contractReg, &cli.GlobalFlags{
			DataDir:    dataDir,
			RuntimeDir: dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{Version: "1.0.0-test", DrainLinger: -1, StandbyInterval: 40 * time.Millisecond})
	}()

	select {
	case err := <-errChA:
		t.Fatalf("runServe exited prematurely during standby (likely opened store before UDS ownership): %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "armari.db")); !os.IsNotExist(statErr) {
		t.Fatalf("expected armari.db to remain absent while serve is in standby, statErr=%v", statErr)
	}

	standbyCancel()
	select {
	case err := <-errChA:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("standby runServe returned unexpected error on cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for standby runServe to exit on cancel")
	}

	// Part B: second serve in standby takes over cleanly once holder stops and store is ready.
	takeoverCtx, takeoverCancel := context.WithCancel(context.Background())
	defer takeoverCancel()
	errChB := make(chan error, 1)
	go func() {
		errChB <- serve.Run(takeoverCtx, contractReg, &cli.GlobalFlags{
			DataDir:    dataDir,
			RuntimeDir: dataDir,
			LibraryDir: libDir,
			ConfigPath: cfgPath,
		}, serve.Options{Version: "1.0.0-test", DrainLinger: -1, StandbyInterval: 40 * time.Millisecond})
	}()

	select {
	case err := <-errChB:
		t.Fatalf("second runServe exited during standby: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	// Initialize store while holder still owns UDS, then release UDS.
	db, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
	if err := holder.Stop(context.Background()); err != nil {
		t.Fatalf("holder.Stop: %v", err)
	}

	// Wait for serve to take over and answer app.get over UDS.
	deadline := time.Now().Add(10 * time.Second)
	var gotOK bool
	for time.Now().Before(deadline) {
		c, info, derr := daemon.Discover(context.Background(), dataDir)
		if derr == nil {
			if info.Role == daemon.RoleServe {
				if _, ierr := c.Invoke(context.Background(), daemon.Caller{Transport: string(op.TransportCLI)}, "app.get", []byte(`{}`)); ierr == nil {
					gotOK = true
					_ = c.Close()
					break
				}
			}
			_ = c.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !gotOK {
		t.Fatal("standby serve did not take over UDS and serve app.get after holder stopped")
	}

	takeoverCancel()
	select {
	case err := <-errChB:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("takeover runServe exited with error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for takeover runServe shutdown")
	}
}

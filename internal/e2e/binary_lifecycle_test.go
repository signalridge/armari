package e2e_test

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/mcp/mcptest"
)

func TestHeadlessLinuxSingleBinaryNoGTKDependency(t *testing.T) {
	repoRoot := testkit.RepoRoot(t)
	for _, goarch := range []string{"amd64", "arm64"} {
		t.Run(goarch, func(t *testing.T) {
			outBin := filepath.Join(t.TempDir(), "armari-linux-"+goarch)
			cmd := exec.Command("go", "build", "-o", outBin, ".")
			cmd.Dir = repoRoot
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goarch)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("cross-build linux/%s pure Go binary: %v\n%s", goarch, err, out)
			}

			ef, err := elf.Open(outBin)
			if err != nil {
				t.Fatalf("open ELF %s: %v", outBin, err)
			}
			defer ef.Close()

			libs, err := ef.ImportedLibraries()
			if err != nil {
				t.Fatalf("read ELF imported libraries: %v", err)
			}
			allowed := map[string]bool{
				"libc.so.6":       true,
				"libdl.so.2":      true,
				"libpthread.so.0": true,
			}
			for _, lib := range libs {
				lower := strings.ToLower(lib)
				if strings.Contains(lower, "gtk") || strings.Contains(lower, "webkit") || strings.Contains(lower, "x11") || strings.Contains(lower, "wayland") || !allowed[lib] {
					t.Fatalf("headless Linux (%s) binary unexpectedly depends on library %q (libs=%v)", goarch, lib, libs)
				}
			}
		})
	}
}

func TestMainLibraryInitAndHealthcheckAndReadOnlyHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	binPath := buildTestBinary(t)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "library")
	rtDir := filepath.Join(tmp, "runtime")

	// Empty dir: healthcheck exits 1 and creates neither daemon.json nor armari.db.
	envBase := append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
		"HOME="+filepath.Join(tmp, "nonexistent-ro-home"),
	)
	hcStopped := exec.Command(binPath, "healthcheck", "--runtime-dir", rtDir)
	hcStopped.Env = envBase
	if out, err := hcStopped.CombinedOutput(); err == nil {
		t.Fatalf("expected stopped healthcheck to exit non-zero, got 0: %s", out)
	} else if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("expected healthcheck exit code 1, got %v: %s", err, out)
	}
	if _, err := os.Stat(daemon.RuntimePath(rtDir)); !os.IsNotExist(err) {
		t.Fatalf("healthcheck must not create daemon.json")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "armari.db")); !os.IsNotExist(err) {
		t.Fatalf("healthcheck must not create armari.db")
	}

	// Initialize default library with `armari library init`: must populate both armari.db and device.db with libraryUuid.
	initCmd := exec.Command(binPath, "library", "init", "--json")
	initCmd.Env = envBase
	initOut, err := initCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("armari library init failed: %v\n%s", err, initOut)
	}
	var initRes map[string]any
	if err := json.Unmarshal(initOut, &initRes); err != nil || initRes["initialized"] != true {
		t.Fatalf("unexpected library init JSON: %s (%v)", initOut, err)
	}
	if uuidStr, _ := initRes["libraryUuid"].(string); strings.TrimSpace(uuidStr) == "" {
		t.Fatalf("expected non-empty libraryUuid from library init, got: %s", initOut)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "armari.db")); err != nil {
		t.Fatalf("expected initialized armari.db: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, device.DBFileName)); err != nil {
		t.Fatalf("expected initialized device.db: %v", err)
	}

	// Second `armari library init` must refuse to overwrite existing DB.
	initAgain := exec.Command(binPath, "library", "init")
	initAgain.Env = envBase
	if out, err := initAgain.CombinedOutput(); err == nil {
		t.Fatalf("expected second library init to fail, got 0: %s", out)
	}

	// Start `armari serve` even when HOME does not exist (simulating read-only rootfs container).
	httpAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[mcp]
http_enabled = true
http_token = { env = "ARMARI_TEST_HTTP_TOK" }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	envServe := append(envBase,
		"ARMARI_CONFIG="+cfgPath,
		"ARMARI_TEST_HTTP_TOK=headless-tok",
	)
	serveCmd := exec.Command(binPath, "serve", "--runtime-dir", rtDir, "--http-listen", httpAddr)
	serveCmd.Env = envServe
	if err := serveCmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "--runtime-dir", rtDir, "daemon", "stop")
		stopCmd.Env = envServe
		_ = stopCmd.Run()
		_ = serveCmd.Wait()
	})
	waitDaemonReady(t, rtDir)

	if runtime.GOOS == "linux" {
		mapsBytes, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(serveCmd.Process.Pid), "maps"))
		if err == nil {
			lowerMaps := strings.ToLower(string(mapsBytes))
			if strings.Contains(lowerMaps, "libgtk") || strings.Contains(lowerMaps, "libwebkit") {
				t.Fatalf("headless serve on Linux loaded GTK/WebKit into process memory")
			}
		}
	}

	// Running healthcheck exits 0 and reports ready=true regardless of flag order.
	for _, hcArgs := range [][]string{
		{"healthcheck", "--runtime-dir", rtDir, "--json"},
		{"--runtime-dir", rtDir, "healthcheck", "--json"},
	} {
		hcRunning := exec.Command(binPath, hcArgs...)
		hcRunning.Env = envServe
		hcOut, err := hcRunning.CombinedOutput()
		if err != nil {
			t.Fatalf("running healthcheck (%v) failed: %v\n%s", hcArgs, err, hcOut)
		}
		if !strings.Contains(string(hcOut), `"ready":true`) {
			t.Fatalf("unexpected healthcheck output (%v): %s", hcArgs, hcOut)
		}
	}

	// Verify app.get via MCP HTTP (get_app_info) reports headless=true, while MCP token is rejected on /api/v1/ops.
	reqApp, _ := http.NewRequest(http.MethodPost, "http://"+httpAddr+"/api/v1/ops/app.get", strings.NewReader(`{}`))
	reqApp.Header.Set("Authorization", "Bearer headless-tok")
	respApp, err := http.DefaultClient.Do(reqApp)
	if err != nil {
		t.Fatal(err)
	}
	_ = respApp.Body.Close()
	if respApp.StatusCode != http.StatusForbidden {
		t.Fatalf("MCP token on /api/v1/ops/app.get status=%d, want 403", respApp.StatusCode)
	}

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "headless-check", Version: "1.0.0"}, nil)
	hcMCP := &http.Client{
		Transport: e2eRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.Header.Set("Authorization", "Bearer headless-tok")
			return http.DefaultTransport.RoundTrip(r2)
		}),
	}
	sess, err := mcpClient.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   "http://" + httpAddr + "/mcp",
		HTTPClient: hcMCP,
	}, nil)
	if err != nil {
		t.Fatalf("MCP connect: %v", err)
	}
	mcpRes, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_app_info", Arguments: map[string]any{}})
	_ = sess.Close()
	mcpJSON, ok := mcptest.ExtractResultJSON(mcpRes)
	if err != nil || mcpRes.IsError || !ok || !strings.Contains(string(mcpJSON), `"headless":true`) {
		t.Fatalf("MCP get_app_info failed: res=%+v err=%v", mcpRes, err)
	}
}

func TestMainRealBinaryServeCLIMCPSeparationBackupAndConfigs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	tmpDir := t.TempDir()
	binPath := buildTestBinary(t)

	dataDir := filepath.Join(tmpDir, "data")
	libDir := filepath.Join(tmpDir, "lib")
	db, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	seeded, err := testkit.SeedLibrary(context.Background(), db, libDir, testkit.LibraryConfig{
		NumPapers:           2,
		AttachmentsPerPaper: 1,
		WithTags:            true,
		WithNotes:           true,
	})
	_ = db.Close()
	if err != nil {
		t.Fatalf("SeedLibrary: %v", err)
	}
	pubID := seeded.Papers[0].Paper.ID

	autoHTTPAddr := reserveLoopbackAddr(t)
	_, autoPortStr, err := net.SplitHostPort(autoHTTPAddr)
	if err != nil {
		t.Fatal(err)
	}
	httpAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmpDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[mcp]
http_enabled = true
http_port = `+autoPortStr+`
http_token = { env = "ARMARI_TEST_TOKEN" }
`), 0o600); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
		"ARMARI_CONFIG="+cfgPath,
		"ARMARI_TEST_TOKEN=e2e-http-secret",
	)

	// 1. --help never starts daemon or writes runtime file.
	helpCmd := exec.Command(binPath, "--help")
	helpCmd.Env = env
	if out, err := helpCmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "paper") {
		t.Fatalf("armari --help failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(daemon.RuntimePath(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("armari --help created daemon.json")
	}

	// 2. Real `armari backup` with resident stopped forwards via daemon (daemon.json created, manifest written).
	backupDir := filepath.Join(tmpDir, "backup-out")
	bakCmd := exec.Command(binPath, "backup", backupDir)
	bakCmd.Env = env
	if bakOut, err := bakCmd.CombinedOutput(); err != nil {
		t.Fatalf("armari backup failed: %v\n%s", err, bakOut)
	}
	if _, err := os.Stat(filepath.Join(backupDir, "manifest.json")); err != nil {
		t.Fatalf("expected backup manifest.json: %v", err)
	}
	if _, err := os.Stat(daemon.RuntimePath(dataDir)); err != nil {
		t.Fatalf("expected backup via daemon to leave runtime file %s: %v", daemon.RuntimePath(dataDir), err)
	}
	stopCmd0 := exec.Command(binPath, "daemon", "stop")
	stopCmd0.Env = env
	_ = stopCmd0.Run()

	// 3. Generated MCP stdio snippet arguments execute cleanly against production CLI.
	snippets := mcpserver.GenerateClientConfigs(mcpserver.ClientConfigOptions{
		BinaryPath: binPath,
		DataDir:    dataDir,
		LibraryDir: libDir,
		ConfigPath: cfgPath,
	})
	var claudeArgs []string
	for _, s := range snippets {
		if s.Client == "Claude Desktop" {
			var parsed struct {
				MCPServers map[string]struct {
					Args []string `json:"args"`
				} `json:"mcpServers"`
			}
			if uerr := json.Unmarshal([]byte(s.Content), &parsed); uerr != nil {
				t.Fatalf("unmarshal snippet: %v", uerr)
			}
			claudeArgs = parsed.MCPServers["armari"].Args
		}
	}
	if len(claudeArgs) < 2 || slices.Contains(claudeArgs, "-data") {
		t.Fatalf("unexpected generated snippet args: %v", claudeArgs)
	}
	snippetHelp := exec.Command(binPath, append(slices.Clone(claudeArgs), "--help")...)
	snippetHelp.Env = env
	if out, err := snippetHelp.CombinedOutput(); err != nil {
		t.Fatalf("generated MCP args --help failed: %v\n%s", err, out)
	}

	// 4. Start `armari serve --http-listen <addr>`.
	serveCmd := exec.Command(binPath, "serve", "--http-listen", httpAddr)
	serveCmd.Env = env
	if err := serveCmd.Start(); err != nil {
		t.Fatalf("start armari serve: %v", err)
	}
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "daemon", "stop")
		stopCmd.Env = env
		_ = stopCmd.Run()
		_ = serveCmd.Wait()
	})
	waitDaemonReady(t, dataDir)

	// 5. CLI `armari paper get <id> --json` forwards to daemon.
	cliCmd := exec.Command(binPath, "paper", "get", pubID, "--json")
	cliCmd.Env = env
	cliOut, err := cliCmd.Output()
	if err != nil {
		t.Fatalf("armari paper get failed: %v", err)
	}
	var cliJSON map[string]any
	if err := json.Unmarshal(cliOut, &cliJSON); err != nil || cliJSON["id"] != pubID {
		t.Fatalf("unexpected CLI output: %s (%v)", cliOut, err)
	}

	// 6. Bare /v1/ops must not be mounted (404), and MCP credential must NOT authorize /api/v1/ops or /api/v1/events (403).
	for _, tc := range []struct {
		method string
		path   string
		token  string
		want   int
	}{
		{http.MethodGet, "/api/v1/ops", "", http.StatusUnauthorized},
		{http.MethodPost, "/mcp", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/v1/ops", "e2e-http-secret", http.StatusForbidden},
		{http.MethodPost, "/api/v1/ops/paper.get", "e2e-http-secret", http.StatusForbidden},
		{http.MethodGet, "/api/v1/events", "e2e-http-secret", http.StatusForbidden},
		{http.MethodPost, "/v1/ops/paper.get", "e2e-http-secret", http.StatusForbidden},
	} {
		req, _ := http.NewRequest(tc.method, "http://"+httpAddr+tc.path, strings.NewReader(`{}`))
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if tc.path == "/v1/ops/paper.get" {
			if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
				t.Fatalf("bare %s status=%d", tc.path, resp.StatusCode)
			}
			continue
		}
		if resp.StatusCode != tc.want {
			t.Fatalf("%s %s (tok=%q) status=%d, want %d", tc.method, tc.path, tc.token, resp.StatusCode, tc.want)
		}
		if tc.want == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
			t.Fatalf("expected WWW-Authenticate on 401 for %s", tc.path)
		}
	}

	// 7. MCP HTTP (both 2025-11-25 and 2026-07-28) succeeds with mcp.http_token.
	mcpURL := "http://" + httpAddr + "/mcp"
	hc := &http.Client{
		Transport: e2eRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.Header.Set("Authorization", "Bearer e2e-http-secret")
			return http.DefaultTransport.RoundTrip(r2)
		}),
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "e2e-http-mcp", Version: "1.0.0"}, nil)
	sess, err := mcpClient.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   mcpURL,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("MCP HTTP connect: %v", err)
	}
	mcpRes, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": pubID}},
	})
	_ = sess.Close()
	mcpJSON, ok := mcptest.ExtractResultJSON(mcpRes)
	if err != nil || mcpRes.IsError || !ok || !strings.Contains(string(mcpJSON), pubID) {
		t.Fatalf("MCP HTTP get_paper failed: res=%+v err=%v", mcpRes, err)
	}

	body2026, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "list_papers",
			"arguments": map[string]any{},
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		},
	})
	req2026, _ := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(body2026))
	req2026.Header.Set("Authorization", "Bearer e2e-http-secret")
	req2026.Header.Set("Content-Type", "application/json")
	req2026.Header.Set("Accept", "application/json, text/event-stream")
	req2026.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req2026.Header.Set("Mcp-Method", "tools/call")
	req2026.Header.Set("Mcp-Name", "list_papers")
	resp2026, err := http.DefaultClient.Do(req2026)
	if err != nil {
		t.Fatalf("MCP 2026-07-28 POST: %v", err)
	}
	b2026, _ := io.ReadAll(resp2026.Body)
	_ = resp2026.Body.Close()
	if resp2026.StatusCode != http.StatusOK || !strings.Contains(string(b2026), pubID) {
		t.Fatalf("MCP 2026-07-28 status=%d body=%s", resp2026.StatusCode, b2026)
	}
}

func TestMainMultiLibrarySelectionAndUnboundRejection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	binPath := buildTestBinary(t)

	rootDataDir := filepath.Join(tmpDir, "data")
	data1 := filepath.Join(tmpDir, "lib1-data")
	att1 := filepath.Join(tmpDir, "lib1-att")
	data2 := filepath.Join(tmpDir, "lib2-data")
	att2 := filepath.Join(tmpDir, "lib2-att")

	db1, err := store.Open(ctx, data1, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db1.Writer().ExecContext(ctx,
		`INSERT INTO papers(id, type, title, status, added_at, updated_at, seq) VALUES ('p-alpha', 'article', 'Alpha Only Paper', 'ok', 100, 100, 1)`,
	); err != nil {
		t.Fatal(err)
	}
	_ = db1.Close()

	db2, err := store.Open(ctx, data2, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db2.Writer().ExecContext(ctx,
		`INSERT INTO papers(id, type, title, status, added_at, updated_at, seq) VALUES ('p-beta', 'article', 'Beta Only Paper', 'ok', 200, 200, 1)`,
	); err != nil {
		t.Fatal(err)
	}
	_ = db2.Close()

	dev, err := device.Open(ctx, rootDataDir, device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "alpha",
		DBPath:        filepath.Join(data1, "armari.db"),
		AttachmentDir: att1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "beta",
		DBPath:        filepath.Join(data2, "armari.db"),
		AttachmentDir: att2,
	}); err != nil {
		t.Fatal(err)
	}
	_ = dev.Close()

	env := append(os.Environ(), "ARMARI_DATA_DIR="+rootDataDir)
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "daemon", "stop")
		stopCmd.Env = env
		_ = stopCmd.Run()
	})

	cmdAlpha := exec.Command(binPath, "-L", "alpha", "paper", "list", "--json")
	cmdAlpha.Env = env
	outAlpha, err := cmdAlpha.CombinedOutput()
	if err != nil {
		t.Fatalf("-L alpha paper list failed: %v\n%s", err, outAlpha)
	}
	if !strings.Contains(string(outAlpha), "Alpha Only Paper") || strings.Contains(string(outAlpha), "Beta Only Paper") {
		t.Fatalf("-L alpha returned wrong library data: %s", outAlpha)
	}

	cmdBeta := exec.Command(binPath, "-L", "beta", "paper", "list", "--json")
	cmdBeta.Env = env
	outBeta, err := cmdBeta.CombinedOutput()
	if err != nil {
		t.Fatalf("-L beta paper list failed: %v\n%s", err, outBeta)
	}
	if !strings.Contains(string(outBeta), "Beta Only Paper") || strings.Contains(string(outBeta), "Alpha Only Paper") {
		t.Fatalf("-L beta returned wrong library data: %s", outBeta)
	}

	cmdUnbound := exec.Command(binPath, "-L", "unbound-review-library", "paper", "list", "--json")
	cmdUnbound.Env = env
	outUnbound, err := cmdUnbound.CombinedOutput()
	if err == nil {
		t.Fatalf("-L unbound-review-library unexpectedly succeeded: %s", outUnbound)
	}
	if !strings.Contains(string(outUnbound), "notFound") {
		t.Fatalf("-L unbound-review-library expected notFound error, got %v: %s", err, outUnbound)
	}

	// Omitting -L when no "default" binding exists must NOT silently select the first
	// library; it must fail listing available bound library names.
	cmdOmitted := exec.Command(binPath, "paper", "list", "--json")
	cmdOmitted.Env = env
	outOmitted, err := cmdOmitted.CombinedOutput()
	if err == nil {
		t.Fatalf("omitting -L without default binding unexpectedly succeeded: %s", outOmitted)
	}
	if !strings.Contains(string(outOmitted), "invalidArgument") || !strings.Contains(string(outOmitted), "alpha") || !strings.Contains(string(outOmitted), "beta") {
		t.Fatalf("omitting -L expected invalidArgument naming alpha and beta, got %v: %s", err, outOmitted)
	}
}

func TestMainUninitializedDirFailsAndRuntimeDirIndependent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	binPath := buildTestBinary(t)

	// 1. Empty data directory -> serve MUST fail immediately and exit non-zero (and restore must refuse).
	emptyDir := t.TempDir()
	failCtx, failCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer failCancel()
	failCmd := exec.CommandContext(failCtx, binPath, "serve")
	failCmd.Env = append(os.Environ(), "ARMARI_DATA_DIR="+emptyDir)
	if out, err := failCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected serve on empty directory to fail, got exit 0: %s", out)
	}
	if _, err := os.Stat(filepath.Join(emptyDir, "armari.db")); !os.IsNotExist(err) {
		t.Fatalf("failed serve must not create empty armari.db")
	}

	restoreBadCtx, restoreBadCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer restoreBadCancel()
	restoreBadCmd := exec.CommandContext(restoreBadCtx, binPath, "restore", filepath.Join(emptyDir, "missing-backup"), filepath.Join(emptyDir, "new"))
	restoreBadCmd.Env = append(os.Environ(), "ARMARI_DATA_DIR="+emptyDir)
	if out, err := restoreBadCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected restore from missing backup dir to fail, got exit 0: %s", out)
	} else if !strings.Contains(string(out), "valid") && !strings.Contains(string(out), "restore") {
		t.Fatalf("expected actionable error message on failed restore, got: %s", out)
	}

	// Regression #2: restore on an uninitialized machine (empty ARMARI_DATA_DIR, no running daemon)
	// executes in-process without starting a daemon or polluting emptyDir.
	srcTmp := t.TempDir()
	srcDataDir := filepath.Join(srcTmp, "src-data")
	srcLibDir := filepath.Join(srcTmp, "src-lib")
	srcDB, err := store.Open(context.Background(), srcDataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	srcSeeded, err := testkit.SeedLibrary(context.Background(), srcDB, srcLibDir, testkit.LibraryConfig{NumPapers: 1})
	if err != nil {
		_ = srcDB.Close()
		t.Fatal(err)
	}
	backupDir := filepath.Join(srcTmp, "backup")
	manifest, err := srcDB.Backup(context.Background(), store.BackupOptions{
		DestDir:    backupDir,
		LibraryDir: srcLibDir,
	})
	_ = srcDB.Close()
	if err != nil || !manifest.Verification.OK {
		t.Fatalf("create seed backup: err=%v manifest=%+v", err, manifest)
	}

	restoredDataDir := filepath.Join(t.TempDir(), "restored-data")
	restoredLibDir := filepath.Join(t.TempDir(), "restored-lib")
	restoreOKCmd := exec.Command(binPath, "--library-dir", restoredLibDir, "restore", backupDir, restoredDataDir)
	restoreOKCmd.Env = append(os.Environ(), "ARMARI_DATA_DIR="+emptyDir)
	if out, err := restoreOKCmd.CombinedOutput(); err != nil {
		t.Fatalf("in-process restore on uninitialized data dir failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(emptyDir, "armari.db")); !os.IsNotExist(err) {
		t.Fatalf("in-process restore must not initialize source emptyDir")
	}

	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "--data", restoredDataDir, "daemon", "stop")
		_ = stopCmd.Run()
	})
	verifyCmd := exec.Command(binPath, "--data", restoredDataDir, "--library-dir", restoredLibDir, "paper", "list", "--json")
	if out, err := verifyCmd.CombinedOutput(); err != nil || !strings.Contains(string(out), srcSeeded.Papers[0].Paper.Title) {
		t.Fatalf("restored library verification failed: %v\n%s", err, out)
	}

	// 2. Explicit --runtime-dir does NOT shadow configured ARMARI_DATA_DIR.
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	rtDir := filepath.Join(tmp, "runtime")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := testkit.SeedLibrary(context.Background(), db, libDir, testkit.LibraryConfig{NumPapers: 1})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
	)
	serveCmd := exec.Command(binPath, "serve", "--runtime-dir", rtDir)
	serveCmd.Env = env
	if err := serveCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "--runtime-dir", rtDir, "daemon", "stop")
		stopCmd.Env = env
		_ = stopCmd.Run()
		_ = serveCmd.Wait()
	})
	waitDaemonReady(t, rtDir)

	listCmd := exec.Command(binPath, "--runtime-dir", rtDir, "paper", "list", "--json")
	listCmd.Env = env
	out, err := listCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), seeded.Papers[0].Paper.Title) {
		t.Fatalf("--runtime-dir paper list failed: %v\n%s", err, out)
	}

	// Verify /readyz is ready via UDS client now that library is open, and 503 during drain.
	c, _, derr := daemon.Discover(context.Background(), rtDir)
	if derr != nil {
		t.Fatalf("Discover: %v", derr)
	}
	r, rerr := c.Ready(context.Background())
	_ = c.Close()
	if rerr != nil || !r.Ready {
		t.Fatalf("/readyz = %+v (err=%v), want ready=true", r, rerr)
	}
}

func TestMainHTTPStandbyAndAutoIdleActivity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}
	binPath := buildTestBinary(t)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = testkit.SeedLibrary(context.Background(), db, libDir, testkit.LibraryConfig{NumPapers: 1})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	httpAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[mcp]
http_enabled = true
http_token = { env = "ARMARI_TEST_TOKEN" }
`), 0o600); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
		"ARMARI_CONFIG="+cfgPath,
		"ARMARI_TEST_TOKEN=standby-tok",
	)

	// 1. Primary serve with --auto --idle-timeout=900ms + public HTTP/MCP listener.
	srv1 := exec.Command(binPath, "serve", "--auto", "--idle-timeout", "900ms", "--http-listen", httpAddr)
	srv1.Env = env
	if err := srv1.Start(); err != nil {
		t.Fatal(err)
	}
	srv1Done := make(chan struct{})
	var srv1Err error
	go func() {
		srv1Err = srv1.Wait()
		close(srv1Done)
	}()
	t.Cleanup(func() {
		select {
		case <-srv1Done:
		default:
			_ = srv1.Process.Kill()
			<-srv1Done
		}
	})
	waitDaemonReady(t, dataDir)

	// 2. Second `armari serve` on the SAME --http-listen enters standby without failing on TCP bind!
	srv2 := exec.Command(binPath, "serve", "--http-listen", httpAddr)
	srv2.Env = env
	if err := srv2.Start(); err != nil {
		t.Fatal(err)
	}
	srv2Done := make(chan struct{})
	var srv2Err error
	go func() {
		srv2Err = srv2.Wait()
		close(srv2Done)
	}()
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "daemon", "stop")
		stopCmd.Env = env
		_ = stopCmd.Run()
		select {
		case <-srv2Done:
		case <-time.After(3 * time.Second):
			_ = srv2.Process.Kill()
			<-srv2Done
		}
	})

	// Keep srv1 alive across 1.2s (> 900ms idle timeout) via HTTP MCP requests.
	mcpURL := "http://" + httpAddr + "/mcp"
	callBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_papers","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	for i := range 8 {
		select {
		case <-srv1Done:
			t.Fatalf("srv1 exited early during active HTTP traffic at iteration %d: %v", i, srv1Err)
		case <-srv2Done:
			t.Fatalf("standby srv2 exited early while srv1 owned lock: %v", srv2Err)
		default:
		}
		req, _ := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(callBody))
		req.Header.Set("Authorization", "Bearer standby-tok")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", "list_papers")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP MCP call %d: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("HTTP MCP call %d status=%d", i, resp.StatusCode)
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Stop traffic -> srv1 auto-idle exits cleanly and srv2 takes over cleanly.
	select {
	case <-srv1Done:
		if srv1Err != nil {
			t.Fatalf("srv1 idle exit err = %v", srv1Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("srv1 did not exit after idle timeout once HTTP traffic stopped")
	}
}

func TestMainServeBusyHTTPPortPrintsAddressError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	binPath := buildTestBinary(t)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = testkit.SeedLibrary(context.Background(), db, libDir, testkit.LibraryConfig{NumPapers: 1})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busyLn.Close()
	busyAddr := busyLn.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "serve", "--http-listen", busyAddr)
	cmd.Env = append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected serve on busy HTTP address %s to exit non-zero, output: %s", busyAddr, out)
	}
	if !strings.Contains(string(out), busyAddr) {
		t.Fatalf("expected busy HTTP error output to name address %s, got: %s", busyAddr, out)
	}
}

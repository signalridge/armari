package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/httpapi"
	"github.com/signalridge/armari/internal/transport/mcp/mcptest"
	"github.com/signalridge/armari/internal/transport/serve"
)

func TestMainLocalHTTPAttachmentRangeServing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := testkit.SeedLibrary(ctx, db, libDir, testkit.LibraryConfig{
		NumPapers:           2,
		AttachmentsPerPaper: 1,
		PrivateEvery:        2,
	})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	pubAtt := seeded.Papers[0].Attachments[0]
	privAtt := seeded.Papers[1].Attachments[0]

	dbRead, err := store.OpenExisting(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	attRec, err := files.GetAttachment(ctx, dbRead, pubAtt.ID)
	_ = dbRead.Close()
	if err != nil {
		t.Fatal(err)
	}
	attPath, err := files.ResolvePath(*attRec, libDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attPath, []byte("%PDF-1.7\nhello-headless\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, rerr := resident.NewHost(ctx, dataDir, libDir, "1.0.0", resident.HostOptions{}); rerr == nil {
		t.Fatal("expected resident.NewHost to fail closed when required cfgMgr/secStore are missing")
	}

	libRouter := openTestLibraryRouter(t, ctx, dataDir, libDir, true)
	defer libRouter.CloseAll()

	hs, err := httpapi.NewServer(httpapi.Config{
		Registry:    libRouter.DefaultRegistry(),
		Addr:        "127.0.0.1:0",
		Token:       "range-owner-tok",
		PDFResolver: libRouter,
		CallerBuilder: func(_ *http.Request) (op.Caller, error) {
			return op.Caller{
				Transport:    op.TransportHTTP,
				Locality:     op.LocalityLocal,
				LibraryID:    "default",
				Principal:    "owner",
				Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent),
				AllowPrivate: false,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hs.Start()
	defer func() { _ = hs.Close(context.Background()) }()

	req, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/attachments/"+pubAtt.ID+"/pdf", nil)
	req.Header.Set("Authorization", "Bearer range-owner-tok")
	req.Header.Set("Range", "bytes=0-7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "%PDF-1.7" {
		t.Fatalf("attachment range status=%d body=%q", resp.StatusCode, body)
	}

	// Private paper attachment must return 404 to remote/non-private caller.
	reqPriv, _ := http.NewRequest(http.MethodGet, hs.URL()+"/api/v1/attachments/"+privAtt.ID+"/pdf", nil)
	reqPriv.Header.Set("Authorization", "Bearer range-owner-tok")
	respPriv, err := http.DefaultClient.Do(reqPriv)
	if err != nil {
		t.Fatal(err)
	}
	_ = respPriv.Body.Close()
	if respPriv.StatusCode != http.StatusNotFound {
		t.Fatalf("private attachment status=%d, want 404", respPriv.StatusCode)
	}
}

func TestBoot1OfflineSplitBrainUUIDRoutingAndOverrideBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "library")
	binPath := buildTestBinary(t)

	initCmd := exec.Command(binPath, "library", "init", "--data", dataDir, "--library-dir", libDir, "--json")
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("library init: %v\n%s", err, out)
	}

	remoteAddr := reserveLoopbackAddr(t)
	cfgPath := filepath.Join(tmp, "config.toml")
	// Even with default_network_mode = no_upstream in config.toml, freshly initialized
	// library in device.db starts offline and MUST NOT open RemoteServer on boot #1.
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[privacy]
default_network_mode = "no_upstream"
[remote]
enabled = true
listen = "`+remoteAddr+`"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify router resolves by id, name, AND unique library_uuid, while duplicate library_uuid fails closed.
	libRouter := openTestLibraryRouter(t, ctx, dataDir, libDir, true)
	defLib, err := libRouter.Resolve(ctx, "")
	if err != nil {
		libRouter.CloseAll()
		t.Fatalf("Resolve default: %v", err)
	}
	b, err := libRouter.DeviceStore().GetLibrary(ctx, defLib.ID)
	if err != nil || b.LibraryUUID == "" {
		libRouter.CloseAll()
		t.Fatalf("expected binding with non-empty library_uuid, got %+v err=%v", b, err)
	}
	byUUID, err := libRouter.Resolve(ctx, b.LibraryUUID)
	if err != nil || byUUID.ID != defLib.ID {
		libRouter.CloseAll()
		t.Fatalf("Resolve by LibraryUUID failed: err=%v resolved=%v", err, byUUID)
	}
	// Duplicate library_uuid must fail closed.
	dupDir := filepath.Join(tmp, "dup-db")
	dupAtt := filepath.Join(tmp, "dup-att")
	dupDB, err := store.Open(ctx, dupDir, store.Options{})
	if err != nil {
		libRouter.CloseAll()
		t.Fatal(err)
	}
	_ = dupDB.Close()
	if _, err := libRouter.DeviceStore().RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "dup",
		LibraryUUID:   b.LibraryUUID,
		DBPath:        filepath.Join(dupDir, "armari.db"),
		AttachmentDir: dupAtt,
	}); err != nil {
		libRouter.CloseAll()
		t.Fatal(err)
	}
	if _, err := libRouter.Resolve(ctx, b.LibraryUUID); err == nil {
		libRouter.CloseAll()
		t.Fatal("expected duplicate library_uuid to fail closed")
	}
	libRouter.CloseAll()

	// Test boot #1 split-brain + override block on fresh init directory.
	tmpBoot := t.TempDir()
	dataBoot := filepath.Join(tmpBoot, "data")
	libBoot := filepath.Join(tmpBoot, "library")
	if out, err := exec.Command(binPath, "library", "init", "--data", dataBoot, "--library-dir", libBoot).CombinedOutput(); err != nil {
		t.Fatalf("library init boot: %v\n%s", err, out)
	}
	remoteAddrBoot := reserveLoopbackAddr(t)
	cfgBoot := filepath.Join(tmpBoot, "config.toml")
	_ = os.WriteFile(cfgBoot, []byte(`
config_version = 1
[privacy]
default_network_mode = "no_upstream"
[remote]
enabled = true
listen = "`+remoteAddrBoot+`"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32"]
`), 0o600)

	reg, _ := ops.ContractRegistry()
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve.Run(serveCtx, reg, &cli.GlobalFlags{
			DataDir:    dataBoot,
			LibraryDir: libBoot,
			ConfigPath: cfgBoot,
		}, serve.Options{DrainLinger: -1})
	}()
	waitDaemonReady(t, dataBoot)

	// Boot #1 must keep RemoteServer closed because device.db has network_mode=offline.
	if conn, derr := net.DialTimeout("tcp", remoteAddrBoot, 200*time.Millisecond); derr == nil {
		_ = conn.Close()
		t.Fatalf("split-brain bug: remote socket %s opened on boot #1 for offline library", remoteAddrBoot)
	}

	dc, _, err := daemon.Discover(ctx, dataBoot)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	ownerCaller := daemon.Caller{Transport: string(op.TransportCLI), Subject: "owner"}

	// Create a PAT while library is still registered, then flip libraryNetworkMode -> no_upstream.
	patRaw, err := dc.Invoke(ctx, ownerCaller, "token.create", []byte(`{"requestId":"f1-pat","libraryId":"default","label":"f1","scopes":["armari:read"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var patOut struct {
		Plaintext string `json:"plaintext"`
	}
	if err := json.Unmarshal(patRaw, &patOut); err != nil || !strings.HasPrefix(patOut.Plaintext, device.PATPrefix) {
		t.Fatalf("unexpected f1 token.create response: %s (%v)", patRaw, err)
	}

	if _, err := dc.Invoke(ctx, ownerCaller, "privacy.set", []byte(`{"libraryNetworkMode":"no_upstream"}`)); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var readyRemote bool
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodPost, "http://"+remoteAddrBoot+"/api/v1/ops/app.get", bytes.NewReader([]byte(`{}`)))
		req.Host = "armari.example.com"
		req.Header.Set("Authorization", "Bearer "+patOut.Plaintext)
		resp, rerr := http.DefaultClient.Do(req)
		if rerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				readyRemote = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !readyRemote {
		t.Fatalf("remote server did not open after privacy.set no_upstream")
	}

	// Both ?library= and X-Armari-Library header overrides MUST be rejected on remote surface.
	for _, mod := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("X-Armari-Library", "default") },
		func(r *http.Request) { r.URL.RawQuery = "library=default" },
	} {
		req, _ := http.NewRequest(http.MethodPost, "http://"+remoteAddrBoot+"/api/v1/ops/paper.list", bytes.NewReader([]byte(`{}`)))
		req.Host = "armari.example.com"
		req.Header.Set("Authorization", "Bearer "+patOut.Plaintext)
		mod(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("remote library override status=%d, want 403", resp.StatusCode)
		}
	}

	cancelServe()
	if err := <-errCh; err != nil {
		t.Fatalf("runServe shutdown error: %v", err)
	}
}

func TestNamedBoundLibraryMissingOrSchemaMismatchFailsServeAndReadyz(t *testing.T) {
	ctx := context.Background()
	binPath := buildTestBinary(t)

	// 2a. Missing bound named library DB fails startup / /readyz.
	tmpMissing := t.TempDir()
	dataMissing := filepath.Join(tmpMissing, "data")
	attMissing := filepath.Join(tmpMissing, "att")
	if out, err := exec.Command(binPath, "library", "init", "--data", dataMissing, "-L", "research", "--library-dir", attMissing).CombinedOutput(); err != nil {
		t.Fatalf("library init -L research: %v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(dataMissing, "libraries", "research", "armari.db")); err != nil {
		t.Fatal(err)
	}
	cfgMgr1, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfgMgr1.Close() })
	sec1, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resident.NewHost(ctx, dataMissing, attMissing, "1.0.0", resident.HostOptions{
		CfgMgr:   cfgMgr1,
		SecStore: sec1,
		Headless: true,
	}); err == nil {
		t.Fatal("expected resident.NewHost to fail closed when bound named library DB is missing")
	}

	// 2b. Schema-mismatched bound named library DB fails with CodeSchemaMismatch.
	tmpBad := t.TempDir()
	dataBad := filepath.Join(tmpBad, "data")
	attBad := filepath.Join(tmpBad, "att")
	if out, err := exec.Command(binPath, "library", "init", "--data", dataBad, "-L", "research", "--library-dir", attBad).CombinedOutput(); err != nil {
		t.Fatalf("library init bad: %v\n%s", err, out)
	}
	resDB, err := store.Open(ctx, filepath.Join(dataBad, "libraries", "research"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resDB.Writer().Exec(`UPDATE meta SET value = 'corrupted-fingerprint' WHERE key = 'schema_fingerprint'`); err != nil {
		_ = resDB.Close()
		t.Fatal(err)
	}
	_ = resDB.Close()

	_, err = resident.NewHost(ctx, dataBad, attBad, "1.0.0", resident.HostOptions{
		CfgMgr:   cfgMgr1,
		SecStore: sec1,
		Headless: true,
	})
	if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeSchemaMismatch {
		t.Fatalf("expected CodeSchemaMismatch for corrupted bound named library, got: %v", err)
	}
}

func TestSystemdUnitsDoNotForceConfigOrReadOnlyLibrary(t *testing.T) {
	repoRoot := testkit.RepoRoot(t)
	for _, rel := range []string{"deploy/armari.service", "deploy/armari.user.service"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		text := string(raw)
		if strings.Contains(text, "Environment=ARMARI_CONFIG=") {
			t.Fatalf("%s must not force Environment=ARMARI_CONFIG= (causes MustExist exit 4 on fresh installs)", rel)
		}
		if rel == "deploy/armari.user.service" {
			if strings.Contains(text, "--library-dir ~/armari") && !strings.Contains(text, "%h/armari") {
				t.Fatalf("deploy/armari.user.service ProtectSystem=strict must grant ReadWritePaths for documented ~/armari")
			}
		}
	}

	if runtime.GOOS == "windows" {
		return
	}
	// Verify fresh `armari library init` + `armari serve` with no config.toml on disk works cleanly (no exit 4).
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	homeDir := filepath.Join(tmp, "home")
	binPath := buildTestBinary(t)

	initCmd := exec.Command(binPath, "library", "init", "--data", dataDir, "--library-dir", libDir)
	initCmd.Env = append(os.Environ(), "HOME="+homeDir, "XDG_CONFIG_HOME="+filepath.Join(homeDir, ".config"))
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("fresh library init: %v\n%s", err, out)
	}

	serveCmd := exec.Command(binPath, "serve", "--data", dataDir, "--runtime-dir", dataDir)
	serveCmd.Env = append(os.Environ(), "HOME="+homeDir, "XDG_CONFIG_HOME="+filepath.Join(homeDir, ".config"))
	if err := serveCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "daemon", "stop", "--runtime-dir", dataDir)
		stopCmd.Env = serveCmd.Env
		_ = stopCmd.Run()
		_ = serveCmd.Wait()
	})
	waitDaemonReady(t, dataDir)
}

func TestMainStdioMCPLiveConfigReloadAndLibraryPrivatePolicy(t *testing.T) {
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
	seeded, err := testkit.SeedLibrary(context.Background(), db, libDir, testkit.LibraryConfig{
		NumPapers:    2,
		PrivateEvery: 2,
	})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	privID := seeded.Papers[1].Paper.ID

	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n[mcp.tools]\nget_paper = true\nlist_papers = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
		"ARMARI_CONFIG="+cfgPath,
	)
	serveCmd := exec.Command(binPath, "serve")
	serveCmd.Env = env
	if err := serveCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "daemon", "stop")
		stopCmd.Env = env
		_ = stopCmd.Run()
		_ = serveCmd.Wait()
	})
	waitDaemonReady(t, dataDir)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Default library policy: private paper hidden (notFound).
	c1 := mcp.NewClient(&mcp.Implementation{Name: "stdio-no-priv", Version: "1.0.0"}, nil)
	cmd1 := exec.Command(binPath, "mcp")
	cmd1.Env = env
	s1, err := c1.Connect(ctx, &mcp.CommandTransport{Command: cmd1}, nil)
	if err != nil {
		t.Fatalf("connect stdio 1: %v", err)
	}
	rNoPriv, err := s1.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": privID}},
	})
	if e, ok := mcptest.ExtractError(rNoPriv, err); !ok || e.Code != "notFound" {
		t.Fatalf("expected notFound under the default library policy, got %+v %v", e, err)
	}
	_ = s1.Close()

	// 2. After the owner opens private visibility for this library through the
	// per-library policy op: private paper returned AND live config.toml change
	// disables get_paper mid-session.
	dc, _, err := daemon.Discover(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	ownerCaller := daemon.Caller{Transport: string(op.TransportCLI), Subject: "owner"}
	if _, err := dc.Invoke(ctx, ownerCaller, "mcp-policy.set", []byte(`{"privateVisible":true}`)); err != nil {
		t.Fatalf("mcp-policy.set privateVisible: %v", err)
	}
	c2 := mcp.NewClient(&mcp.Implementation{Name: "stdio-with-priv", Version: "1.0.0"}, nil)
	cmd2 := exec.Command(binPath, "mcp")
	cmd2.Env = env
	s2, err := c2.Connect(ctx, &mcp.CommandTransport{Command: cmd2}, nil)
	if err != nil {
		t.Fatalf("connect stdio 2: %v", err)
	}
	defer s2.Close()

	rPriv, err := s2.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": privID}},
	})
	privJSON, ok := mcptest.ExtractResultJSON(rPriv)
	if err != nil || rPriv.IsError || !ok || !strings.Contains(string(privJSON), privID) {
		t.Fatalf("expected private paper with the library policy open, got res=%+v err=%v", rPriv, err)
	}

	// Flip get_paper = false in config.toml while session s2 remains connected.
	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n[mcp.tools]\nget_paper = false\nlist_papers = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	var toolDisabled bool
	for time.Now().Before(deadline) {
		listed, lerr := s2.ListTools(ctx, nil)
		if lerr != nil {
			t.Fatalf("ListTools during reload: %v", lerr)
		}
		hasGet := false
		for _, tl := range listed.Tools {
			if tl.Name == "get_paper" {
				hasGet = true
			}
		}
		if !hasGet {
			toolDisabled = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !toolDisabled {
		t.Fatal("expected live config.toml edit to hide get_paper in connected stdio MCP session")
	}

	rDis, errDis := s2.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": privID}},
	})
	if e, ok := mcptest.ExtractError(rDis, errDis); !ok || e.Code != "policyDenied" {
		t.Fatalf("expected policyDenied after disabling get_paper, got %+v %v", e, errDis)
	}
}

func TestMainSlowInFlightOpSurvivesSIGTERMExceedingDrainLinger(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket daemon test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := testkit.SeedLibrary(ctx, db, libDir, testkit.LibraryConfig{NumPapers: 1})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	libRouter := openTestLibraryRouter(t, ctx, dataDir, libDir, false)
	defer libRouter.CloseAll()

	started := make(chan struct{})
	release := make(chan struct{})
	const drainLinger = 40 * time.Millisecond

	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:  dataDir,
		Version:     "1.0.0",
		Role:        daemon.RoleServe,
		DrainLinger: drainLinger,
		ReadyCheck:  libRouter.Ready,
		OnDrain: func(context.Context) error {
			// Matches runServe: HTTP shuts down here, NOT libRouter.CloseAll(), so
			// in-flight ops exceeding DrainLinger still have live SQLite handles.
			return nil
		},
		Invoker: daemon.InvokerFunc(func(invCtx context.Context, _ daemon.Caller, name string, _ []byte) ([]byte, error) {
			if name == "test.slow_db" {
				close(started)
				<-release
				target, rerr := libRouter.Resolve(invCtx, "")
				if rerr != nil {
					return nil, rerr
				}
				var count int
				if qerr := target.DB.Reader().QueryRowContext(invCtx, `SELECT COUNT(*) FROM papers`).Scan(&count); qerr != nil {
					return nil, qerr
				}
				return json.Marshal(map[string]int{"count": count})
			}
			return nil, fmt.Errorf("unexpected op %s", name)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}

	client, err := daemon.EnsureRunning(ctx, daemon.ClientOptions{RuntimeDir: dataDir, Version: "1.0.0"})
	if err != nil {
		_ = srv.Stop(ctx)
		t.Fatal(err)
	}
	defer client.Close()

	opErrCh := make(chan error, 1)
	opOutCh := make(chan []byte, 1)
	go func() {
		out, ierr := client.Invoke(ctx, daemon.Caller{Transport: "cli"}, "test.slow_db", []byte(`{}`))
		opOutCh <- out
		opErrCh <- ierr
	}()

	<-started

	// Trigger drain while op is in-flight, wait 3x DrainLinger before letting it hit SQLite.
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- srv.Stop(context.Background())
	}()

	time.Sleep(drainLinger * 3)
	close(release)

	if ierr := <-opErrCh; ierr != nil {
		t.Fatalf("slow in-flight op failed after DrainLinger elapsed: %v (seeded=%s)", ierr, seeded.Papers[0].Paper.ID)
	}
	if out := <-opOutCh; !strings.Contains(string(out), `"count":1`) {
		t.Fatalf("unexpected slow op output: %s", out)
	}
	if serr := <-stopDone; serr != nil {
		t.Fatalf("daemon Stop error: %v", serr)
	}
}

func TestMainStdioMCPRecoversAfterAutoIdleExit(t *testing.T) {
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
	seeded, err := testkit.SeedLibrary(context.Background(), db, libDir, testkit.LibraryConfig{NumPapers: 1})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
	)

	// Start an auto daemon with a very short idle timeout first.
	srv1 := exec.Command(binPath, "serve", "--auto", "--idle-timeout", "500ms")
	srv1.Env = env
	if err := srv1.Start(); err != nil {
		t.Fatal(err)
	}
	srv1Done := make(chan error, 1)
	go func() { srv1Done <- srv1.Wait() }()
	waitDaemonReady(t, dataDir)

	rt1, err := daemon.ReadRuntime(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		stopCmd := exec.Command(binPath, "daemon", "stop")
		stopCmd.Env = env
		_ = stopCmd.Run()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "stdio-idle-recovery", Version: "1.0.0"}, nil)
	mcpCmd := exec.Command(binPath, "mcp")
	mcpCmd.Env = env
	sess, err := mcpClient.Connect(ctx, &mcp.CommandTransport{Command: mcpCmd}, nil)
	if err != nil {
		t.Fatalf("connect stdio mcp: %v", err)
	}
	defer sess.Close()

	// 1. Call tool on initial auto-started daemon.
	res1, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[0].Paper.ID}},
	})
	if err != nil || res1.IsError {
		t.Fatalf("first stdio CallTool failed: res=%+v err=%v", res1, err)
	}

	// 2. Wait for the first auto daemon to idle out completely.
	select {
	case werr := <-srv1Done:
		if werr != nil {
			t.Fatalf("srv1 idle exit failed: %v", werr)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("srv1 did not exit after idle timeout")
	}

	// Wait until Discover confirms srv1 is gone before sending next MCP requests.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c, _, derr := daemon.Discover(ctx, dataDir)
		if errors.Is(derr, daemon.ErrNotRunning) {
			break
		}
		if c != nil {
			_ = c.Close()
		}
		time.Sleep(30 * time.Millisecond)
	}

	// 3. Same stdio MCP session executes ListTools and CallTool; EnsureRunning brings daemon back!
	listed, err := sess.ListTools(ctx, nil)
	if err != nil || len(listed.Tools) == 0 {
		t.Fatalf("ListTools after daemon idle exit failed: listed=%+v err=%v", listed, err)
	}
	res2, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[0].Paper.ID}},
	})
	res2JSON, ok := mcptest.ExtractResultJSON(res2)
	if err != nil || res2.IsError || !ok || !strings.Contains(string(res2JSON), seeded.Papers[0].Paper.Title) {
		t.Fatalf("CallTool after daemon idle exit failed: res=%+v err=%v", res2, err)
	}

	rt2, err := daemon.ReadRuntime(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if rt2.PID == rt1.PID {
		t.Fatalf("expected stdio MCP to auto-start a fresh daemon PID after idle exit (still PID %d)", rt2.PID)
	}
}

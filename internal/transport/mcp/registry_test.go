package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/httpapi"
	"github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/mcp/mcptest"
)

type mcpWriteIn struct {
	op.WriteMeta
	Label string `json:"label"`
}

type mcpWriteOut struct {
	OK    bool   `json:"ok"`
	Label string `json:"label"`
}

func setupRegistryForMCPTests(t *testing.T) (*op.Registry, *testkit.SeededLibrary) {
	t.Helper()
	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{
			Papers:     seeded.Library,
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if err := op.Register(reg, op.Spec{
		Name:        "synthetic.write",
		Description: "Create a synthetic write (write tool).",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "synthetic_write",
		Effect:  op.EffectWrite,
	}, func(_ context.Context, _ op.Caller, in mcpWriteIn) (mcpWriteOut, error) {
		return mcpWriteOut{OK: true, Label: in.Label}, nil
	}); err != nil {
		t.Fatalf("register synthetic.write: %v", err)
	}
	if err := op.Register(reg, op.Spec{
		Name:        "paper.sync",
		Description: "Sync paper (network tool).",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "sync_paper",
		Effect:  op.EffectNetwork,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"synced": true}, nil
	}); err != nil {
		t.Fatalf("register paper.sync: %v", err)
	}
	return reg, seeded
}

func TestMCPToolDefaultsAndConfigIntegration(t *testing.T) {
	reg, _ := setupRegistryForMCPTests(t)
	defaults := mcpserver.MCPToolDefaults(reg)

	if !defaults["get_paper"] || !defaults["list_papers"] {
		t.Fatalf("read tools must default to true, got %+v", defaults)
	}
	if defaults["synthetic_write"] {
		t.Fatalf("write tool synthetic_write must default to false, got %+v", defaults)
	}
	if defaults["sync_paper"] {
		t.Fatalf("network tool sync_paper must default to false, got %+v", defaults)
	}

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := config.Open(config.Options{
		ConfigPath:      cfgPath,
		MCPToolDefaults: defaults,
	})
	if err != nil {
		t.Fatalf("config.Open with MCPToolDefaults: %v", err)
	}
	defer mgr.Close()

	tools := mgr.Snapshot().Config.MCP.Tools
	if !tools["get_paper"] || tools["synthetic_write"] || tools["sync_paper"] {
		t.Fatalf("unexpected merged config MCP.Tools: %+v", tools)
	}
}

func TestMCPRegistryServerToolsListToggleAndErrors(t *testing.T) {
	reg, seeded := setupRegistryForMCPTests(t)
	ctx := context.Background()

	var mu sync.Mutex
	toggles := mcpserver.MCPToolDefaults(reg)

	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{
		ToolToggles: func() map[string]bool {
			mu.Lock()
			defer mu.Unlock()
			cp := make(map[string]bool, len(toggles))
			for k, v := range toggles {
				cp[k] = v
			}
			return cp
		},
	})
	if err != nil {
		t.Fatalf("NewRegistryServer: %v", err)
	}

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- rs.MCP().Run(ctx, srvTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() {
		_ = session.Close()
		<-srvErrCh
	}()

	// 1. Default tools/list exposes read tools only (get_paper, list_papers), hiding write/network tools.
	list1, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names1 []string
	for _, tl := range list1.Tools {
		names1 = append(names1, tl.Name)
	}
	if !slices.Contains(names1, "get_paper") || !slices.Contains(names1, "list_papers") {
		t.Fatalf("expected read tools in tools/list, got %v", names1)
	}
	if slices.Contains(names1, "synthetic_write") || slices.Contains(names1, "sync_paper") {
		t.Fatalf("write/network tools must be hidden by default, got %v", names1)
	}

	// Calling disabled write tool is rejected.
	resDis, errDis := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "synthetic_write",
		Arguments: map[string]any{"label": "hi"},
	})
	errObj, hasErr := mcptest.ExtractError(resDis, errDis)
	if !hasErr || errObj.Code != errs.CodePolicyDenied {
		t.Fatalf("expected policyDenied calling disabled tool, got res=%+v err=%v extracted=%+v", resDis, errDis, errObj)
	}

	// 2. Live toggle: enable synthetic_write, disable get_paper.
	mu.Lock()
	toggles["synthetic_write"] = true
	toggles["get_paper"] = false
	mu.Unlock()

	list2, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools 2: %v", err)
	}
	var names2 []string
	for _, tl := range list2.Tools {
		names2 = append(names2, tl.Name)
	}
	if !slices.Contains(names2, "synthetic_write") || slices.Contains(names2, "get_paper") {
		t.Fatalf("unexpected tools after toggle: %v", names2)
	}

	// Now synthetic_write succeeds and disabled get_paper fails.
	resWrite, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "synthetic_write",
		Arguments: map[string]any{"label": "test"},
	})
	if err != nil || resWrite.IsError {
		t.Fatalf("enabled synthetic_write failed: res=%+v err=%v", resWrite, err)
	}
	resGetDis, errGetDis := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[0].Paper.ID}},
	})
	if e, ok := mcptest.ExtractError(resGetDis, errGetDis); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("expected policyDenied for disabled get_paper, got %+v %v", e, errGetDis)
	}

	// Re-enable get_paper and test notFound on private paper (AllowPrivate=false by default).
	mu.Lock()
	toggles["get_paper"] = true
	mu.Unlock()

	resPriv, errPriv := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[1].Paper.ID}},
	})
	if e, ok := mcptest.ExtractError(resPriv, errPriv); !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("expected notFound for private paper, got %+v (res=%+v, err=%v)", e, resPriv, errPriv)
	}

	// Public paper succeeds with camelCase JSON.
	resPub, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[0].Paper.ID}},
	})
	if err != nil || resPub.IsError {
		t.Fatalf("public get_paper failed: res=%+v err=%v", resPub, err)
	}
	rawJSON, ok := mcptest.ExtractResultJSON(resPub)
	if !ok || !strings.Contains(string(rawJSON), seeded.Papers[0].Paper.ID) {
		t.Fatalf("unexpected get_paper result: structured=%+v content=%+v", resPub.StructuredContent, resPub.Content)
	}
}

func TestMCPStdioThinClientForwardsToDaemon(t *testing.T) {
	reg, seeded := setupRegistryForMCPTests(t)
	rtDir := t.TempDir()

	var togglesMu sync.Mutex
	liveToggles := mcpserver.MCPToolDefaults(reg)

	// Resident daemon hosts the op.Registry and live MCP toggles; stdio MCP never opens SQLite or config.toml directly.
	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          rtDir,
		Version:             "1.0.0",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		MCPTools: func(context.Context, string) (map[string]bool, error) {
			togglesMu.Lock()
			defer togglesMu.Unlock()
			cp := make(map[string]bool, len(liveToggles))
			for k, v := range liveToggles {
				cp[k] = v
			}
			return cp, nil
		},
		Invoker: daemon.InvokerFunc(func(ctx context.Context, dc daemon.Caller, name string, input []byte) ([]byte, error) {
			res, err := reg.Invoke(ctx, op.Caller{
				Transport:    op.Transport(dc.Transport),
				Locality:     op.LocalityLocal,
				LibraryID:    dc.LibraryID,
				Principal:    dc.Subject,
				ClientID:     dc.ClientID,
				Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
				Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true},
				AllowPrivate: true, // stands in for a library whose device.db policy shows private items
			}, name, input)
			if err != nil {
				return nil, err
			}
			return res.JSON, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdioDone := make(chan error, 1)
	go func() {
		contractReg, cerr := ops.ContractRegistry()
		if cerr != nil {
			stdioDone <- cerr
			return
		}
		// Include the test write op contract alongside production ops, matching how compiled binaries share specs.
		if err := op.Register(contractReg, op.Spec{
			Name: "synthetic.write",
			Surfaces: op.Surfaces{
				CLI:     op.On(),
				MCP:     op.LocalOnly(),
				Desktop: op.On(),
				HTTP:    op.On(),
			},
			MCPTool: "synthetic_write",
			Effect:  op.EffectWrite,
		}, func(_ context.Context, _ op.Caller, _ mcpWriteIn) (mcpWriteOut, error) {
			return mcpWriteOut{}, nil
		}); err != nil {
			stdioDone <- err
			return
		}
		stdioDone <- mcpserver.RunRegistryStdio(ctx, contractReg, mcpserver.StdioOptions{
			RuntimeDir: rtDir,
			Version:    "1.0.0",
			Transport:  srvTransport,
		})
	}()

	connectCtx, connectCancel := context.WithTimeout(ctx, 30*time.Second)
	defer connectCancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(connectCtx, cliTransport, nil)
	if err != nil {
		select {
		case serr := <-stdioDone:
			t.Fatalf("client.Connect: %v (RunRegistryStdio returned: %v)", err, serr)
		default:
			t.Fatalf("client.Connect: %v", err)
		}
	}

	// Private paper is visible when the daemon's library policy shows private items.
	resPriv, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[1].Paper.ID}},
	})
	if err != nil || resPriv.IsError {
		t.Fatalf("stdio forwarded private get_paper failed: res=%+v err=%v", resPriv, err)
	}

	// Toggle change on daemon is observed live on the very next tools/list without reconnecting.
	togglesMu.Lock()
	liveToggles["synthetic_write"] = true
	togglesMu.Unlock()

	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var toolNames []string
	for _, tl := range listed.Tools {
		toolNames = append(toolNames, tl.Name)
	}
	if !slices.Contains(toolNames, "synthetic_write") {
		t.Fatalf("expected live daemon toggle change to expose synthetic_write, got %v", toolNames)
	}

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[0].Paper.ID}},
	})
	if err != nil || res.IsError {
		t.Fatalf("stdio forwarded get_paper failed: res=%+v err=%v", res, err)
	}
	rawStdio, ok := mcptest.ExtractResultJSON(res)
	if !ok || !strings.Contains(string(rawStdio), seeded.Papers[0].Paper.Title) {
		t.Fatalf("unexpected stdio get_paper result: structured=%+v content=%+v", res.StructuredContent, res.Content)
	}

	_ = session.Close()
	cancel()
	select {
	case <-stdioDone:
	case <-time.After(2 * time.Second):
		t.Fatal("RunRegistryStdio did not exit on cancel")
	}
}

func TestMCPRegistryHTTPStatelessBothProtocolVersions(t *testing.T) {
	reg, seeded := setupRegistryForMCPTests(t)
	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{})
	if err != nil {
		t.Fatal(err)
	}

	hs, err := httpapi.NewServer(httpapi.Config{
		Registry:       reg,
		Addr:           "127.0.0.1:0",
		MCPToken:       "mcp-http-secret",
		AllowedOrigins: []string{"http://localhost:5173"},
		MCPHandler:     mcpserver.NewRegistryHTTPHandler(rs, nil, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	hs.Start()
	t.Cleanup(func() { _ = hs.Close(context.Background()) })

	endpoint := hs.URL() + "/mcp"

	// 1. Unauthorized without token -> 401.
	resp401, err := http.Post(endpoint, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp401.Body.Close()
	if resp401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp401.StatusCode)
	}

	// 2. Protocol 2025-11-25 via StreamableClientTransport (with initialize).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.Header.Set("Authorization", "Bearer mcp-http-secret")
			return http.DefaultTransport.RoundTrip(r2)
		}),
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "http-2025", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("StreamableClientTransport connect: %v", err)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_paper",
		Arguments: map[string]any{"selector": map[string]any{"id": seeded.Papers[0].Paper.ID}},
	})
	_ = session.Close()
	if err != nil || res.IsError {
		t.Fatalf("2025-11-25 HTTP MCP call failed: res=%+v err=%v", res, err)
	}

	// 3. Protocol 2026-07-28 direct stateless call WITHOUT prior initialize handshake.
	bodyBytes, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "list_papers",
			"arguments": map[string]any{"page": map[string]any{"limit": 2}},
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		},
	})
	req2026, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	req2026.Header.Set("Authorization", "Bearer mcp-http-secret")
	req2026.Header.Set("Content-Type", "application/json")
	req2026.Header.Set("Accept", "application/json, text/event-stream")
	req2026.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req2026.Header.Set("Mcp-Method", "tools/call")
	req2026.Header.Set("Mcp-Name", "list_papers")
	resp2026, err := http.DefaultClient.Do(req2026)
	if err != nil {
		t.Fatalf("2026-07-28 direct POST: %v", err)
	}
	defer resp2026.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp2026.Body)
	if resp2026.StatusCode != http.StatusOK || !strings.Contains(buf.String(), seeded.Papers[0].Paper.ID) {
		t.Fatalf("2026-07-28 stateless tools/call failed: status=%d body=%s", resp2026.StatusCode, buf.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMCPRegistryServerInfoAndInstructionsIncludeLicenseAndSourceURL(t *testing.T) {
	reg, _ := setupRegistryForMCPTests(t)
	ctx := context.Background()

	const forkSource = "https://fork.example.org/armari"
	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{
		ServerVersion: "1.2.3",
		SourceURL:     forkSource,
	})
	if err != nil {
		t.Fatalf("NewRegistryServer: %v", err)
	}

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- rs.MCP().Run(ctx, srvTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "info-test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() {
		_ = session.Close()
		<-srvErrCh
	}()

	initRes := session.InitializeResult()
	if initRes == nil || initRes.ServerInfo == nil {
		t.Fatalf("missing InitializeResult ServerInfo: %+v", initRes)
	}
	if initRes.ServerInfo.WebsiteURL != forkSource {
		t.Fatalf("ServerInfo.WebsiteURL = %q, want %q", initRes.ServerInfo.WebsiteURL, forkSource)
	}
	if !strings.Contains(initRes.ServerInfo.Description, "AGPL-3.0-or-later") || !strings.Contains(initRes.ServerInfo.Description, forkSource) {
		t.Fatalf("ServerInfo.Description = %q, want license and source URL", initRes.ServerInfo.Description)
	}
	if !strings.Contains(initRes.Instructions, "AGPL-3.0-or-later") || !strings.Contains(initRes.Instructions, forkSource) {
		t.Fatalf("Instructions = %q, want license and source URL", initRes.Instructions)
	}
}

func TestMCPStdioLogHonorsConfigLoggingSettings(t *testing.T) {
	reg, _ := setupRegistryForMCPTests(t)
	rtDir := t.TempDir()
	dataDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n[logging]\nlevel = \"debug\"\nformat = \"json\"\ninclude_content = false\nmax_size_mb = 5\nmax_files = 2\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          rtDir,
		Version:             "1.0.0",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker:             daemon.InvokerFunc(func(context.Context, daemon.Caller, string, []byte) ([]byte, error) { return []byte(`{}`), nil }),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdioDone := make(chan error, 1)
	go func() {
		stdioDone <- mcpserver.RunRegistryStdio(ctx, reg, mcpserver.StdioOptions{
			DataDir:    dataDir,
			RuntimeDir: rtDir,
			ConfigPath: cfgPath,
			Version:    "1.0.0",
			Transport:  srvTransport,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "log-cfg-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// Call a missing tool to make MCP server log/handle and flush, then close cleanly.
	_, _ = session.ListTools(ctx, nil)
	_ = session.Close()
	cancel()
	<-stdioDone

	logFile := filepath.Join(dataDir, "logs", "mcp.log")
	if _, err := os.Stat(logFile); err == nil {
		if runtime.GOOS != "windows" {
			info, _ := os.Stat(logFile)
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("mcp.log perm = %04o, want 0600", info.Mode().Perm())
			}
		}
		raw, _ := os.ReadFile(logFile)
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] != '{' {
			t.Fatalf("expected JSON log line from [logging] format=json, got: %s", string(raw))
		}
	}
}

func TestMCPToolAnnotationsDestructiveHint(t *testing.T) {
	reg, _ := setupRegistryForMCPTests(t)
	ctx := context.Background()

	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{
		ServerVersion: "1.2.3",
		Tools: map[string]bool{
			"search_papers":       true,
			"synthetic_write":     true,
			"delete_subscription": true,
		},
	})
	if err != nil {
		t.Fatalf("NewRegistryServer: %v", err)
	}

	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- rs.MCP().Run(ctx, srvTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "hint-test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() {
		_ = session.Close()
		<-srvErrCh
	}()

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	byName := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		byName[tool.Name] = tool
	}

	delTool, ok := byName["delete_subscription"]
	if !ok {
		t.Fatalf("expected delete_subscription tool in MCP ListTools")
	}
	if delTool.Annotations == nil || delTool.Annotations.DestructiveHint == nil || !*delTool.Annotations.DestructiveHint {
		t.Fatalf("delete_subscription DestructiveHint = %+v, want true", delTool.Annotations)
	}

	writeTool, ok := byName["synthetic_write"]
	if !ok {
		t.Fatalf("expected synthetic_write tool in MCP ListTools")
	}
	if writeTool.Annotations == nil || writeTool.Annotations.DestructiveHint == nil || *writeTool.Annotations.DestructiveHint {
		t.Fatalf("synthetic_write DestructiveHint = %+v, want explicit false", writeTool.Annotations)
	}

	searchTool, ok := byName["search_papers"]
	if !ok {
		t.Fatalf("expected search_papers tool in MCP ListTools")
	}
	if searchTool.Annotations == nil || searchTool.Annotations.DestructiveHint == nil || *searchTool.Annotations.DestructiveHint {
		t.Fatalf("search_papers DestructiveHint = %+v, want explicit false", searchTool.Annotations)
	}
}

func TestMCPTextOnlyClientAndOutputSchemaPairing(t *testing.T) {
	reg, seeded := setupRegistryForMCPTests(t)
	type passageOut struct {
		Items      []string `json:"items"`
		NextCursor string   `json:"nextCursor,omitzero"`
	}
	type passageIn struct {
		MaxTokens int       `json:"maxTokens,omitzero"`
		Budget    op.Budget `json:"budget,omitzero"`
	}
	if err := op.Register(reg, op.Spec{
		Name:        "passage.textonly",
		Description: "Return passages without outputSchema.",
		Surfaces:    op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
		MCPTool:     "text_only_passages",
		Effect:      op.EffectRead,
	}, func(_ context.Context, _ op.Caller, _ passageIn) (passageOut, error) {
		return passageOut{Items: []string{"alpha passage", "beta passage"}, NextCursor: "next-1"}, nil
	}); err != nil {
		t.Fatalf("register passage.textonly: %v", err)
	}
	if entry, ok := reg.Get("passage.textonly"); !ok {
		t.Fatal("missing passage.textonly in registry")
	} else {
		entry.SetOutputSchemaForTest(nil)
	}

	ctx := context.Background()
	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{})
	if err != nil {
		t.Fatalf("NewRegistryServer: %v", err)
	}
	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- rs.MCP().Run(ctx, srvTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "text-only-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() {
		_ = session.Close()
		<-srvErrCh
	}()

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	byName := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tl := range toolsRes.Tools {
		byName[tl.Name] = tl
	}
	if byName["get_paper"].OutputSchema == nil {
		t.Fatalf("expected get_paper to declare OutputSchema")
	}
	if byName["text_only_passages"].OutputSchema != nil {
		t.Fatalf("expected text_only_passages OutputSchema == nil, got %+v", byName["text_only_passages"].OutputSchema)
	}

	// Text-only client view: ignores StructuredContent and reads ONLY Content[0].Text.
	readTextOnlyJSON := func(toolName string, args map[string]any) (*mcp.CallToolResult, map[string]any) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s failed: res=%+v err=%v", toolName, res, err)
		}
		if len(res.Content) != 1 {
			t.Fatalf("%s expected 1 Content block, got %d", toolName, len(res.Content))
		}
		tc, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s expected *mcp.TextContent, got %T", toolName, res.Content[0])
		}
		var parsed map[string]any
		if uerr := json.Unmarshal([]byte(tc.Text), &parsed); uerr != nil {
			t.Fatalf("%s Content[0].Text is not valid JSON (%v): %q", toolName, uerr, tc.Text)
		}
		return res, parsed
	}

	// 1. Tool WITH outputSchema: full JSON in Content[0].Text AND matching StructuredContent.
	paperRes, paperTextObj := readTextOnlyJSON("get_paper", map[string]any{
		"selector": map[string]any{"id": seeded.Papers[0].Paper.ID},
	})
	if paperTextObj["title"] != seeded.Papers[0].Paper.Title {
		t.Fatalf("text-only client view lost title from get_paper Content[0].Text: %+v", paperTextObj)
	}
	if paperRes.StructuredContent == nil {
		t.Fatalf("expected StructuredContent for get_paper with OutputSchema")
	}
	scBytes, err := json.Marshal(paperRes.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	if !strings.Contains(string(scBytes), seeded.Papers[0].Paper.Title) {
		t.Fatalf("StructuredContent missing title: %s", scBytes)
	}

	// 2. Tool WITHOUT outputSchema: full JSON in Content[0].Text and StructuredContent MUST be nil.
	txtRes, txtObj := readTextOnlyJSON("text_only_passages", map[string]any{})
	if txtRes.StructuredContent != nil {
		t.Fatalf("expected StructuredContent == nil when tool has no OutputSchema, got %+v", txtRes.StructuredContent)
	}
	items, ok := txtObj["items"].([]any)
	if !ok || len(items) != 2 || items[0] != "alpha passage" {
		t.Fatalf("text-only client view lost items from Content[0].Text: %+v", txtObj)
	}
}

func TestMCPBudgetAccountsForSentContentAndStructuredPayload(t *testing.T) {
	reg, _ := setupRegistryForMCPTests(t)
	type passageOut struct {
		Items      []string `json:"items"`
		NextCursor string   `json:"nextCursor,omitzero"`
	}
	type passageIn struct {
		MaxTokens int       `json:"maxTokens,omitzero"`
		Budget    op.Budget `json:"budget,omitzero"`
		Page      op.Page   `json:"page,omitzero"`
	}

	var seenDualMaxTokens []int
	registerPassageOp := func(opName, mcpName string, withOutputSchema bool, seen *[]int) {
		if err := op.Register(reg, op.Spec{
			Name:        opName,
			Description: "Return budgeted passages.",
			Surfaces:    op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
			MCPTool:     mcpName,
			Effect:      op.EffectRead,
		}, func(_ context.Context, _ op.Caller, in passageIn) (passageOut, error) {
			if seen != nil && in.MaxTokens > 0 {
				*seen = append(*seen, in.MaxTokens)
			}
			// Include quotes in strings so JSON string escaping inside TextContent is exercised.
			all := make([]string, 20)
			for i := range all {
				all[i] = fmt.Sprintf(`passage #%02d "quoted" %s`, i, strings.Repeat("token ", 20))
			}
			start := 0
			if in.Page.Cursor == "cur-1" {
				start = 1
			}
			window := all[start:]
			if in.MaxTokens > 0 {
				// 50 tokens per passage.
				maxItems := max(1, in.MaxTokens/50)
				if maxItems < len(window) {
					window = window[:maxItems]
				}
			}
			if in.Budget.MaxBytes > 0 {
				packed, _, truncated, err := op.PackWithinBudget(window, in.Budget.MaxBytes, func(prefix []string, trunc bool) (any, error) {
					out := passageOut{Items: prefix}
					if trunc {
						out.NextCursor = "cur-1"
					}
					return out, nil
				})
				if err != nil {
					return passageOut{}, err
				}
				out := passageOut{Items: packed}
				if truncated {
					out.NextCursor = "cur-1"
				}
				return out, nil
			}
			return passageOut{Items: window}, nil
		}); err != nil {
			t.Fatalf("register %s: %v", opName, err)
		}
		if !withOutputSchema {
			entry, ok := reg.Get(opName)
			if !ok {
				t.Fatalf("missing %s", opName)
			}
			entry.SetOutputSchemaForTest(nil)
		}
	}

	var seenTextOnlyMaxTokens []int
	registerPassageOp("passage.budget", "budgeted_passages", true, &seenDualMaxTokens)
	registerPassageOp("passage.textbudget", "text_only_budgeted", false, &seenTextOnlyMaxTokens)

	ctx := context.Background()
	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{})
	if err != nil {
		t.Fatalf("NewRegistryServer: %v", err)
	}
	srvTransport, cliTransport := mcp.NewInMemoryTransports()
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- rs.MCP().Run(ctx, srvTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "budget-test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, cliTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() {
		_ = session.Close()
		<-srvErrCh
	}()

	measureWireNoMeta := func(res *mcp.CallToolResult) int {
		t.Helper()
		cp := *res
		cp.Meta = nil
		b, err := json.Marshal(&cp)
		if err != nil {
			t.Fatalf("marshal CallToolResult: %v", err)
		}
		return len(b)
	}

	// 1. Dual output (TextContent + StructuredContent) strictly respects budget.maxBytes on the combined wire payload.
	const maxBytes = 2500
	resDual, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "budgeted_passages",
		Arguments: map[string]any{
			"maxTokens": 400,
			"budget":    map[string]any{"maxBytes": maxBytes},
		},
	})
	if err != nil || resDual.IsError {
		t.Fatalf("budgeted_passages failed: res=%+v err=%v", resDual, err)
	}
	if resDual.StructuredContent == nil {
		t.Fatalf("expected non-nil StructuredContent when OutputSchema is declared")
	}
	tcDual, ok := resDual.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tcDual.Text, `"passage #00`) {
		t.Fatalf("expected full JSON in TextContent, got %+v", resDual.Content)
	}
	if dualWire := measureWireNoMeta(resDual); dualWire > maxBytes {
		t.Fatalf("dual CallToolResult wire size %d bytes exceeded budget.maxBytes %d", dualWire, maxBytes)
	}
	if len(seenDualMaxTokens) == 0 || seenDualMaxTokens[0] != 200 {
		t.Fatalf("dual output should halve maxTokens (400 -> 200) when budget.maxBytes is set, op saw %v", seenDualMaxTokens)
	}

	// 1b. Dual output WITHOUT budget.maxBytes MUST preserve full requested maxTokens (400 -> 400).
	seenDualMaxTokens = nil
	resDualNoBudget, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "budgeted_passages",
		Arguments: map[string]any{
			"maxTokens": 400,
		},
	})
	if err != nil || resDualNoBudget.IsError {
		t.Fatalf("budgeted_passages without budget failed: res=%+v err=%v", resDualNoBudget, err)
	}
	if len(seenDualMaxTokens) == 0 || seenDualMaxTokens[0] != 400 {
		t.Fatalf("dual output without budget.maxBytes should preserve maxTokens (400), op saw %v", seenDualMaxTokens)
	}

	// 2. Text-only output (no OutputSchema) omits StructuredContent, preserves full maxTokens, and packs ~2x items.
	resTextOnly, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "text_only_budgeted",
		Arguments: map[string]any{
			"maxTokens": 400,
			"budget":    map[string]any{"maxBytes": maxBytes},
		},
	})
	if err != nil || resTextOnly.IsError {
		t.Fatalf("text_only_budgeted failed: res=%+v err=%v", resTextOnly, err)
	}
	if resTextOnly.StructuredContent != nil {
		t.Fatalf("expected nil StructuredContent when no OutputSchema, got %+v", resTextOnly.StructuredContent)
	}
	if textWire := measureWireNoMeta(resTextOnly); textWire > maxBytes {
		t.Fatalf("text-only CallToolResult wire size %d bytes exceeded budget.maxBytes %d", textWire, maxBytes)
	}
	if len(seenTextOnlyMaxTokens) == 0 || seenTextOnlyMaxTokens[0] != 400 {
		t.Fatalf("text-only output should keep full maxTokens (400), op saw %v", seenTextOnlyMaxTokens)
	}
	var dualOut, textOnlyOut passageOut
	_ = json.Unmarshal([]byte(tcDual.Text), &dualOut)
	_ = json.Unmarshal([]byte(resTextOnly.Content[0].(*mcp.TextContent).Text), &textOnlyOut)
	if len(textOnlyOut.Items) <= len(dualOut.Items) {
		t.Fatalf("expected text-only (%d items) to fit strictly more items than dual (%d items) under maxBytes=%d",
			len(textOnlyOut.Items), len(dualOut.Items), maxBytes)
	}

	// 3. budgetTooSmall returns accurate MCP minBytes that succeeds when retried.
	resTooSmall, errTooSmall := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "budgeted_passages",
		Arguments: map[string]any{"budget": map[string]any{"maxBytes": 200}},
	})
	e, isErr := mcptest.ExtractError(resTooSmall, errTooSmall)
	if !isErr || e.Code != errs.CodeBudgetTooSmall {
		t.Fatalf("expected CodeBudgetTooSmall, got res=%+v err=%v extracted=%+v", resTooSmall, errTooSmall, e)
	}
	minBytesFloat, ok := e.Details["minBytes"].(float64)
	if !ok || int(minBytesFloat) <= 200 {
		t.Fatalf("expected positive minBytes > 200 in Details, got %+v", e.Details)
	}
	minBytes := int(minBytesFloat)
	resExactMin, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "budgeted_passages",
		Arguments: map[string]any{"budget": map[string]any{"maxBytes": minBytes}},
	})
	if err != nil || resExactMin.IsError {
		t.Fatalf("retry with minBytes=%d failed: res=%+v err=%v", minBytes, resExactMin, err)
	}
	if gotLen := measureWireNoMeta(resExactMin); gotLen > minBytes {
		t.Fatalf("retry at minBytes=%d produced wire size %d > minBytes", minBytes, gotLen)
	}

	// 4. Real list_papers with OutputSchema respects budget.maxBytes across TextContent + StructuredContent.
	const listBudget = 2500
	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_papers",
		Arguments: map[string]any{"budget": map[string]any{"maxBytes": listBudget}},
	})
	if err != nil || listRes.IsError {
		t.Fatalf("list_papers failed: res=%+v err=%v", listRes, err)
	}
	if listWire := measureWireNoMeta(listRes); listWire > listBudget {
		t.Fatalf("list_papers wire CallToolResult %d bytes exceeded budget %d", listWire, listBudget)
	}
	if listRes.StructuredContent == nil || len(listRes.Content) == 0 {
		t.Fatalf("list_papers expected both TextContent and StructuredContent")
	}
}

func TestMCPInitializeAdvertisesListChangedFalse(t *testing.T) {
	reg, _ := setupRegistryForMCPTests(t)
	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t1, t2 := mcp.NewInMemoryTransports()
	go func() { _ = rs.MCP().Run(ctx, t1) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "cap-check", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer session.Close()

	initRes := session.InitializeResult()
	if initRes == nil || initRes.Capabilities == nil {
		t.Fatalf("missing InitializeResult capabilities: %+v", initRes)
	}
	if initRes.Capabilities.Tools != nil && initRes.Capabilities.Tools.ListChanged {
		t.Fatalf("expected tools.listChanged=false (server does not emit notifications/tools/list_changed), got true")
	}
}

func TestMCPLoopbackHTTPPropagatesRequestCancellation(t *testing.T) {
	reg := op.NewRegistry()
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	if err := op.Register(reg, op.Spec{
		Name:     "slow.read",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
		MCPTool:  "slow_read",
		Effect:   op.EffectRead,
	}, func(ctx context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		close(started)
		select {
		case <-ctx.Done():
			close(canceled)
			return nil, ctx.Err()
		case <-release:
			return map[string]bool{"ok": true}, nil
		}
	}); err != nil {
		t.Fatal(err)
	}

	rs, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	hs, err := httpapi.NewServer(httpapi.Config{
		Registry:   reg,
		Addr:       "127.0.0.1:0",
		MCPToken:   "mcp-http-secret",
		MCPHandler: mcpserver.NewRegistryHTTPHandler(rs, nil, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	hs.Start()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = hs.Close(cctx)
	})

	bodyBytes, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "slow_read",
			"arguments": map[string]any{},
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		},
	})
	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, hs.URL()+"/mcp", bytes.NewReader(bodyBytes))
	req.Header.Set("Authorization", "Bearer mcp-http-secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "slow_read")

	done := make(chan error, 1)
	go func() {
		resp, doErr := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- doErr
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("slow_read never started")
	}
	cancelReq()

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("local loopback MCP HTTP did not propagate client cancellation to tool execution")
	}
	<-done
}

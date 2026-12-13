package shell

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

func localMCPTestCaller(tr op.Transport, libraryID string) op.Caller {
	return op.Caller{
		Transport: tr,
		Locality:  op.LocalityLocal,
		LibraryID: libraryID,
		Principal: "local-mcp",
		ClientID:  "test-mcp",
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:      op.HostCapabilities{Paths: true, ReadLocalFiles: true},
	}
}

// withMCPDefaults gives the test runtime the registry's default tool switches
// the production bridge supplies (reads on, writes and network off).
func withMCPDefaults(t *testing.T, rt *DesktopRuntime) {
	t.Helper()
	defaults := map[string]bool{}
	for _, e := range rt.OpRegistry().List() {
		if e.Spec.MCPTool != "" && e.Spec.Surfaces.MCP.Mode != op.SurfaceOff {
			defaults[e.Spec.MCPTool] = e.Spec.Effect == op.EffectRead
		}
	}
	rt.mu.Lock()
	rt.mcpToolDefaults = defaults
	rt.mu.Unlock()
}

// useMCPConfig points the desktop runtime at a config.toml with the given
// [mcp.tools] body (call after shellTestEnv, before starting the runtime).
func useMCPConfig(t *testing.T, toolsBody string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("config_version = 1\n[mcp.tools]\n"+toolsBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("ARMARI_CONFIG", path)
}

func firstID(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	var find func(any) string
	find = func(n any) string {
		switch x := n.(type) {
		case map[string]any:
			if s, ok := x["id"].(string); ok && s != "" {
				return s
			}
			for _, c := range x {
				if s := find(c); s != "" {
					return s
				}
			}
		case []any:
			for _, c := range x {
				if s := find(c); s != "" {
					return s
				}
			}
		}
		return ""
	}
	id := find(v)
	if id == "" {
		t.Fatalf("no id in %s", raw)
	}
	return id
}

func mcpListTitles(t *testing.T, rt *DesktopRuntime, caller op.Caller) []string {
	t.Helper()
	res, err := rt.invoke(context.Background(), caller, "paper.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("paper.list: %v", err)
	}
	var out struct {
		Data []struct {
			Title string `json:"title"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("decode paper.list %s: %v", res.JSON, err)
	}
	titles := make([]string, 0, len(out.Data))
	for _, it := range out.Data {
		titles = append(titles, it.Title)
	}
	return titles
}

func wantPolicyDenied(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected a policy denial, got success", what)
	}
	if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("%s: err = %v, want policyDenied", what, err)
	}
}

// TestLocalMCPPolicyIsPerLibrary drives the desktop's MCP choke point with two
// bound libraries: library A opens writes, imports and private items, library B
// keeps the closed defaults, and no permission leaks across.
func TestLocalMCPPolicyIsPerLibrary(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shellTestEnv(t, dataDir)
	useMCPConfig(t, "create_note = true\nimport_file = true\n")
	rt := startDesktopRuntimeForTest(t, dataDir)
	withMCPDefaults(t, rt)
	idA := rt.ActiveLibraryID()
	bindLibraryOnRunningHost(t, rt, "second")
	libB, err := rt.Host().Resolve(ctx, "second")
	if err != nil {
		t.Fatalf("Resolve(second): %v", err)
	}
	idB := libB.ID

	// Same content in both libraries: one public and one private paper.
	for _, id := range []string{idA, idB} {
		owner := desktopTestCaller(id)
		for _, spec := range []struct {
			title   string
			private bool
		}{{"Public paper", false}, {"Private paper", true}} {
			raw, _ := json.Marshal(map[string]any{"title": spec.title, "private": spec.private})
			if _, err := rt.invoke(ctx, owner, "paper.create", raw); err != nil {
				t.Fatalf("seed %s in %s: %v", spec.title, id, err)
			}
		}
	}
	paperRes, err := rt.invoke(ctx, desktopTestCaller(idA), "paper.create", []byte(`{"title":"Note target"}`))
	if err != nil {
		t.Fatalf("seed note target: %v", err)
	}
	notePaperA := firstID(t, paperRes.JSON)
	paperRes, err = rt.invoke(ctx, desktopTestCaller(idB), "paper.create", []byte(`{"title":"Note target"}`))
	if err != nil {
		t.Fatalf("seed note target B: %v", err)
	}
	notePaperB := firstID(t, paperRes.JSON)

	importDir := t.TempDir()
	bibPath := filepath.Join(importDir, "one.bib")
	if err := os.WriteFile(bibPath, []byte("@article{pol2025, title={Policy Bib Paper}, author={Doe, Jane}, year={2025}}\n"), 0o600); err != nil {
		t.Fatalf("write bib: %v", err)
	}

	for _, tr := range []op.Transport{op.TransportMCPStdio, op.TransportMCPHTTP} {
		t.Run(string(tr), func(t *testing.T) {
			mcpA := localMCPTestCaller(tr, idA)
			mcpB := localMCPTestCaller(tr, idB)
			noteJSON := func(paperID string) []byte {
				raw, _ := json.Marshal(map[string]any{"selector": map[string]any{"id": paperID}, "bodyMd": "hello"})
				return raw
			}
			importJSON, _ := json.Marshal(map[string]any{"path": bibPath})

			// Defaults: nothing writable, importable or private anywhere.
			if _, err := rt.invoke(ctx, mcpA, "note.create", noteJSON(notePaperA)); err == nil {
				t.Fatal("default policy must refuse writes")
			} else {
				wantPolicyDenied(t, "default write", err)
			}
			if titles := mcpListTitles(t, rt, mcpA); strings.Contains(strings.Join(titles, "|"), "Private paper") {
				t.Fatalf("default policy exposed private papers: %v", titles)
			}

			// Open A only.
			dev := rt.Host().DeviceStore()
			yes := true
			if _, err := dev.SetMCPPolicy(ctx, idA, device.MCPPolicyPatch{
				WriteEnabled: &yes, PrivateVisible: &yes, AddImportDirs: []string{importDir},
			}); err != nil {
				t.Fatalf("open policy A: %v", err)
			}
			t.Cleanup(func() {
				no := false
				_, _ = dev.SetMCPPolicy(ctx, idA, device.MCPPolicyPatch{
					WriteEnabled: &no, PrivateVisible: &no, RemoveImportDirs: []string{importDir},
				})
			})

			// A: writes, private reads and imports work.
			if _, err := rt.invoke(ctx, mcpA, "note.create", noteJSON(notePaperA)); err != nil {
				t.Fatalf("A write: %v", err)
			}
			if titles := strings.Join(mcpListTitles(t, rt, mcpA), "|"); !strings.Contains(titles, "Private paper") || !strings.Contains(titles, "Public paper") {
				t.Fatalf("A must see private and public papers, got %s", titles)
			}
			if _, err := rt.invoke(ctx, mcpA, "import.file", importJSON); err != nil {
				t.Fatalf("A import from allowed dir: %v", err)
			}

			// B stays closed although A is open.
			_, err := rt.invoke(ctx, mcpB, "note.create", noteJSON(notePaperB))
			wantPolicyDenied(t, "B write", err)
			titles := mcpListTitles(t, rt, mcpB)
			if joined := strings.Join(titles, "|"); strings.Contains(joined, "Private paper") || !strings.Contains(joined, "Public paper") {
				t.Fatalf("B must show only public papers, got %v", titles)
			}
			// Even with its own write switch on, B has no import directory.
			if _, err := dev.SetMCPPolicy(ctx, idB, device.MCPPolicyPatch{WriteEnabled: &yes}); err != nil {
				t.Fatalf("B write on: %v", err)
			}
			_, err = rt.invoke(ctx, mcpB, "import.file", importJSON)
			if err == nil {
				t.Fatal("B imported from a directory only A allows")
			}
			if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
				t.Fatalf("B import err = %v, want policyDenied", err)
			}
			no := false
			if _, err := dev.SetMCPPolicy(ctx, idB, device.MCPPolicyPatch{WriteEnabled: &no}); err != nil {
				t.Fatalf("B write off: %v", err)
			}

			// tools/list answers follow the same per-library policy.
			toolsA, err := rt.liveMCPTools(ctx, idA)
			if err != nil {
				t.Fatalf("liveMCPTools A: %v", err)
			}
			toolsB, err := rt.liveMCPTools(ctx, idB)
			if err != nil {
				t.Fatalf("liveMCPTools B: %v", err)
			}
			if !toolsA["create_note"] || !toolsA["import_file"] || toolsB["create_note"] || toolsB["import_file"] {
				t.Fatalf("tool switches not per library: A.create_note=%v A.import_file=%v B.create_note=%v B.import_file=%v",
					toolsA["create_note"], toolsA["import_file"], toolsB["create_note"], toolsB["import_file"])
			}
			if !toolsB["list_papers"] {
				t.Fatal("read tools must stay available on a closed library")
			}
		})
	}
}

// TestLocalMCPPolicyFailsClosedOnCorruptRow checks that an unreadable stored
// policy turns writes, imports and private visibility off while reads still work.
func TestLocalMCPPolicyFailsClosedOnCorruptRow(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shellTestEnv(t, dataDir)
	useMCPConfig(t, "create_note = true\n")
	rt := startDesktopRuntimeForTest(t, dataDir)
	withMCPDefaults(t, rt)
	id := rt.ActiveLibraryID()

	owner := desktopTestCaller(id)
	if _, err := rt.invoke(ctx, owner, "paper.create", []byte(`{"title":"Private paper","private":true}`)); err != nil {
		t.Fatalf("seed private: %v", err)
	}
	paperRes, err := rt.invoke(ctx, owner, "paper.create", []byte(`{"title":"Target"}`))
	if err != nil {
		t.Fatalf("seed target: %v", err)
	}
	target := firstID(t, paperRes.JSON)

	dir := t.TempDir()
	dev := rt.Host().DeviceStore()
	yes := true
	if _, err := dev.SetMCPPolicy(ctx, id, device.MCPPolicyPatch{WriteEnabled: &yes, PrivateVisible: &yes, AddImportDirs: []string{dir}}); err != nil {
		t.Fatalf("seed policy: %v", err)
	}
	mcp := localMCPTestCaller(op.TransportMCPStdio, id)
	noteJSON, _ := json.Marshal(map[string]any{"selector": map[string]any{"id": target}, "bodyMd": "x"})
	if _, err := rt.invoke(ctx, mcp, "note.create", noteJSON); err != nil {
		t.Fatalf("sanity: open policy must allow the write: %v", err)
	}

	// Corrupt the stored row behind the store's back.
	if _, err := dev.DB().Writer().ExecContext(ctx,
		`UPDATE library_mcp_policy SET import_dirs = '["not/absolute"]' WHERE library_id = ?`, id); err != nil {
		t.Fatalf("corrupt row: %v", err)
	}
	_, err = rt.invoke(ctx, mcp, "note.create", noteJSON)
	wantPolicyDenied(t, "write on corrupt policy", err)
	if joined := strings.Join(mcpListTitles(t, rt, mcp), "|"); strings.Contains(joined, "Private paper") || !strings.Contains(joined, "Target") {
		t.Fatalf("corrupt policy must hide private items but keep reads, got %s", joined)
	}
	tools, err := rt.liveMCPTools(ctx, id)
	if err != nil || tools["create_note"] || !tools["list_papers"] {
		t.Fatalf("tools on corrupt policy: create_note=%v list_papers=%v err=%v", tools["create_note"], tools["list_papers"], err)
	}

	// The settings op reports the problem and the closed values, and a patch repairs it.
	got, err := invokeDesktopOp[ops.McpPolicyView](t, rt, "mcp-policy.get", ops.McpPolicyGetIn{})
	if err != nil {
		t.Fatalf("mcp-policy.get: %v", err)
	}
	if got.Valid || got.Problem == "" || got.WriteEnabled || got.PrivateVisible || len(got.ImportDirs) != 0 {
		t.Fatalf("corrupt policy view = %+v", got)
	}
	set, err := invokeDesktopOp[ops.McpPolicySetOut](t, rt, "mcp-policy.set", map[string]any{"writeEnabled": true})
	if err != nil || !set.Policy.Valid || !set.Policy.WriteEnabled || set.Policy.PrivateVisible {
		t.Fatalf("repair via mcp-policy.set = %+v err=%v", set, err)
	}
}

// TestLocalMCPPolicyWithoutDeviceStoreFailsClosed covers the missing-source path.
func TestLocalMCPPolicyWithoutDeviceStoreFailsClosed(t *testing.T) {
	var rt DesktopRuntime
	if rt.mcpPolicySource() != nil {
		t.Fatal("a runtime without a host must expose no policy source")
	}
}

// TestLocalMCPDeviceToolSwitchStillAppliesWithLibraryWriteOn checks the
// intersection rule: with the library write switch on, a tool still needs its
// own device-wide switch, both for an explicit deny and for the fail-closed
// lock-down written when mcp.tools fails validation.
func TestLocalMCPDeviceToolSwitchStillAppliesWithLibraryWriteOn(t *testing.T) {
	cases := map[string]string{
		"explicit per-tool deny":      "create_note = false\nimport_file = true\n",
		"invalid mcp.tools lock-down": "create_note = \"bad\"\nimport_file = true\n",
		"tool never enabled":          "",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dataDir := t.TempDir()
			shellTestEnv(t, dataDir)
			useMCPConfig(t, body)
			rt := startDesktopRuntimeForTest(t, dataDir)
			withMCPDefaults(t, rt)
			id := rt.ActiveLibraryID()
			paperRes, err := rt.invoke(ctx, desktopTestCaller(id), "paper.create", []byte(`{"title":"Target"}`))
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			noteJSON, _ := json.Marshal(map[string]any{"selector": map[string]any{"id": firstID(t, paperRes.JSON)}, "bodyMd": "x"})
			yes := true
			if _, err := rt.Host().DeviceStore().SetMCPPolicy(ctx, id, device.MCPPolicyPatch{WriteEnabled: &yes}); err != nil {
				t.Fatalf("library write on: %v", err)
			}
			for _, tr := range []op.Transport{op.TransportMCPStdio, op.TransportMCPHTTP} {
				_, err := rt.invoke(ctx, localMCPTestCaller(tr, id), "note.create", noteJSON)
				wantPolicyDenied(t, string(tr)+" create_note", err)
			}
			tools, err := rt.liveMCPTools(ctx, id)
			if err != nil || tools["create_note"] || !tools["list_papers"] {
				t.Fatalf("tools/list: create_note=%v list_papers=%v err=%v", tools["create_note"], tools["list_papers"], err)
			}
		})
	}
}

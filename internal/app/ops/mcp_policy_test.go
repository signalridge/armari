package ops_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
)

type policyOpsFixture struct {
	reg  *op.Registry
	dev  *device.Store
	libA device.LibraryBinding
	libB device.LibraryBinding
}

func newPolicyOpsFixture(t *testing.T) policyOpsFixture {
	t.Helper()
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	bus := event.NewBus(event.Options{})
	devDir := t.TempDir()
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(devDir, "config.toml"), EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	dev, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = dev.Close() })
	reg := func(name, uuid, dbPath, attDir string) device.LibraryBinding {
		lb, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{Name: name, LibraryUUID: uuid, DBPath: dbPath, AttachmentDir: attDir, NetworkMode: device.NetworkOffline})
		if err != nil {
			t.Fatalf("RegisterLibrary %s: %v", name, err)
		}
		return lb
	}
	libA := reg("alpha", "01950000-0000-7000-8000-0000000000a1", seeded.DB.DBPath(), seeded.LibraryDir)
	libB := reg("beta", "01950000-0000-7000-8000-0000000000b2", filepath.Join(t.TempDir(), "b.db"), t.TempDir())
	r := op.NewRegistry()
	if err := ops.RegisterPrivacy(r, ops.PrivacyDeps{Config: cfgMgr, Device: dev, DB: seeded.DB, Bus: bus}); err != nil {
		t.Fatalf("RegisterPrivacy: %v", err)
	}
	return policyOpsFixture{reg: r, dev: dev, libA: libA, libB: libB}
}

func policyCaller(tr op.Transport, loc op.Locality, lib string) op.Caller {
	return op.Caller{
		Transport: tr, Locality: loc, LibraryID: lib, Principal: "p", ClientID: "c",
		Scopes: op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:   op.HostCapabilities{Paths: true, ReadLocalFiles: true},
	}
}

func TestMCPPolicyOpsAvailabilityNeverRemoteNeverMCP(t *testing.T) {
	f := newPolicyOpsFixture(t)
	for _, name := range []string{"mcp-policy.get", "mcp-policy.set"} {
		entry, ok := f.reg.Get(name)
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		s := entry.Spec.Surfaces
		if s.Desktop.Mode != op.SurfaceOn || s.CLI.Mode != op.SurfaceOn {
			t.Errorf("%s: desktop=%v cli=%v, want on", name, s.Desktop.Mode, s.CLI.Mode)
		}
		if s.MCP.Mode != op.SurfaceOff || entry.Spec.MCPTool != "" {
			t.Errorf("%s must not be an MCP tool (mode=%v tool=%q)", name, s.MCP.Mode, entry.Spec.MCPTool)
		}
		if s.HTTP.Mode != op.SurfaceLocalOnly {
			t.Errorf("%s: http=%v, want localOnly (never remote)", name, s.HTTP.Mode)
		}
	}
	ctx := context.Background()
	// Even a caller that reaches the handler is refused when remote or MCP.
	for name, c := range map[string]op.Caller{
		"remote http": policyCaller(op.TransportHTTP, op.LocalityRemote, f.libA.ID),
		"mcp stdio":   policyCaller(op.TransportMCPStdio, op.LocalityLocal, f.libA.ID),
		"mcp http":    policyCaller(op.TransportMCPHTTP, op.LocalityLocal, f.libA.ID),
	} {
		for _, call := range []struct{ op, in string }{
			{"mcp-policy.get", `{}`},
			{"mcp-policy.set", `{"writeEnabled":true}`},
		} {
			if _, err := f.reg.Invoke(ctx, c, call.op, []byte(call.in)); err == nil {
				t.Errorf("%s may call %s", name, call.op)
			}
		}
	}
	p, err := f.dev.GetMCPPolicy(ctx, f.libA.ID)
	if err != nil || p.WriteEnabled {
		t.Fatalf("a refused caller changed the policy: %+v err=%v", p, err)
	}
}

func TestMCPPolicyOpsGetSetPerLibrary(t *testing.T) {
	f := newPolicyOpsFixture(t)
	ctx := context.Background()
	cli := policyCaller(op.TransportCLI, op.LocalityLocal, f.libA.ID)
	dir := t.TempDir()

	invoke := func(c op.Caller, name string, in any) (json.RawMessage, error) {
		raw, _ := json.Marshal(in)
		res, err := f.reg.Invoke(ctx, c, name, raw)
		return res.JSON, err
	}

	// New library: closed defaults, library name visible.
	raw, err := invoke(cli, "mcp-policy.get", map[string]any{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	var v ops.McpPolicyView
	_ = json.Unmarshal(raw, &v)
	if v.LibraryName != "alpha" || v.WriteEnabled || v.PrivateVisible || len(v.ImportDirs) != 0 || !v.Valid {
		t.Fatalf("defaults = %+v", v)
	}

	// Dry-run changes nothing.
	if _, err := invoke(cli, "mcp-policy.set", map[string]any{"writeEnabled": true, "dryRun": true}); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if p, _ := f.dev.GetMCPPolicy(ctx, f.libA.ID); p.WriteEnabled {
		t.Fatal("dry-run wrote the policy")
	}

	raw, err = invoke(cli, "mcp-policy.set", map[string]any{"writeEnabled": true, "privateVisible": true, "addImportDirs": []string{dir}})
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	var set ops.McpPolicySetOut
	_ = json.Unmarshal(raw, &set)
	if !set.Policy.WriteEnabled || !set.Policy.PrivateVisible || len(set.Policy.ImportDirs) != 1 {
		t.Fatalf("set result = %+v", set.Policy)
	}
	if pB, _ := f.dev.GetMCPPolicy(ctx, f.libB.ID); pB.WriteEnabled || pB.PrivateVisible || len(pB.ImportDirs) != 0 {
		t.Fatalf("setting library A changed library B: %+v", pB)
	}

	// A caller bound to A cannot address B's policy.
	for _, in := range []map[string]any{{"libraryId": f.libB.Name, "writeEnabled": true}, {"libraryId": f.libB.ID, "writeEnabled": true}} {
		if _, err := invoke(cli, "mcp-policy.set", in); err == nil {
			t.Fatalf("caller bound to A wrote B's policy via %v", in)
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library set err = %v, want policyDenied", err)
		}
	}

	// Invalid input is refused without side effects.
	if _, err := invoke(cli, "mcp-policy.set", map[string]any{"addImportDirs": []string{"relative/dir"}}); err == nil {
		t.Fatal("relative import dir accepted")
	}
	if _, err := invoke(cli, "mcp-policy.set", map[string]any{}); err == nil {
		t.Fatal("empty patch accepted")
	}

	// Remove directory and switch off.
	if _, err := invoke(cli, "mcp-policy.set", map[string]any{"writeEnabled": false, "removeImportDirs": []string{dir}}); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if p, _ := f.dev.GetMCPPolicy(ctx, f.libA.ID); p.WriteEnabled || len(p.ImportDirs) != 0 || !p.PrivateVisible {
		t.Fatalf("revert result = %+v", p)
	}

	// The desktop caller works the same way and addresses its own library.
	desk := policyCaller(op.TransportDesktop, op.LocalityLocal, f.libB.ID)
	raw, err = invoke(desk, "mcp-policy.get", map[string]any{})
	if err != nil {
		t.Fatalf("desktop get: %v", err)
	}
	_ = json.Unmarshal(raw, &v)
	if v.LibraryID != f.libB.ID {
		t.Fatalf("desktop get addressed %q, want %q", v.LibraryID, f.libB.ID)
	}
}

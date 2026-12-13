package resident_test

import (
	"context"
	"errors"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

type fakePolicySource struct {
	byLib map[string]device.MCPPolicy
	err   error
}

func (f fakePolicySource) GetMCPPolicy(_ context.Context, id string) (device.MCPPolicy, error) {
	if f.err != nil {
		return device.DefaultMCPPolicy(id), f.err
	}
	if p, ok := f.byLib[id]; ok {
		return p, nil
	}
	return device.DefaultMCPPolicy(id), nil
}

func policyRegistry(t *testing.T) (*op.Registry, map[string]bool) {
	t.Helper()
	reg := op.NewRegistry()
	type in struct{}
	type out struct{}
	mk := func(name, tool string, eff op.Effect) {
		if err := op.Register(reg, op.Spec{
			Name:     name,
			Surfaces: op.Surfaces{MCP: op.On(), CLI: op.On(), Desktop: op.On(), HTTP: op.On()},
			MCPTool:  tool,
			Effect:   eff,
		}, func(context.Context, op.Caller, in) (out, error) { return out{}, nil }); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	mk("probe.read", "probe_read", op.EffectRead)
	mk("probe.write", "probe_write", op.EffectWrite)
	mk("probe.fetch", "probe_fetch", op.EffectNetwork)
	return reg, map[string]bool{"probe_read": true, "probe_write": false, "probe_fetch": false}
}

func mcpCaller(tr op.Transport, loc op.Locality, lib string) op.Caller {
	return op.Caller{Transport: tr, Locality: loc, LibraryID: lib, AllowPrivate: true}
}

func TestPrepareMCPCallerAppliesTheLibraryPolicy(t *testing.T) {
	ctx := context.Background()
	reg, defaults := policyRegistry(t)
	dir := t.TempDir()
	src := fakePolicySource{byLib: map[string]device.MCPPolicy{
		"open": {LibraryID: "open", WriteEnabled: true, PrivateVisible: true, ImportDirs: []string{dir}},
	}}

	on := map[string]bool{"probe_write": true, "probe_fetch": true}
	got, err := resident.PrepareMCPCaller(ctx, src, reg, mcpCaller(op.TransportMCPStdio, op.LocalityLocal, "open"), "probe.write", defaults, on)
	if err != nil || !got.AllowPrivate || len(got.MCPImportDirs) != 1 || got.MCPImportDirs[0] != dir {
		t.Fatalf("open library: caller=%+v err=%v", got, err)
	}
	if _, err := resident.PrepareMCPCaller(ctx, src, reg, mcpCaller(op.TransportMCPHTTP, op.LocalityLocal, "open"), "probe.fetch", defaults, on); err != nil {
		t.Fatalf("network tools follow the write switch: %v", err)
	}

	// A closed library denies writes and network tools, hides private items, keeps reads.
	closed := mcpCaller(op.TransportMCPStdio, op.LocalityLocal, "closed")
	for _, name := range []string{"probe.write", "probe.fetch"} {
		_, err := resident.PrepareMCPCaller(ctx, src, reg, closed, name, defaults, on)
		if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("%s on closed library: err=%v, want policyDenied", name, err)
		}
	}
	got, err = resident.PrepareMCPCaller(ctx, src, reg, closed, "probe.read", defaults, nil)
	if err != nil || got.AllowPrivate || len(got.MCPImportDirs) != 0 {
		t.Fatalf("closed library read: caller=%+v err=%v (the caller's own AllowPrivate must be overwritten)", got, err)
	}
}

func TestPrepareMCPCallerConfigCannotOpenWritesForLocalCallers(t *testing.T) {
	ctx := context.Background()
	reg, defaults := policyRegistry(t)
	overrides := map[string]bool{"probe_write": true, "probe_read": false}
	closed := mcpCaller(op.TransportMCPStdio, op.LocalityLocal, "closed")
	if _, err := resident.PrepareMCPCaller(ctx, fakePolicySource{}, reg, closed, "probe.write", defaults, overrides); err == nil {
		t.Fatal("a config.toml write toggle must not open writes on a library whose policy is off")
	}
	// Read tools still obey the device-wide switch.
	if _, err := resident.PrepareMCPCaller(ctx, fakePolicySource{}, reg, closed, "probe.read", defaults, overrides); err == nil {
		t.Fatal("device-wide read switch ignored")
	}
}

func TestPrepareMCPCallerFailsClosed(t *testing.T) {
	ctx := context.Background()
	reg, defaults := policyRegistry(t)
	caller := mcpCaller(op.TransportMCPStdio, op.LocalityLocal, "lib")
	for name, src := range map[string]resident.MCPPolicySource{
		"read error":    fakePolicySource{err: errors.New("device.db unavailable")},
		"corrupt row":   fakePolicySource{err: device.ErrCorruptMCPPolicy},
		"missing store": nil,
	} {
		if _, err := resident.PrepareMCPCaller(ctx, src, reg, caller, "probe.write", defaults, nil); err == nil {
			t.Errorf("%s: write allowed", name)
		}
		got, err := resident.PrepareMCPCaller(ctx, src, reg, caller, "probe.read", defaults, nil)
		if err != nil || got.AllowPrivate || len(got.MCPImportDirs) != 0 {
			t.Errorf("%s: read caller=%+v err=%v", name, got, err)
		}
	}
	if m := resident.MCPToolTogglesFor(ctx, fakePolicySource{err: errors.New("x")}, "lib", defaults, nil); m["probe_write"] || !m["probe_read"] {
		t.Fatalf("tools/list on unreadable policy = %v", m)
	}
}

func TestPrepareMCPCallerLeavesRemoteAndOtherTransportsAlone(t *testing.T) {
	ctx := context.Background()
	reg, defaults := policyRegistry(t)
	open := fakePolicySource{byLib: map[string]device.MCPPolicy{
		"lib": {LibraryID: "lib", WriteEnabled: true, PrivateVisible: true, ImportDirs: []string{t.TempDir()}},
	}}

	// Remote MCP: the per-library local policy neither grants writes nor private items nor paths.
	remote := mcpCaller(op.TransportMCPHTTP, op.LocalityRemote, "lib")
	if _, err := resident.PrepareMCPCaller(ctx, open, reg, remote, "probe.write", defaults, nil); err == nil {
		t.Fatal("remote caller must not inherit the library's local write switch")
	}
	got, err := resident.PrepareMCPCaller(ctx, open, reg, remote, "probe.write", defaults, map[string]bool{"probe_write": true})
	if err != nil {
		t.Fatalf("remote keeps the device-wide config toggles: %v", err)
	}
	if got.AllowPrivate || len(got.MCPImportDirs) != 0 {
		t.Fatalf("remote caller gained local permissions: %+v", got)
	}

	// Non-MCP transports are untouched (the owner's desktop keeps its own caller).
	desk := op.Caller{Transport: op.TransportDesktop, Locality: op.LocalityLocal, LibraryID: "lib", AllowPrivate: true}
	got, err = resident.PrepareMCPCaller(ctx, fakePolicySource{}, reg, desk, "probe.write", defaults, nil)
	if err != nil || !got.AllowPrivate {
		t.Fatalf("desktop caller changed: %+v err=%v", got, err)
	}
}

func TestPrepareMCPCallerIntersectsLibrarySwitchWithDeviceToolSwitch(t *testing.T) {
	ctx := context.Background()
	reg, defaults := policyRegistry(t)
	open := fakePolicySource{byLib: map[string]device.MCPPolicy{"lib": {LibraryID: "lib", WriteEnabled: true}}}
	caller := mcpCaller(op.TransportMCPStdio, op.LocalityLocal, "lib")
	cases := map[string]map[string]bool{
		"explicit per-tool deny":       {"probe_write": false, "probe_fetch": true},
		"fail-closed lock-down":        {"probe_write": false, "probe_fetch": false},
		"never enabled in config.toml": nil,
	}
	for name, overrides := range cases {
		for _, tr := range []op.Transport{op.TransportMCPStdio, op.TransportMCPHTTP} {
			c := caller
			c.Transport = tr
			if _, err := resident.PrepareMCPCaller(ctx, open, reg, c, "probe.write", defaults, overrides); err == nil {
				t.Errorf("%s/%s: probe_write allowed with the library switch on", name, tr)
			}
		}
		if m := resident.MCPToolTogglesFor(ctx, open, "lib", defaults, overrides); m["probe_write"] || !m["probe_read"] {
			t.Errorf("%s: tools/list = %v, want probe_write hidden and probe_read kept", name, m)
		}
	}
	// Both on: allowed. The other write tool is unaffected by the first one's deny.
	on := map[string]bool{"probe_write": true, "probe_fetch": false}
	if _, err := resident.PrepareMCPCaller(ctx, open, reg, caller, "probe.write", defaults, on); err != nil {
		t.Fatalf("both switches on must allow: %v", err)
	}
	if _, err := resident.PrepareMCPCaller(ctx, open, reg, caller, "probe.fetch", defaults, on); err == nil {
		t.Fatal("probe_fetch denied in config but allowed")
	}
}

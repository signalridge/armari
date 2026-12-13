package resident

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

// MCPPolicySource reads the per device × library local MCP policy (device.db).
type MCPPolicySource interface {
	GetMCPPolicy(ctx context.Context, libraryID string) (device.MCPPolicy, error)
}

// ResolveMCPPolicy returns libraryID's local MCP policy, failing closed: a
// missing source, an unreadable store or a corrupt row all yield the default
// policy (writes off, no import directories, private items hidden) together
// with the underlying error so callers can log it.
func ResolveMCPPolicy(ctx context.Context, src MCPPolicySource, libraryID string) (device.MCPPolicy, error) {
	if src == nil {
		return device.DefaultMCPPolicy(libraryID), errors.New("local MCP policy store is not configured")
	}
	p, err := src.GetMCPPolicy(ctx, libraryID)
	if err != nil {
		return device.DefaultMCPPolicy(libraryID), err
	}
	return p, nil
}

// LocalMCPToggles builds the effective tool switches for a local MCP caller on
// a library. Read tools follow the device-wide config switches. Every tool the
// registry marks non-read (defaults[name] == false: writes and network access)
// is the intersection of the library's write switch and the device-wide
// per-tool switch (config.toml, including the fail-closed lock-down written
// when mcp.tools fails validation): it needs both on. A config entry can
// therefore never open writes on a library whose policy is off, and an
// explicit per-tool deny holds even when the library switch is on.
func LocalMCPToggles(defaults, overrides map[string]bool, p device.MCPPolicy) map[string]bool {
	out := MergeMCPToolToggles(defaults, overrides)
	for name, def := range defaults {
		if !def {
			out[name] = p.WriteEnabled && out[name]
		}
	}
	return out
}

// PrepareMCPCaller is the single choke point that turns an MCP caller into its
// effective permissions on a resolved library. Non-MCP callers pass through
// unchanged. Remote MCP callers keep the device-wide tool toggles and never see
// private items. Local MCP callers get tool availability, private visibility
// and import directories from the library's device.db policy (fail closed).
// It returns the caller to invoke with, or a policyDenied error when the tool
// is switched off.
func PrepareMCPCaller(
	ctx context.Context,
	src MCPPolicySource,
	reg *op.Registry,
	caller op.Caller,
	name string,
	defaults, overrides map[string]bool,
) (op.Caller, error) {
	if caller.Transport != op.TransportMCPStdio && caller.Transport != op.TransportMCPHTTP {
		return caller, nil
	}
	var toggles map[string]bool
	if caller.IsRemote() {
		toggles = MergeMCPToolToggles(defaults, overrides)
		caller.AllowPrivate = false
		caller.MCPImportDirs = nil
	} else {
		// A read error is deliberately not surfaced as a failure: the default
		// policy still allows read tools, and everything riskier stays off.
		p, perr := ResolveMCPPolicy(ctx, src, caller.LibraryID)
		warnUnreadablePolicy(caller.LibraryID, perr)
		toggles = LocalMCPToggles(defaults, overrides, p)
		caller.AllowPrivate = p.PrivateVisible
		caller.MCPImportDirs = slices.Clone(p.ImportDirs)
	}
	if err := enforceMCPToolToggle(reg, caller, name, toggles); err != nil {
		return caller, err
	}
	return caller, nil
}

// MCPToolTogglesFor returns the tool switches a client of libraryID sees in
// tools/list, matching what PrepareMCPCaller enforces for local callers.
func MCPToolTogglesFor(ctx context.Context, src MCPPolicySource, libraryID string, defaults, overrides map[string]bool) map[string]bool {
	p, perr := ResolveMCPPolicy(ctx, src, libraryID)
	warnUnreadablePolicy(libraryID, perr)
	return LocalMCPToggles(defaults, overrides, p)
}

var policyWarned sync.Map

// warnUnreadablePolicy logs, once per library and error text, that the local
// MCP policy could not be read and the closed defaults are being enforced.
func warnUnreadablePolicy(libraryID string, err error) {
	if err == nil {
		return
	}
	if _, seen := policyWarned.LoadOrStore(libraryID+"\x00"+err.Error(), struct{}{}); seen {
		return
	}
	slog.Warn("local MCP policy unreadable; enforcing closed defaults (writes off, imports denied, private hidden)",
		"library", libraryID, "error", err)
}

func enforceMCPToolToggle(reg *op.Registry, caller op.Caller, name string, toggles map[string]bool) error {
	if reg == nil {
		return errs.New(errs.CodeUnavailable, "operation registry is not available")
	}
	entry, ok := reg.Get(name)
	if !ok || entry.Spec.MCPTool == "" {
		return nil
	}
	if enabled, present := toggles[entry.Spec.MCPTool]; !present || !enabled {
		return errs.New(errs.CodePolicyDenied, fmt.Sprintf("MCP tool %q is disabled in configuration", entry.Spec.MCPTool))
	}
	return nil
}

// MergeMCPToolToggles merges registry defaults with config.toml overrides into
// a single device-wide toggle map. Remote MCP callers use it as is; local MCP
// callers go through LocalMCPToggles.
func MergeMCPToolToggles(defaults, overrides map[string]bool) map[string]bool {
	out := make(map[string]bool, len(defaults)+len(overrides))
	maps.Copy(out, defaults)
	maps.Copy(out, overrides)
	return out
}

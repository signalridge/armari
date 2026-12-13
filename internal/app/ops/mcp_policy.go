package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

// McpPolicyGetIn is the input for mcp-policy.get.
type McpPolicyGetIn struct {
	LibraryID string `json:"libraryId,omitzero" jsonschema:"Library ID or name (defaults to the caller library; CLI: -L)"`
}

// McpPolicyView is one library's local MCP policy on this device.
type McpPolicyView struct {
	LibraryID      string   `json:"libraryId"`
	LibraryName    string   `json:"libraryName"`
	WriteEnabled   bool     `json:"writeEnabled" jsonschema:"Local MCP write and network tools are available for this library"`
	PrivateVisible bool     `json:"privateVisible" jsonschema:"Private items are visible to local MCP callers of this library"`
	ImportDirs     []string `json:"importDirs" jsonschema:"Absolute directories local MCP callers may import files from"`
	// Valid is false when the stored policy is unreadable; the fail-closed
	// defaults (writes off, no import directories, private hidden) apply.
	Valid          bool   `json:"valid"`
	Problem        string `json:"problem,omitzero"`
	PolicyRevision int64  `json:"policyRevision,omitzero"`
}

// McpPolicySetIn is the input for mcp-policy.set.
type McpPolicySetIn struct {
	IdempotentMeta
	LibraryID        string              `json:"libraryId,omitzero" jsonschema:"Library ID or name (defaults to the caller library; CLI: -L)"`
	WriteEnabled     op.PatchField[bool] `json:"writeEnabled,omitzero" jsonschema:"Allow local MCP write and network tools on this library"`
	PrivateVisible   op.PatchField[bool] `json:"privateVisible,omitzero" jsonschema:"Make private items visible to local MCP callers of this library"`
	AddImportDirs    []string            `json:"addImportDirs,omitzero" jsonschema:"Absolute directories to allow for local MCP imports"`
	RemoveImportDirs []string            `json:"removeImportDirs,omitzero" jsonschema:"Directories to remove from the local MCP import allowlist"`
}

// McpPolicySetOut is the output for mcp-policy.set.
type McpPolicySetOut struct {
	Policy  McpPolicyView     `json:"policy"`
	DryRun  bool              `json:"dryRun,omitzero"`
	Changes []op.DryRunChange `json:"changes,omitzero"`
}

func registerMCPPolicy(r *op.Registry, deps PrivacyDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "mcp-policy.get",
		Description:    "Show a library's local MCP policy on this device: write tools, private-item visibility and allowed import directories.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in McpPolicyGetIn) (McpPolicyView, error) {
		return handleMCPPolicyGet(ctx, deps, caller, in.LibraryID)
	}); err != nil {
		return err
	}
	return op.Register(r, op.Spec{
		Name:           "mcp-policy.set",
		Description:    "Change a library's local MCP policy on this device: write tools, private-item visibility and allowed import directories. Never affects remote access.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in McpPolicySetIn) (McpPolicySetOut, error) {
		return handleMCPPolicySet(ctx, deps, caller, in)
	})
}

func mcpPolicyLibrary(ctx context.Context, deps PrivacyDeps, caller op.Caller, explicit string) (device.LibraryBinding, error) {
	if caller.IsRemote() || caller.IsLocalMCP() {
		return device.LibraryBinding{}, errs.New(errs.CodePolicyDenied, "the local MCP policy can only be managed from the desktop or the CLI")
	}
	if deps.Device == nil {
		return device.LibraryBinding{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	libID, err := resolvePrivacyLibraryID(ctx, deps.Device, caller, explicit, true)
	if err != nil {
		return device.LibraryBinding{}, err
	}
	if libID == "" {
		return device.LibraryBinding{}, errs.New(errs.CodeInvalidArgument, "a library is required (use -L <library>)")
	}
	lb, err := deps.Device.GetLibrary(ctx, libID)
	if err != nil {
		return device.LibraryBinding{}, mapDeviceErr(err)
	}
	return lb, nil
}

func mcpPolicyView(ctx context.Context, deps PrivacyDeps, lb device.LibraryBinding, p device.MCPPolicy, perr error) McpPolicyView {
	view := McpPolicyView{
		LibraryID:      lb.ID,
		LibraryName:    lb.Name,
		WriteEnabled:   p.WriteEnabled,
		PrivateVisible: p.PrivateVisible,
		ImportDirs:     append([]string{}, p.ImportDirs...),
		Valid:          perr == nil,
	}
	if perr != nil {
		view.WriteEnabled, view.PrivateVisible, view.ImportDirs = false, false, []string{}
		view.Problem = perr.Error()
	}
	if rev, err := deps.Device.PolicyRevision(ctx); err == nil {
		view.PolicyRevision = rev
	}
	return view
}

func handleMCPPolicyGet(ctx context.Context, deps PrivacyDeps, caller op.Caller, explicit string) (McpPolicyView, error) {
	lb, err := mcpPolicyLibrary(ctx, deps, caller, explicit)
	if err != nil {
		return McpPolicyView{}, err
	}
	p, perr := deps.Device.GetMCPPolicy(ctx, lb.ID)
	return mcpPolicyView(ctx, deps, lb, p, perr), nil
}

func handleMCPPolicySet(ctx context.Context, deps PrivacyDeps, caller op.Caller, in McpPolicySetIn) (McpPolicySetOut, error) {
	lb, err := mcpPolicyLibrary(ctx, deps, caller, in.LibraryID)
	if err != nil {
		return McpPolicySetOut{}, err
	}
	patch := device.MCPPolicyPatch{
		AddImportDirs:    in.AddImportDirs,
		RemoveImportDirs: in.RemoveImportDirs,
	}
	var changes []op.DryRunChange
	if in.WriteEnabled.Set {
		if in.WriteEnabled.Clear {
			return McpPolicySetOut{}, errs.New(errs.CodeInvalidArgument, "writeEnabled cannot be cleared; set it to true or false")
		}
		v := in.WriteEnabled.Value
		patch.WriteEnabled = &v
		changes = append(changes, op.DryRunChange{Kind: "update", Target: "writeEnabled", Detail: fmt.Sprintf("%v", v)})
	}
	if in.PrivateVisible.Set {
		if in.PrivateVisible.Clear {
			return McpPolicySetOut{}, errs.New(errs.CodeInvalidArgument, "privateVisible cannot be cleared; set it to true or false")
		}
		v := in.PrivateVisible.Value
		patch.PrivateVisible = &v
		changes = append(changes, op.DryRunChange{Kind: "update", Target: "privateVisible", Detail: fmt.Sprintf("%v", v)})
	}
	for _, d := range in.AddImportDirs {
		changes = append(changes, op.DryRunChange{Kind: "create", Target: strings.TrimSpace(d), Detail: "allow local MCP imports"})
	}
	for _, d := range in.RemoveImportDirs {
		changes = append(changes, op.DryRunChange{Kind: "delete", Target: strings.TrimSpace(d), Detail: "stop allowing local MCP imports"})
	}
	if patch.IsEmpty() {
		return McpPolicySetOut{}, errs.New(errs.CodeInvalidArgument, "no local MCP policy changes supplied")
	}
	if in.DryRun {
		for _, d := range in.AddImportDirs {
			if _, nerr := device.NormalizeMCPImportDir(d); nerr != nil {
				return McpPolicySetOut{}, mapDeviceErr(nerr)
			}
		}
		cur, perr := deps.Device.GetMCPPolicy(ctx, lb.ID)
		return McpPolicySetOut{Policy: mcpPolicyView(ctx, deps, lb, cur, perr), DryRun: true, Changes: changes}, nil
	}
	p, err := deps.Device.SetMCPPolicy(ctx, lb.ID, patch)
	if err != nil {
		if errors.Is(err, device.ErrCorruptMCPPolicy) {
			return McpPolicySetOut{}, errs.Wrap(errs.CodeInternal, err.Error(), err)
		}
		return McpPolicySetOut{}, mapDeviceErr(err)
	}
	emitDomainEvent(deps.Bus, event.DomainConfig)
	return McpPolicySetOut{Policy: mcpPolicyView(ctx, deps, lb, p, nil), Changes: changes}, nil
}

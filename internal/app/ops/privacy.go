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
	"github.com/signalridge/armari/internal/platform/store"
)

// PrivacyDeviceStore abstracts per-library network mode and outbound approvals in device.db.
type PrivacyDeviceStore interface {
	PolicyRevision(ctx context.Context) (int64, error)
	GetLibrary(ctx context.Context, idOrName string) (device.LibraryBinding, error)
	UpdateLibraryNetworkMode(ctx context.Context, id string, mode device.NetworkMode) error
	UpdateLibraryNetworkModeChecked(ctx context.Context, id string, mode device.NetworkMode, expectedPolicyRevision *int64) (int64, error)
	ApproveOutbound(ctx context.Context, libraryID, purpose, rawURL string) (device.OutboundApproval, error)
	ListOutboundApprovals(ctx context.Context, libraryID string, includeRevoked bool) ([]device.OutboundApproval, error)
	RevokeOutboundApproval(ctx context.Context, approvalID string) error
	RevokeOutboundByTarget(ctx context.Context, libraryID, purpose, rawURL string) (bool, error)
	DenyOutbound(ctx context.Context, libraryID, purpose, rawURL string) (bool, error)
	GetMCPPolicy(ctx context.Context, libraryID string) (device.MCPPolicy, error)
	SetMCPPolicy(ctx context.Context, libraryID string, patch device.MCPPolicyPatch) (device.MCPPolicy, error)
}

// PrivacyDeps holds dependencies for privacy.* and approval.* operations.
type PrivacyDeps struct {
	Config      ConfigManager
	Device      PrivacyDeviceStore
	DB          *store.DB
	Receipts    op.ReceiptStore
	Bus         *event.Bus
	memReceipts *memReceiptStore
}

// PrivacyGetIn is the input for privacy.get.
type PrivacyGetIn struct {
	LibraryID string `json:"libraryId,omitzero" jsonschema:"Optional library ID to include per-library effective network mode"`
}

// PrivacyFeaturesView describes per-category outbound feature switches.
type PrivacyFeaturesView struct {
	ScrapeIdentifier bool   `json:"scrapeIdentifier"`
	ScrapeTitle      bool   `json:"scrapeTitle"`
	DownloadPDF      bool   `json:"downloadPdf"`
	LayoutParse      bool   `json:"layoutParse"`
	Embedding        bool   `json:"embedding"`
	Extract          bool   `json:"extract"`
	UpdateCheck      bool   `json:"updateCheck"`
	CrossrefMailto   string `json:"crossrefMailto,omitzero"`
}

// PrivacyGetOut is the output for privacy.get.
type PrivacyGetOut struct {
	DefaultNetworkMode string              `json:"defaultNetworkMode"`
	LibraryNetworkMode string              `json:"libraryNetworkMode,omitzero"`
	EffectiveMode      string              `json:"effectiveMode"`
	Features           PrivacyFeaturesView `json:"features"`
	ConfigRevision     string              `json:"configRevision,omitzero"`
	PolicyRevision     int64               `json:"policyRevision,omitzero"`
}

// PrivacySetIn is the input for privacy.set.
type PrivacySetIn struct {
	IdempotentMeta
	LibraryID              string                `json:"libraryId,omitzero" jsonschema:"Optional library ID for per-library networkMode update"`
	DefaultNetworkMode     op.PatchField[string] `json:"defaultNetworkMode,omitzero" jsonschema:"Global default network mode: offline, no_upstream, identifiers_only, identifiers_and_title"`
	LibraryNetworkMode     op.PatchField[string] `json:"libraryNetworkMode,omitzero" jsonschema:"Per-library override mode: offline, no_upstream, identifiers_only, identifiers_and_title"`
	ScrapeIdentifier       op.PatchField[bool]   `json:"scrapeIdentifier,omitzero" jsonschema:"Enable DOI/arXiv identifier lookup"`
	ScrapeTitle            op.PatchField[bool]   `json:"scrapeTitle,omitzero" jsonschema:"Enable title/author metadata queries"`
	DownloadPDF            op.PatchField[bool]   `json:"downloadPdf,omitzero" jsonschema:"Enable open-access PDF downloads"`
	LayoutParse            op.PatchField[bool]   `json:"layoutParse,omitzero" jsonschema:"Enable external PDF layout parser"`
	Embedding              op.PatchField[bool]   `json:"embedding,omitzero" jsonschema:"Enable external embedding service"`
	Extract                op.PatchField[bool]   `json:"extract,omitzero" jsonschema:"Enable external LLM structured extraction"`
	UpdateCheck            op.PatchField[bool]   `json:"updateCheck,omitzero" jsonschema:"Enable update check requests"`
	CrossrefMailto         op.PatchField[string] `json:"crossrefMailto,omitzero" jsonschema:"Polite Crossref contact email"`
	ExpectedConfigRevision string                `json:"expectedConfigRevision,omitzero" jsonschema:"Optional expected config revision hash"`
	ExpectedPolicyRevision *int64                `json:"expectedPolicyRevision,omitzero" jsonschema:"Optional expected device policy revision"`
}

// PrivacySetOut is the output for privacy.set.
type PrivacySetOut struct {
	State   PrivacyGetOut     `json:"state"`
	DryRun  bool              `json:"dryRun,omitzero"`
	Changes []op.DryRunChange `json:"changes,omitzero"`
}

// ApprovalListIn is the input for approval.list.
type ApprovalListIn struct {
	LibraryID      string `json:"libraryId,omitzero" jsonschema:"Library ID (defaults to caller library)"`
	IncludeRevoked bool   `json:"includeRevoked,omitzero" jsonschema:"Include revoked approvals"`
}

// ApprovalListOut is the output for approval.list.
type ApprovalListOut struct {
	Items          []device.OutboundApproval `json:"items"`
	PolicyRevision int64                     `json:"policyRevision"`
}

// ApprovalGrantIn is the input for approval.grant.
type ApprovalGrantIn struct {
	IdempotentMeta
	LibraryID string `json:"libraryId,omitzero" jsonschema:"Library ID (defaults to caller library)"`
	Purpose   string `json:"purpose" jsonschema:"Approval purpose (e.g. llm, embedding, parse, site_scrape, sync)"`
	TargetURL string `json:"targetUrl" jsonschema:"Target endpoint URL or origin"`
}

// ApprovalGrantOut is the output for approval.grant.
type ApprovalGrantOut struct {
	Approval       *device.OutboundApproval `json:"approval,omitzero"`
	PolicyRevision int64                    `json:"policyRevision"`
	DryRun         bool                     `json:"dryRun,omitzero"`
	Changes        []op.DryRunChange        `json:"changes,omitzero"`
}

// ApprovalRevokeIn is the input for approval.revoke.
type ApprovalRevokeIn struct {
	IdempotentMeta
	ApprovalID string `json:"approvalId,omitzero" jsonschema:"Explicit approval ID to revoke"`
	LibraryID  string `json:"libraryId,omitzero" jsonschema:"Library ID when revoking by targetUrl"`
	Purpose    string `json:"purpose,omitzero" jsonschema:"Purpose when revoking by targetUrl"`
	TargetURL  string `json:"targetUrl,omitzero" jsonschema:"Target URL when revoking by targetUrl"`
}

// ApprovalDenyIn is the input for approval.deny.
type ApprovalDenyIn struct {
	IdempotentMeta
	LibraryID string `json:"libraryId,omitzero" jsonschema:"Library ID (defaults to caller library)"`
	Purpose   string `json:"purpose" jsonschema:"Approval purpose (e.g. llm, metadata, oa_pdf, site_scrape, sync)"`
	TargetURL string `json:"targetUrl" jsonschema:"Target endpoint URL or origin"`
}

// ApprovalDenyOut is the output for approval.deny.
type ApprovalDenyOut struct {
	Changed        bool              `json:"changed"`
	PolicyRevision int64             `json:"policyRevision"`
	DryRun         bool              `json:"dryRun,omitzero"`
	Changes        []op.DryRunChange `json:"changes,omitzero"`
}

// ApprovalRevokeOut is the output for approval.revoke.
type ApprovalRevokeOut struct {
	Revoked        bool              `json:"revoked"`
	PolicyRevision int64             `json:"policyRevision"`
	DryRun         bool              `json:"dryRun,omitzero"`
	Changes        []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterPrivacy registers privacy.* and approval.* operations on r.
func RegisterPrivacy(r *op.Registry, deps PrivacyDeps) error {
	if deps.memReceipts == nil {
		deps.memReceipts = newMemReceiptStore()
	}
	if err := op.Register(r, op.Spec{
		Name:           "privacy.get",
		Description:    "Inspect current global and per-library network privacy mode and feature switches.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_privacy",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in PrivacyGetIn) (PrivacyGetOut, error) {
		return handlePrivacyGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "privacy.set",
		Description:    "Update global or per-library network privacy mode and outbound feature switches.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in PrivacySetIn) (PrivacySetOut, error) {
		return handlePrivacySet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "approval.list",
		Description:    "List confirmed outbound non-loopback endpoint and host approvals.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in ApprovalListIn) (ApprovalListOut, error) {
		if deps.Device == nil {
			return ApprovalListOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		libID, err := resolvePrivacyLibraryID(ctx, deps.Device, caller, in.LibraryID, true)
		if err != nil {
			return ApprovalListOut{}, err
		}
		items, err := deps.Device.ListOutboundApprovals(ctx, libID, in.IncludeRevoked)
		if err != nil {
			return ApprovalListOut{}, mapDeviceErr(err)
		}
		if items == nil {
			items = []device.OutboundApproval{}
		}
		rev, _ := deps.Device.PolicyRevision(ctx)
		return ApprovalListOut{Items: items, PolicyRevision: rev}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "approval.grant",
		Description:    "Approve an external endpoint URL or host for a library outbound purpose.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in ApprovalGrantIn) (ApprovalGrantOut, error) {
		if deps.Device == nil {
			return ApprovalGrantOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		purpose := strings.TrimSpace(in.Purpose)
		target := strings.TrimSpace(in.TargetURL)
		libID, err := resolvePrivacyLibraryID(ctx, deps.Device, caller, in.LibraryID, true)
		if err != nil {
			return ApprovalGrantOut{}, err
		}
		if libID == "" || purpose == "" || target == "" {
			return ApprovalGrantOut{}, errs.New(errs.CodeInvalidArgument, "libraryId, purpose, and targetUrl are required")
		}
		if in.DryRun {
			rev, _ := deps.Device.PolicyRevision(ctx)
			return ApprovalGrantOut{
				PolicyRevision: rev,
				DryRun:         true,
				Changes: []op.DryRunChange{{
					Kind:   "create",
					Target: target,
					Detail: fmt.Sprintf("approve %s outbound access for library %s", purpose, libID),
				}},
			}, nil
		}
		rec, err := deps.Device.ApproveOutbound(ctx, libID, purpose, target)
		if err != nil {
			return ApprovalGrantOut{}, mapDeviceErr(err)
		}
		rev, _ := deps.Device.PolicyRevision(ctx)
		emitDomainEvent(deps.Bus, event.DomainConfig)
		return ApprovalGrantOut{Approval: &rec, PolicyRevision: rev}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "approval.deny",
		Description:    "Record that a target origin is denied for a library outbound purpose, in one step: an active approval is revoked, otherwise a revoked record is stored. Never creates an active approval.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in ApprovalDenyIn) (ApprovalDenyOut, error) {
		if deps.Device == nil {
			return ApprovalDenyOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		purpose := strings.TrimSpace(in.Purpose)
		target := strings.TrimSpace(in.TargetURL)
		libID, err := resolvePrivacyLibraryID(ctx, deps.Device, caller, in.LibraryID, true)
		if err != nil {
			return ApprovalDenyOut{}, err
		}
		if libID == "" || purpose == "" || target == "" {
			return ApprovalDenyOut{}, errs.New(errs.CodeInvalidArgument, "libraryId, purpose, and targetUrl are required")
		}
		if in.DryRun {
			rev, _ := deps.Device.PolicyRevision(ctx)
			return ApprovalDenyOut{
				PolicyRevision: rev,
				DryRun:         true,
				Changes: []op.DryRunChange{{
					Kind:   "update",
					Target: target,
					Detail: fmt.Sprintf("deny %s outbound access for library %s", purpose, libID),
				}},
			}, nil
		}
		changed, err := deps.Device.DenyOutbound(ctx, libID, purpose, target)
		if err != nil {
			return ApprovalDenyOut{}, mapDeviceErr(err)
		}
		rev, _ := deps.Device.PolicyRevision(ctx)
		if changed {
			emitDomainEvent(deps.Bus, event.DomainConfig)
		}
		return ApprovalDenyOut{Changed: changed, PolicyRevision: rev}, nil
	}); err != nil {
		return err
	}

	if err := registerMCPPolicy(r, deps); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "approval.revoke",
		Description:    "Revoke a previously granted outbound approval by ID or target URL.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in ApprovalRevokeIn) (ApprovalRevokeOut, error) {
		if deps.Device == nil {
			return ApprovalRevokeOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		approvalID := strings.TrimSpace(in.ApprovalID)
		if approvalID == "" && (strings.TrimSpace(in.Purpose) == "" || strings.TrimSpace(in.TargetURL) == "") {
			return ApprovalRevokeOut{}, errs.New(errs.CodeInvalidArgument, "approvalId or (purpose + targetUrl) is required")
		}
		libID, err := resolvePrivacyLibraryID(ctx, deps.Device, caller, in.LibraryID, approvalID == "")
		if err != nil {
			return ApprovalRevokeOut{}, err
		}
		if approvalID != "" && libID != "" {
			if err := verifyApprovalBelongsToLibrary(ctx, deps.Device, approvalID, libID); err != nil {
				return ApprovalRevokeOut{}, err
			}
		}
		if in.DryRun {
			rev, _ := deps.Device.PolicyRevision(ctx)
			target := approvalID
			if target == "" {
				target = in.TargetURL
			}
			return ApprovalRevokeOut{
				Revoked:        false,
				PolicyRevision: rev,
				DryRun:         true,
				Changes: []op.DryRunChange{{
					Kind:   "delete",
					Target: target,
					Detail: "revoke outbound approval",
				}},
			}, nil
		}
		if approvalID != "" {
			if err := deps.Device.RevokeOutboundApproval(ctx, approvalID); err != nil {
				return ApprovalRevokeOut{}, mapDeviceErr(err)
			}
			rev, _ := deps.Device.PolicyRevision(ctx)
			emitDomainEvent(deps.Bus, event.DomainConfig)
			return ApprovalRevokeOut{Revoked: true, PolicyRevision: rev}, nil
		}
		revoked, err := deps.Device.RevokeOutboundByTarget(ctx, libID, strings.TrimSpace(in.Purpose), strings.TrimSpace(in.TargetURL))
		if err != nil {
			return ApprovalRevokeOut{}, mapDeviceErr(err)
		}
		rev, _ := deps.Device.PolicyRevision(ctx)
		if revoked {
			emitDomainEvent(deps.Bus, event.DomainConfig)
		}
		return ApprovalRevokeOut{Revoked: revoked, PolicyRevision: rev}, nil
	})
}

func handlePrivacyGet(ctx context.Context, deps PrivacyDeps, caller op.Caller, in PrivacyGetIn) (PrivacyGetOut, error) {
	out := PrivacyGetOut{
		DefaultNetworkMode: "standard",
		EffectiveMode:      "standard",
	}
	if deps.Config != nil {
		snap := deps.Config.Snapshot()
		p := snap.Config.Privacy
		if p.DefaultNetworkMode != "" {
			out.DefaultNetworkMode = string(p.DefaultNetworkMode)
			out.EffectiveMode = string(p.DefaultNetworkMode)
		}
		out.ConfigRevision = snap.Revision
		out.Features = PrivacyFeaturesView{
			ScrapeIdentifier: p.ScrapeIdentifier,
			ScrapeTitle:      p.ScrapeTitle,
			DownloadPDF:      p.DownloadPDF,
			LayoutParse:      p.LayoutParse,
			Embedding:        p.Embedding,
			Extract:          p.Extract,
			UpdateCheck:      p.UpdateCheck,
			CrossrefMailto:   p.CrossrefMailto,
		}
	}
	if deps.Device != nil {
		rev, err := deps.Device.PolicyRevision(ctx)
		if err != nil {
			return PrivacyGetOut{}, mapDeviceErr(err)
		}
		out.PolicyRevision = rev
		libID, err := resolvePrivacyLibraryID(ctx, deps.Device, caller, in.LibraryID, caller.IsRemote())
		if err != nil {
			return PrivacyGetOut{}, err
		}
		if libID != "" {
			lb, err := deps.Device.GetLibrary(ctx, libID)
			if err != nil {
				return PrivacyGetOut{}, mapDeviceErr(err)
			}
			out.LibraryNetworkMode = string(lb.NetworkMode)
			if lb.NetworkMode != "" {
				out.EffectiveMode = string(lb.NetworkMode)
			}
		}
	} else if caller.IsRemote() && strings.TrimSpace(in.LibraryID) != "" && strings.TrimSpace(in.LibraryID) != strings.TrimSpace(caller.LibraryID) {
		return PrivacyGetOut{}, errs.New(errs.CodePolicyDenied, "libraryId does not match caller library")
	}
	return out, nil
}

func handlePrivacySet(ctx context.Context, deps PrivacyDeps, caller op.Caller, in PrivacySetIn) (PrivacySetOut, error) {
	cfgChanges := make(map[string]any)
	var preview []op.DryRunChange

	if in.DefaultNetworkMode.Set {
		if in.DefaultNetworkMode.Clear || !isValidNetworkModeStr(in.DefaultNetworkMode.Value, false) {
			return PrivacySetOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid defaultNetworkMode %q", in.DefaultNetworkMode.Value))
		}
		cfgChanges["privacy.default_network_mode"] = in.DefaultNetworkMode.Value
		preview = append(preview, op.DryRunChange{Kind: "update", Target: "privacy.default_network_mode", Detail: in.DefaultNetworkMode.Value})
	}
	addBool := func(f op.PatchField[bool], key string) {
		if f.Set && !f.Clear {
			cfgChanges[key] = f.Value
			preview = append(preview, op.DryRunChange{Kind: "update", Target: key, Detail: fmt.Sprintf("%v", f.Value)})
		}
	}
	addBool(in.ScrapeIdentifier, "privacy.scrape_identifier")
	addBool(in.ScrapeTitle, "privacy.scrape_title")
	addBool(in.DownloadPDF, "privacy.download_pdf")
	addBool(in.LayoutParse, "privacy.layout_parse")
	addBool(in.Embedding, "privacy.embedding")
	addBool(in.Extract, "privacy.extract")
	addBool(in.UpdateCheck, "privacy.update_check")
	if in.CrossrefMailto.Set {
		v := ""
		if !in.CrossrefMailto.Clear {
			v = in.CrossrefMailto.Value
		}
		cfgChanges["privacy.crossref_mailto"] = v
		preview = append(preview, op.DryRunChange{Kind: "update", Target: "privacy.crossref_mailto", Detail: v})
	}

	var libID string
	var libMode device.NetworkMode
	hasLibChange := false
	if in.LibraryNetworkMode.Set {
		if in.LibraryNetworkMode.Clear || !isValidNetworkModeStr(in.LibraryNetworkMode.Value, true) {
			return PrivacySetOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid libraryNetworkMode %q", in.LibraryNetworkMode.Value))
		}
		libID = strings.TrimSpace(in.LibraryID)
		if libID == "" {
			libID = caller.LibraryID
		}
		if libID == "" {
			return PrivacySetOut{}, errs.New(errs.CodeInvalidArgument, "libraryId is required when setting libraryNetworkMode")
		}
		libMode = device.NetworkMode(in.LibraryNetworkMode.Value)
		hasLibChange = true
		preview = append(preview, op.DryRunChange{Kind: "update", Target: libID, Detail: "networkMode=" + in.LibraryNetworkMode.Value})
	}

	if len(cfgChanges) == 0 && !hasLibChange {
		return PrivacySetOut{}, errs.New(errs.CodeInvalidArgument, "no privacy changes supplied")
	}

	if len(cfgChanges) > 0 && deps.Config == nil {
		return PrivacySetOut{}, errs.New(errs.CodeUnavailable, "config manager is not configured")
	}
	if hasLibChange && deps.Device == nil {
		return PrivacySetOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}

	preValidate := func() (expCfgRev string, resolvedLibID string, prevLibMode device.NetworkMode, err error) {
		if len(cfgChanges) > 0 {
			expCfgRev = strings.TrimSpace(in.ExpectedConfigRevision)
			if expCfgRev == "" {
				expCfgRev = deps.Config.Snapshot().Revision
			}
			if _, err := deps.Config.PreviewApply(ctx, cfgChanges, expCfgRev); err != nil {
				return "", "", "", err
			}
		}
		if hasLibChange || (deps.Device != nil && strings.TrimSpace(in.LibraryID) != "") {
			targetID, rerr := resolvePrivacyLibraryID(ctx, deps.Device, caller, in.LibraryID, hasLibChange)
			if rerr != nil {
				return "", "", "", rerr
			}
			resolvedLibID = targetID
			if hasLibChange {
				lb, err := deps.Device.GetLibrary(ctx, resolvedLibID)
				if err != nil {
					return "", "", "", mapDeviceErr(err)
				}
				resolvedLibID = lb.ID
				prevLibMode = lb.NetworkMode
			}
		}
		if deps.Device != nil && in.ExpectedPolicyRevision != nil {
			actualRev, err := deps.Device.PolicyRevision(ctx)
			if err != nil {
				return "", "", "", mapDeviceErr(err)
			}
			if err := op.CheckRevision(in.ExpectedPolicyRevision, actualRev); err != nil {
				return "", "", "", err
			}
		}
		return expCfgRev, resolvedLibID, prevLibMode, nil
	}

	if in.DryRun {
		_, resolvedLibID, _, err := preValidate()
		if err != nil {
			return PrivacySetOut{}, err
		}
		stateLibID := libID
		if resolvedLibID != "" {
			stateLibID = resolvedLibID
		}
		cur, err := handlePrivacyGet(ctx, deps, caller, PrivacyGetIn{LibraryID: stateLibID})
		if err != nil {
			return PrivacySetOut{}, err
		}
		return PrivacySetOut{State: cur, DryRun: true, Changes: preview}, nil
	}

	inputHash, err := hashOpInput(struct {
		LibraryID              string
		CfgChanges             map[string]any
		LibraryNetworkMode     string
		ExpectedConfigRevision string
		ExpectedPolicyRevision *int64
	}{libID, cfgChanges, string(libMode), in.ExpectedConfigRevision, in.ExpectedPolicyRevision})
	if err != nil {
		return PrivacySetOut{}, err
	}

	out, replayed, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "privacy.set", in.IdempotentMeta),
		inputHash,
		func() (PrivacySetOut, PrivacySetOut, error) {
			expCfgRev, resolvedLibID, prevLibMode, err := preValidate()
			if err != nil {
				return PrivacySetOut{}, PrivacySetOut{}, err
			}
			if hasLibChange {
				if _, err := deps.Device.UpdateLibraryNetworkModeChecked(ctx, resolvedLibID, libMode, in.ExpectedPolicyRevision); err != nil {
					return PrivacySetOut{}, PrivacySetOut{}, mapDeviceErr(err)
				}
			}
			if len(cfgChanges) > 0 {
				if _, err := deps.Config.Apply(ctx, cfgChanges, expCfgRev); err != nil {
					if hasLibChange {
						_ = deps.Device.UpdateLibraryNetworkMode(ctx, resolvedLibID, prevLibMode)
					}
					return PrivacySetOut{}, PrivacySetOut{}, err
				}
			}

			stateLibID := libID
			if resolvedLibID != "" {
				stateLibID = resolvedLibID
			}
			state, err := handlePrivacyGet(ctx, deps, caller, PrivacyGetIn{LibraryID: stateLibID})
			if err != nil {
				return PrivacySetOut{}, PrivacySetOut{}, err
			}
			res := PrivacySetOut{State: state}
			return res, res, nil
		},
	)
	if err != nil {
		return PrivacySetOut{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Bus, event.DomainConfig)
	}
	return out, nil
}

func isValidNetworkModeStr(raw string, libraryScoped bool) bool {
	if libraryScoped {
		switch device.NetworkMode(raw) {
		case device.NetworkOffline, device.NetworkNoUpstream, device.NetworkIdentifiersOnly, device.NetworkIdentifiersAndTitle:
			return true
		default:
			return false
		}
	}
	switch raw {
	case "offline", "no_upstream", "identifiers_only", "identifiers_and_title", "standard", "unrestricted":
		return true
	default:
		return false
	}
}

func resolvePrivacyLibraryID(ctx context.Context, dev PrivacyDeviceStore, caller op.Caller, explicit string, required bool) (string, error) {
	callerRaw := strings.TrimSpace(caller.LibraryID)
	explicitRaw := strings.TrimSpace(explicit)

	var callerCanonical string
	if callerRaw != "" {
		if dev != nil {
			cb, err := dev.GetLibrary(ctx, callerRaw)
			if err == nil {
				callerCanonical = cb.ID
			} else if !errors.Is(err, device.ErrNotFound) {
				return "", mapDeviceErr(err)
			} else if explicitRaw == "" {
				return "", mapDeviceErr(err)
			}
		} else {
			callerCanonical = callerRaw
		}
	} else if caller.IsRemote() {
		return "", errs.New(errs.CodeUnauthenticated, "missing bound library for remote caller")
	}

	if explicitRaw != "" {
		if dev != nil {
			eb, err := dev.GetLibrary(ctx, explicitRaw)
			if err != nil {
				return "", mapDeviceErr(err)
			}
			if callerCanonical != "" && eb.ID != callerCanonical {
				return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match caller library", explicitRaw))
			}
			if callerRaw != "" && callerCanonical == "" && explicitRaw != callerRaw && eb.ID != callerRaw {
				return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match caller library", explicitRaw))
			}
			return eb.ID, nil
		}
		if callerCanonical != "" && explicitRaw != callerCanonical {
			return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match caller library", explicitRaw))
		}
		return explicitRaw, nil
	}

	if callerCanonical == "" && required {
		return "", errs.New(errs.CodeInvalidArgument, "libraryId is required")
	}
	return callerCanonical, nil
}

func verifyApprovalBelongsToLibrary(ctx context.Context, dev PrivacyDeviceStore, approvalID, libraryID string) error {
	libApprovals, err := dev.ListOutboundApprovals(ctx, libraryID, true)
	if err != nil {
		return mapDeviceErr(err)
	}
	for _, a := range libApprovals {
		if a.ID == approvalID {
			return nil
		}
	}
	allApprovals, err := dev.ListOutboundApprovals(ctx, "", true)
	if err != nil {
		return mapDeviceErr(err)
	}
	for _, a := range allApprovals {
		if a.ID == approvalID {
			return errs.New(errs.CodePolicyDenied, fmt.Sprintf("approval %q does not belong to caller library", approvalID))
		}
	}
	return errs.New(errs.CodeNotFound, fmt.Sprintf("device: not found: approval %q", approvalID))
}

func mapDeviceErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, device.ErrNotFound):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, device.ErrInvalidArgument):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, device.ErrAlreadyExists):
		return errs.Wrap(errs.CodeAlreadyExists, err.Error(), err)
	case errors.Is(err, device.ErrRevisionConflict):
		return errs.Wrap(errs.CodeRevisionConflict, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}

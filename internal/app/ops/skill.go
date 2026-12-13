package ops

import (
	"context"
	"errors"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/skill"
	"github.com/signalridge/armari/internal/platform/errs"
)

// SkillDeps configures skill.* operation dependencies.
type SkillDeps struct {
	CommonDeps
}

// SkillListIn is the input for skill.list.
type SkillListIn struct {
	Scope      string `json:"scope,omitzero" jsonschema:"Target skill scope: user (default ~/.claude/skills) or project"`
	ProjectDir string `json:"projectDir,omitzero" armari:"localPath" jsonschema:"Project root directory when scope=project"`
	TargetDir  string `json:"targetDir,omitzero" armari:"localPath" jsonschema:"Optional explicit skills directory override"`
}

// SkillListOut is the output for skill.list.
type SkillListOut struct {
	TargetDir string         `json:"targetDir,omitzero"`
	Items     []skill.Status `json:"items"`
}

// SkillInstallIn is the input for skill.install (M-P-26).
type SkillInstallIn struct {
	IdempotentMeta
	Scope      string   `json:"scope,omitzero" jsonschema:"Target skill scope: user (default ~/.claude/skills) or project"`
	ProjectDir string   `json:"projectDir,omitzero" armari:"localPath" jsonschema:"Project root directory when scope=project"`
	TargetDir  string   `json:"targetDir,omitzero" jsonschema:"Optional explicit skills directory override"`
	Skills     []string `json:"skills,omitzero" jsonschema:"Optional subset of built-in skill IDs (default installs all read-only skills)"`
}

// SkillInstallOut is the output for skill.install.
type SkillInstallOut struct {
	TargetDir         string            `json:"targetDir,omitzero"`
	Installed         []string          `json:"installed"`
	WriteToolsEnabled bool              `json:"writeToolsEnabled"`
	DryRun            bool              `json:"dryRun,omitzero"`
	Changes           []op.DryRunChange `json:"changes,omitzero"`
}

// SkillUninstallIn is the input for skill.uninstall (M-P-26).
type SkillUninstallIn struct {
	IdempotentMeta
	Scope      string   `json:"scope,omitzero" jsonschema:"Target skill scope: user (default ~/.claude/skills) or project"`
	ProjectDir string   `json:"projectDir,omitzero" armari:"localPath" jsonschema:"Project root directory when scope=project"`
	TargetDir  string   `json:"targetDir,omitzero" jsonschema:"Optional explicit skills directory override"`
	Skills     []string `json:"skills,omitzero" jsonschema:"Optional subset of built-in skill IDs (default removes all installed Armari skills)"`
}

// SkillUninstallOut is the output for skill.uninstall.
type SkillUninstallOut struct {
	TargetDir string            `json:"targetDir,omitzero"`
	Removed   []string          `json:"removed"`
	DryRun    bool              `json:"dryRun,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterSkill registers skill.list, skill.install, and skill.uninstall on r.
func RegisterSkill(r *op.Registry, deps SkillDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "skill.list",
		Description:    "List Armari's built-in read-only Agent Skills and their Claude Code installation status.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(_ context.Context, _ op.Caller, in SkillListIn) (SkillListOut, error) {
		return handleSkillList(in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "skill.install",
		Description:    "Explicitly install Armari's read-only Agent Skills for Claude Code without enabling write tools.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in SkillInstallIn) (SkillInstallOut, error) {
		return handleSkillInstall(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "skill.uninstall",
		Description:    "Explicitly uninstall Armari's read-only Agent Skills from Claude Code without altering MCP config.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in SkillUninstallIn) (SkillUninstallOut, error) {
		return handleSkillUninstall(ctx, deps, caller, in)
	})
}

func handleSkillList(in SkillListIn) (SkillListOut, error) {
	targetOpts := skill.TargetOptions{
		Scope:      strings.TrimSpace(in.Scope),
		ProjectDir: strings.TrimSpace(in.ProjectDir),
		TargetDir:  strings.TrimSpace(in.TargetDir),
	}
	targetDir, err := skill.ResolveSkillsDir(targetOpts)
	if err != nil {
		return SkillListOut{}, mapSkillErr(err)
	}
	items, err := skill.List(targetOpts)
	if err != nil {
		return SkillListOut{}, mapSkillErr(err)
	}
	return SkillListOut{
		TargetDir: targetDir,
		Items:     items,
	}, nil
}

func handleSkillInstall(ctx context.Context, deps SkillDeps, caller op.Caller, in SkillInstallIn) (SkillInstallOut, error) {
	if err := requireTxDB(deps.DB); err != nil {
		return SkillInstallOut{}, err
	}
	opts := skill.InstallOptions{
		TargetOptions: skill.TargetOptions{
			Scope:      strings.TrimSpace(in.Scope),
			ProjectDir: strings.TrimSpace(in.ProjectDir),
			TargetDir:  strings.TrimSpace(in.TargetDir),
		},
		Skills: in.Skills,
		DryRun: in.DryRun,
	}
	if in.DryRun {
		res, err := skill.Install(opts)
		if err != nil {
			return SkillInstallOut{}, mapSkillErr(err)
		}
		changes := make([]op.DryRunChange, 0, len(res.Installed))
		for _, id := range res.Installed {
			changes = append(changes, op.DryRunChange{
				Kind:   "installSkill",
				Target: id,
				Detail: "install read-only skill (write tools stay disabled)",
			})
		}
		return SkillInstallOut{
			TargetDir:         res.TargetDir,
			Installed:         res.Installed,
			WriteToolsEnabled: false,
			DryRun:            true,
			Changes:           changes,
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		Scope, ProjectDir, TargetDir string
		Skills                       []string
	}{opts.Scope, opts.ProjectDir, opts.TargetDir, opts.Skills})
	if err != nil {
		return SkillInstallOut{}, err
	}

	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		nil,
		newIdempotentReceiptKey(caller, "skill.install", in.IdempotentMeta),
		inputHash,
		func() (SkillInstallOut, SkillInstallOut, error) {
			res, err := skill.Install(opts)
			if err != nil {
				return SkillInstallOut{}, SkillInstallOut{}, mapSkillErr(err)
			}
			out := SkillInstallOut{
				TargetDir:         res.TargetDir,
				Installed:         res.Installed,
				WriteToolsEnabled: false,
			}
			return out, out, nil
		},
	)
	return out, err
}

func handleSkillUninstall(ctx context.Context, deps SkillDeps, caller op.Caller, in SkillUninstallIn) (SkillUninstallOut, error) {
	if err := requireTxDB(deps.DB); err != nil {
		return SkillUninstallOut{}, err
	}
	opts := skill.UninstallOptions{
		TargetOptions: skill.TargetOptions{
			Scope:      strings.TrimSpace(in.Scope),
			ProjectDir: strings.TrimSpace(in.ProjectDir),
			TargetDir:  strings.TrimSpace(in.TargetDir),
		},
		Skills: in.Skills,
		DryRun: in.DryRun,
	}
	if in.DryRun {
		res, err := skill.Uninstall(opts)
		if err != nil {
			return SkillUninstallOut{}, mapSkillErr(err)
		}
		changes := make([]op.DryRunChange, 0, len(res.Removed))
		for _, id := range res.Removed {
			changes = append(changes, op.DryRunChange{
				Kind:   "uninstallSkill",
				Target: id,
				Detail: "remove installed Armari skill",
			})
		}
		return SkillUninstallOut{
			TargetDir: res.TargetDir,
			Removed:   res.Removed,
			DryRun:    true,
			Changes:   changes,
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		Scope, ProjectDir, TargetDir string
		Skills                       []string
	}{opts.Scope, opts.ProjectDir, opts.TargetDir, opts.Skills})
	if err != nil {
		return SkillUninstallOut{}, err
	}

	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		nil,
		newIdempotentReceiptKey(caller, "skill.uninstall", in.IdempotentMeta),
		inputHash,
		func() (SkillUninstallOut, SkillUninstallOut, error) {
			res, err := skill.Uninstall(opts)
			if err != nil {
				return SkillUninstallOut{}, SkillUninstallOut{}, mapSkillErr(err)
			}
			out := SkillUninstallOut{
				TargetDir: res.TargetDir,
				Removed:   res.Removed,
			}
			return out, out, nil
		},
	)
	return out, err
}

func mapSkillErr(err error) error {
	switch {
	case errors.Is(err, skill.ErrUnknownSkill), errors.Is(err, skill.ErrInvalidTarget):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}

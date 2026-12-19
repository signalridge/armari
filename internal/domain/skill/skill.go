// Package skill embeds and manages Armari's two read-only Agent Skills for
// Claude Code (cited answers and folder review) without ever enabling write tools (M-P-26).
package skill

import (
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

//go:embed skills/*/SKILL.md
var embeddedSkillsFS embed.FS

// Built-in skill identifiers (M-P-26).
const (
	SkillCitedAnswers = "armari-cited-answers"
	SkillFolderReview = "armari-folder-review"
)

var (
	// ErrUnknownSkill indicates an unrecognized skill identifier.
	ErrUnknownSkill = errors.New("skill: unknown skill")
	// ErrInvalidTarget indicates an invalid installation scope or target directory.
	ErrInvalidTarget = errors.New("skill: invalid target directory or scope")
)

// Spec describes one built-in read-only Agent Skill.
type Spec struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	ReadOnly     bool     `json:"readOnly"`
	AllowedTools []string `json:"allowedTools"`
	Markdown     string   `json:"-"`
}

// Status pairs a built-in Skill Spec with its installation status on disk.
type Status struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	ReadOnly     bool     `json:"readOnly"`
	AllowedTools []string `json:"allowedTools"`
	Installed    bool     `json:"installed"`
	InstallPath  string   `json:"installPath,omitempty"`
}

// TargetOptions selects the Claude Code skills directory to inspect or modify.
type TargetOptions struct {
	Scope      string // "user" (default: ~/.claude/skills) or "project" (<ProjectDir>/.claude/skills)
	ProjectDir string
	TargetDir  string // Explicit target directory override (takes precedence)
}

// ListOptions configures List.
type ListOptions = TargetOptions

// InstallOptions configures Install.
type InstallOptions struct {
	TargetOptions
	Skills []string // Optional subset of built-in skill IDs; empty installs all.
	DryRun bool
}

// InstallResult describes the result of Install.
type InstallResult struct {
	TargetDir         string   `json:"targetDir"`
	Installed         []string `json:"installed"`
	WriteToolsEnabled bool     `json:"writeToolsEnabled"`
	DryRun            bool     `json:"dryRun,omitempty"`
}

// UninstallOptions configures Uninstall.
type UninstallOptions struct {
	TargetOptions
	Skills []string // Optional subset of built-in skill IDs; empty removes all installed built-in skills.
	DryRun bool
}

// UninstallResult describes the result of Uninstall.
type UninstallResult struct {
	TargetDir string   `json:"targetDir"`
	Removed   []string `json:"removed"`
	DryRun    bool     `json:"dryRun,omitempty"`
}

type builtinDef struct {
	id          string
	title       string
	description string
	tools       []string
}

var builtinDefs = []builtinDef{
	{
		id:          SkillCitedAnswers,
		title:       "引用回答 / Cited Answers",
		description: "Answer research questions strictly from the Armari library using read-only MCP tools with [citationKey] and armari:// links.",
		tools: []string{
			"search_papers",
			"get_paper",
			"get_paper_outline",
			"read_paper",
			"search_in_paper",
			"list_annotations",
			"list_notes",
			"get_extraction",
			"list_references",
			"find_related",
			"check_citations",
		},
	},
	{
		id:          SkillFolderReview,
		title:       "文件夹综述 / Folder Review",
		description: "Synthesize a structured literature review for an Armari folder using read-only MCP tools with per-claim citations and armari:// links.",
		tools: []string{
			"list_collections",
			"list_papers",
			"get_paper",
			"search_papers",
			"get_paper_outline",
			"read_paper",
			"search_in_paper",
			"list_annotations",
			"list_notes",
			"get_extraction",
			"list_references",
			"list_tags",
			"export_citations",
		},
	},
}

// BuiltinSkills returns Armari's embedded read-only Agent Skills.
func BuiltinSkills() []Spec {
	out := make([]Spec, 0, len(builtinDefs))
	for _, def := range builtinDefs {
		raw, err := embeddedSkillsFS.ReadFile("skills/" + def.id + "/SKILL.md")
		md := ""
		if err == nil {
			md = string(raw)
		}
		out = append(out, Spec{
			ID:           def.id,
			Title:        def.title,
			Description:  def.description,
			ReadOnly:     true,
			AllowedTools: append([]string(nil), def.tools...),
			Markdown:     md,
		})
	}
	return out
}

// ResolveSkillsDir resolves the Claude Code skills installation directory.
func ResolveSkillsDir(opts TargetOptions) (string, error) {
	if override := strings.TrimSpace(opts.TargetDir); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("%w: resolve targetDir %q: %v", ErrInvalidTarget, override, err)
		}
		return filepath.Clean(abs), nil
	}

	scope := strings.ToLower(strings.TrimSpace(opts.Scope))
	if scope == "" {
		scope = "user"
	}
	switch scope {
	case "user":
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", fmt.Errorf("%w: resolve home directory: %v", ErrInvalidTarget, err)
		}
		return filepath.Join(home, ".claude", "skills"), nil
	case "project":
		proj := strings.TrimSpace(opts.ProjectDir)
		if proj == "" {
			return "", fmt.Errorf("%w: projectDir is required for project scope", ErrInvalidTarget)
		}
		abs, err := filepath.Abs(proj)
		if err != nil {
			return "", fmt.Errorf("%w: resolve projectDir %q: %v", ErrInvalidTarget, proj, err)
		}
		return filepath.Join(filepath.Clean(abs), ".claude", "skills"), nil
	default:
		return "", fmt.Errorf("%w: unsupported scope %q (want user or project)", ErrInvalidTarget, opts.Scope)
	}
}

func selectSkills(requested []string) ([]Spec, error) {
	all := BuiltinSkills()
	if len(requested) == 0 {
		return all, nil
	}
	byID := make(map[string]Spec, len(all))
	for _, s := range all {
		byID[s.ID] = s
	}
	var out []Spec
	seen := make(map[string]bool, len(requested))
	for _, raw := range requested {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		s, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownSkill, id)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return all, nil
	}
	return out, nil
}

// List reports all built-in read-only skills and whether each is installed in
// the resolved Claude Code skills directory.
func List(opts ListOptions) ([]Status, error) {
	targetDir, err := ResolveSkillsDir(opts)
	if err != nil {
		return nil, err
	}
	all := BuiltinSkills()
	out := make([]Status, 0, len(all))
	for _, s := range all {
		skillFile := filepath.Join(targetDir, s.ID, "SKILL.md")
		_, statErr := os.Stat(skillFile)
		installed := statErr == nil
		st := Status{
			ID:           s.ID,
			Title:        s.Title,
			Description:  s.Description,
			ReadOnly:     true,
			AllowedTools: append([]string(nil), s.AllowedTools...),
			Installed:    installed,
		}
		if installed {
			st.InstallPath = skillFile
		}
		out = append(out, st)
	}
	return out, nil
}

// Install explicitly writes the selected built-in read-only skills into
// `<skillsDir>/<skill-id>/SKILL.md` without modifying config.toml or enabling any write tools.
func Install(opts InstallOptions) (InstallResult, error) {
	selected, err := selectSkills(opts.Skills)
	if err != nil {
		return InstallResult{}, err
	}
	targetDir, err := ResolveSkillsDir(opts.TargetOptions)
	if err != nil {
		return InstallResult{}, err
	}

	installedIDs := make([]string, 0, len(selected))
	if opts.DryRun {
		for _, s := range selected {
			installedIDs = append(installedIDs, s.ID)
		}
		return InstallResult{
			TargetDir:         targetDir,
			Installed:         installedIDs,
			WriteToolsEnabled: false,
			DryRun:            true,
		}, nil
	}

	for _, s := range selected {
		if !s.ReadOnly || strings.TrimSpace(s.Markdown) == "" {
			return InstallResult{}, fmt.Errorf("skill %q is invalid or not read-only", s.ID)
		}
		skillDir := filepath.Join(targetDir, s.ID)
		if err := writeSkillAtomic(filepath.Join(skillDir, "SKILL.md"), []byte(s.Markdown)); err != nil {
			return InstallResult{}, fmt.Errorf("install skill %q: %w", s.ID, err)
		}
		installedIDs = append(installedIDs, s.ID)
	}
	return InstallResult{
		TargetDir:         targetDir,
		Installed:         installedIDs,
		WriteToolsEnabled: false,
	}, nil
}

// Uninstall explicitly removes installed Armari skills from the resolved Claude Code
// skills directory, leaving all non-Armari user skills untouched.
func Uninstall(opts UninstallOptions) (UninstallResult, error) {
	selected, err := selectSkills(opts.Skills)
	if err != nil {
		return UninstallResult{}, err
	}
	targetDir, err := ResolveSkillsDir(opts.TargetOptions)
	if err != nil {
		return UninstallResult{}, err
	}

	removed := make([]string, 0, len(selected))
	for _, s := range selected {
		skillDir := filepath.Join(targetDir, s.ID)
		skillFile := filepath.Join(skillDir, "SKILL.md")
		if _, statErr := os.Stat(skillFile); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return UninstallResult{}, fmt.Errorf("stat skill %q: %w", s.ID, statErr)
		}
		if !opts.DryRun {
			if err := os.Remove(skillFile); err != nil && !errors.Is(err, os.ErrNotExist) {
				return UninstallResult{}, fmt.Errorf("remove skill file %q: %w", skillFile, err)
			}
			// Remove the directory only if empty (will not delete user-created extra files).
			_ = os.Remove(skillDir)
		}
		removed = append(removed, s.ID)
	}
	return UninstallResult{
		TargetDir: targetDir,
		Removed:   removed,
		DryRun:    opts.DryRun,
	}, nil
}

func writeSkillAtomic(dstPath string, content []byte) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".armari-skill-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

var backtickToolRe = regexp.MustCompile("`([a-z]+_[a-z0-9_]+)`")

// ExtractReferencedTools returns the sorted unique snake_case MCP tool identifiers
// referenced in backticks inside a SKILL.md document, for contract drift tests.
func ExtractReferencedTools(markdown string) []string {
	matches := backtickToolRe.FindAllStringSubmatch(markdown, -1)
	seen := make(map[string]bool, len(matches))
	var out []string
	for _, m := range matches {
		name := m[1]
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

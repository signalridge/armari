package ops_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/skill"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

// TestAgentSkillsReferenceOnlyExistingReadOnlyMCPTools verifies M-P-26 and prevents
// skill/tool drift: every MCP tool referenced in the embedded SKILL.md files must
// exist in ContractRegistry() and have EffectRead (never write or network tools).
func TestAgentSkillsReferenceOnlyExistingReadOnlyMCPTools(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	byTool := make(map[string]*op.Operation)
	for _, entry := range reg.List() {
		if entry.Spec.Surfaces.MCP.Mode == op.SurfaceOff || entry.Spec.MCPTool == "" {
			continue
		}
		byTool[entry.Spec.MCPTool] = entry
	}

	skills := skill.BuiltinSkills()
	if len(skills) != 2 {
		t.Fatalf("expected 2 built-in skills, got %d", len(skills))
	}

	for _, sk := range skills {
		if !sk.ReadOnly {
			t.Fatalf("skill %q must be ReadOnly", sk.ID)
		}
		for _, tool := range sk.AllowedTools {
			entry, ok := byTool[tool]
			if !ok {
				t.Fatalf("skill %q AllowedTools references unknown or MCP-disabled tool %q", sk.ID, tool)
			}
			if entry.Spec.Effect != op.EffectRead {
				t.Fatalf("skill %q AllowedTools references non-read tool %q (effect=%s)", sk.ID, tool, entry.Spec.Effect)
			}
		}

		extracted := skill.ExtractReferencedTools(sk.Markdown)
		if len(extracted) == 0 {
			t.Fatalf("skill %q markdown referenced no MCP tools", sk.ID)
		}
		for _, tool := range extracted {
			entry, ok := byTool[tool]
			if !ok {
				t.Fatalf("skill %q SKILL.md references unknown or MCP-disabled tool %q", sk.ID, tool)
			}
			if entry.Spec.Effect != op.EffectRead {
				t.Fatalf("skill %q SKILL.md references non-read tool %q (effect=%s)", sk.ID, tool, entry.Spec.Effect)
			}
		}
		if strings.Contains(sk.Markdown, "attachmentId=") {
			t.Fatalf("skill %q SKILL.md must not instruct invalid armari://open?attachmentId=... links", sk.ID)
		}
		if !strings.Contains(sk.Markdown, "openUrl") {
			t.Fatalf("skill %q SKILL.md must reference server-provided openUrl", sk.ID)
		}
	}
}

func TestSkillOpsInstallUninstallNeverEnableWriteTools(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)

	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{DB: seeded.DB, LibraryDir: seeded.LibraryDir},
		Paper:  ops.PaperDeps{Papers: seeded.Library},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	// Missing DB fails closed for write ops instead of using volatile memory receipts.
	unwiredReg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	if _, err := unwiredReg.Invoke(ctx, localOwnerCaller(), "skill.install", mustMarshal(t, ops.SkillInstallIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "unwired-1"},
		TargetDir:      filepath.Join(t.TempDir(), ".claude", "skills"),
	})); !errors.Is(err, errs.New(errs.CodeUnavailable, "")) {
		t.Fatalf("expected CodeUnavailable when SkillDeps.DB is nil, got %v", err)
	}

	mcpDefaults := make(map[string]bool)
	for _, entry := range reg.List() {
		if entry.Spec.Surfaces.MCP.Mode == op.SurfaceOff || entry.Spec.MCPTool == "" {
			continue
		}
		mcpDefaults[entry.Spec.MCPTool] = entry.Spec.Effect == op.EffectRead
	}
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{
		ConfigPath:      cfgPath,
		MCPToolDefaults: mcpDefaults,
	})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer cfgMgr.Close()

	writeTools := []string{"create_note", "apply_tags", "add_to_collection", "import_file", "import_identifier"}
	for _, wt := range writeTools {
		if cfgMgr.Snapshot().Config.MCP.Tools[wt] {
			t.Fatalf("write tool %q unexpectedly enabled at baseline", wt)
		}
	}

	skillsDir := filepath.Join(t.TempDir(), ".claude", "skills")
	owner := localOwnerCaller()
	remote := remoteReadCaller()

	// Remote caller cannot list/install/uninstall local skills (enforced by registry LocalOnly).
	if _, err := reg.Invoke(ctx, remote, "skill.install", mustMarshal(t, ops.SkillInstallIn{
		TargetDir: skillsDir,
	})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for remote skill.install, got %v", err)
	}

	// scope="project" without projectDir must fail cleanly instead of reading daemon cwd.
	if _, err := reg.Invoke(ctx, owner, "skill.install", mustMarshal(t, ops.SkillInstallIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "proj-missing-dir"},
		Scope:          "project",
	})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("expected CodeInvalidArgument for scope=project without projectDir, got %v", err)
	}

	// Dry-run install does not touch disk.
	dryRes, err := reg.Invoke(ctx, owner, "skill.install", mustMarshal(t, ops.SkillInstallIn{
		IdempotentMeta: ops.IdempotentMeta{DryRun: true},
		TargetDir:      skillsDir,
	}))
	if err != nil || !dryRes.DryRun {
		t.Fatalf("skill.install dryRun failed: res=%+v err=%v", dryRes, err)
	}
	if _, err := os.Stat(skillsDir); !os.IsNotExist(err) {
		t.Fatalf("dryRun must not create %s", skillsDir)
	}

	// Install via op registry.
	instRes, err := reg.Invoke(ctx, owner, "skill.install", mustMarshal(t, ops.SkillInstallIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "skill-inst-1"},
		TargetDir:      skillsDir,
	}))
	if err != nil {
		t.Fatalf("skill.install: %v", err)
	}
	var instOut ops.SkillInstallOut
	_ = json.Unmarshal(instRes.JSON, &instOut)
	if len(instOut.Installed) != 2 || instOut.WriteToolsEnabled {
		t.Fatalf("unexpected SkillInstallOut: %+v", instOut)
	}

	// Durable SQLite receipt across daemon restarts (fresh registry on same DB):
	// reusing requestId with different input must return CodeRequestIDConflict (M-I-18).
	restartedReg := op.NewRegistry()
	if err := ops.RegisterSkill(restartedReg, ops.SkillDeps{CommonDeps: ops.CommonDeps{DB: seeded.DB}}); err != nil {
		t.Fatalf("RegisterSkill restart: %v", err)
	}
	if _, err := restartedReg.Invoke(ctx, owner, "skill.install", mustMarshal(t, ops.SkillInstallIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "skill-inst-1"},
		TargetDir:      filepath.Join(t.TempDir(), ".claude", "skills"),
	})); !errors.Is(err, errs.New(errs.CodeRequestIDConflict, "")) {
		t.Fatalf("expected CodeRequestIDConflict on restarted registry receipt collision, got %v", err)
	}

	// Config / MCP write tool toggles must remain completely untouched.
	for _, wt := range writeTools {
		if cfgMgr.Snapshot().Config.MCP.Tools[wt] {
			t.Fatalf("skill.install must NEVER enable write tool %q", wt)
		}
	}

	// List reports both installed.
	listRes, err := reg.Invoke(ctx, owner, "skill.list", mustMarshal(t, ops.SkillListIn{
		TargetDir: skillsDir,
	}))
	if err != nil {
		t.Fatalf("skill.list: %v", err)
	}
	var listOut ops.SkillListOut
	_ = json.Unmarshal(listRes.JSON, &listOut)
	if len(listOut.Items) != 2 || !listOut.Items[0].Installed || !listOut.Items[1].Installed {
		t.Fatalf("expected both skills installed in skill.list, got %+v", listOut)
	}

	// Uninstall cleans up both skills cleanly.
	unRes, err := reg.Invoke(ctx, owner, "skill.uninstall", mustMarshal(t, ops.SkillUninstallIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "skill-uninst-1"},
		TargetDir:      skillsDir,
	}))
	if err != nil {
		t.Fatalf("skill.uninstall: %v", err)
	}
	var unOut ops.SkillUninstallOut
	_ = json.Unmarshal(unRes.JSON, &unOut)
	if len(unOut.Removed) != 2 {
		t.Fatalf("expected 2 removed skills, got %+v", unOut)
	}
}

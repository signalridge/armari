package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltinSkillsInstallUninstallAndIsolation(t *testing.T) {
	skills := BuiltinSkills()
	if len(skills) != 2 {
		t.Fatalf("expected 2 built-in read-only skills, got %d", len(skills))
	}
	for _, s := range skills {
		if !s.ReadOnly {
			t.Fatalf("skill %q must be marked ReadOnly=true", s.ID)
		}
		if len(s.AllowedTools) == 0 {
			t.Fatalf("skill %q must list allowed read-only tools", s.ID)
		}
	}

	targetDir := filepath.Join(t.TempDir(), ".claude", "skills")

	// Seed an unrelated user skill and a config.toml to verify neither is touched.
	unrelatedDir := filepath.Join(targetDir, "my-custom-skill")
	if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unrelatedFile := filepath.Join(unrelatedDir, "SKILL.md")
	if err := os.WriteFile(unrelatedFile, []byte("# Custom User Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Install both skills.
	res, err := Install(InstallOptions{TargetDir: targetDir})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if len(res.Installed) != 2 || res.WriteToolsEnabled {
		t.Fatalf("unexpected Install result: %+v", res)
	}
	for _, s := range skills {
		p := filepath.Join(targetDir, s.ID, "SKILL.md")
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			t.Fatalf("expected installed skill file %s: %v", p, rerr)
		}
		if !strings.Contains(string(data), "name: "+s.ID) {
			t.Fatalf("installed skill %s missing frontmatter name", s.ID)
		}
	}

	// 2. Re-install is idempotent.
	res2, err := Install(InstallOptions{TargetDir: targetDir})
	if err != nil {
		t.Fatalf("repeat Install: %v", err)
	}
	if len(res2.Installed) != 2 {
		t.Fatalf("expected 2 skills on repeat install, got %+v", res2)
	}

	// 3. List reflects installed state.
	statuses, err := List(ListOptions{TargetDir: targetDir})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, st := range statuses {
		if !st.Installed {
			t.Fatalf("expected skill %q marked Installed=true", st.ID)
		}
	}

	// 4. Uninstall removes only armari skills and leaves unrelated user skill intact.
	unres, err := Uninstall(UninstallOptions{TargetDir: targetDir})
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if len(unres.Removed) != 2 {
		t.Fatalf("expected 2 removed skills, got %+v", unres)
	}
	for _, s := range skills {
		if _, err := os.Stat(filepath.Join(targetDir, s.ID)); !os.IsNotExist(err) {
			t.Fatalf("expected skill directory %s removed", s.ID)
		}
	}
	if got, err := os.ReadFile(unrelatedFile); err != nil || string(got) != "# Custom User Skill\n" {
		t.Fatalf("unrelated user skill was modified or deleted: err=%v got=%q", err, string(got))
	}

	// 5. Repeat uninstall is idempotent.
	unres2, err := Uninstall(UninstallOptions{TargetDir: targetDir})
	if err != nil || len(unres2.Removed) != 0 {
		t.Fatalf("repeat Uninstall expected empty Removed and nil err, got %+v err=%v", unres2, err)
	}

	// 6. project scope requires explicit projectDir (never falls back to daemon cwd).
	if _, err := ResolveSkillsDir(TargetOptions{Scope: "project"}); err == nil {
		t.Fatalf("expected error for scope=project without projectDir")
	}
	projDir := filepath.Join(t.TempDir(), "repo")
	resolvedProj, err := ResolveSkillsDir(TargetOptions{Scope: "project", ProjectDir: projDir})
	if err != nil || resolvedProj != filepath.Join(projDir, ".claude", "skills") {
		t.Fatalf("ResolveSkillsDir project scope = %q, err=%v", resolvedProj, err)
	}
}

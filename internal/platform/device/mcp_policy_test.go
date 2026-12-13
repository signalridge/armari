package device

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func openPolicyStore(t *testing.T) (*Store, LibraryBinding, LibraryBinding) {
	t.Helper()
	ctx := context.Background()
	dev, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = dev.Close() })
	reg := func(name string) LibraryBinding {
		lb, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
			Name:          name,
			DBPath:        filepath.Join(t.TempDir(), name+".db"),
			AttachmentDir: t.TempDir(),
			NetworkMode:   NetworkOffline,
		})
		if err != nil {
			t.Fatalf("RegisterLibrary %s: %v", name, err)
		}
		return lb
	}
	return dev, reg("lib1"), reg("lib2")
}

func boolPtr(b bool) *bool { return &b }

func TestMCPPolicyDefaultsAreFailClosed(t *testing.T) {
	ctx := context.Background()
	dev, lib1, _ := openPolicyStore(t)
	p, err := dev.GetMCPPolicy(ctx, lib1.ID)
	if err != nil {
		t.Fatalf("GetMCPPolicy: %v", err)
	}
	if p.WriteEnabled || p.PrivateVisible || len(p.ImportDirs) != 0 || p.ImportDirs == nil {
		t.Fatalf("new library must get the closed defaults, got %+v", p)
	}
}

func TestMCPPolicyIsPerLibrary(t *testing.T) {
	ctx := context.Background()
	dev, lib1, lib2 := openPolicyStore(t)
	dir := t.TempDir()
	if _, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{
		WriteEnabled: boolPtr(true), PrivateVisible: boolPtr(true), AddImportDirs: []string{dir},
	}); err != nil {
		t.Fatalf("SetMCPPolicy lib1: %v", err)
	}
	p1, err := dev.GetMCPPolicy(ctx, lib1.ID)
	if err != nil || !p1.WriteEnabled || !p1.PrivateVisible || !reflect.DeepEqual(p1.ImportDirs, []string{dir}) {
		t.Fatalf("lib1 policy = %+v err=%v", p1, err)
	}
	p2, err := dev.GetMCPPolicy(ctx, lib2.ID)
	if err != nil || p2.WriteEnabled || p2.PrivateVisible || len(p2.ImportDirs) != 0 {
		t.Fatalf("lib2 must stay closed, got %+v err=%v", p2, err)
	}
}

func TestMCPPolicyPatchSemanticsAndRevision(t *testing.T) {
	ctx := context.Background()
	dev, lib1, _ := openPolicyStore(t)
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	rev0, _ := dev.PolicyRevision(ctx)
	if _, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{AddImportDirs: []string{a, a + "/", b}}); err != nil {
		t.Fatalf("add: %v", err)
	}
	p, _ := dev.GetMCPPolicy(ctx, lib1.ID)
	if !reflect.DeepEqual(p.ImportDirs, []string{a, b}) {
		t.Fatalf("duplicate dirs must collapse, got %v", p.ImportDirs)
	}
	// A patch that only toggles a switch keeps the directories.
	if _, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{WriteEnabled: boolPtr(true)}); err != nil {
		t.Fatalf("toggle: %v", err)
	}
	if _, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{RemoveImportDirs: []string{a + "/"}}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	p, _ = dev.GetMCPPolicy(ctx, lib1.ID)
	if !p.WriteEnabled || !reflect.DeepEqual(p.ImportDirs, []string{b}) {
		t.Fatalf("patch result = %+v", p)
	}
	rev1, _ := dev.PolicyRevision(ctx)
	if rev1 <= rev0 {
		t.Fatalf("policy revision must advance (%d -> %d)", rev0, rev1)
	}
}

func TestMCPPolicyRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	dev, lib1, _ := openPolicyStore(t)
	for name, dir := range map[string]string{
		"relative": "papers/inbox",
		"dotdot":   "../escape",
		"empty":    "  ",
		"root":     "/",
		"control":  "/tmp/a\nb",
	} {
		_, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{AddImportDirs: []string{dir}})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: want ErrInvalidArgument, got %v", name, err)
		}
	}
	if _, err := dev.SetMCPPolicy(ctx, "no-such-library", MCPPolicyPatch{WriteEnabled: boolPtr(true)}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown library: want ErrNotFound, got %v", err)
	}
	// Rejected input leaves no row behind.
	if p, err := dev.GetMCPPolicy(ctx, lib1.ID); err != nil || p.WriteEnabled || len(p.ImportDirs) != 0 {
		t.Fatalf("policy changed by rejected input: %+v err=%v", p, err)
	}
}

func TestMCPPolicyCorruptRowFailsClosedAndCanBeRepaired(t *testing.T) {
	ctx := context.Background()
	dev, lib1, _ := openPolicyStore(t)
	if _, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{WriteEnabled: boolPtr(true), PrivateVisible: boolPtr(true)}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for name, raw := range map[string]string{
		"relative dir":  `["relative/dir"]`,
		"non-string":    `[1]`,
		"non-canonical": `["/tmp/a/../b"]`,
		"object":        `[{"a":1}]`,
		"too many dirs": "[" + strings.TrimSuffix(strings.Repeat(`"/tmp/x",`, MaxMCPImportDirs+1), ",") + "]",
	} {
		if _, err := dev.DB().Writer().ExecContext(ctx, `UPDATE library_mcp_policy SET import_dirs = ? WHERE library_id = ?`, raw, lib1.ID); err != nil {
			t.Fatalf("%s: corrupt row: %v", name, err)
		}
		p, err := dev.GetMCPPolicy(ctx, lib1.ID)
		if !errors.Is(err, ErrCorruptMCPPolicy) {
			t.Fatalf("%s: want ErrCorruptMCPPolicy, got %v", name, err)
		}
		// Even a caller that ignores the error gets the closed policy, not the stored switches.
		if p.WriteEnabled || p.PrivateVisible || len(p.ImportDirs) != 0 {
			t.Fatalf("%s: corrupt policy leaked permissions: %+v", name, p)
		}
	}
	// A new patch repairs the row from the closed defaults.
	if _, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{WriteEnabled: boolPtr(true)}); err != nil {
		t.Fatalf("repair: %v", err)
	}
	p, err := dev.GetMCPPolicy(ctx, lib1.ID)
	if err != nil || !p.WriteEnabled || p.PrivateVisible || len(p.ImportDirs) != 0 {
		t.Fatalf("repaired policy = %+v err=%v", p, err)
	}
}

func TestMCPPolicyRemovedWithLibrary(t *testing.T) {
	ctx := context.Background()
	dev, lib1, _ := openPolicyStore(t)
	if _, err := dev.SetMCPPolicy(ctx, lib1.ID, MCPPolicyPatch{WriteEnabled: boolPtr(true)}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := dev.DeleteLibrary(ctx, lib1.ID); err != nil {
		t.Fatalf("DeleteLibrary: %v", err)
	}
	var n int
	if err := dev.DB().Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM library_mcp_policy`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("policy rows after library delete = %d err=%v", n, err)
	}
}

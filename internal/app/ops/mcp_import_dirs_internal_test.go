package ops

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
)

func localMCPImportCaller(dirs ...string) op.Caller {
	return op.Caller{
		Transport:     op.TransportMCPStdio,
		Locality:      op.LocalityLocal,
		MCPImportDirs: dirs,
		Host:          op.HostCapabilities{Paths: true, ReadLocalFiles: true},
	}
}

func TestLocalMCPImportUsesOnlyTheLibraryAllowlist(t *testing.T) {
	allowed, other := t.TempDir(), t.TempDir()
	inside := filepath.Join(allowed, "in.bib")
	outside := filepath.Join(other, "out.bib")
	for _, p := range []string{inside, outside} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A registry-level allowlist must not widen the per-library policy.
	registryWide := []string{allowed, other}

	if _, err := resolveLocalImportPath(localMCPImportCaller(allowed), inside, registryWide); err != nil {
		t.Fatalf("file under the library's dir: %v", err)
	}
	for name, c := range map[string]op.Caller{
		"other dir": localMCPImportCaller(allowed),
		"no dirs":   localMCPImportCaller(),
		"other lib": localMCPImportCaller(other),
	} {
		target := outside
		if name == "other lib" {
			target = inside
		}
		_, err := resolveLocalImportPath(c, target, registryWide)
		if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Errorf("%s: err = %v, want policyDenied", name, err)
		}
	}
}

func TestLocalMCPImportSymlinkAndDotDotStaySafe(t *testing.T) {
	allowed, secret := t.TempDir(), t.TempDir()
	target := filepath.Join(secret, "secret.bib")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(allowed, "link.bib")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	c := localMCPImportCaller(allowed)
	if _, err := resolveLocalImportPath(c, link, nil); err == nil {
		t.Fatal("symlink escaping the allowed dir was accepted")
	}
	dirLink := filepath.Join(allowed, "dirlink")
	if err := os.Symlink(secret, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveLocalImportDir(c, dirLink, nil); err == nil {
		t.Fatal("symlinked directory escaping the allowed dir was accepted")
	}
	sneaky := filepath.Join(allowed, "..", filepath.Base(secret), "secret.bib")
	if _, err := resolveLocalImportPath(c, sneaky, nil); err == nil {
		t.Fatal(".. escape was accepted")
	}
	// An allowed dir that is itself a symlink to a real dir still authorizes its contents.
	realDir := t.TempDir()
	f := filepath.Join(realDir, "ok.bib")
	_ = os.WriteFile(f, []byte("x"), 0o600)
	viaLink := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(realDir, viaLink); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveLocalImportPath(localMCPImportCaller(viaLink), f, nil); err != nil {
		t.Fatalf("symlinked allowed root: %v", err)
	}
}

func TestLocalMCPImportIgnoresAllowedDirResolvingToRoot(t *testing.T) {
	outside := t.TempDir()
	f := filepath.Join(outside, "x.bib")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(t.TempDir(), "rootlink")
	if err := os.Symlink(string(filepath.Separator), rootLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	_, err := resolveLocalImportPath(localMCPImportCaller(rootLink), f, nil)
	if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("symlink to / authorized %q: err=%v", f, err)
	}
}

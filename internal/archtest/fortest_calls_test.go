package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// allowedForTestFields are config fields (not functions) that production code
// may declare and read. Each weakens a security check for loopback test
// servers; adding a name here needs review, so the list is explicit.
var allowedForTestFields = map[string]bool{
	"AllowInsecureLoopbackForTest": true, // authn: http:// loopback PublicURL
	"DisableSecureCookieForTest":   true, // authn: non-HTTPS cookies in httptest
	"AllowLoopbackCIMDForTest":     true, // oauth: skips the CIMD SSRF block for loopback
}

// forTestUses returns "file:line: name" for every use of an identifier ending
// in ForTest in non-test Go files under root, other than the declaration of
// that identifier and the allow-listed config fields. Test-only setters weaken
// production invariants (visibility checks, lock lease margins), so only
// _test.go files may reference them: calls, method values (`f := e.XForTest`),
// parenthesised and generic calls are all caught because every identifier is
// inspected, not just call expressions. Unparsable files fail the test.
func forTestUses(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "build", "dist", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			t.Errorf("parse %s: %v", path, perr)
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		decl := map[*ast.Ident]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				decl[x.Name] = true
			case *ast.TypeSpec:
				decl[x.Name] = true
			case *ast.ValueSpec:
				for _, id := range x.Names {
					decl[id] = true
				}
			case *ast.Field:
				for _, id := range x.Names {
					decl[id] = true
				}
			}
			return true
		})
		ast.Inspect(f, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || decl[id] || !strings.HasSuffix(id.Name, "ForTest") || allowedForTestFields[id.Name] {
				return true
			}
			out = append(out, filepath.ToSlash(rel)+":"+strconv.Itoa(fset.Position(id.Pos()).Line)+": "+id.Name)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func TestProductionCodeDoesNotUseForTestHelpers(t *testing.T) {
	for _, v := range forTestUses(t, findRepoRoot(t)) {
		t.Errorf("production file uses a *ForTest identifier (only _test.go files may): %s", v)
	}
}

func TestForTestUseDetectorFlagsProductionUses(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, name), src)
	}
	write("call.go", "package x\nfunc f(e *E) { e.SetVisibilityCheckerForTest(nil) }\n")
	write("value.go", "package x\nfunc g(e *E) { h := e.SetClockForTest; _ = h }\n")
	write("paren.go", "package x\nfunc k(e *E) { (e.SetEnqueuerForTest)(nil) }\n")
	write("generic.go", "package x\nfunc m() { fooForTest[int](1) }\n")
	write("decl.go", "package x\nfunc (e *E) SetFooForTest() {}\ntype T struct{ BarForTest int }\n")
	write("allowed.go", "package x\nvar c = Cfg{AllowInsecureLoopbackForTest: true}\nfunc r(c Cfg) bool { return c.DisableSecureCookieForTest }\n")
	write("call_test.go", "package x\nfunc n(e *E) { e.SetClockForTest(nil) }\n")
	got := forTestUses(t, dir)
	want := map[string]bool{"call.go": false, "value.go": false, "paren.go": false, "generic.go": false}
	for _, g := range got {
		name, _, _ := strings.Cut(g, ":")
		if _, ok := want[name]; !ok {
			t.Fatalf("unexpected violation %q", g)
		}
		want[name] = true
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("%s: violation not detected (got %v)", name, got)
		}
	}
}

func writeFile(t *testing.T, path, src string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

package wire

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWirePackageHasNoInitFunctions guards M-A-03: wire.Open is the single
// assembly point, so package init functions must not register or configure
// anything implicitly.
func TestWirePackageHasNoInitFunctions(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "init" {
				t.Errorf("%s declares func init; set defaults in Open or use constants", name)
			}
		}
	}
}

func TestPublicWatermarkTimeoutDefault(t *testing.T) {
	if got := publicWatermarkTimeout(); got != 5*time.Second {
		t.Fatalf("publicWatermarkTimeout() = %v, want 5s", got)
	}
}

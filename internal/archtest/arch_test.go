package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const modulePrefix = "github.com/signalridge/armari"

type pkgGraph struct {
	nonTestImports map[string]map[string]bool
	testImports    map[string]map[string]bool
	fileImports    []fileImport
	goFiles        []string
	cgoFiles       []string
}

type fileImport struct {
	relFile string
	pkgPath string
	isTest  bool
	impPath string
}

func loadPkgGraph(t *testing.T) pkgGraph {
	t.Helper()
	root := findRepoRoot(t)
	g := pkgGraph{
		nonTestImports: make(map[string]map[string]bool),
		testImports:    make(map[string]map[string]bool),
	}

	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "build" || name == "dist" || name == ".mygo" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		pkgPath := modulePrefix
		if relSlash != "." {
			pkgPath = modulePrefix + "/" + relSlash
		}

		relFile, _ := filepath.Rel(root, path)
		relFileSlash := filepath.ToSlash(relFile)
		g.goFiles = append(g.goFiles, relFileSlash)

		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		isTest := strings.HasSuffix(path, "_test.go")
		targetMap := g.nonTestImports
		if isTest {
			targetMap = g.testImports
		}
		if targetMap[pkgPath] == nil {
			targetMap[pkgPath] = make(map[string]bool)
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath == "C" {
				g.cgoFiles = append(g.cgoFiles, relFileSlash)
			}
			targetMap[pkgPath][impPath] = true
			g.fileImports = append(g.fileImports, fileImport{
				relFile: relFileSlash,
				pkgPath: pkgPath,
				isTest:  isTest,
				impPath: impPath,
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
	return g
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root with go.mod")
		}
		dir = parent
	}
}

func layerOf(pkg string) string {
	sub := strings.TrimPrefix(pkg, modulePrefix+"/")
	switch {
	case strings.HasPrefix(sub, "internal/transport/"):
		return "transport"
	case strings.HasPrefix(sub, "internal/app/"):
		return "app"
	case strings.HasPrefix(sub, "internal/domain/"):
		return "domain"
	case strings.HasPrefix(sub, "internal/platform/"):
		return "platform"
	default:
		return ""
	}
}

func isMyGoImport(imp string) bool {
	return imp == "github.com/egoist/mygo" || strings.HasPrefix(imp, "github.com/egoist/mygo/")
}

func isAISDKImport(imp string) bool {
	return imp == "github.com/signalridge/aisdk-go" || strings.HasPrefix(imp, "github.com/signalridge/aisdk-go/")
}

func TestAISDKGoAllowedOnlyInAdapters(t *testing.T) {
	g := loadPkgGraph(t)
	allowed := map[string]bool{
		modulePrefix + "/internal/domain/llm":    true,
		modulePrefix + "/internal/domain/embed":  true,
		modulePrefix + "/internal/domain/rerank": true,
	}

	var violations []string
	for _, fi := range g.fileImports {
		if !isAISDKImport(fi.impPath) {
			continue
		}
		if allowed[fi.pkgPath] {
			continue
		}
		violations = append(violations, fi.relFile+" ("+fi.pkgPath+") -> "+fi.impPath)
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("github.com/signalridge/aisdk-go may only be imported by internal/domain/{llm,embed,rerank}; violations:\n%s", strings.Join(violations, "\n"))
	}
}

const mcpSDKPrefix = "github.com/modelcontextprotocol/go-sdk"

// TestMCPSDKAllowedPackages keeps the MCP Go SDK out of the rest of the code:
// the server and registry live in transport/mcp, the OAuth metadata helpers in
// transport/oauth and platform/oauthclient (the native-app OAuth client), and
// the thin MCP client for MCP-backed discover sources in domain/discover. Black-box tests that drive the real server (e2e, parity,
// serve, and the wire discover-source test) may also import it.
func TestMCPSDKAllowedPackages(t *testing.T) {
	g := loadPkgGraph(t)
	allowed := map[string]bool{
		modulePrefix + "/internal/transport/mcp":         true,
		modulePrefix + "/internal/transport/mcp/mcptest": true,
		modulePrefix + "/internal/transport/oauth":       true,
		modulePrefix + "/internal/domain/discover":       true,
		modulePrefix + "/internal/platform/oauthclient":  true,
	}
	allowedInTests := map[string]bool{
		modulePrefix + "/internal/e2e":              true,
		modulePrefix + "/internal/transport/parity": true,
		modulePrefix + "/internal/transport/serve":  true,
		modulePrefix + "/internal/app/wire":         true,
	}

	var violations []string
	for _, fi := range g.fileImports {
		if fi.impPath != mcpSDKPrefix && !strings.HasPrefix(fi.impPath, mcpSDKPrefix+"/") {
			continue
		}
		if allowed[fi.pkgPath] || (fi.isTest && allowedInTests[fi.pkgPath]) {
			continue
		}
		violations = append(violations, fi.relFile+" ("+fi.pkgPath+") -> "+fi.impPath)
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("the MCP Go SDK may only be imported by internal/transport/{mcp,oauth}, internal/platform/oauthclient and internal/domain/discover (plus e2e/parity/serve tests); violations:\n%s", strings.Join(violations, "\n"))
	}
}

func TestPureGoNoCgo(t *testing.T) {
	g := loadPkgGraph(t)
	if len(g.cgoFiles) > 0 {
		t.Fatalf("cgo import \"C\" forbidden (pure Go required): %v", g.cgoFiles)
	}
}

func TestMyGoAllowedOnlyInDesktopAndShell(t *testing.T) {
	g := loadPkgGraph(t)
	allowed := map[string]bool{
		modulePrefix + "/internal/transport/desktop": true,
		modulePrefix + "/internal/app/shell":         true,
	}

	// Narrow exemption: only generated locales/catalog_gen.go may import these mygo i18n subpackages.
	allowedLocalesCatalogImports := map[string]bool{
		"github.com/egoist/mygo/i18n":            true,
		"github.com/egoist/mygo/locales/ja":      true,
		"github.com/egoist/mygo/locales/zh-Hans": true,
		"github.com/egoist/mygo/locales/zh-Hant": true,
	}

	var violations []string
	for _, fi := range g.fileImports {
		if !isMyGoImport(fi.impPath) {
			continue
		}
		if allowed[fi.pkgPath] {
			continue
		}
		if !fi.isTest && fi.relFile == "locales/catalog_gen.go" && allowedLocalesCatalogImports[fi.impPath] {
			continue
		}
		violations = append(violations, fi.relFile+" ("+fi.pkgPath+") -> "+fi.impPath)
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("mygo may only be imported by internal/transport/desktop and internal/app/shell (plus generated locales/catalog_gen.go i18n imports); violations:\n%s", strings.Join(violations, "\n"))
	}
}

func TestHeadlessPackagesHaveNoMyGoInTransitiveClosure(t *testing.T) {
	g := loadPkgGraph(t)

	// Select every non-test package by exclusion of the GUI shell/desktop entrypoints
	// and generated locales package so newly added headless packages
	// are automatically covered without editing an explicit package list.
	excluded := map[string]bool{
		modulePrefix: true, // root main.go dispatches to desktop
		modulePrefix + "/internal/transport/desktop": true,
		modulePrefix + "/internal/app/shell":         true,
		modulePrefix + "/locales":                    true,
	}

	var roots []string
	for pkg := range g.nonTestImports {
		if excluded[pkg] {
			continue
		}
		roots = append(roots, pkg)
	}
	sort.Strings(roots)
	if len(roots) == 0 {
		t.Fatal("expected headless roots to inspect")
	}

	for _, root := range roots {
		visited := map[string]bool{root: true}
		queue := []string{root}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for imp := range g.nonTestImports[cur] {
				if isMyGoImport(imp) {
					t.Fatalf("headless package %s reaches %s via %s", root, imp, cur)
				}
				if strings.HasPrefix(imp, modulePrefix) && !visited[imp] {
					visited[imp] = true
					queue = append(queue, imp)
				}
			}
		}
	}
}

func TestOpIsolatedFromDomainAndTransport(t *testing.T) {
	g := loadPkgGraph(t)
	opPkgs := []string{
		modulePrefix + "/internal/app/op",
		modulePrefix + "/internal/app/op/gen",
	}
	for _, pkg := range opPkgs {
		for _, m := range []map[string]map[string]bool{g.nonTestImports, g.testImports} {
			for imp := range m[pkg] {
				layer := layerOf(imp)
				if layer == "domain" || layer == "transport" {
					t.Fatalf("op package %s must not import %s layer package %s", pkg, layer, imp)
				}
				if imp == modulePrefix+"/internal/app/ops" ||
					imp == modulePrefix+"/internal/app/wire" ||
					imp == modulePrefix+"/internal/app/shell" {
					t.Fatalf("op package %s must not import %s", pkg, imp)
				}
			}
		}
	}
}

func TestLayerDependencyDirectionAndNoDirectTransportToDomain(t *testing.T) {
	g := loadPkgGraph(t)

	isIllegalEdge := func(pkg, imp string) bool {
		fromLayer := layerOf(pkg)
		toLayer := layerOf(imp)
		if fromLayer == "" || toLayer == "" {
			return false
		}
		switch fromLayer {
		case "platform":
			return toLayer == "domain" || toLayer == "app" || toLayer == "transport"
		case "domain":
			return toLayer == "app" || toLayer == "transport"
		case "app":
			return toLayer == "transport"
		case "transport":
			return toLayer == "domain"
		default:
			return false
		}
	}

	var violations []string
	for _, entry := range []struct {
		scope string
		edges map[string]map[string]bool
	}{
		{"prod", g.nonTestImports},
		{"test", g.testImports},
	} {
		for pkg, imps := range entry.edges {
			for imp := range imps {
				if isIllegalEdge(pkg, imp) {
					violations = append(violations, entry.scope+": "+pkg+" -> "+imp)
				}
			}
		}
	}

	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("layer dependency violations (expected transport -> app -> domain -> platform; no direct transport -> domain):\n%s",
			strings.Join(violations, "\n"))
	}
}

func TestProductionCodeDoesNotImportTestkit(t *testing.T) {
	g := loadPkgGraph(t)
	testOnlyPkgs := []string{
		modulePrefix + "/internal/testkit",
		modulePrefix + "/internal/e2e",
		modulePrefix + "/internal/transport/parity",
		modulePrefix + "/internal/domain/sync/synctest",
		modulePrefix + "/internal/transport/mcp/mcptest",
	}
	for pkg, imps := range g.nonTestImports {
		for _, testPkg := range testOnlyPkgs {
			if pkg == testPkg {
				continue
			}
			if imps[testPkg] {
				t.Fatalf("non-test code in %s must not import %s", pkg, testPkg)
			}
		}
	}
}

func TestEveryInternalPackageBelongsToALayer(t *testing.T) {
	g := loadPkgGraph(t)
	seen := make(map[string]bool)
	for pkg := range g.nonTestImports {
		seen[pkg] = true
	}
	for pkg := range g.testImports {
		seen[pkg] = true
	}

	internalPrefix := modulePrefix + "/internal/"
	var violations []string
	for pkg := range seen {
		if !strings.HasPrefix(pkg, internalPrefix) && pkg != modulePrefix+"/internal" {
			continue
		}
		if layerOf(pkg) != "" {
			continue
		}
		sub := strings.TrimPrefix(pkg, internalPrefix)
		switch {
		case sub == "archtest",
			sub == "testkit",
			sub == "e2e",
			strings.HasPrefix(sub, "tools/"):
			continue
		default:
			violations = append(violations, pkg)
		}
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("internal packages without a recognized layer (expected transport, app, domain, platform, tools, archtest, testkit, or e2e):\n%s",
			strings.Join(violations, "\n"))
	}

	// Build/check tools must never be imported by runtime layers.
	for _, entry := range []struct {
		scope string
		edges map[string]map[string]bool
	}{
		{"prod", g.nonTestImports},
		{"test", g.testImports},
	} {
		for pkg, imps := range entry.edges {
			if layerOf(pkg) == "" {
				continue
			}
			for imp := range imps {
				if strings.HasPrefix(imp, internalPrefix+"tools/") || imp == internalPrefix+"tools" {
					t.Fatalf("%s code in %s must not import internal tool %s", entry.scope, pkg, imp)
				}
			}
		}
	}
}

func TestNoRootGoFilesExceptMain(t *testing.T) {
	g := loadPkgGraph(t)

	var violations []string
	for _, relFile := range g.goFiles {
		if strings.Contains(relFile, "/") {
			continue
		}
		if relFile == "main.go" {
			continue
		}
		violations = append(violations, relFile)
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("unexpected Go file(s) at repository root (only main.go is permitted; move code into internal/):\n%s",
			strings.Join(violations, "\n"))
	}
}

func TestRootMainImportAllowlist(t *testing.T) {
	g := loadPkgGraph(t)
	allowed := map[string]bool{
		modulePrefix + "/internal/transport/cli":      true,
		modulePrefix + "/internal/transport/desktop":  true,
		modulePrefix + "/internal/transport/serve":    true,
		modulePrefix + "/internal/app/op":             true,
		modulePrefix + "/internal/app/ops":            true,
		modulePrefix + "/internal/app/shell":          true,
		modulePrefix + "/internal/platform/errs":      true,
		modulePrefix + "/internal/platform/procguard": true, // stdlib-only, test-only parent-death guard
		modulePrefix + "/internal/domain/pdftext":     true,
	}

	var violations []string
	for _, fi := range g.fileImports {
		if fi.pkgPath != modulePrefix || fi.isTest {
			continue
		}
		if !strings.HasPrefix(fi.impPath, modulePrefix) {
			continue
		}
		if !allowed[fi.impPath] {
			violations = append(violations, fi.relFile+" -> "+fi.impPath)
		}
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("root package main may only import thin dispatch packages; violations:\n%s", strings.Join(violations, "\n"))
	}
}

func TestTransportToTransportAllowlist(t *testing.T) {
	g := loadPkgGraph(t)
	allowed := map[string]map[string]bool{
		modulePrefix + "/internal/transport/httpapi": {
			modulePrefix + "/internal/transport/authn": true,
		},
		modulePrefix + "/internal/transport/oauth": {
			modulePrefix + "/internal/transport/authn": true,
		},
		modulePrefix + "/internal/transport/serve": {
			modulePrefix + "/internal/transport/cli":           true,
			modulePrefix + "/internal/transport/httpapi":       true,
			modulePrefix + "/internal/transport/httpapi/webui": true,
			modulePrefix + "/internal/transport/mcp":           true,
			modulePrefix + "/internal/transport/oauth":         true,
			modulePrefix + "/internal/transport/authn":         true,
		},
		modulePrefix + "/internal/transport/desktop": {
			modulePrefix + "/internal/transport/serve": true,
			modulePrefix + "/internal/transport/mcp":   true,
		},
		modulePrefix + "/internal/transport/cli": {
			modulePrefix + "/internal/transport/mcp": true,
		},
	}

	var violations []string
	for pkg, imps := range g.nonTestImports {
		if layerOf(pkg) != "transport" {
			continue
		}
		for imp := range imps {
			if layerOf(imp) != "transport" || imp == pkg {
				continue
			}
			if !allowed[pkg][imp] {
				violations = append(violations, pkg+" -> "+imp)
			}
		}
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("forbidden transport -> transport import(s):\n%s", strings.Join(violations, "\n"))
	}
}

// TestAppWireImportedOnlyByResident enforces one composition root: the
// resident host (desktop and headless serve alike) is the only production
// importer of internal/app/wire.
func TestAppWireImportedOnlyByResident(t *testing.T) {
	g := loadPkgGraph(t)
	wirePkg := modulePrefix + "/internal/app/wire"
	allowed := map[string]bool{
		wirePkg:                                 true,
		modulePrefix + "/internal/app/resident": true,
	}

	var violations []string
	for pkg, imps := range g.nonTestImports {
		if !imps[wirePkg] {
			continue
		}
		if !allowed[pkg] {
			violations = append(violations, pkg+" -> "+wirePkg)
		}
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("internal/app/wire may only be imported by internal/app/resident; violations:\n%s", strings.Join(violations, "\n"))
	}
}

// TestWireHasSingleOpenEntryPoint keeps wire.Open the only constructor of a
// library Container, so there is no second composition path to drift.
func TestWireHasSingleOpenEntryPoint(t *testing.T) {
	root := findRepoRoot(t)
	dir := filepath.Join(root, "internal", "app", "wire")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	hasOpen := false
	var violations []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv != nil {
				continue
			}
			switch {
			case fd.Name.Name == "Open":
				hasOpen = true
			case strings.HasPrefix(fd.Name.Name, "NewContainer"):
				violations = append(violations, name+": "+fd.Name.Name)
			}
		}
	}
	if !hasOpen {
		t.Fatal("internal/app/wire must export Open as the Container entry point")
	}
	if len(violations) > 0 {
		t.Fatalf("wire.Open is the single Container constructor; remove:\n%s", strings.Join(violations, "\n"))
	}
}

var waveOrReviewTestFileRE = regexp.MustCompile(`(?i)^((fix|review|repro|regression|mvp|w\d+|r\d+[a-z]?|g|e\d+|c\d+)_.*|.*_(fixes|review\d*|repro\d*))_test\.go$`)

func TestTestFilesNotNamedAfterWavesOrReviews(t *testing.T) {
	g := loadPkgGraph(t)

	var violations []string
	for _, relFile := range g.goFiles {
		base := filepath.Base(relFile)
		if !strings.HasSuffix(base, "_test.go") {
			continue
		}
		if !waveOrReviewTestFileRE.MatchString(base) {
			continue
		}
		violations = append(violations, relFile)
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("test file(s) must be named after subject/behavior rather than review rounds or fix waves:\n%s",
			strings.Join(violations, "\n"))
	}
}

// TestSchedIsKindAgnostic enforces layout rule 7: platform/sched imports nothing
// from armari except platform/event, platform/store and the leaf utility
// platform/retryafter, and declares no
// river.JobArgs implementation and no exported Kind* string constants
// (business job kinds live in app/pipeline).
func TestSchedIsKindAgnostic(t *testing.T) {
	g := loadPkgGraph(t)
	schedPkg := modulePrefix + "/internal/platform/sched"
	allowed := map[string]bool{
		modulePrefix + "/internal/platform/event": true,
		modulePrefix + "/internal/platform/store": true,
		// A stdlib-only leaf: Retry-After parsing and its 1-hour ceiling.
		modulePrefix + "/internal/platform/retryafter": true,
	}
	for imp := range g.nonTestImports[schedPkg] {
		if strings.HasPrefix(imp, modulePrefix+"/") && !allowed[imp] {
			t.Fatalf("platform/sched must not import %s", imp)
		}
	}

	root := findRepoRoot(t)
	dir := filepath.Join(root, "internal", "platform", "sched")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.CONST {
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, id := range vs.Names {
						if id.IsExported() && strings.HasPrefix(id.Name, "Kind") {
							t.Fatalf("%s declares exported constant %s: product job kind strings belong in internal/app/pipeline", name, id.Name)
						}
					}
				}
				continue
			}
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil {
				continue
			}
			if fn.Name.Name != "Kind" && fn.Name.Name != "InsertOpts" {
				continue
			}
			// Unexported scheduler-internal housekeeping jobs are fine; exported
			// argument types would be product job kinds.
			recv := fn.Recv.List[0].Type
			if star, ok := recv.(*ast.StarExpr); ok {
				recv = star.X
			}
			if id, ok := recv.(*ast.Ident); ok && id.IsExported() {
				t.Fatalf("%s declares %s.%s: river.JobArgs implementations for product jobs belong in internal/app/pipeline", name, id.Name, fn.Name.Name)
			}
		}
	}
}

// TestSyncTransportsAreIsolated enforces the sync engine/transport split:
// the engine (domain/sync) never imports the git or WebDAV transport, the two
// transports never import each other (not even in tests; scenario tests that
// need both live in the engine's external test package), and only app/wire
// wires them up in production code. Tests may import a transport from the
// engine's external test package, ops and wire.
func TestSyncTransportsAreIsolated(t *testing.T) {
	g := loadPkgGraph(t)
	engine := modulePrefix + "/internal/domain/sync"
	gitremote := engine + "/gitremote"
	webdav := engine + "/webdav"
	synctest := engine + "/synctest"
	wire := modulePrefix + "/internal/app/wire"

	var violations []string
	for _, fi := range g.fileImports {
		if fi.impPath != gitremote && fi.impPath != webdav && fi.impPath != synctest {
			continue
		}
		switch {
		case fi.pkgPath == engine && !fi.isTest && fi.impPath != synctest:
			violations = append(violations, fi.relFile+" (engine imports transport "+fi.impPath+")")
		case fi.pkgPath == gitremote && fi.impPath == webdav, fi.pkgPath == webdav && fi.impPath == gitremote:
			violations = append(violations, fi.relFile+" (transport imports the other transport)")
		case !fi.isTest && fi.impPath != synctest && fi.pkgPath != wire:
			violations = append(violations, fi.relFile+" (production code outside app/wire imports "+fi.impPath+")")
		case !fi.isTest && fi.impPath == synctest:
			violations = append(violations, fi.relFile+" (production code imports synctest)")
		}
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("sync engine/transport isolation violated:\n%s", strings.Join(violations, "\n"))
	}
}

package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var waveOrTaskModelFileRE = regexp.MustCompile(`(?i)^((fix|review|repro|regression|mvp|w\d+|w|r\d+[a-z]?|g|e\d+|c\d+|batch|round|phase)_.*|.*_(fixes|review\d*|repro\d*|w\d+|r\d+[a-z]?)|wire)\.go$`)

func TestDomainModelPurityAndMultiConsumer(t *testing.T) {
	root := findRepoRoot(t)
	modelPkg := modulePrefix + "/internal/domain/model"
	modelDir := filepath.Join(root, "internal", "domain", "model")

	entries, err := os.ReadDir(modelDir)
	if err != nil {
		t.Fatalf("read model dir: %v", err)
	}

	bannedSuffixes := []string{"In", "Out", "DTO", "Request", "Response", "Params", "Event"}

	fset := token.NewFileSet()
	exportedTypes := make(map[string]bool)
	exportedFuncs := make(map[string]bool)
	exportedConsts := make(map[string]int) // const name -> const declaration group ID
	constGroupNames := make(map[int][]string)
	intraModelRefs := make(map[string]map[string]bool)      // symbol -> referenced model symbols in its decl
	intraModelValueRefs := make(map[string]map[string]bool) // func/const -> identifiers referenced in value/body

	var purityViolations []string
	nextConstGroup := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		if waveOrTaskModelFileRE.MatchString(entry.Name()) {
			purityViolations = append(purityViolations, entry.Name()+": model file must use a concept name rather than a wave/fix/task name")
		}
		path := filepath.Join(modelDir, entry.Name())
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, imp := range f.Imports {
			impPath, _ := strconv.Unquote(imp.Path.Value)
			if !isStdlibImport(impPath) {
				purityViolations = append(purityViolations, entry.Name()+": model must import only Go stdlib, got "+impPath)
			}
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				switch d.Tok {
				case token.TYPE:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok || !ast.IsExported(ts.Name.Name) {
							continue
						}
						name := ts.Name.Name
						exportedTypes[name] = true
						for _, suffix := range bannedSuffixes {
							if strings.HasSuffix(name, suffix) {
								purityViolations = append(purityViolations, entry.Name()+": type "+name+" has banned suffix "+suffix+" (belongs in app/ops or app/wire)")
								break
							}
						}
						intraModelRefs[name] = collectTypeIdents(ts.Type)
					}
				case token.CONST:
					groupID := nextConstGroup
					nextConstGroup++
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						var valIdents map[string]bool
						for _, val := range vs.Values {
							for k := range collectIdents(val) {
								if valIdents == nil {
									valIdents = make(map[string]bool)
								}
								valIdents[k] = true
							}
						}
						typeIdents := collectTypeIdents(vs.Type)
						for _, id := range vs.Names {
							if !ast.IsExported(id.Name) {
								continue
							}
							exportedConsts[id.Name] = groupID
							constGroupNames[groupID] = append(constGroupNames[groupID], id.Name)
							if len(typeIdents) > 0 {
								intraModelRefs[id.Name] = typeIdents
							}
							if len(valIdents) > 0 {
								intraModelValueRefs[id.Name] = valIdents
							}
						}
					}
				case token.VAR:
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for _, id := range vs.Names {
							if ast.IsExported(id.Name) {
								purityViolations = append(purityViolations, entry.Name()+": model must not declare exported package variable "+id.Name)
							}
						}
					}
				}
			case *ast.FuncDecl:
				var bodyIdents map[string]bool
				if d.Body != nil {
					bodyIdents = collectIdents(d.Body)
				}
				if d.Recv == nil && ast.IsExported(d.Name.Name) {
					name := d.Name.Name
					exportedFuncs[name] = true
					refs := collectTypeIdents(d.Type)
					for k := range bodyIdents {
						refs[k] = true
					}
					intraModelRefs[name] = refs
				}
				if len(bodyIdents) > 0 {
					intraModelValueRefs[d.Name.Name] = bodyIdents
				}
			}
		}
	}
	sort.Strings(purityViolations)
	if len(purityViolations) > 0 {
		t.Fatalf("internal/domain/model purity violations:\n%s", strings.Join(purityViolations, "\n"))
	}

	g := loadPkgGraph(t)
	consumers := make(map[string]map[string]bool) // model symbol -> set of non-model pkgPaths
	for sym := range exportedTypes {
		consumers[sym] = make(map[string]bool)
	}
	for sym := range exportedFuncs {
		consumers[sym] = make(map[string]bool)
	}
	for c := range exportedConsts {
		consumers[c] = make(map[string]bool)
	}

	for _, relFile := range g.goFiles {
		if strings.HasPrefix(relFile, "internal/domain/model/") {
			continue
		}
		absPath := filepath.Join(root, filepath.FromSlash(relFile))
		f, err := parser.ParseFile(fset, absPath, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", relFile, err)
		}

		var aliases []string
		dotImport := false
		for _, imp := range f.Imports {
			impPath, _ := strconv.Unquote(imp.Path.Value)
			if impPath != modelPkg {
				continue
			}
			if imp.Name != nil {
				switch imp.Name.Name {
				case "_":
					continue
				case ".":
					dotImport = true
				default:
					aliases = append(aliases, imp.Name.Name)
				}
			} else {
				aliases = append(aliases, "model")
			}
		}
		if len(aliases) == 0 && !dotImport {
			continue
		}
		aliasSet := make(map[string]bool, len(aliases))
		for _, a := range aliases {
			aliasSet[a] = true
		}

		relDir := filepath.ToSlash(filepath.Dir(relFile))
		pkgPath := modulePrefix
		if relDir != "." {
			pkgPath = modulePrefix + "/" + relDir
		}

		ast.Inspect(f, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.SelectorExpr:
				if id, ok := node.X.(*ast.Ident); ok && aliasSet[id.Name] {
					if set, exists := consumers[node.Sel.Name]; exists {
						set[pkgPath] = true
					}
				}
			case *ast.Ident:
				if dotImport {
					if set, exists := consumers[node.Name]; exists {
						set[pkgPath] = true
					}
				}
			}
			return true
		})
	}

	// Propagate consumers across exported field/signature references within model
	// (e.g., DiscoverProviderStatus -> DiscoverRateLimit).
	changed := true
	for changed {
		changed = false
		for sym, refs := range intraModelRefs {
			for ref := range refs {
				targetSet, ok := consumers[ref]
				if !ok {
					continue
				}
				for pkg := range consumers[sym] {
					if !targetSet[pkg] {
						targetSet[pkg] = true
						changed = true
					}
				}
			}
		}
	}

	var singleOrDead []string
	for sym, pkgs := range consumers {
		if _, isConst := exportedConsts[sym]; isConst {
			continue
		}
		if len(pkgs) < 2 {
			pkgList := make([]string, 0, len(pkgs))
			for p := range pkgs {
				pkgList = append(pkgList, strings.TrimPrefix(p, modulePrefix+"/"))
			}
			sort.Strings(pkgList)
			singleOrDead = append(singleOrDead, sym+" (consumers="+strconv.Itoa(len(pkgs))+": "+strings.Join(pkgList, ", ")+")")
		}
	}

	intraUsed := make(map[string]bool)
	for _, refs := range intraModelValueRefs {
		for k := range refs {
			intraUsed[k] = true
		}
	}
	for groupID, names := range constGroupNames {
		groupPkgs := make(map[string]bool)
		for _, name := range names {
			for p := range consumers[name] {
				groupPkgs[p] = true
			}
			if len(consumers[name]) == 0 && !intraUsed[name] {
				singleOrDead = append(singleOrDead, "const "+name+" (unreferenced)")
			}
		}
		if len(groupPkgs) < 2 {
			pkgList := make([]string, 0, len(groupPkgs))
			for p := range groupPkgs {
				pkgList = append(pkgList, strings.TrimPrefix(p, modulePrefix+"/"))
			}
			sort.Strings(pkgList)
			singleOrDead = append(singleOrDead, "const group ["+strings.Join(names, ", ")+"] (group "+strconv.Itoa(groupID)+", consumers="+strconv.Itoa(len(groupPkgs))+": "+strings.Join(pkgList, ", ")+")")
		}
	}
	sort.Strings(singleOrDead)
	if len(singleOrDead) > 0 {
		t.Fatalf("internal/domain/model symbols must be referenced by >= 2 non-model packages:\n%s", strings.Join(singleOrDead, "\n"))
	}
}

func isStdlibImport(impPath string) bool {
	if impPath == "" || impPath == "C" || strings.HasPrefix(impPath, modulePrefix) {
		return false
	}
	firstSeg, _, _ := strings.Cut(impPath, "/")
	return !strings.Contains(firstSeg, ".")
}

// collectTypeIdents gathers type identifiers referenced by type expressions,
// ignoring struct/interface/function field names.
func collectTypeIdents(node ast.Node) map[string]bool {
	out := make(map[string]bool)
	collectTypeIdentsInto(node, out)
	return out
}

func collectTypeIdentsInto(node ast.Node, out map[string]bool) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.Field:
			collectTypeIdentsInto(v.Type, out)
			return false
		case *ast.SelectorExpr:
			return false
		case *ast.Ident:
			out[v.Name] = true
		}
		return true
	})
}

func collectIdents(node ast.Node) map[string]bool {
	out := make(map[string]bool)
	if node == nil {
		return out
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			out[id.Name] = true
		}
		return true
	})
	return out
}

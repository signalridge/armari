package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	workflowPinRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_./-]+)?@[0-9a-f]{40}\s+#\s+v\S+`)
	goModMyGoRe   = regexp.MustCompile(`^\s*(?:require\s+)?github\.com/egoist/mygo\s+(v\S+)`)
	mygoMinVerRe  = regexp.MustCompile(`minimumSystemVersion:\s*"([^"]+)"`)
)

// checkMyGoVersions verifies that github.com/egoist/mygo in go.mod matches
// mygo-runtime and mygo-cli in package.json.
func checkMyGoVersions(rootDir string) []string {
	goModPath := filepath.Join(rootDir, "go.mod")
	pkgJSONPath := filepath.Join(rootDir, "package.json")

	goModData, err := os.ReadFile(goModPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{fmt.Sprintf("go.mod: read failed: %v", err)}
	}
	pkgData, err := os.ReadFile(pkgJSONPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{fmt.Sprintf("package.json: read failed: %v", err)}
	}

	var goVer string
	sc := bufio.NewScanner(strings.NewReader(string(goModData)))
	for sc.Scan() {
		if m := goModMyGoRe.FindStringSubmatch(sc.Text()); len(m) == 2 {
			goVer = strings.TrimPrefix(m[1], "v")
			break
		}
	}
	if goVer == "" {
		return []string{"go.mod: missing github.com/egoist/mygo requirement"}
	}

	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(pkgData, &pkg); err != nil {
		return []string{fmt.Sprintf("package.json: parse failed: %v", err)}
	}

	runtimeVer := strings.TrimSpace(pkg.Dependencies["mygo-runtime"])
	cliVer := strings.TrimSpace(pkg.DevDependencies["mygo-cli"])
	var violations []string
	if runtimeVer == "" {
		violations = append(violations, "package.json: missing dependencies.mygo-runtime")
	} else if runtimeVer != goVer {
		violations = append(violations, fmt.Sprintf("package.json: dependencies.mygo-runtime = %q, want %q (matching go.mod github.com/egoist/mygo)", runtimeVer, goVer))
	}
	if cliVer == "" {
		violations = append(violations, "package.json: missing devDependencies.mygo-cli")
	} else if cliVer != goVer {
		violations = append(violations, fmt.Sprintf("package.json: devDependencies.mygo-cli = %q, want %q (matching go.mod github.com/egoist/mygo)", cliVer, goVer))
	}
	return violations
}

// checkMacOSMinVersion verifies that packaging/homebrew/armari.rb.tmpl and
// mygo.config.ts enforce macOS 13 (Ventura) or newer rather than macOS 12.
func checkMacOSMinVersion(rootDir string) []string {
	var violations []string

	caskPath := filepath.Join(rootDir, "packaging", "homebrew", "armari.rb.tmpl")
	if data, err := os.ReadFile(caskPath); err == nil {
		text := string(data)
		if strings.Contains(text, ":monterey") {
			violations = append(violations, "packaging/homebrew/armari.rb.tmpl: depends_on macos still references :monterey (must be >= :ventura)")
		}
		if !strings.Contains(text, `depends_on macos: ">= :ventura"`) {
			violations = append(violations, `packaging/homebrew/armari.rb.tmpl: missing depends_on macos: ">= :ventura"`)
		}
	} else if !os.IsNotExist(err) {
		violations = append(violations, fmt.Sprintf("packaging/homebrew/armari.rb.tmpl: read failed: %v", err))
	}

	cfgPath := filepath.Join(rootDir, "mygo.config.ts")
	if data, err := os.ReadFile(cfgPath); err == nil {
		m := mygoMinVerRe.FindStringSubmatch(string(data))
		if len(m) != 2 {
			violations = append(violations, `mygo.config.ts: missing macos.minimumSystemVersion (must be "13.0" or newer)`)
		} else if strings.HasPrefix(m[1], "10.") || strings.HasPrefix(m[1], "11.") || strings.HasPrefix(m[1], "12.") {
			violations = append(violations, fmt.Sprintf("mygo.config.ts: macos.minimumSystemVersion = %q, must be >= 13.0", m[1]))
		}
	} else if !os.IsNotExist(err) {
		violations = append(violations, fmt.Sprintf("mygo.config.ts: read failed: %v", err))
	}

	return violations
}

// checkWorkflowActionPins verifies that every external `uses:` reference in
// .github/workflows/*.{yml,yaml} is pinned to a 40-hex-character commit SHA
// followed by a `# v...` version comment.
func checkWorkflowActionPins(rootDir string) []string {
	wfDir := filepath.Join(rootDir, ".github", "workflows")
	entries, err := os.ReadDir(wfDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{fmt.Sprintf(".github/workflows: read dir failed: %v", err)}
	}

	var violations []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		rel := filepath.ToSlash(filepath.Join(".github", "workflows", name))
		data, err := os.ReadFile(filepath.Join(wfDir, name))
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: read failed: %v", rel, err))
			continue
		}
		lines := strings.Split(string(data), "\n")
		for idx, raw := range lines {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "- ")
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "uses:") {
				continue
			}
			val := strings.TrimSpace(strings.TrimPrefix(line, "uses:"))
			if strings.HasPrefix(val, "./") || strings.HasPrefix(val, "docker://") {
				continue
			}
			if !workflowPinRe.MatchString(val) {
				violations = append(violations, fmt.Sprintf("%s:%d: action ref %q must be pinned as <action>@<40-hex-sha> # v<version>", rel, idx+1, val))
			}
		}
	}
	sort.Strings(violations)
	return violations
}

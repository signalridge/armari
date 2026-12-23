// Command repo-check enforces repository hygiene gates:
//   - reject tracked files larger than 1 MiB unless explicitly allowlisted with a reason
//   - reject image files under docs/
//   - reject editor/tool leftovers (*-E, *-e, *.orig, *.rej, *.bak, *~) among tracked and untracked files
//   - enforce a 1,500-line budget on non-generated Go/TS/CSS source files via a ratchet
//   - verify locales/{en,zh-Hans,zh-Hant,ja,de}.json key completeness and absence of duplicate keys
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxTrackedFileBytes int64 = 1 << 20 // 1 MiB
	lineBudgetLimit           = 1500
)

type allowlistEntry struct {
	Reason string
}

var largeFileAllowlist = map[string]allowlistEntry{
	"internal/platform/pdfiumwasm/pdfium.wasm.gz": {
		Reason: "embedded compressed PDFium WebAssembly binary for the PDF reader",
	},
	"locales/catalog_gen.go": {
		Reason: "generated Go i18n message catalog (mygo generate)",
	},
	"src/locales.ts": {
		Reason: "generated TypeScript i18n message catalog (mygo generate)",
	},
	"contracts/ops.lock.json": {
		Reason: "generated operation contract snapshot (internal/tools/armari-gen)",
	},
}

// strayFileAllowlist lists files that legitimately match a stray-file
// pattern. Keep it empty unless a real file needs the exception.
var strayFileAllowlist = map[string]allowlistEntry{}

// strayFileSuffixes are name endings of backup files left behind by tools:
// "-E"/"-e" from macOS "sed -i -E", ".orig"/".rej" from patch and merges,
// ".bak" and "~" from editors.
var strayFileSuffixes = []string{"-E", "-e", ".orig", ".rej", ".bak", "~"}

// sensitiveFileNames are local credential/config files that must never be
// committed or left unignored in the repo.
var sensitiveFileNames = map[string]bool{
	".codex":    true,
	"auth.json": true,
}

// isStrayFile reports whether rel looks like a tool backup file, a stray
// shell-flag leftover (leading "-"), or a sensitive credential file.
func isStrayFile(rel string) bool {
	if _, ok := strayFileAllowlist[rel]; ok {
		return false
	}
	base := filepath.Base(rel)
	if strings.HasPrefix(base, "-") && len(base) > 1 {
		return true
	}
	if sensitiveFileNames[base] {
		return true
	}
	for _, suf := range strayFileSuffixes {
		if strings.HasSuffix(base, suf) && len(base) > len(suf) {
			return true
		}
	}
	return false
}

var docDisallowedImageExts = map[string]bool{
	".png":  true,
	".jpg":  true,
	".jpeg": true,
	".gif":  true,
	".webp": true,
	".bmp":  true,
	".ico":  true,
	".tiff": true,
	".tif":  true,
	".avif": true,
	".heic": true,
}

var budgetSourceExts = map[string]bool{
	".go":  true,
	".ts":  true,
	".tsx": true,
	".css": true,
}

type ratchetConfig struct {
	Limit   int            `json:"limit"`
	Ratchet map[string]int `json:"ratchet"`
}

func main() {
	rootDir := flag.String("root", ".", "repository root directory")
	ratchetPath := flag.String("ratchet", filepath.Join("internal", "tools", "repo-check", "line_budget_ratchet.json"), "line-budget ratchet JSON file relative to root (or absolute)")
	flag.Parse()

	if err := run(*rootDir, *ratchetPath); err != nil {
		fmt.Fprintf(os.Stderr, "repo-check: %v\n", err)
		os.Exit(1)
	}
}

func run(rootDir, ratchetPath string) error {
	resolvedRatchet := ratchetPath
	if !filepath.IsAbs(resolvedRatchet) {
		resolvedRatchet = filepath.Join(rootDir, ratchetPath)
	}
	cfg, err := loadRatchet(resolvedRatchet)
	if err != nil {
		return err
	}

	tracked, err := gitListFiles(rootDir, false)
	if err != nil {
		return err
	}
	untracked, err := gitListFiles(rootDir, true)
	if err != nil {
		return err
	}

	violations := checkRepo(rootDir, tracked, untracked, cfg)
	violations = append(violations, checkLocalesDir(filepath.Join(rootDir, "locales"))...)
	violations = append(violations, checkMyGoVersions(rootDir)...)
	violations = append(violations, checkMacOSMinVersion(rootDir)...)
	violations = append(violations, checkWorkflowActionPins(rootDir)...)
	violations = append(violations, checkMarkdownLinks(rootDir, tracked)...)
	sort.Strings(violations)
	if len(violations) > 0 {
		return fmt.Errorf("failed with %d violation(s):\n  - %s", len(violations), strings.Join(violations, "\n  - "))
	}
	return nil
}

func loadRatchet(path string) (ratchetConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ratchetConfig{}, fmt.Errorf("read ratchet %s: %w", path, err)
	}
	var cfg ratchetConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ratchetConfig{}, fmt.Errorf("parse ratchet %s: %w", path, err)
	}
	if cfg.Limit <= 0 {
		cfg.Limit = lineBudgetLimit
	}
	if cfg.Ratchet == nil {
		cfg.Ratchet = map[string]int{}
	}
	return cfg, nil
}

func gitListFiles(rootDir string, untracked bool) ([]string, error) {
	args := []string{"-C", rootDir, "ls-files", "-z"}
	if untracked {
		args = append(args, "--others", "--exclude-standard")
	}
	cmd := exec.Command("git", args...)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	parts := bytes.Split(out, []byte{0})
	files := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		files = append(files, filepath.ToSlash(string(p)))
	}
	return files, nil
}

func checkRepo(rootDir string, tracked, untracked []string, cfg ratchetConfig) []string {
	var violations []string
	limit := cfg.Limit
	if limit <= 0 {
		limit = lineBudgetLimit
	}

	seenLines := make(map[string]int, len(tracked))
	trackedSet := make(map[string]bool, len(tracked))

	for _, rel := range tracked {
		rel = filepath.ToSlash(rel)
		trackedSet[rel] = true
		if isStrayFile(rel) {
			violations = append(violations, fmt.Sprintf("%s: stray backup file (*-E, *-e, *.orig, *.rej, *.bak, *~); delete it", rel))
		}
		abs := filepath.Join(rootDir, filepath.FromSlash(rel))
		info, err := os.Stat(abs)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			violations = append(violations, fmt.Sprintf("%s: stat failed: %v", rel, err))
			continue
		}
		if info.IsDir() {
			continue
		}

		if info.Size() > maxTrackedFileBytes {
			entry, ok := largeFileAllowlist[rel]
			if !ok || strings.TrimSpace(entry.Reason) == "" {
				violations = append(violations, fmt.Sprintf("%s: tracked file size %d bytes exceeds %d bytes (1 MiB) and is not in largeFileAllowlist", rel, info.Size(), maxTrackedFileBytes))
			}
		}

		if isDisallowedDocsImage(rel) {
			violations = append(violations, fmt.Sprintf("%s: image files are not allowed under docs/", rel))
		}

		ext := strings.ToLower(filepath.Ext(rel))
		if budgetSourceExts[ext] {
			data, err := os.ReadFile(abs)
			if err != nil {
				violations = append(violations, fmt.Sprintf("%s: read failed: %v", rel, err))
				continue
			}
			if isGeneratedSource(data) {
				continue
			}
			lines := countLines(data)
			seenLines[rel] = lines
			if lines > limit {
				maxAllowed, ok := cfg.Ratchet[rel]
				if !ok {
					violations = append(violations, fmt.Sprintf("%s: %d lines exceeds %d-line budget (split into smaller cohesive files)", rel, lines, limit))
				} else if lines > maxAllowed {
					violations = append(violations, fmt.Sprintf("%s: %d lines exceeds ratchet limit %d (ratchet may only go down)", rel, lines, maxAllowed))
				}
			}
		}
	}

	for _, rel := range untracked {
		rel = filepath.ToSlash(rel)
		if isStrayFile(rel) {
			violations = append(violations, fmt.Sprintf("%s: stray backup file (*-E, *-e, *.orig, *.rej, *.bak, *~); delete it", rel))
		}
		if isDisallowedDocsImage(rel) {
			violations = append(violations, fmt.Sprintf("%s: new image files are not allowed under docs/", rel))
		}
	}

	ratchetKeys := make([]string, 0, len(cfg.Ratchet))
	for k := range cfg.Ratchet {
		ratchetKeys = append(ratchetKeys, k)
	}
	sort.Strings(ratchetKeys)
	for _, k := range ratchetKeys {
		maxAllowed := cfg.Ratchet[k]
		if maxAllowed <= limit {
			violations = append(violations, fmt.Sprintf("ratchet entry %s (%d) is <= %d-line limit; remove it", k, maxAllowed, limit))
			continue
		}
		if !trackedSet[k] {
			violations = append(violations, fmt.Sprintf("ratchet entry %s does not exist among tracked files; remove it", k))
			continue
		}
		if lines, ok := seenLines[k]; ok && lines <= limit {
			violations = append(violations, fmt.Sprintf("ratchet entry %s is now %d lines (<= %d); remove it from ratchet", k, lines, limit))
		}
	}

	sort.Strings(violations)
	return violations
}

func isDisallowedDocsImage(rel string) bool {
	if !strings.HasPrefix(rel, "docs/") || strings.HasPrefix(rel, "docs/assets/") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(rel))
	return docDisallowedImageExts[ext]
}

func isGeneratedSource(data []byte) bool {
	firstLine := data
	if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
		firstLine = data[:idx]
	}
	s := string(firstLine)
	return strings.Contains(s, "Code generated") && strings.Contains(s, "DO NOT EDIT.")
}

func countLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

var expectedLocales = []string{"de", "en", "ja", "zh-Hans", "zh-Hant"}

func checkLocalesDir(localesDir string) []string {
	entries, err := os.ReadDir(localesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{fmt.Sprintf("locales: read dir failed: %v", err)}
	}

	found := make(map[string]string)
	var violations []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		tag := strings.TrimSuffix(e.Name(), ".json")
		found[tag] = filepath.Join(localesDir, e.Name())
	}

	expectedSet := make(map[string]bool, len(expectedLocales))
	for _, tag := range expectedLocales {
		expectedSet[tag] = true
		if _, ok := found[tag]; !ok {
			violations = append(violations, fmt.Sprintf("locales/%s.json: missing required locale catalog", tag))
		}
	}
	for tag := range found {
		if !expectedSet[tag] {
			violations = append(violations, fmt.Sprintf("locales/%s.json: unexpected locale catalog (expected only %s)", tag, strings.Join(expectedLocales, ", ")))
		}
	}

	enPath, hasEn := found["en"]
	if !hasEn {
		sort.Strings(violations)
		return violations
	}
	enMsgs, enLocale, enV := parseLocaleCatalogFile(enPath, "locales/en.json")
	violations = append(violations, enV...)
	if enLocale != "en" {
		violations = append(violations, fmt.Sprintf("locales/en.json: @@locale = %q, want \"en\"", enLocale))
	}

	for _, tag := range expectedLocales {
		if tag == "en" {
			continue
		}
		p, ok := found[tag]
		if !ok {
			continue
		}
		rel := fmt.Sprintf("locales/%s.json", tag)
		msgs, declared, v := parseLocaleCatalogFile(p, rel)
		violations = append(violations, v...)
		if declared != tag {
			violations = append(violations, fmt.Sprintf("%s: @@locale = %q, want %q", rel, declared, tag))
		}
		for k := range enMsgs {
			val, exists := msgs[k]
			if !exists {
				violations = append(violations, fmt.Sprintf("%s: missing key %q", rel, k))
			} else if strings.TrimSpace(val) == "" {
				violations = append(violations, fmt.Sprintf("%s: empty translation for key %q", rel, k))
			}
		}
		for k := range msgs {
			if _, exists := enMsgs[k]; !exists {
				violations = append(violations, fmt.Sprintf("%s: unknown extra key %q not present in locales/en.json", rel, k))
			}
		}
	}

	sort.Strings(violations)
	return violations
}

func parseLocaleCatalogFile(absPath, relLabel string) (map[string]string, string, []string) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, "", []string{fmt.Sprintf("%s: read failed: %v", relLabel, err)}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, "", []string{fmt.Sprintf("%s: expected top-level JSON object", relLabel)}
	}
	seenRawKeys := make(map[string]bool)
	msgs := make(map[string]string)
	var declaredLocale string
	var violations []string

	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: invalid key token: %v", relLabel, err))
			break
		}
		key, ok := kt.(string)
		if !ok {
			violations = append(violations, fmt.Sprintf("%s: non-string key", relLabel))
			break
		}
		if seenRawKeys[key] {
			violations = append(violations, fmt.Sprintf("%s: duplicate key %q", relLabel, key))
		}
		seenRawKeys[key] = true

		var rawVal json.RawMessage
		if err := dec.Decode(&rawVal); err != nil {
			if err == io.EOF {
				break
			}
			violations = append(violations, fmt.Sprintf("%s: decode key %q failed: %v", relLabel, key, err))
			break
		}
		if key == "@@locale" {
			_ = json.Unmarshal(rawVal, &declaredLocale)
			continue
		}
		if strings.HasPrefix(key, "@") {
			continue
		}
		var strVal string
		if err := json.Unmarshal(rawVal, &strVal); err != nil {
			violations = append(violations, fmt.Sprintf("%s: key %q must have a string value", relLabel, key))
			continue
		}
		msgs[key] = strVal
	}
	return msgs, declaredLocale, violations
}

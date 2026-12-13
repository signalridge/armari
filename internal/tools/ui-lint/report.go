package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Rect describes a CSS pixel bounding box reported by the browser checker.
type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// RawViolation is a single rule violation emitted for one UI state.
type RawViolation struct {
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	Selector string `json:"selector"`
	Message  string `json:"message"`
	Detail   string `json:"detail,omitempty"`
	Rect     Rect   `json:"rect"`
}

// StateAuditResult is the output of running checker.js on one (view, locale, size, theme) state.
type StateAuditResult struct {
	View           string         `json:"view"`
	Locale         string         `json:"locale"`
	Size           string         `json:"size"`
	Theme          string         `json:"theme"`
	Dir            string         `json:"dir"`
	DPR            float64        `json:"dpr"`
	ScreenshotPath string         `json:"screenshotPath,omitempty"`
	Violations     []RawViolation `json:"violations"`
}

// DedupViolation represents a unique (view, rule, selector) violation aggregated across states.
type DedupViolation struct {
	Key       string   `json:"key"`
	View      string   `json:"view"`
	Rule      string   `json:"rule"`
	Severity  string   `json:"severity"`
	Selector  string   `json:"selector"`
	Message   string   `json:"message"`
	Detail    string   `json:"detail,omitempty"`
	Count     int      `json:"count"`
	States    []string `json:"states"`
	Rect      Rect     `json:"rect"`
	CropPath  string   `json:"cropPath,omitempty"`
	Baselined bool     `json:"baselined"`
}

// ViewGroup groups deduplicated violations under one view name.
type ViewGroup struct {
	View       string           `json:"view"`
	TotalCount int              `json:"totalCount"`
	NewCount   int              `json:"newCount"`
	Items      []DedupViolation `json:"items"`
}

// Report is the full JSON report written to report.json.
type Report struct {
	RunID             string         `json:"runId"`
	GeneratedAt       string         `json:"generatedAt"`
	Locales           []string       `json:"locales"`
	Sizes             []string       `json:"sizes"`
	Themes            []string       `json:"themes"`
	StatesAudited     int            `json:"statesAudited"`
	TotalRawCount     int            `json:"totalRawCount"`
	TotalUniqueCount  int            `json:"totalUniqueCount"`
	NewViolationCount int            `json:"newViolationCount"`
	BaselineCount     int            `json:"baselineCount"`
	ByRuleCounts      map[string]int `json:"byRuleCounts"`
	Views             []ViewGroup    `json:"views"`
}

// BaselineFile is the committed baseline snapshot of allowed existing violations.
type BaselineFile struct {
	Version int             `json:"version"`
	Entries []BaselineEntry `json:"entries"`
}

// BaselineEntry identifies a known violation by (view, rule, selector).
type BaselineEntry struct {
	Key      string `json:"key"`
	View     string `json:"view"`
	Rule     string `json:"rule"`
	Selector string `json:"selector"`
	Count    int    `json:"count"`
	Sample   string `json:"sample,omitempty"`
}

// ViolationKey builds the canonical deduplication key for a violation.
func ViolationKey(view, rule, selector string) string {
	return view + " | " + rule + " | " + selector
}

// StateTag formats a compact state identifier like "en@1280x800:light".
func StateTag(locale, size, theme string) string {
	return locale + "@" + size + ":" + theme
}

// CropID produces a short deterministic filename stem for a crop image.
func CropID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// DeduplicateAndGroup collapses raw violations across states by (view, rule, selector),
// crops the first captured screenshot for each unique violation into cropsDir,
// compares against baselineKeys, and returns grouped view summaries plus new violations.
func DeduplicateAndGroup(
	results []StateAuditResult,
	baselineKeys map[string]bool,
	cropsDir string,
) (groups []ViewGroup, byRule map[string]int, totalRaw int, newViolations []DedupViolation) {
	byRule = make(map[string]int)
	type accum struct {
		item           DedupViolation
		stateSet       map[string]bool
		screenshotPath string
		dpr            float64
	}
	byKey := make(map[string]*accum)

	for _, res := range results {
		stTag := StateTag(res.Locale, res.Size, res.Theme)
		for _, v := range res.Violations {
			totalRaw++
			byRule[v.Rule]++
			key := ViolationKey(res.View, v.Rule, v.Selector)
			acc, ok := byKey[key]
			if !ok {
				acc = &accum{
					item: DedupViolation{
						Key:       key,
						View:      res.View,
						Rule:      v.Rule,
						Severity:  v.Severity,
						Selector:  v.Selector,
						Message:   v.Message,
						Detail:    v.Detail,
						Rect:      v.Rect,
						Baselined: baselineKeys[key],
					},
					stateSet:       make(map[string]bool),
					screenshotPath: res.ScreenshotPath,
					dpr:            res.DPR,
				}
				byKey[key] = acc
			}
			acc.item.Count++
			acc.stateSet[stTag] = true
		}
	}

	viewMap := make(map[string][]DedupViolation)
	for _, acc := range byKey {
		states := make([]string, 0, len(acc.stateSet))
		for s := range acc.stateSet {
			states = append(states, s)
		}
		sort.Strings(states)
		acc.item.States = states

		if cropsDir != "" && acc.screenshotPath != "" {
			cropRel := filepath.Join("crops", CropID(acc.item.Key)+".png")
			cropAbs := filepath.Join(filepath.Dir(cropsDir), cropRel)
			if err := CropScreenshot(acc.screenshotPath, cropAbs, acc.item.Rect, acc.dpr, 16); err == nil {
				acc.item.CropPath = filepath.ToSlash(cropRel)
			}
		}

		if !acc.item.Baselined {
			newViolations = append(newViolations, acc.item)
		}
		viewMap[acc.item.View] = append(viewMap[acc.item.View], acc.item)
	}

	viewNames := make([]string, 0, len(viewMap))
	for vn := range viewMap {
		viewNames = append(viewNames, vn)
	}
	sort.Strings(viewNames)

	for _, vn := range viewNames {
		items := viewMap[vn]
		sort.Slice(items, func(i, j int) bool {
			if items[i].Count != items[j].Count {
				return items[i].Count > items[j].Count
			}
			if items[i].Rule != items[j].Rule {
				return items[i].Rule < items[j].Rule
			}
			return items[i].Selector < items[j].Selector
		})
		totalCnt := 0
		newCnt := 0
		for _, it := range items {
			totalCnt += it.Count
			if !it.Baselined {
				newCnt++
			}
		}
		groups = append(groups, ViewGroup{
			View:       vn,
			TotalCount: totalCnt,
			NewCount:   newCnt,
			Items:      items,
		})
	}

	sort.Slice(newViolations, func(i, j int) bool {
		if newViolations[i].View != newViolations[j].View {
			return newViolations[i].View < newViolations[j].View
		}
		if newViolations[i].Rule != newViolations[j].Rule {
			return newViolations[i].Rule < newViolations[j].Rule
		}
		return newViolations[i].Selector < newViolations[j].Selector
	})

	return groups, byRule, totalRaw, newViolations
}

// CropScreenshot crops srcPNG around rect (scaled by dpr, with pad CSS pixels)
// and writes the resulting PNG to dstPNG.
func CropScreenshot(srcPNG, dstPNG string, rect Rect, dpr float64, pad int) error {
	if dpr <= 0 {
		dpr = 1
	}
	f, err := os.Open(srcPNG)
	if err != nil {
		return fmt.Errorf("open screenshot %s: %w", srcPNG, err)
	}
	defer f.Close()

	img, err := png.Decode(f)
	if err != nil {
		return fmt.Errorf("decode screenshot %s: %w", srcPNG, err)
	}
	bounds := img.Bounds()

	x0 := int(float64(rect.X-pad)*dpr) + bounds.Min.X
	y0 := int(float64(rect.Y-pad)*dpr) + bounds.Min.Y
	x1 := int(float64(rect.X+rect.Width+pad)*dpr) + bounds.Min.X
	y1 := int(float64(rect.Y+rect.Height+pad)*dpr) + bounds.Min.Y

	if x0 < bounds.Min.X {
		x0 = bounds.Min.X
	}
	if y0 < bounds.Min.Y {
		y0 = bounds.Min.Y
	}
	if x1 > bounds.Max.X {
		x1 = bounds.Max.X
	}
	if y1 > bounds.Max.Y {
		y1 = bounds.Max.Y
	}
	if x1 <= x0 {
		x1 = min(bounds.Max.X, x0+1)
	}
	if y1 <= y0 {
		y1 = min(bounds.Max.Y, y0+1)
	}

	cropRect := image.Rect(x0, y0, x1, y1)
	dst := image.NewRGBA(image.Rect(0, 0, cropRect.Dx(), cropRect.Dy()))
	draw.Draw(dst, dst.Bounds(), img, cropRect.Min, draw.Src)

	if err := os.MkdirAll(filepath.Dir(dstPNG), 0o755); err != nil {
		return fmt.Errorf("create crop dir: %w", err)
	}
	out, err := os.Create(dstPNG)
	if err != nil {
		return fmt.Errorf("create crop %s: %w", dstPNG, err)
	}
	defer out.Close()
	if err := png.Encode(out, dst); err != nil {
		return fmt.Errorf("encode crop %s: %w", dstPNG, err)
	}
	return nil
}

// LoadBaseline reads a committed baseline.json, returning an empty map if missing.
func LoadBaseline(path string) (BaselineFile, map[string]bool, error) {
	keys := make(map[string]bool)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return BaselineFile{Version: 1}, keys, nil
		}
		return BaselineFile{}, nil, fmt.Errorf("read baseline %s: %w", path, err)
	}
	var bf BaselineFile
	if err := json.Unmarshal(data, &bf); err != nil {
		return BaselineFile{}, nil, fmt.Errorf("parse baseline %s: %w", path, err)
	}
	if bf.Version == 0 {
		bf.Version = 1
	}
	for _, e := range bf.Entries {
		keys[e.Key] = true
	}
	return bf, keys, nil
}

// BuildBaselineFromReport constructs a sorted BaselineFile from a Report.
func BuildBaselineFromReport(rep Report) BaselineFile {
	var entries []BaselineEntry
	for _, vg := range rep.Views {
		for _, it := range vg.Items {
			entries = append(entries, BaselineEntry{
				Key:      it.Key,
				View:     it.View,
				Rule:     it.Rule,
				Selector: it.Selector,
				Count:    it.Count,
				Sample:   it.Message,
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Key < entries[j].Key
	})
	return BaselineFile{
		Version: 1,
		Entries: entries,
	}
}

// UpdateBaseline enforces the monotonic shrinking invariant: unless seed is true,
// any key not already present in existingKeys is rejected.
func UpdateBaseline(path string, rep Report, seed bool) (BaselineFile, error) {
	_, existingKeys, err := LoadBaseline(path)
	if err != nil {
		return BaselineFile{}, err
	}
	next := BuildBaselineFromReport(rep)
	if !seed && len(existingKeys) > 0 {
		var added []string
		for _, e := range next.Entries {
			if !existingKeys[e.Key] {
				added = append(added, e.Key)
			}
		}
		if len(added) > 0 {
			return BaselineFile{}, fmt.Errorf("baseline may only shrink; refusing %d new violation(s) without --seed-baseline (first: %s)", len(added), added[0])
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return BaselineFile{}, fmt.Errorf("create baseline dir: %w", err)
	}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return BaselineFile{}, fmt.Errorf("encode baseline JSON: %w", err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		return BaselineFile{}, fmt.Errorf("write baseline %s: %w", path, err)
	}
	return next, nil
}

// WriteReport writes report.json and report.md into outDir.
func WriteReport(outDir string, rep Report) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create output dir %s: %w", outDir, err)
	}
	jsonBytes, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report.json: %w", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "report.json"), append(jsonBytes, '\n'), 0o644); err != nil {
		return fmt.Errorf("write report.json: %w", err)
	}
	md := FormatReportMarkdown(rep)
	if err := os.WriteFile(filepath.Join(outDir, "report.md"), []byte(md), 0o644); err != nil {
		return fmt.Errorf("write report.md: %w", err)
	}
	return nil
}

// FormatReportMarkdown renders a human-readable Markdown summary of rep.
func FormatReportMarkdown(rep Report) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Armari UI Lint Report (%s)\n\n", rep.RunID)
	fmt.Fprintf(&sb, "- Generated: %s\n", rep.GeneratedAt)
	fmt.Fprintf(&sb, "- Matrix: %d locales (`%s`) × %d sizes (`%s`) × %d themes (`%s`)\n",
		len(rep.Locales), strings.Join(rep.Locales, ", "),
		len(rep.Sizes), strings.Join(rep.Sizes, ", "),
		len(rep.Themes), strings.Join(rep.Themes, ", "),
	)
	fmt.Fprintf(&sb, "- States audited: %d\n", rep.StatesAudited)
	fmt.Fprintf(&sb, "- Raw violations: %d\n", rep.TotalRawCount)
	fmt.Fprintf(&sb, "- Unique (view, rule, selector): %d\n", rep.TotalUniqueCount)
	fmt.Fprintf(&sb, "- Baseline entries: %d\n", rep.BaselineCount)
	fmt.Fprintf(&sb, "- **New violations vs baseline: %d**\n\n", rep.NewViolationCount)

	if len(rep.ByRuleCounts) > 0 {
		sb.WriteString("## Top Violations by Rule\n\n")
		sb.WriteString("| Rule | Raw Count |\n|---|---:|\n")
		type rc struct {
			rule  string
			count int
		}
		var list []rc
		for r, c := range rep.ByRuleCounts {
			list = append(list, rc{r, c})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].count != list[j].count {
				return list[i].count > list[j].count
			}
			return list[i].rule < list[j].rule
		})
		for _, item := range list {
			fmt.Fprintf(&sb, "| `%s` | %d |\n", item.rule, item.count)
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## Violations Grouped by View\n\n")
	if len(rep.Views) == 0 {
		sb.WriteString("No violations detected.\n")
		return sb.String()
	}
	for _, vg := range rep.Views {
		fmt.Fprintf(&sb, "### %s (%d unique, %d raw, %d new)\n\n", vg.View, len(vg.Items), vg.TotalCount, vg.NewCount)
		sb.WriteString("| Status | Rule | Selector | Count | Sample | States | Crop |\n")
		sb.WriteString("|---|---|---|---:|---|---|---|\n")
		for _, it := range vg.Items {
			status := "baseline"
			if !it.Baselined {
				status = "**NEW**"
			}
			cropLink := "—"
			if it.CropPath != "" {
				cropLink = fmt.Sprintf("[crop](%s)", it.CropPath)
			}
			msg := strings.ReplaceAll(it.Message, "|", "\\|")
			sel := strings.ReplaceAll(it.Selector, "|", "\\|")
			states := strings.Join(it.States, ", ")
			if len(it.States) > 4 {
				states = fmt.Sprintf("%s (+%d more)", strings.Join(it.States[:4], ", "), len(it.States)-4)
			}
			fmt.Fprintf(&sb, "| %s | `%s` | `%s` | %d | %s | %s | %s |\n",
				status, it.Rule, sel, it.Count, msg, states, cropLink)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

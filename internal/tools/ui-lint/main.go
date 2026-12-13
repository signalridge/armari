// Command ui-lint runs an automated headless layout, contrast, alignment, and
// i18n audit against the real armari Web UI across locales, viewport sizes, and themes.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() { os.Exit(run()) }

// run executes ui-lint and returns the process exit code. All exits go through
// return so deferred cleanup (stopping the armari child) always runs.
func run() int {
	var (
		armariBin      = flag.String("armari-bin", filepath.Join("build", "armari"), "path to built headless armari binary")
		corpusDir      = flag.String("corpus-dir", "", "optional directory to cache/reuse downloaded arXiv PDFs (defaults to temp dir removed on exit)")
		outDir         = flag.String("out-dir", "", "output directory for report.json, report.md, and crops/ (default .artifacts/ui-lint/<runId>)")
		screenshotsDir = flag.String("screenshots-dir", "", "optional directory to save full-view <locale>-<view>-<theme>-<size>.png screenshots")
		runID          = flag.String("run-id", "", "run identifier (default UTC/local timestamp)")
		baselinePath   = flag.String("baseline", filepath.Join("internal", "tools", "ui-lint", "baseline.json"), "committed baseline JSON path")
		updateBaseline = flag.Bool("update-baseline", false, "update baseline.json when violations match or shrink")
		seedBaseline   = flag.Bool("seed-baseline", false, "seed or overwrite baseline.json with current run violations")
		localesCSV     = flag.String("locales", "", "comma-separated locales to audit (defaults to auto-discovery from locales/*.json)")
		sizesCSV       = flag.String("sizes", "900x700,1280x800,1920x1080", "comma-separated WxH viewports to audit")
		narrowSizesCSV = flag.String("narrow-sizes", "640x800", "comma-separated WxH narrow viewports, audited only for -narrow-locales (empty disables)")
		narrowLocCSV   = flag.String("narrow-locales", "en,de", "locales audited at the narrow sizes (the reference locale and the longest-text locale)")
		tightSizesCSV  = flag.String("tight-sizes", "480x800", "comma-separated WxH tightest viewports (480px = quick-paste window minimum), audited only for -tight-locales (empty disables)")
		tightLocCSV    = flag.String("tight-locales", "en", "locales audited at the tight sizes")
		themesCSV      = flag.String("themes", "light,dark", "comma-separated themes to audit")
		viewsCSV       = flag.String("views", "", "optional comma-separated view subset filter")
		arxivCount     = flag.Int("arxiv-count", 20, "number of real arXiv PDFs to download and import")
		delayMs        = flag.Int("delay-ms", 3100, "delay in ms between arXiv PDF downloads (clamped to >= 3000ms)")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancelCtx := context.WithCancel(ctx)
	defer cancelCtx()
	// Die with the launcher: if `go run`/make is killed, ui-lint is re-parented
	// and must not keep the headless armari (and its instance lock) alive.
	go watchParent(ctx, cancelCtx, os.Getppid, parentPollInterval)

	rid := strings.TrimSpace(*runID)
	if rid == "" {
		rid = time.Now().Format("20060102-150405")
	}
	resolvedOutDir := strings.TrimSpace(*outDir)
	if resolvedOutDir == "" {
		resolvedOutDir = filepath.Join(".artifacts", "ui-lint", rid)
	}

	absBin, err := filepath.Abs(*armariBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ui-lint: resolve binary path: %v\n", err)
		return 1
	}
	if _, err := os.Stat(absBin); err != nil {
		fmt.Fprintf(os.Stderr, "ui-lint: armari binary not found at %s (run `make build-headless` first)\n", absBin)
		return 1
	}

	locales := splitCSV(*localesCSV)
	if len(locales) == 0 {
		discovered, derr := DiscoverLocales("locales")
		if derr != nil {
			fmt.Fprintf(os.Stderr, "ui-lint: discover locales: %v\n", derr)
			return 1
		}
		locales = discovered
	}
	sizes := splitCSV(*sizesCSV)
	narrowSizes := splitCSV(*narrowSizesCSV)
	narrowLocales := make(map[string]bool)
	for _, l := range splitCSV(*narrowLocCSV) {
		narrowLocales[l] = true
	}
	sizes, narrowSizes = splitNarrow(sizes, narrowSizes)
	tightSizes := splitCSV(*tightSizesCSV)
	tightLocales := make(map[string]bool)
	for _, l := range splitCSV(*tightLocCSV) {
		tightLocales[l] = true
	}
	// A tight size already covered by the wider tiers is audited there, once.
	_, tightSizes = splitNarrow(append(append([]string{}, sizes...), narrowSizes...), tightSizes)
	themes := splitCSV(*themesCSV)
	viewFilter := make(map[string]bool)
	for _, v := range splitCSV(*viewsCSV) {
		viewFilter[v] = true
	}

	activeCorpusDir := strings.TrimSpace(*corpusDir)
	if activeCorpusDir == "" {
		tmpCorpus, err := os.MkdirTemp("", "armari-ui-lint-corpus-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "ui-lint: create temp corpus dir: %v\n", err)
			return 1
		}
		defer os.RemoveAll(tmpCorpus)
		activeCorpusDir = tmpCorpus
	}

	delay := time.Duration(*delayMs) * time.Millisecond
	if delay < minDownloadDelay {
		delay = minDownloadDelay
	}

	fmt.Fprintf(os.Stderr, "ui-lint: preparing %d real arXiv PDFs in %s (>= %v apart)...\n", *arxivCount, activeCorpusDir, delay)
	pdfPaths, err := DownloadArxivCorpus(ctx, CorpusDownloadOptions{
		DstDir: activeCorpusDir,
		Count:  *arxivCount,
		Delay:  delay,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ui-lint: corpus download failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "ui-lint: prepared %d valid PDFs; starting headless armari serve...\n", len(pdfPaths))

	sess, err := StartServerAndSeed(ctx, absBin, pdfPaths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ui-lint: server startup/seed failed: %v\n", err)
		return 1
	}
	defer sess.Close()
	fmt.Fprintf(os.Stderr, "ui-lint: server ready at %s; auditing %d locales × %d sizes × %d themes (+ %d narrow sizes for %d locales, %d tight sizes for %d locales)...\n",
		sess.RemoteURL, len(locales), len(sizes), len(themes), len(narrowSizes), len(narrowLocales), len(tightSizes), len(tightLocales))

	results, err := RunBrowserAudit(ctx, AuditConfig{
		SessionName:    "armari-ui-lint-" + rid,
		RemoteURL:      sess.RemoteURL,
		Cookie:         sess.SessionCookie,
		FirstPaper:     sess.FirstPaperID,
		SecondPaper:    sess.SecondPaperID,
		Locales:        locales,
		Sizes:          sizes,
		NarrowSizes:    narrowSizes,
		NarrowLocales:  narrowLocales,
		TightSizes:     tightSizes,
		TightLocales:   tightLocales,
		Themes:         themes,
		ViewFilter:     viewFilter,
		WorkDir:        sess.RunRoot,
		OutDir:         resolvedOutDir,
		ScreenshotsDir: strings.TrimSpace(*screenshotsDir),
		Daemon:         sess.DaemonClient,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ui-lint: browser audit failed: %v\n", err)
		return 1
	}

	_, baselineKeys, err := LoadBaseline(*baselinePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ui-lint: load baseline: %v\n", err)
		return 1
	}

	cropsDir := filepath.Join(resolvedOutDir, "crops")
	groups, byRule, totalRaw, newViolations := DeduplicateAndGroup(results, baselineKeys, cropsDir)
	totalUnique := 0
	for _, g := range groups {
		totalUnique += len(g.Items)
	}

	rep := Report{
		RunID:             rid,
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		Locales:           locales,
		Sizes:             append(append(append([]string{}, sizes...), narrowSizes...), tightSizes...),
		Themes:            themes,
		StatesAudited:     len(results),
		TotalRawCount:     totalRaw,
		TotalUniqueCount:  totalUnique,
		NewViolationCount: len(newViolations),
		BaselineCount:     len(baselineKeys),
		ByRuleCounts:      byRule,
		Views:             groups,
	}

	if *seedBaseline || *updateBaseline {
		bf, berr := UpdateBaseline(*baselinePath, rep, *seedBaseline)
		if berr != nil {
			fmt.Fprintf(os.Stderr, "ui-lint: %v\n", berr)
			return 1
		}
		rep.BaselineCount = len(bf.Entries)
		// Re-mark items as baselined after baseline update.
		newKeys := make(map[string]bool, len(bf.Entries))
		for _, e := range bf.Entries {
			newKeys[e.Key] = true
		}
		for gi := range rep.Views {
			rep.Views[gi].NewCount = 0
			for ii := range rep.Views[gi].Items {
				rep.Views[gi].Items[ii].Baselined = newKeys[rep.Views[gi].Items[ii].Key]
				if !rep.Views[gi].Items[ii].Baselined {
					rep.Views[gi].NewCount++
				}
			}
		}
		rep.NewViolationCount = 0
		newViolations = nil
		fmt.Fprintf(os.Stderr, "ui-lint: updated baseline at %s (%d entries)\n", *baselinePath, len(bf.Entries))
	}

	if err := WriteReport(resolvedOutDir, rep); err != nil {
		fmt.Fprintf(os.Stderr, "ui-lint: write report: %v\n", err)
		return 1
	}

	fmt.Fprintf(os.Stderr, "ui-lint: audited %d states -> %d raw / %d unique violations (%d new vs %d baseline)\n",
		rep.StatesAudited, rep.TotalRawCount, rep.TotalUniqueCount, rep.NewViolationCount, rep.BaselineCount)
	fmt.Fprintf(os.Stderr, "ui-lint: report written to %s/report.{json,md}\n", resolvedOutDir)

	if len(newViolations) > 0 {
		fmt.Fprintf(os.Stderr, "ui-lint: FAIL — %d new violation(s) beyond baseline:\n", len(newViolations))
		for i, v := range newViolations {
			if i >= 20 {
				fmt.Fprintf(os.Stderr, "  ... and %d more (see %s/report.md)\n", len(newViolations)-20, resolvedOutDir)
				break
			}
			fmt.Fprintf(os.Stderr, "  - [%s] %s | %s: %s\n", v.View, v.Rule, v.Selector, v.Message)
		}
		return 1
	}
	return 0
}

func splitCSV(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		t := strings.TrimSpace(p)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// splitNarrow drops narrow sizes that are already part of the full matrix, so an explicit
// -sizes list that includes a narrow size audits it once, for every locale.
func splitNarrow(sizes, narrow []string) ([]string, []string) {
	have := make(map[string]bool, len(sizes))
	for _, sz := range sizes {
		have[sz] = true
	}
	var out []string
	for _, sz := range narrow {
		if !have[sz] {
			out = append(out, sz)
		}
	}
	return sizes, out
}

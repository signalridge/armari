package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
)

//go:embed checker.js
var checkerJS string

// ViewSpec defines a UI view or modal state to audit.
type ViewSpec struct {
	Name        string
	NarrowOnly  bool
	DesktopOnly bool
	// WideOnly skips viewports narrower than 1100px (the sidebar rail is a drawer there).
	WideOnly  bool
	WaitMs    int
	PrepJS    string
	CleanupJS string
}

// AuditConfig holds matrix dimensions and execution paths for a UI lint run.
type AuditConfig struct {
	SessionName string
	RemoteURL   string
	Cookie      *http.Cookie
	FirstPaper  string
	SecondPaper string
	Locales     []string
	Sizes       []string
	// NarrowSizes are extra viewports audited only for the locales in NarrowLocales, which keeps
	// the cost of a narrow size at a fraction of the full locale matrix.
	NarrowSizes   []string
	NarrowLocales map[string]bool
	// TightSizes are the narrowest viewports (the 480px minimum of the quick-paste window, and the
	// main window's 960px minimum at 200% zoom), audited for TightLocales only.
	TightSizes     []string
	TightLocales   map[string]bool
	Themes         []string
	ViewFilter     map[string]bool
	WorkDir        string
	OutDir         string
	ScreenshotsDir string
	Daemon         *daemon.Client
}

type batchItemOutput struct {
	Command []string        `json:"command"`
	Error   any             `json:"error"`
	Success bool            `json:"success"`
	Result  json.RawMessage `json:"result"`
}

type evalResultEnvelope struct {
	Result json.RawMessage `json:"result"`
}

type checkerRawOutput struct {
	View     string `json:"view"`
	Locale   string `json:"locale"`
	Dir      string `json:"dir"`
	Viewport struct {
		Width  int     `json:"width"`
		Height int     `json:"height"`
		DPR    float64 `json:"dpr"`
	} `json:"viewport"`
	Violations []RawViolation `json:"violations"`
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// RunBrowserAudit drives headless Chrome via agent-browser across the full matrix
// of views × locales × sizes × themes, capturing crops for unique violations.
func RunBrowserAudit(ctx context.Context, cfg AuditConfig) ([]StateAuditResult, error) {
	checkerPath := filepath.Join(cfg.WorkDir, "checker.js")
	if err := os.WriteFile(checkerPath, []byte(checkerJS), 0o600); err != nil {
		return nil, fmt.Errorf("write checker.js: %w", err)
	}

	u, err := url.Parse(cfg.RemoteURL)
	if err != nil {
		return nil, fmt.Errorf("parse remote URL: %w", err)
	}
	uiURL := strings.TrimRight(cfg.RemoteURL, "/") + "/ui/?armari_ui_lint=1#/library"

	defer func() {
		closeCmd := exec.Command("agent-browser", "--session", cfg.SessionName, "close")
		_ = closeCmd.Run()
	}()

	// Launch browser session with --init-script checker.js and set session cookie before navigating to /ui/.
	initBatch := [][]string{
		{"open"},
		{"cookies", "set", cfg.Cookie.Name, cfg.Cookie.Value, "--url", u.Scheme + "://" + u.Host, "--http-only", "--secure", "--same-site", "Lax"},
		{"navigate", uiURL},
		{"wait", "600"},
	}
	if _, err := runAgentBatch(ctx, cfg.SessionName, checkerPath, initBatch); err != nil {
		return nil, fmt.Errorf("initialize browser session: %w", err)
	}

	allViews := append(append(append(append(append(DefaultViewSpecs(cfg.FirstPaper, cfg.SecondPaper), wizardViewSpecs()...), backupViewSpecs()...), parseDockerViewSpecs()...), attachmentViewSpecs()...), discoverViewSpecs()...)
	owner := daemon.Caller{Transport: string(op.TransportCLI), Subject: "ui-lint"}
	screenshotsDir := filepath.Join(cfg.WorkDir, "screenshots")
	if err := os.MkdirAll(screenshotsDir, 0o755); err != nil {
		return nil, err
	}
	var fullShotsDir string
	if cfg.ScreenshotsDir != "" {
		absShots, err := filepath.Abs(cfg.ScreenshotsDir)
		if err != nil {
			return nil, fmt.Errorf("resolve screenshots-dir: %w", err)
		}
		if err := os.MkdirAll(absShots, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir screenshots-dir: %w", err)
		}
		fullShotsDir = absShots
	}

	seenCropKeys := make(map[string]bool)
	var allResults []StateAuditResult
	screenshotCounter := 0

	for _, loc := range cfg.Locales {
		if cfg.Daemon != nil {
			if _, err := invokeDaemonJSON(ctx, cfg.Daemon, owner, "locale.set", map[string]any{
				"requestId": "ui-lint-loc-" + loc,
				"tag":       loc,
			}); err != nil {
				return nil, fmt.Errorf("locale.set(%s): %w", loc, err)
			}
			// Reload /ui/ once per locale so locale.get + all localized strings/dir settle cleanly.
			if _, err := runAgentBatch(ctx, cfg.SessionName, checkerPath, [][]string{
				{"navigate", uiURL},
				{"wait", "450"},
			}); err != nil {
				return nil, fmt.Errorf("reload for locale %s: %w", loc, err)
			}
		}

		locSizes := cfg.Sizes
		if cfg.NarrowLocales[loc] {
			locSizes = append(append([]string{}, cfg.Sizes...), cfg.NarrowSizes...)
		}
		if cfg.TightLocales[loc] {
			locSizes = append(append([]string{}, locSizes...), cfg.TightSizes...)
		}
		for _, sizeStr := range locSizes {
			w, h, err := parseViewportSize(sizeStr)
			if err != nil {
				return nil, err
			}
			for _, theme := range cfg.Themes {
				var activeViews []ViewSpec
				for _, v := range allViews {
					if len(cfg.ViewFilter) > 0 && !cfg.ViewFilter[v.Name] {
						continue
					}
					if v.NarrowOnly && w >= 1100 {
						continue
					}
					if v.DesktopOnly && w < 800 {
						continue
					}
					if v.WideOnly && w < 1100 {
						continue
					}
					activeViews = append(activeViews, v)
				}
				if len(activeViews) == 0 {
					continue
				}

				cmds := [][]string{
					{"set", "viewport", strconv.Itoa(w), strconv.Itoa(h)},
					{"set", "media", theme},
					{"eval", fmt.Sprintf(`document.documentElement.setAttribute('data-appearance', %s)`, jsString(theme))},
					{"press", "Tab"},
					{"wait", "80"},
				}

				type cmdRef struct {
					view     ViewSpec
					idx      int
					shotPath string
				}
				var evalRefs []cmdRef
				for _, v := range activeViews {
					cmds = append(cmds, []string{"eval", v.PrepJS})
					cmds = append(cmds, []string{"wait", strconv.Itoa(v.WaitMs)})
					var fullShotPath string
					if fullShotsDir != "" {
						fullShotPath = filepath.Join(fullShotsDir, fmt.Sprintf("%s-%s-%s-%s.png", loc, v.Name, theme, sizeStr))
						cmds = append(cmds, []string{"screenshot", fullShotPath})
					}
					evalIdx := len(cmds)
					cmds = append(cmds, []string{"eval", fmt.Sprintf(`window.__armariUiLint(%s)`, jsString(v.Name))})
					evalRefs = append(evalRefs, cmdRef{view: v, idx: evalIdx, shotPath: fullShotPath})
					if v.CleanupJS != "" {
						cmds = append(cmds, []string{"eval", v.CleanupJS})
					}
				}

				outs, err := runAgentBatch(ctx, cfg.SessionName, checkerPath, cmds)
				if err != nil {
					return nil, fmt.Errorf("audit batch (%s %s %s): %w", loc, sizeStr, theme, err)
				}

				var needScreenshots []ViewSpec
				batchResults := make(map[string]int)

				for _, ref := range evalRefs {
					if ref.idx >= len(outs) {
						continue
					}
					item := outs[ref.idx]
					if !item.Success {
						return nil, fmt.Errorf("eval failed for %s (%s %s %s): %v", ref.view.Name, loc, sizeStr, theme, item.Error)
					}
					var env evalResultEnvelope
					if err := json.Unmarshal(item.Result, &env); err != nil {
						return nil, fmt.Errorf("decode eval envelope (%s): %w", ref.view.Name, err)
					}
					var parsed checkerRawOutput
					if err := json.Unmarshal(env.Result, &parsed); err != nil {
						return nil, fmt.Errorf("decode checker output (%s): %w (raw: %s)", ref.view.Name, err, string(env.Result))
					}

					stRes := StateAuditResult{
						View:           ref.view.Name,
						Locale:         loc,
						Size:           sizeStr,
						Theme:          theme,
						Dir:            parsed.Dir,
						DPR:            parsed.Viewport.DPR,
						Violations:     parsed.Violations,
						ScreenshotPath: ref.shotPath,
					}

					needShot := false
					for _, v := range parsed.Violations {
						k := ViolationKey(ref.view.Name, v.Rule, v.Selector)
						if !seenCropKeys[k] {
							seenCropKeys[k] = true
							if ref.shotPath == "" {
								needShot = true
							}
						}
					}
					idx := len(allResults)
					allResults = append(allResults, stRes)
					if needShot {
						batchResults[ref.view.Name] = idx
						needScreenshots = append(needScreenshots, ref.view)
					}
				}

				// Capture screenshots only for views that introduced a new unique violation crop.
				if len(needScreenshots) > 0 {
					var shotCmds [][]string
					type shotRef struct {
						viewName string
						path     string
					}
					var shotRefs []shotRef
					for _, v := range needScreenshots {
						screenshotCounter++
						shotPath := filepath.Join(screenshotsDir, fmt.Sprintf("%04d-%s-%s-%s-%s.png", screenshotCounter, v.Name, loc, sizeStr, theme))
						shotCmds = append(shotCmds, []string{"eval", v.PrepJS})
						shotCmds = append(shotCmds, []string{"wait", strconv.Itoa(v.WaitMs)})
						shotCmds = append(shotCmds, []string{"screenshot", shotPath})
						if v.CleanupJS != "" {
							shotCmds = append(shotCmds, []string{"eval", v.CleanupJS})
						}
						shotRefs = append(shotRefs, shotRef{viewName: v.Name, path: shotPath})
					}
					if _, err := runAgentBatch(ctx, cfg.SessionName, checkerPath, shotCmds); err != nil {
						fmt.Fprintf(os.Stderr, "ui-lint: warning: screenshot capture failed (%s %s %s): %v\n", loc, sizeStr, theme, err)
					} else {
						for _, sr := range shotRefs {
							if idx, ok := batchResults[sr.viewName]; ok {
								allResults[idx].ScreenshotPath = sr.path
							}
						}
					}
				}
			}
		}
	}

	return allResults, nil
}

func runAgentBatch(ctx context.Context, sessionName, initScriptPath string, cmds [][]string) ([]batchItemOutput, error) {
	payload, err := json.Marshal(cmds)
	if err != nil {
		return nil, err
	}
	args := []string{
		"--session", sessionName,
		"--ignore-https-errors",
		"--hide-scrollbars", "false",
	}
	if initScriptPath != "" {
		args = append(args, "--init-script", initScriptPath)
	}
	args = append(args, "batch", "--json")

	cmd := exec.CommandContext(ctx, "agent-browser", args...)
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agent-browser batch: %w\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	var outs []batchItemOutput
	if err := json.Unmarshal(stdout.Bytes(), &outs); err != nil {
		return nil, fmt.Errorf("parse agent-browser batch JSON: %w\nraw: %s", err, stdout.String())
	}
	return outs, nil
}

func parseViewportSize(raw string) (int, int, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(raw)), "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid viewport size %q (want WxH)", raw)
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("invalid viewport size %q", raw)
	}
	return w, h, nil
}

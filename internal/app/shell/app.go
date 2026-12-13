package shell

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/domain/importer"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/locales"
)

// IsSubcommand reports whether arg names a headless CLI subcommand that runs
// independently of the desktop single-instance lock (spec.md §3, §14).
func IsSubcommand(arg string) bool {
	switch arg {
	case "mcp", "backup", "restore", "eval":
		return true
	default:
		return false
	}
}

// ShouldLaunchDesktop reports whether non-subcommand CLI arguments represent a
// desktop launch (deep link, macOS LaunchServices flag, or local file/folder).
func ShouldLaunchDesktop(args []string) bool {
	if len(args) == 0 {
		return true
	}
	wd, _ := os.Getwd()
	for _, arg := range args {
		if strings.HasPrefix(arg, "-psn_") || strings.HasPrefix(strings.ToLower(arg), "armari://") {
			continue
		}
		if strings.HasPrefix(strings.ToLower(arg), "file://") {
			if _, ok := ParseLocalFileURI(arg); ok {
				continue
			}
			return false
		}
		if resolved, ok := resolveExistingPath(arg, wd); ok && resolved != "" {
			continue
		}
		if isSupportedLaunchExt(arg) {
			continue
		}
		return false
	}
	return true
}

// Run starts the desktop app with no transport bridge (prefer desktop.Run).
func Run() error {
	return RunWithBridge(HostBridge{})
}

// RunWithBridge starts the desktop app using bridge to bind and notify the
// desktop transport layer without introducing an app -> transport import.
func RunWithBridge(bridge HostBridge) error {
	if bridge.Bind != nil {
		bridge.Bind()
	}
	rt := NewDesktopRuntime(bridge)
	registerPDFProtocol(rt)

	if os.Getenv("MYGO_GENERATE") != "" {
		return mygo.App.Run()
	}

	// Second instance forwards os.Args + cwd to the running instance and exits cleanly.
	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}

	appCtx, cancelApp := context.WithCancel(context.Background())

	var pendingMu sync.Mutex
	var pendingPaths []string
	var pendingURLs []string
	var started bool

	wd, _ := os.Getwd()
	pendingPaths = append(pendingPaths, extractImportPaths(os.Args[1:], wd)...)

	handlePaths := func(paths []string) {
		if len(paths) == 0 {
			return
		}
		pendingMu.Lock()
		isStarted := started
		if !isStarted {
			pendingPaths = append(pendingPaths, paths...)
		}
		pendingMu.Unlock()
		if isStarted {
			rt.SubmitLaunchImport(paths)
		}
	}

	handleURL := func(rawURL string) {
		if strings.TrimSpace(rawURL) == "" {
			return
		}
		focusOrOpenMainWindow()
		pendingMu.Lock()
		isStarted := started
		if !isStarted {
			pendingURLs = append(pendingURLs, rawURL)
		}
		pendingMu.Unlock()
		if isStarted {
			rt.SubmitLaunchURL(rawURL)
		}
	}

	if err := mygo.App.RegisterURLScheme("armari"); err != nil {
		log.Printf("armari: register url scheme: %v", err)
	}
	installAppMenuWith(appCtx, rt, bridge.EmitAppAction)
	offLocale := installLocaleListenersWith(appCtx, rt, bridge.EmitAppAction)
	defer offLocale()
	mygo.App.OnOpenURL(handleURL)
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { bgResidency.markQuitting() })
	mygo.App.OnQuitCanceled(bgResidency.clearQuitting)
	mygo.App.OnActivate(func(visible bool) { handleActivate(visible, focusOrOpenMainWindow) })
	mygo.App.OnDidBecomeActive(func() { mygo.ClearNotifications() })
	mygo.App.OnNotificationClick(func(id string) { handleNotificationClick(id, nil, bridge.EmitAppAction) })

	mygo.App.OnWindowCreated(func(w *mygo.Window) {
		w.OnFileDrop(func(e *mygo.FileDropEvent) {
			if e == nil || len(e.Paths) == 0 {
				return
			}
			if bridge.EmitFilesDropped != nil {
				bridge.EmitFilesDropped(e.Paths, e.X, e.Y)
			}
		})
	})

	mygo.App.OnSecondInstance(func(args []string, workingDir string) {
		focusOrOpenMainWindow()
		handlePaths(extractImportPaths(args, workingDir))
	})

	mygo.App.WhenReady(func() {
		if err := rt.Start(appCtx, mygo.App.Version(), true); err != nil {
			log.Printf("armari: startup failed: %v", err)
			if errors.Is(err, store.ErrSchemaMismatch) {
				go func() {
					handleSchemaMismatchStartup(err)
					mygo.App.Quit()
				}()
				return
			}
			if errors.Is(err, store.ErrLibraryMismatch) {
				go func() {
					handleLibraryMismatchStartup(err)
					mygo.App.Quit()
				}()
				return
			}
			mygo.App.Quit()
			return
		}
		pendingMu.Lock()
		started = true
		queuedPaths := pendingPaths
		queuedURLs := pendingURLs
		pendingPaths = nil
		pendingURLs = nil
		pendingMu.Unlock()
		if len(queuedPaths) > 0 {
			rt.SubmitLaunchImport(queuedPaths)
		}
		for _, rawURL := range queuedURLs {
			rt.SubmitLaunchURL(rawURL)
		}
	})

	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			cancelApp()
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = rt.Stop(stopCtx)
		})
	}
	mygo.App.OnQuit(shutdown)
	defer shutdown()

	return mygo.App.Run()
}

func focusOrOpenMainWindow() {
	if w := currentMainWindow(); w != nil {
		if w.IsMinimized() {
			w.Restore()
		}
		w.Show()
		w.Focus()
		return
	}
	openMainWindow()
}

func openDeepLink(ctx context.Context, handler func(context.Context, string) error, rawURL string) {
	if handler == nil {
		log.Printf("armari: open deep link %s: no deep link handler wired", redactDeepLinkForLog(rawURL))
		return
	}
	if err := handler(ctx, rawURL); err != nil {
		log.Printf("armari: open deep link %s: %v", redactDeepLinkForLog(rawURL), err)
	}
}

func redactDeepLinkForLog(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" {
		return "<invalid>"
	}
	q := u.Query()
	attID := strings.TrimSpace(q.Get("attachment_id"))
	if attID == "" {
		attID = strings.TrimSpace(q.Get("attachment"))
	}
	page := strings.TrimSpace(q.Get("page"))
	target := u.Scheme + "://" + u.Host + u.Path
	if attID != "" && page != "" {
		return target + "?attachment_id=" + attID + "&page=" + page
	}
	if attID != "" {
		return target + "?attachment_id=" + attID
	}
	return target
}

func importLaunchPaths(ctx context.Context, rt *DesktopRuntime, paths []string) {
	if rt == nil || len(paths) == 0 {
		return
	}
	c := rt.Container()
	reg := rt.OpRegistry()
	if c == nil || reg == nil {
		rt.launchMu.Lock()
		rt.pendingLaunch = append(rt.pendingLaunch, paths...)
		rt.launchMu.Unlock()
		return
	}
	linkMode := ""
	if lm, err := resident.LibraryLinkMode(ctx, c.DB); err == nil && lm != "" {
		linkMode = lm
	}
	raw, err := json.Marshal(ops.ImportFileIn{
		Paths:    paths,
		LinkMode: linkMode,
	})
	if err != nil {
		log.Printf("armari: marshal launch import request: %v", err)
		return
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "desktop-launch",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	if _, err := reg.Invoke(ctx, caller, "import.file", raw); err != nil {
		log.Printf("armari: import launch paths: %v", err)
	}
}

func extractImportPaths(args []string, workingDir string) []string {
	if len(args) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(args))
	var out []string
	for _, raw := range args {
		arg := strings.TrimSpace(raw)
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		if strings.HasPrefix(strings.ToLower(arg), "armari://") {
			continue
		}
		resolved, ok := resolveExistingPath(arg, workingDir)
		if !ok {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	return out
}

func resolveExistingPath(arg, workingDir string) (string, bool) {
	candidate := arg
	if strings.HasPrefix(strings.ToLower(candidate), "file://") {
		localPath, ok := ParseLocalFileURI(candidate)
		if !ok {
			return "", false
		}
		candidate = localPath
	}
	if !filepath.IsAbs(candidate) && workingDir != "" {
		candidate = filepath.Join(workingDir, candidate)
	}
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", false
	}
	if _, err := os.Stat(abs); err != nil {
		return "", false
	}
	return abs, true
}

func isSupportedLaunchExt(arg string) bool {
	return strings.EqualFold(filepath.Ext(arg), ".pdf") || importer.IsBibliographyPath(arg)
}

func handleSchemaMismatchStartup(err error) {
	dataDir, dirErr := config.DataDir()
	if dirErr != nil {
		log.Printf("armari: resolve data directory for schema mismatch dialog: %v", dirErr)
	}
	handleSchemaMismatchStartupWith(
		err,
		dataDir,
		locales.In(i18n.Locale()),
		mygo.Dialog.Message,
		mygo.Shell.ShowItemInFolder,
	)
}

// handleLibraryMismatchStartup blocks startup when the default library's
// database carries a different library UUID than its device.db binding
// (spec §20.3, M-C-13). Nothing is opened or modified.
func handleLibraryMismatchStartup(err error) {
	dataDir, dirErr := config.DataDir()
	if dirErr != nil {
		log.Printf("armari: resolve data directory for library mismatch dialog: %v", dirErr)
	}
	msgs := locales.In(i18n.Locale())
	showBlockingStartupDialog(err, dataDir, msgs, msgs.LibraryMismatchTitle(), msgs.LibraryMismatchMessage(), mygo.Dialog.Message, mygo.Shell.ShowItemInFolder)
}

func handleSchemaMismatchStartupWith(
	err error,
	dataDir string,
	msgs locales.Messages,
	showDialog func(mygo.MessageOptions) (mygo.MessageResult, error),
	revealPath func(string),
) {
	showBlockingStartupDialog(err, dataDir, msgs, msgs.SchemaMismatchTitle(), msgs.SchemaMismatchMessage(), showDialog, revealPath)
}

// showBlockingStartupDialog shows an error dialog with "show data directory"
// and "quit" buttons; the data directory is only revealed, never changed.
func showBlockingStartupDialog(
	err error,
	dataDir string,
	msgs locales.Messages,
	title, message string,
	showDialog func(mygo.MessageOptions) (mygo.MessageResult, error),
	revealPath func(string),
) {
	if showDialog == nil {
		return
	}
	revealLabel := schemaMismatchRevealLabel(msgs, runtime.GOOS)
	quitLabel := msgs.SchemaMismatchQuit()

	detail := ""
	if err != nil {
		detail = err.Error()
	}

	res, dlgErr := showDialog(mygo.MessageOptions{
		Type:          mygo.MessageError,
		Title:         title,
		Message:       message,
		Detail:        detail,
		Buttons:       []string{revealLabel, quitLabel},
		DefaultButton: 0,
		CancelButton:  1,
	})
	if dlgErr != nil {
		log.Printf("armari: schema mismatch dialog failed: %v", dlgErr)
		return
	}
	if res.Button == 0 && strings.TrimSpace(dataDir) != "" && revealPath != nil {
		target := dataDir
		dbPath := filepath.Join(dataDir, "armari.db")
		if _, statErr := os.Stat(dbPath); statErr == nil {
			target = dbPath
		}
		revealPath(target)
	}
}

func schemaMismatchRevealLabel(msgs locales.Messages, goos string) string {
	switch goos {
	case "darwin":
		return msgs.SchemaMismatchRevealMac()
	case "windows":
		return msgs.SchemaMismatchRevealWin()
	default:
		return msgs.SchemaMismatchRevealLinux()
	}
}

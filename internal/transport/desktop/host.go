// Package desktop holds the minimal MyGo services bound to the frontend
// (M-A-11, spec.md §12.2): the unified Ops.Invoke entrypoint, AppInfo, and
// OS host services (pickers, reveal, deep links, clipboard, drag-out, window).
package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"

	"github.com/signalridge/armari/internal/app/parsedocker"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/locales"
)

// Rect is a PDF-point rectangle [x1, y1, x2, y2] in CropBox top-left coordinates.
type Rect = [4]float64

// OpenAttachmentEvent navigates the reader UI to an attachment and page
// (triggered by armari://open?... deep links, spec.md §5.6, §11.4).
type OpenAttachmentEvent struct {
	AttachmentID string `json:"attachmentId"`
	PaperID      string `json:"paperId,omitempty"`
	PageIndex    int    `json:"pageIndex"`
	SHA256       string `json:"sha256,omitempty"`
	Rects        []Rect `json:"rects,omitempty"`
	Quote        string `json:"quote,omitempty"`
	PDFURL       string `json:"pdfUrl,omitempty"`
	RawURL       string `json:"rawUrl,omitempty"`
}

// FilesDroppedEvent notifies the UI when files or directories are dropped on a window.
type FilesDroppedEvent struct {
	Paths []string `json:"paths"`
	X     int      `json:"x"`
	Y     int      `json:"y"`
}

// AppActionEvent carries native application menu actions (canonical action IDs
// from internal/app/actions, or "jobs" from background job notifications).
type AppActionEvent struct {
	Action string `json:"action"`
}

// QuickPasteShownEvent notifies the quick-paste panel window to focus and reset search.
type QuickPasteShownEvent struct {
	Timestamp int64 `json:"timestamp"`
}

// ClipboardContent holds the host clipboard payload read via mygo.Clipboard.
type ClipboardContent struct {
	Files []string `json:"files,omitempty"`
	Text  string   `json:"text,omitempty"`
}

// ExportAttachmentResult describes the outcome of exporting a verified attachment file.
type ExportAttachmentResult struct {
	Exported bool   `json:"exported"`
	Filename string `json:"filename,omitempty"`
}

// BackupResult describes the outcome of a desktop full backup. Done is false
// when the user dismissed the folder picker. Missing counts files that were
// absent on disk and Changed counts files whose bytes differ from the indexed
// hash (copied as they are); both are only listed in the backup report.
// Warnings is Missing plus Changed.
type BackupResult struct {
	Done     bool   `json:"done"`
	Dir      string `json:"dir,omitempty"`
	Files    int    `json:"files,omitempty"`
	Verified int    `json:"verified,omitempty"`
	Missing  int    `json:"missing,omitempty"`
	Changed  int    `json:"changed,omitempty"`
	Warnings int    `json:"warnings,omitempty"`
}

// RestoreResult describes the outcome of restoring a backup into a new data
// directory. Done is false when the user dismissed a folder picker.
type RestoreResult struct {
	Done       bool   `json:"done"`
	DataDir    string `json:"dataDir,omitempty"`
	LibraryDir string `json:"libraryDir,omitempty"`
}

// ParseServicesResult is the outcome of detecting Docker or starting the
// bundled parse services (spec.md §8.5). State is one of not_installed,
// not_running, ready, started, failed.
type ParseServicesResult = parsedocker.DockerResult

// Typed host events emitted to frontend pages (spec.md §12.2).
var (
	AttachmentsOpen = mygo.NewEvent[OpenAttachmentEvent]("attachments.open")
	ImporterDropped = mygo.NewEvent[FilesDroppedEvent]("importer.dropped")
	AppAction       = mygo.NewEvent[AppActionEvent]("app.action")
	QuickPasteShown = mygo.NewEvent[QuickPasteShownEvent]("quickpaste.shown")
)

var (
	errHostNotReady       = errors.New("desktop: host backend is not ready")
	errQuickPasteNotReady = errors.New("desktop: quick-paste controller is not ready")

	hostBackendMu sync.RWMutex
	hostBackend   shell.HostBackend

	quickPasteCtrlMu sync.RWMutex
	quickPasteCtrl   shell.QuickPasteController

	pendingOpenMu sync.Mutex
	pendingOpen   *OpenAttachmentEvent

	dialogOpenFn = func(opts mygo.OpenDialogOptions) ([]string, error) { return mygo.Dialog.Open(opts) }
	dialogSaveFn = func(opts mygo.SaveDialogOptions) (string, error) { return mygo.Dialog.Save(opts) }
	dockBadgeFn  = func(n int) {
		if runtime.GOOS != "darwin" {
			return
		}
		ready := mygo.App.IsReady()
		if !ready {
			log.Printf("armari: dock badge %d dropped: app not ready", n)
			return
		}
		mygo.App.SetBadgeCount(n)
		// mygo sets NSDockTile.badgeLabel (no notification permission involved); read it back
		// so a badge that never shows can be told apart from a call that never arrived.
		log.Printf("armari: dock badge set to %d (dock tile now shows %q)", n, mygo.App.Dock.Badge())
	}
	shellShowInDirFn = func(path string) { mygo.Shell.ShowItemInFolder(path) }
	shellOpenPathFn  = func(path string) error { return mygo.Shell.OpenPath(path) }
	shellPreviewFn   = func(path string) error { return mygo.Shell.PreviewItem(path) }
	setThemeSourceFn = func(s mygo.ThemeSource) { mygo.Theme.SetSource(s) }
	clipboardReadFn  = func(formats ...transfer.Format) (transfer.Data, error) {
		if !mygo.App.IsReady() {
			return transfer.Data{}, errs.New(errs.CodeUnsupported, "desktop clipboard is not ready")
		}
		return mygo.Clipboard.Read(formats...)
	}
	clipboardWriteTextFn = func(text string) error {
		if !mygo.App.IsReady() {
			return errs.New(errs.CodeUnsupported, "desktop clipboard is not ready")
		}
		mygo.Clipboard.WriteText(text)
		return nil
	}
)

// SetQuickPasteController installs or clears the controller for the quick-paste panel window.
func SetQuickPasteController(ctrl shell.QuickPasteController) {
	quickPasteCtrlMu.Lock()
	quickPasteCtrl = ctrl
	quickPasteCtrlMu.Unlock()
}

func getQuickPasteController() (shell.QuickPasteController, error) {
	quickPasteCtrlMu.RLock()
	ctrl := quickPasteCtrl
	quickPasteCtrlMu.RUnlock()
	if ctrl == nil {
		return nil, errQuickPasteNotReady
	}
	return ctrl, nil
}

// EmitQuickPasteShown broadcasts a "quickpaste.shown" event to open frontend pages.
func EmitQuickPasteShown() {
	if !mygo.App.IsReady() {
		return
	}
	_ = QuickPasteShown.Broadcast(QuickPasteShownEvent{Timestamp: time.Now().UnixMilli()})
}

// SetHostBackend installs or clears the backend used by Host OS actions.
func SetHostBackend(b shell.HostBackend) {
	hostBackendMu.Lock()
	hostBackend = b
	hostBackendMu.Unlock()
}

func getHostBackend() (shell.HostBackend, error) {
	hostBackendMu.RLock()
	b := hostBackend
	hostBackendMu.RUnlock()
	if b == nil {
		return nil, errHostNotReady
	}
	return b, nil
}

// EmitOpenAttachment stores ev as the latest pending open target (for cold-start
// WebView pickup) and broadcasts an "attachments.open" event when ready.
func EmitOpenAttachment(ev OpenAttachmentEvent) {
	cp := ev
	if len(ev.Rects) > 0 {
		cp.Rects = append([]Rect(nil), ev.Rects...)
	}
	pendingOpenMu.Lock()
	pendingOpen = &cp
	pendingOpenMu.Unlock()

	if !mygo.App.IsReady() {
		return
	}
	_ = AttachmentsOpen.Broadcast(ev)
}

// EmitFilesDropped broadcasts a native window file drop ("importer.dropped") to the frontend.
func EmitFilesDropped(paths []string, x, y int) {
	if !mygo.App.IsReady() || len(paths) == 0 {
		return
	}
	_ = ImporterDropped.Broadcast(FilesDroppedEvent{
		Paths: append([]string(nil), paths...),
		X:     x,
		Y:     y,
	})
}

// EmitAppAction broadcasts a native menu command ("app.action") to the frontend.
func EmitAppAction(action string) {
	if !mygo.App.IsReady() || action == "" {
		return
	}
	_ = AppAction.Broadcast(AppActionEvent{Action: action})
}

func takePendingOpenAttachment() *OpenAttachmentEvent {
	pendingOpenMu.Lock()
	defer pendingOpenMu.Unlock()
	if pendingOpen == nil {
		return nil
	}
	out := *pendingOpen
	pendingOpen = nil
	return &out
}

// Host exposes OS-native desktop capabilities that cannot be fulfilled by the
// headless op registry: file/directory pickers, reveal/open external, deep-link
// handoff, clipboard access, and file drag-out (M-A-11, spec.md §12.2).
type Host struct{}

// PickFiles opens the native OS file picker and returns selected PDF or
// bibliography file paths (nil/empty when canceled).
func (Host) PickFiles(ctx context.Context) ([]string, error) {
	return dialogOpenFn(mygo.OpenDialogOptions{
		Parent: mygo.CallerWindow(ctx),
		Title:  locales.DialogPickFilesTitle(),
		Filters: []mygo.FileFilter{
			{
				Name:       locales.DialogFilterAllPapers(),
				Extensions: []string{"pdf", "bib", "bibtex", "ris", "enw", "json", "csl"},
				MIMETypes:  []string{"application/pdf"},
			},
			{
				Name:       locales.DialogFilterPdf(),
				Extensions: []string{"pdf"},
				MIMETypes:  []string{"application/pdf"},
			},
			{
				Name:       locales.DialogFilterBibliography(),
				Extensions: []string{"bib", "bibtex", "ris", "enw", "json", "csl"},
			},
		},
		Multiple: true,
	})
}

// PickDirectory opens the native OS folder picker and returns the chosen
// directory path (empty string when canceled).
func (Host) PickDirectory(ctx context.Context, title string) (string, error) {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		trimmed = locales.DialogPickFolderTitle()
	}
	paths, err := dialogOpenFn(mygo.OpenDialogOptions{
		Parent:    mygo.CallerWindow(ctx),
		Title:     trimmed,
		Directory: true,
		Multiple:  false,
	})
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "", nil
	}
	return paths[0], nil
}

// pickDir shows the native folder picker and returns "" when canceled.
func pickDir(ctx context.Context, title string) (string, error) {
	paths, err := dialogOpenFn(mygo.OpenDialogOptions{
		Parent:    mygo.CallerWindow(ctx),
		Title:     title,
		Directory: true,
	})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

// BackupLibrary asks for a parent folder, then writes a verified full backup of
// the active library into a new timestamped subfolder of it (spec §13.2).
func (Host) BackupLibrary(ctx context.Context, includeLinked bool) (BackupResult, error) {
	b, err := getHostBackend()
	if err != nil {
		return BackupResult{}, err
	}
	parent, err := pickDir(ctx, locales.DialogPickBackupDestTitle())
	if err != nil || parent == "" {
		return BackupResult{}, err
	}
	dest := newBackupDir(parent, time.Now())
	sum, err := b.BackupLibrary(ctx, dest, includeLinked)
	if err != nil {
		return BackupResult{}, err
	}
	return BackupResult{Done: true, Dir: dest, Files: sum.Files, Verified: sum.Verified, Missing: sum.Missing, Changed: sum.Changed, Warnings: sum.Missing + sum.Changed}, nil
}

// parseDocker is the docker runner; tests replace it.
var parseDocker = parsedocker.Docker{}

// parseServicesDir is where the embedded compose file is written.
func parseServicesDir() (string, error) {
	dir, err := config.DataDir()
	if err != nil {
		return "", fmt.Errorf("desktop: resolve data dir: %w", err)
	}
	return filepath.Join(dir, "parse-services"), nil
}

// ParseServicesStatus reports whether Docker is installed and running, so the
// settings page can offer the "start parse services" button (spec.md §8.5).
func (Host) ParseServicesStatus(ctx context.Context) ParseServicesResult {
	return parseDocker.Detect(ctx)
}

// parseStartMu serialises StartParseServices.
var parseStartMu sync.Mutex

// StartParseServices writes the embedded deploy/compose.yaml into the data
// directory and runs `docker compose up -d` for GROBID and docling-serve. It
// can take minutes while images are pulled.
func (Host) StartParseServices(ctx context.Context) (ParseServicesResult, error) {
	// One start at a time: a second window or a reload must not run a parallel `compose up`.
	if !parseStartMu.TryLock() {
		return ParseServicesResult{}, errors.New("desktop: parse services are already starting")
	}
	defer parseStartMu.Unlock()
	dir, err := parseServicesDir()
	if err != nil {
		return ParseServicesResult{}, err
	}
	return parseDocker.Start(ctx, dir)
}

// RestoreBackup asks for a backup folder and a parent folder, then restores the
// backup into a new subfolder of that parent. The active library is not touched.
func (Host) RestoreBackup(ctx context.Context) (RestoreResult, error) {
	b, err := getHostBackend()
	if err != nil {
		return RestoreResult{}, err
	}
	src, err := pickDir(ctx, locales.DialogPickRestoreSrcTitle())
	if err != nil || src == "" {
		return RestoreResult{}, err
	}
	parent, err := pickDir(ctx, locales.DialogPickRestoreDestTitle())
	if err != nil || parent == "" {
		return RestoreResult{}, err
	}
	dest := filepath.Join(parent, "armari-restored-"+time.Now().Format("20060102-150405"))
	sum, err := b.RestoreBackup(ctx, src, dest)
	if err != nil {
		return RestoreResult{}, err
	}
	return RestoreResult{Done: true, DataDir: sum.DataDir, LibraryDir: sum.LibraryDir}, nil
}

// SetDockBadge shows count on the application's Dock icon (macOS); zero or less
// clears it. It is a no-op where the platform has no Dock badge.
func (Host) SetDockBadge(_ context.Context, count int) error {
	dockBadgeFn(max(count, 0))
	return nil
}

// PickZoteroSource opens the native OS file picker for selecting a Zotero 7
// SQLite database (zotero.sqlite) or a Zotero/Paperlib CSV file.
func (Host) PickZoteroSource(ctx context.Context) (string, error) {
	paths, err := dialogOpenFn(mygo.OpenDialogOptions{
		Parent: mygo.CallerWindow(ctx),
		Title:  locales.DialogPickZoteroTitle(),
		Filters: []mygo.FileFilter{
			{
				Name:       locales.DialogFilterZotero(),
				Extensions: []string{"sqlite", "sqlite3", "db", "csv"},
			},
		},
		Multiple: false,
	})
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "", nil
	}
	return paths[0], nil
}

// PickSavePDFPath opens the native OS Save dialog to choose a destination path
// for exporting an annotated PDF copy (empty string when canceled).
func (Host) PickSavePDFPath(ctx context.Context, defaultFilename string) (string, error) {
	name := pdfserve.AnnotatedFilename(defaultFilename, "annotated")
	return dialogSaveFn(mygo.SaveDialogOptions{
		Parent:            mygo.CallerWindow(ctx),
		Title:             locales.DialogSaveAnnotatedPdfTitle(),
		DefaultPath:       name,
		CreateDirectories: true,
		Filters: []mygo.FileFilter{
			{
				Name:       locales.DialogFilterPdf(),
				Extensions: []string{"pdf"},
				MIMETypes:  []string{"application/pdf"},
			},
		},
	})
}

// SetAppearance synchronizes the native MyGo window appearance (macOS
// NSAppearance, Windows 11 Mica and caption glyphs, and Linux GTK4 window
// controls) with the user's selected theme ("system", "light", or "dark").
func (Host) SetAppearance(mode string) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "dark":
		setThemeSourceFn(mygo.ThemeDark)
	case "light":
		setThemeSourceFn(mygo.ThemeLight)
	default:
		setThemeSourceFn(mygo.ThemeSystem)
	}
}

// RevealAttachment reveals the attachment file in the OS file manager.
func (Host) RevealAttachment(ctx context.Context, attachmentID string) error {
	b, err := getHostBackend()
	if err != nil {
		return err
	}
	absPath, err := b.ResolveAttachmentPath(ctx, attachmentID)
	if err != nil {
		return err
	}
	shellShowInDirFn(absPath)
	return nil
}

// OpenAttachmentExternal opens the attachment file with the system's default application.
func (Host) OpenAttachmentExternal(ctx context.Context, attachmentID string) error {
	b, err := getHostBackend()
	if err != nil {
		return err
	}
	absPath, err := b.ResolveAttachmentPath(ctx, attachmentID)
	if err != nil {
		return err
	}
	return shellOpenPathFn(absPath)
}

// PreviewAttachment shows the attachment file in the macOS Quick Look panel
// (spec §12.4). Other platforms report an unsupported error, which the
// frontend never triggers because it gates the call on the platform.
func (Host) PreviewAttachment(ctx context.Context, attachmentID string) error {
	b, err := getHostBackend()
	if err != nil {
		return err
	}
	absPath, err := b.ResolveAttachmentPath(ctx, attachmentID)
	if err != nil {
		return err
	}
	return shellPreviewFn(absPath)
}

// ExportAttachment verifies the attachment on disk against its recorded SHA-256
// digest, prompts for a destination via the OS save dialog, and atomically writes
// the verified copy (M-P-20 Web-style export fallback).
func (Host) ExportAttachment(ctx context.Context, attachmentID string) (ExportAttachmentResult, error) {
	b, err := getHostBackend()
	if err != nil {
		return ExportAttachmentResult{}, err
	}
	dl, err := b.ResolveAttachmentDownload(ctx, attachmentID)
	if err != nil {
		return ExportAttachmentResult{}, err
	}
	f, info, err := pdfserve.VerifyAndOpenDownload(ctx, dl)
	if err != nil {
		return ExportAttachmentResult{}, err
	}
	defer f.Close()

	destPath, err := dialogSaveFn(mygo.SaveDialogOptions{
		Parent:            mygo.CallerWindow(ctx),
		DefaultPath:       info.Filename,
		CreateDirectories: true,
		Filters:           saveFiltersForAttachment(info.ContentType, info.Filename),
	})
	if err != nil {
		return ExportAttachmentResult{}, fmt.Errorf("desktop: save dialog: %w", err)
	}
	if strings.TrimSpace(destPath) == "" {
		return ExportAttachmentResult{Exported: false}, nil
	}
	if err := pdfserve.CopyVerifiedToPath(ctx, f, info, dl.Path, destPath, dl.RootDir, dl.DataDir); err != nil {
		return ExportAttachmentResult{}, err
	}
	return ExportAttachmentResult{
		Exported: true,
		Filename: filepath.Base(destPath),
	}, nil
}

func saveFiltersForAttachment(contentType, filename string) []mygo.FileFilter {
	if strings.EqualFold(contentType, "application/pdf") || strings.EqualFold(filepath.Ext(filename), ".pdf") {
		return []mygo.FileFilter{
			{
				Name:       locales.DialogFilterPdf(),
				Extensions: []string{"pdf"},
				MIMETypes:  []string{"application/pdf"},
			},
		}
	}
	if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(filename)), "."); ext != "" {
		return []mygo.FileFilter{
			{
				Name:       strings.ToUpper(ext),
				Extensions: []string{ext},
			},
		}
	}
	return nil
}

// readClipboard reads local file paths or text from the system clipboard for
// Go-side host bridge callers (not JS-bound).
func readClipboard(_ context.Context) (ClipboardContent, error) {
	data, err := clipboardReadFn(transfer.FileList, transfer.URIList, transfer.Text)
	if err != nil {
		if errors.Is(err, transfer.ErrFormat) {
			return ClipboardContent{}, nil
		}
		return ClipboardContent{}, err
	}
	if files, fErr := data.Files(); fErr == nil && len(files) > 0 {
		return ClipboardContent{Files: files}, nil
	}
	if raw, tErr := data.Read(transfer.Text); tErr == nil && strings.TrimSpace(string(raw)) != "" {
		return ClipboardContent{Text: string(raw)}, nil
	}
	return ClipboardContent{}, nil
}

// ParseOpenDeepLink parses an armari://open?... deep link URL. It accepts both
// `attachment_id` and `attachment`, along with `page`, `sha256`, `rects`, and `quote`.
func ParseOpenDeepLink(rawURL string) (OpenAttachmentEvent, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return OpenAttachmentEvent{}, errors.New("desktop: invalid deep link URL")
	}
	if !strings.EqualFold(u.Scheme, "armari") {
		return OpenAttachmentEvent{}, fmt.Errorf("desktop: unsupported deep link scheme %q", u.Scheme)
	}
	action := strings.ToLower(strings.Trim(u.Host+u.Path, "/"))
	if action != "open" {
		return OpenAttachmentEvent{}, fmt.Errorf("desktop: unsupported deep link action %q", action)
	}
	q := u.Query()
	attID := strings.TrimSpace(q.Get("attachment_id"))
	if attID == "" {
		attID = strings.TrimSpace(q.Get("attachment"))
	}
	if attID == "" {
		return OpenAttachmentEvent{}, errors.New("desktop: deep link missing attachment id")
	}

	pageIdx := 0
	if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
		p, err := strconv.Atoi(rawPage)
		if err != nil || p < 0 {
			return OpenAttachmentEvent{}, fmt.Errorf("desktop: invalid deep link page %q", rawPage)
		}
		pageIdx = p
	}

	var rects []Rect
	if rawRects := strings.TrimSpace(q.Get("rects")); rawRects != "" {
		if err := json.Unmarshal([]byte(rawRects), &rects); err != nil {
			return OpenAttachmentEvent{}, fmt.Errorf("desktop: invalid deep link rects: %w", err)
		}
	}

	return OpenAttachmentEvent{
		AttachmentID: attID,
		PageIndex:    pageIdx,
		SHA256:       strings.TrimSpace(q.Get("sha256")),
		Rects:        rects,
		Quote:        strings.TrimSpace(q.Get("quote")),
		PDFURL:       "armari-pdf://localhost/" + url.PathEscape(attID),
		RawURL:       rawURL,
	}, nil
}

// resolveOpenURL parses rawURL and verifies the target attachment via HostBackend.
func resolveOpenURL(ctx context.Context, rawURL string) (OpenAttachmentEvent, error) {
	ev, err := ParseOpenDeepLink(rawURL)
	if err != nil {
		return OpenAttachmentEvent{}, err
	}
	b, err := getHostBackend()
	if err != nil {
		return OpenAttachmentEvent{}, err
	}
	paperID, sha, err := b.LookupAttachment(ctx, ev.AttachmentID)
	if err != nil {
		return OpenAttachmentEvent{}, fmt.Errorf("desktop: load attachment %q: %w", ev.AttachmentID, err)
	}
	ev.PaperID = paperID
	if ev.SHA256 == "" {
		ev.SHA256 = sha
	}
	return ev, nil
}

// openURL resolves an armari://open?... deep link, caches it for cold start,
// and broadcasts an "attachments.open" event to open reader views.
func openURL(ctx context.Context, rawURL string) (OpenAttachmentEvent, error) {
	ev, err := resolveOpenURL(ctx, rawURL)
	if err != nil {
		return OpenAttachmentEvent{}, err
	}
	EmitOpenAttachment(ev)
	return ev, nil
}

// ConsumePendingOpenTarget returns and clears any queued deep-link navigation
// target created before the frontend finished mounting.
func (Host) ConsumePendingOpenTarget(_ context.Context) (*OpenAttachmentEvent, error) {
	return takePendingOpenAttachment(), nil
}

// ShowQuickPaste displays and focuses the floating quick-paste panel window.
func (Host) ShowQuickPaste(_ context.Context) error {
	ctrl, err := getQuickPasteController()
	if err != nil {
		return err
	}
	ctrl.Show()
	return nil
}

// HideQuickPaste hides the floating quick-paste panel window.
func (Host) HideQuickPaste(_ context.Context) error {
	ctrl, err := getQuickPasteController()
	if err != nil {
		return err
	}
	ctrl.Hide()
	return nil
}

// CopyText writes plain text directly to the native system clipboard.
func (Host) CopyText(_ context.Context, text string) error {
	return clipboardWriteTextFn(text)
}

// Bind registers the minimal desktop MyGo bindings (Ops + AppInfo + Host + Setup).
func Bind() {
	mygo.Bind(
		AppInfo{},
		Ops{},
		Host{},
		Setup{},
	)
	bindReaderDev()
	bindPerfProbe()
}

// newBackupDir returns a not-yet-existing armari-backup-<timestamp> path in
// parent, adding a numeric suffix when the name is taken. The backup itself
// creates it exclusively and refuses an existing folder.
func newBackupDir(parent string, now time.Time) string {
	base := "armari-backup-" + now.Format("20060102-150405")
	dest := filepath.Join(parent, base)
	for i := 2; i < 1000; i++ {
		if _, err := os.Lstat(dest); errors.Is(err, os.ErrNotExist) {
			break
		}
		dest = filepath.Join(parent, fmt.Sprintf("%s-%d", base, i))
	}
	return dest
}

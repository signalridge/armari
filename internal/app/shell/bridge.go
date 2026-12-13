package shell

import (
	"context"
	"net/http"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
)

// HostBackend supplies attachment lookup capabilities to desktop host services
// without coupling internal/transport/desktop to domain packages.
type HostBackend interface {
	ResolveAttachmentPath(ctx context.Context, attachmentID string) (string, error)
	LookupAttachment(ctx context.Context, attachmentID string) (paperID, sha256 string, err error)
	ResolveAttachmentDownload(ctx context.Context, attachmentID string) (pdfserve.DownloadAttachment, error)
	// BackupLibrary writes a verified full backup of the active library into destDir (spec §13.2).
	BackupLibrary(ctx context.Context, destDir string, includeLinked bool) (BackupSummary, error)
	// RestoreBackup restores backupDir into the new, empty newDataDir; the active library is untouched.
	RestoreBackup(ctx context.Context, backupDir, newDataDir string) (RestoreSummary, error)
}

// BackupSummary reports the attachment verification counts of a finished backup.
type BackupSummary struct {
	Files    int
	Verified int
	// Missing counts managed files that were absent on disk and are only
	// recorded in the backup report.
	Missing int
	// Changed counts files whose bytes differ from the indexed hash; they are
	// copied as they are and reported.
	Changed int
}

// RestoreSummary names the directories a restore created.
type RestoreSummary struct {
	DataDir    string
	LibraryDir string
}

// HTTPListenerHandle controls a daemon-owned loopback HTTP API + /mcp listener.
type HTTPListenerHandle interface {
	CloseSSE()
	Close(ctx context.Context) error
}

// StartHTTPListenerFunc starts a daemon-owned loopback HTTP API + /mcp listener
// provided by the transport layer without introducing an app -> transport import.
type StartHTTPListenerFunc func(
	addr, version string,
	reg *op.Registry,
	bus *event.Bus,
	cfg *config.Manager,
	secrets *secret.Store,
	resolvePDF func(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error),
	resolveDownload func(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.DownloadAttachment, error),
	serveAnnotated func(ctx context.Context, w http.ResponseWriter, r *http.Request, caller op.Caller, attachmentID string) error,
	readyCheck func(context.Context) error,
	admit func(ctx context.Context) (context.Context, func(), bool),
	liveMCPTools func(ctx context.Context, libSelector string) (map[string]bool, error),
	invoke func(ctx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error),
) (HTTPListenerHandle, error)

// MCPConfigGenFunc generates copyable MCP client configuration snippets.
type MCPConfigGenFunc func(opts ops.MCPClientGenOptions) []ops.MCPClientSnippetDTO

// QuickPasteController controls the desktop quick-paste floating panel window.
type QuickPasteController interface {
	Show()
	Hide()
	Toggle()
}

// HostBridge decouples internal/app/shell from internal/transport/desktop (and
// other transport packages) so dependencies flow strictly transport -> app ->
// domain -> platform (M-A-22).
type HostBridge struct {
	Bind                    func()
	SetOps                  func(reg *op.Registry, bus *event.Bus)
	SetLibraryResolver      func(fn func() string)
	SetHostBackend          func(backend HostBackend)
	SetSetupBackend         func(backend SetupBackend)
	SetQuickPasteController func(ctrl QuickPasteController)
	EmitFilesDropped        func(paths []string, x, y int)
	EmitAppAction           func(action string)
	EmitQuickPasteShown     func()
	OpenDeepLink            func(ctx context.Context, rawURL string) error
	ReadClipboard           func(ctx context.Context) (ops.ClipboardContent, error)
	MCPConfigGen            MCPConfigGenFunc
	MCPToolDefaults         func(reg *op.Registry) map[string]bool
	StartHTTPListener       StartHTTPListenerFunc
	AppNotices              string
}

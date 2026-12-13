package desktop

import (
	"context"
	"net/http"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/serve"
)

type loopbackAttachmentResolver struct {
	resolvePDF      func(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error)
	resolveDownload func(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.DownloadAttachment, error)
	serveAnnotated  func(ctx context.Context, w http.ResponseWriter, r *http.Request, caller op.Caller, attachmentID string) error
}

func (r loopbackAttachmentResolver) ResolvePDF(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error) {
	return r.resolvePDF(ctx, caller, attachmentID)
}

func (r loopbackAttachmentResolver) ResolveDownload(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.DownloadAttachment, error) {
	return r.resolveDownload(ctx, caller, attachmentID)
}

func (r loopbackAttachmentResolver) ServeAnnotatedPDF(ctx context.Context, w http.ResponseWriter, req *http.Request, caller op.Caller, attachmentID string) error {
	return r.serveAnnotated(ctx, w, req, caller, attachmentID)
}

// NewHostBridge constructs the shell.HostBridge connecting shell lifecycle
// events to the desktop MyGo transport bindings, MCP helpers, and loopback
// HTTP listener. Optional appNotices supplies embedded third-party notices.
func NewHostBridge(appNotices ...string) shell.HostBridge {
	notices := ""
	if len(appNotices) > 0 {
		notices = appNotices[0]
	}
	return shell.HostBridge{
		Bind:                    Bind,
		SetOps:                  SetOps,
		SetLibraryResolver:      SetLibraryResolver,
		SetHostBackend:          SetHostBackend,
		SetSetupBackend:         SetSetupBackend,
		SetQuickPasteController: SetQuickPasteController,
		EmitFilesDropped:        EmitFilesDropped,
		EmitAppAction:           EmitAppAction,
		EmitQuickPasteShown:     EmitQuickPasteShown,
		OpenDeepLink: func(ctx context.Context, rawURL string) error {
			_, err := openURL(ctx, rawURL)
			return err
		},
		ReadClipboard: func(ctx context.Context) (ops.ClipboardContent, error) {
			snap, err := readClipboard(ctx)
			if err != nil {
				return ops.ClipboardContent{}, err
			}
			return ops.ClipboardContent{
				Text:  snap.Text,
				Files: snap.Files,
			}, nil
		},
		MCPConfigGen:    mcpserver.GenerateClientSnippetDTOs,
		MCPToolDefaults: mcpserver.MCPToolDefaults,
		StartHTTPListener: func(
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
		) (shell.HTTPListenerHandle, error) {
			res := loopbackAttachmentResolver{
				resolvePDF:      resolvePDF,
				resolveDownload: resolveDownload,
				serveAnnotated:  serveAnnotated,
			}
			return serve.StartLoopbackHTTPListener(serve.LoopbackHTTPConfig{
				Addr:                 addr,
				Version:              version,
				Registry:             reg,
				Bus:                  bus,
				Config:               cfg,
				Secrets:              secrets,
				PDFResolver:          res,
				DownloadResolver:     res,
				AnnotatedPDFExporter: res,
				ReadyCheck:           readyCheck,
				Admit:                admit,
				LiveMCPTools:         liveMCPTools,
				Invoke:               invoke,
			})
		},
		AppNotices: notices,
	}
}

// Run launches the desktop application with the desktop transport bound.
func Run(appNotices ...string) error {
	return shell.RunWithBridge(NewHostBridge(appNotices...))
}

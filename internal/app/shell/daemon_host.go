package shell

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
)

type desktopLocaleBackend struct{}

func (desktopLocaleBackend) ActiveLanguage() string {
	if mygo.App.IsReady() {
		if loc := strings.TrimSpace(mygo.App.Locale()); loc != "" {
			return loc
		}
	}
	if env := strings.TrimSpace(os.Getenv("MYGO_LOCALE")); env != "" {
		if _, resolved := resolveShellConfigLanguage(env); resolved != "" {
			return resolved
		}
	}
	return "en"
}

func (desktopLocaleBackend) ApplyLanguage(tag string) (string, error) {
	chosen, resolved := resolveShellConfigLanguage(tag)
	if mygo.App.IsReady() {
		mygo.App.SetLocale(chosen)
		// ChosenLocale waits for any queued SetLocale call on the main thread.
		_ = mygo.App.ChosenLocale()
		if loc := strings.TrimSpace(mygo.App.Locale()); loc != "" {
			return loc, nil
		}
	}
	if resolved == "" {
		return "en", nil
	}
	return resolved, nil
}

func (desktopLocaleBackend) SupportedLanguages() []ops.LocaleOptionView {
	tags := mygo.App.Languages()
	opts := make([]ops.LocaleOptionView, 0, len(tags)+1)
	for _, tag := range tags {
		label := i18n.Autonym(tag)
		if label == "" {
			label = tag
		}
		opts = append(opts, ops.LocaleOptionView{
			Tag:   tag,
			Label: label,
		})
	}
	opts = append(opts, ops.LocaleOptionView{
		Tag:   "system",
		Label: "跟随系统 / System",
	})
	return opts
}

type desktopHostShell struct{}

func (desktopHostShell) RevealFile(_ context.Context, absPath string) error {
	if strings.TrimSpace(absPath) == "" {
		return errs.New(errs.CodeInvalidArgument, "path is required")
	}
	if !mygo.App.IsReady() {
		return errs.New(errs.CodeUnsupported, "desktop shell is not ready")
	}
	mygo.Shell.ShowItemInFolder(absPath)
	return nil
}

var (
	shellAppReadyFn     = func() bool { return mygo.App.IsReady() }
	shellOpenExternalFn = func(rawURL string) error { return mygo.Shell.OpenExternal(rawURL) }
	shellOpenPathFn     = func(path string) error { return mygo.Shell.OpenPath(path) }
)

func (desktopHostShell) OpenExternal(_ context.Context, target string) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return errs.New(errs.CodeInvalidArgument, "path is required")
	}
	if !shellAppReadyFn() {
		return errs.New(errs.CodeUnsupported, "desktop shell is not ready")
	}
	if isExternalHTTPURL(target) {
		return shellOpenExternalFn(target)
	}
	return shellOpenPathFn(target)
}

type desktopClipboardReader struct {
	readFn func(ctx context.Context) (ops.ClipboardContent, error)
}

func (r desktopClipboardReader) ReadText(ctx context.Context) (string, error) {
	c, err := r.ReadClipboard(ctx)
	if err != nil {
		return "", err
	}
	return c.Text, nil
}

func (r desktopClipboardReader) ReadClipboard(ctx context.Context) (ops.ClipboardContent, error) {
	if r.readFn == nil {
		return ops.ClipboardContent{}, errs.New(errs.CodeUnsupported, "clipboard reader is unavailable")
	}
	return r.readFn(ctx)
}

// desktopPDFResolver serves the loopback HTTP listener's attachment routes
// from the shared host; an unspecified library means the current library.
type desktopPDFResolver struct {
	d *DesktopRuntime
}

func (r desktopPDFResolver) host() (*resident.Host, error) {
	h := r.d.Host()
	if h == nil {
		return nil, errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
	}
	return h, nil
}

func (r desktopPDFResolver) ResolvePDF(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error) {
	h, err := r.host()
	if err != nil {
		return pdfserve.ResolvedAttachment{}, err
	}
	return h.ResolvePDF(ctx, caller, attachmentID)
}

func (r desktopPDFResolver) ResolveDownload(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.DownloadAttachment, error) {
	h, err := r.host()
	if err != nil {
		return pdfserve.DownloadAttachment{}, err
	}
	return h.ResolveDownload(ctx, caller, attachmentID)
}

func (r desktopPDFResolver) ServeAnnotatedPDF(ctx context.Context, w http.ResponseWriter, req *http.Request, caller op.Caller, attachmentID string) error {
	h, err := r.host()
	if err != nil {
		return err
	}
	return h.ServeAnnotatedPDF(ctx, w, req, caller, attachmentID)
}

// startDaemonServer acquires resident daemon UDS ownership (RoleDesktop) before
// any SQLite database, device.db, or River worker pool is opened (M-A-15).
func (d *DesktopRuntime) startDaemonServer(ctx context.Context, appVersion string) error {
	runtimeDir, err := config.DataDir()
	if err != nil {
		return err
	}
	ver := strings.TrimSpace(appVersion)
	if ver == "" {
		ver = "0.1.0"
	}

	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:  runtimeDir,
		Version:     ver,
		Role:        daemon.RoleDesktop,
		DrainLinger: -1,
		ReadyCheck: func(rctx context.Context) error {
			h := d.Host()
			if h == nil || d.ActiveLibraryID() == "" {
				return errs.New(errs.CodeUnavailable, "desktop runtime is starting")
			}
			return h.Ready(rctx)
		},
		ExternalStatus: func(sctx context.Context) map[string]any {
			if h := d.Host(); h != nil {
				return h.ExternalStatus(sctx)
			}
			return nil
		},
		MCPTools: d.liveMCPTools,
		OnBeginDrain: func() {
			d.httpMu.Lock()
			hs := d.httpSrv
			d.httpMu.Unlock()
			if hs != nil {
				hs.CloseSSE()
			}
		},
		OnDrain: func(drainCtx context.Context) error {
			return d.stopHTTPListener(drainCtx)
		},
		Invoker: daemon.RichInvokerFunc(func(invCtx context.Context, dc daemon.Caller, name string, input []byte) (daemon.InvokeResponse, error) {
			h := d.Host()
			if h == nil {
				return daemon.InvokeResponse{}, errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
			}
			switch name {
			case "resident.backup":
				out, err := h.HandleResidentBackup(invCtx, dc.LibraryID, input)
				return daemon.InvokeResponse{JSON: out}, err
			case "resident.restore":
				out, err := h.HandleResidentRestore(invCtx, dc.LibraryID, input)
				return daemon.InvokeResponse{JSON: out}, err
			}
			caller := resident.DaemonCallerToOpCaller(dc, "")
			res, ierr := d.invoke(invCtx, caller, name, input)
			if ierr != nil {
				return daemon.InvokeResponse{}, ierr
			}
			out := daemon.InvokeResponse{JSON: res.JSON}
			if res.Attachment != nil {
				out.AttachmentMIME = res.Attachment.MIME
				out.AttachmentData = res.Attachment.Data
			}
			return out, nil
		}),
	})
	if err != nil {
		return err
	}
	if err := srv.Start(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	d.daemonSrv = srv
	d.appVersion = ver
	d.mu.Unlock()
	return nil
}

func (d *DesktopRuntime) stopDaemonServer(ctx context.Context) error {
	d.mu.Lock()
	srv := d.daemonSrv
	d.daemonSrv = nil
	d.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Stop(ctx)
}

func (d *DesktopRuntime) stopHTTPListener(ctx context.Context) error {
	d.httpMu.Lock()
	hs := d.httpSrv
	d.httpSrv = nil
	d.httpAddr = ""
	d.httpMu.Unlock()
	if hs == nil {
		return nil
	}
	hs.CloseSSE()
	return hs.Close(ctx)
}

func (d *DesktopRuntime) reconcileHTTPListener(ctx context.Context) error {
	if d.bridge.StartHTTPListener == nil {
		return nil
	}
	d.mu.Lock()
	c := d.activeContainerLocked()
	reg := d.activeRegLocked()
	bus := d.eventBus
	srv := d.daemonSrv
	ver := d.appVersion
	d.mu.Unlock()
	if c == nil || c.Config == nil || reg == nil || srv == nil {
		return nil
	}

	desiredAddr := resident.ListenAddrFromConfig(c.Config.Snapshot().Config)

	d.httpMu.Lock()
	if desiredAddr == d.httpAddr && (desiredAddr == "" || d.httpSrv != nil) {
		d.httpMu.Unlock()
		return nil
	}
	prev := d.httpSrv
	d.httpSrv = nil
	d.httpAddr = ""
	d.httpMu.Unlock()

	if prev != nil {
		prev.CloseSSE()
		_ = prev.Close(ctx)
	}
	if desiredAddr == "" {
		return nil
	}

	res := desktopPDFResolver{d: d}
	handle, err := d.bridge.StartHTTPListener(
		desiredAddr,
		ver,
		reg,
		bus,
		c.Config,
		c.Secrets,
		res.ResolvePDF,
		res.ResolveDownload,
		res.ServeAnnotatedPDF,
		func(rctx context.Context) error {
			if srv.Draining() {
				return errs.New(errs.CodeUnavailable, "daemon is draining")
			}
			h := d.Host()
			if h == nil {
				return errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
			}
			return h.Ready(rctx)
		},
		func(reqCtx context.Context) (context.Context, func(), bool) {
			opCtx, done, ok := srv.TryAdmitRequest()
			if !ok {
				return reqCtx, nil, false
			}
			derived, cancel := context.WithCancel(reqCtx)
			stopAfter := context.AfterFunc(opCtx, cancel)
			return derived, func() {
				stopAfter()
				cancel()
				done()
			}, true
		},
		d.liveMCPTools,
		func(invCtx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error) {
			return d.invoke(invCtx, caller, name, raw)
		},
	)
	if err != nil {
		return err
	}
	d.httpMu.Lock()
	if srv.Draining() {
		d.httpMu.Unlock()
		handle.CloseSSE()
		_ = handle.Close(context.Background())
		return errors.New("daemon is draining")
	}
	d.httpSrv = handle
	d.httpAddr = desiredAddr
	d.httpMu.Unlock()
	return nil
}

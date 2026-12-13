package shell

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

// SetupStatus tells the desktop UI whether the first-run wizard must run.
type SetupStatus struct {
	// Needed is true while no library is bound on this device.
	Needed bool
	// DefaultLibraryDir is the attachment folder the wizard proposes.
	DefaultLibraryDir string
	// DefaultNetworkMode is the preselected network mode (M-C-30).
	DefaultNetworkMode string
	// DataDir is where armari keeps its device data, shown so a wrong location is visible.
	DataDir string
}

// SetupInput carries the wizard's choices.
type SetupInput struct {
	// LibraryName is the library's name; empty keeps the reserved default name.
	LibraryName string
	// LibraryDir is the attachment folder; empty selects the default.
	LibraryDir string
	// NetworkMode is one of the four network modes; empty means offline.
	NetworkMode string
}

// SetupBackend is the desktop first-run wizard's view of the runtime. It lets
// internal/transport/desktop expose the wizard without importing domain
// packages.
type SetupBackend interface {
	SetupStatus(ctx context.Context) (SetupStatus, error)
	CompleteSetup(ctx context.Context, in SetupInput) (libraryID string, err error)
}

// SetupPending reports whether the first-run wizard is still waiting. While it
// is, library-dependent entry points (the quick-paste hotkey and the menu
// actions that need a library) stay inert.
func (d *DesktopRuntime) SetupPending() bool {
	host := d.Host()
	return host != nil && host.NeedsSetup()
}

// syncQuickPasteShortcut registers the quick-paste hotkey unless the wizard is
// still pending; CompleteSetup calls it again once a library exists.
func (d *DesktopRuntime) syncQuickPasteShortcut(m *quickPasteManager, keymap map[string]string) {
	if d.SetupPending() {
		return
	}
	syncQuickPasteShortcutForManager(m, keymap)
}

// afterSetupCompleted re-enables what the pending wizard held back: the
// quick-paste hotkey and the library-dependent menu entries.
func (d *DesktopRuntime) afterSetupCompleted(ctx context.Context) {
	var km map[string]string
	if c := d.Container(); c != nil && c.Config != nil {
		km = c.Config.Snapshot().Config.UI.Keymap
	}
	d.syncQuickPasteShortcut(d.QuickPaste(), km)
	if mygo.App.IsReady() {
		installAppMenuWith(ctx, d, d.bridge.EmitAppAction)
	}
}

// SetupStatus reports whether the host waits for the first-run wizard.
func (d *DesktopRuntime) SetupStatus(ctx context.Context) (SetupStatus, error) {
	host := d.Host()
	if host == nil {
		return SetupStatus{}, errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
	}
	out := SetupStatus{DefaultNetworkMode: string(device.NetworkOffline)}
	if !host.NeedsSetup() {
		return out, nil
	}
	out.Needed = true
	// Finder-visible default for the first (default) library, spec l.436 / M-C-08.
	dir, err := config.DefaultLibraryDir()
	if err != nil {
		return SetupStatus{}, errs.Wrap(errs.CodeUnavailable, "resolve default library directory", err)
	}
	out.DefaultLibraryDir = dir
	out.DataDir = host.DataDir()
	return out, nil
}

// CompleteSetup creates the first library from the wizard's choices through the
// same path as `armari library init`, makes it the current library and binds
// the operation registry, so the window can load it without a restart.
func (d *DesktopRuntime) CompleteSetup(ctx context.Context, in SetupInput) (string, error) {
	id, err := d.completeSetupLocked(ctx, in)
	if err != nil {
		return "", err
	}
	// UI work (menu, global shortcut) runs after switchMu is released: the
	// menu call waits for the main thread, which may be in Stop waiting for it.
	d.afterSetupCompleted(ctx)
	return id, nil
}

func (d *DesktopRuntime) completeSetupLocked(ctx context.Context, in SetupInput) (string, error) {
	d.switchMu.Lock()
	defer d.switchMu.Unlock()
	d.mu.Lock()
	host := d.host
	bus := d.eventBus
	d.mu.Unlock()
	if host == nil {
		return "", errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
	}
	if dir := strings.TrimSpace(in.LibraryDir); dir != "" && !filepath.IsAbs(dir) {
		return "", errs.New(errs.CodeInvalidArgument, "attachment folder must be an absolute path")
	}
	mode := device.NetworkMode(strings.TrimSpace(in.NetworkMode))
	lib, err := host.CreateFirstLibrary(ctx, resident.InitLibraryInput{
		Name:        in.LibraryName,
		LibraryDir:  in.LibraryDir,
		NetworkMode: mode,
	})
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	if d.host != host {
		d.mu.Unlock()
		return "", errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
	}
	d.active = lib
	d.mu.Unlock()
	if dev := host.DeviceStore(); dev != nil {
		_ = dev.SetDesktopLastLibraryID(ctx, lib.ID)
	}
	if d.bridge.SetHostBackend != nil {
		d.bridge.SetHostBackend(containerHostBackend{d: d})
	}
	if d.bridge.SetOps != nil {
		d.bridge.SetOps(lib.Reg, bus)
	}
	_ = d.reconcileHTTPListener(ctx)
	if bus != nil {
		scoped := bus.Scoped(lib.ID)
		scoped.Publish(event.DomainPaper)
		scoped.Publish(event.DomainJob)
	}
	d.launchMu.Lock()
	pending := d.pendingLaunch
	d.pendingLaunch = nil
	d.launchMu.Unlock()
	if len(pending) > 0 {
		d.SubmitLaunchImport(pending)
	}
	return lib.ID, nil
}

// setupGatedQuickPaste wraps the panel controller so that neither the webview
// path (Host.ShowQuickPaste) nor the menu can open the panel while the
// first-run wizard is pending.
type setupGatedQuickPaste struct {
	inner   QuickPasteController
	pending func() bool
}

func (g setupGatedQuickPaste) Show() {
	if !g.pending() {
		g.inner.Show()
	}
}

func (g setupGatedQuickPaste) Hide() { g.inner.Hide() }

func (g setupGatedQuickPaste) Toggle() {
	if !g.pending() {
		g.inner.Toggle()
	}
}

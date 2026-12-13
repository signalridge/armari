package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

// Component is a lifecycle-managed desktop subsystem with Start and Stop hooks.
type Component struct {
	Name  string
	Start func(ctx context.Context) error
	Stop  func(ctx context.Context) error
}

// Lifecycle starts components sequentially and stops started components in reverse
// order on shutdown or startup failure. Calling Stop while Start is still running
// (for example, blocked in daemon standby) cancels Start and waits for rollback.
type Lifecycle struct {
	mu          sync.Mutex
	components  []Component
	started     []Component
	stopped     bool
	starting    bool
	startCancel context.CancelFunc
	startDone   chan struct{}
}

// NewLifecycle builds a Lifecycle from an ordered list of Components.
func NewLifecycle(components ...Component) *Lifecycle {
	return &Lifecycle{components: append([]Component(nil), components...)}
}

// Start starts all components in order. If any component fails to start or Stop
// cancels startup mid-flight, already-started components are stopped in reverse
// order with a fresh bounded cleanup context before returning.
func (l *Lifecycle) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, runCancel := context.WithCancel(ctx)
	done := make(chan struct{})

	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		runCancel()
		close(done)
		return context.Canceled
	}
	components := append([]Component(nil), l.components...)
	l.started = nil
	l.starting = true
	l.startCancel = runCancel
	l.startDone = done
	l.mu.Unlock()

	succeeded := false
	defer func() {
		l.mu.Lock()
		l.starting = false
		if !succeeded {
			l.startCancel = nil
		}
		l.mu.Unlock()
		if !succeeded {
			runCancel()
		}
		close(done)
	}()

	for _, comp := range components {
		l.mu.Lock()
		alreadyStopped := l.stopped
		l.mu.Unlock()
		if alreadyStopped {
			l.rollbackStarted()
			return context.Canceled
		}
		if comp.Start != nil {
			if err := comp.Start(runCtx); err != nil {
				l.rollbackStarted()
				return fmt.Errorf("app: start component %q: %w", comp.Name, err)
			}
		}
		l.mu.Lock()
		l.started = append(l.started, comp)
		stopNow := l.stopped
		l.mu.Unlock()
		if stopNow {
			l.rollbackStarted()
			return context.Canceled
		}
	}
	succeeded = true
	return nil
}

func (l *Lifecycle) rollbackStarted() {
	l.mu.Lock()
	started := append([]Component(nil), l.started...)
	l.started = nil
	l.mu.Unlock()
	if len(started) == 0 {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = stopComponentsReverse(rbCtx, started)
}

// Stop cancels any in-flight Start (waiting for rollback bounded by ctx) and
// stops all started components in reverse order. Calling Stop multiple times is safe.
func (l *Lifecycle) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	l.mu.Lock()
	alreadyStopped := l.stopped
	l.stopped = true
	inStart := l.starting
	cancelStart := l.startCancel
	startDone := l.startDone
	l.mu.Unlock()

	if inStart {
		if cancelStart != nil {
			cancelStart()
		}
		if startDone != nil {
			select {
			case <-startDone:
			case <-ctx.Done():
				return fmt.Errorf("app: wait for startup cancellation: %w", ctx.Err())
			}
		}
	}

	l.mu.Lock()
	started := append([]Component(nil), l.started...)
	l.started = nil
	runCancel := l.startCancel
	l.startCancel = nil
	l.mu.Unlock()

	if alreadyStopped && len(started) == 0 {
		if runCancel != nil {
			runCancel()
		}
		return nil
	}
	err := stopComponentsReverse(ctx, started)
	if runCancel != nil {
		runCancel()
	}
	return err
}

func stopComponentsReverse(ctx context.Context, started []Component) error {
	var errs []error
	for i := len(started) - 1; i >= 0; i-- {
		comp := started[i]
		if comp.Stop == nil {
			continue
		}
		if err := comp.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("app: stop component %q: %w", comp.Name, err))
		}
	}
	return errors.Join(errs...)
}

// DesktopRuntime coordinates the desktop process lifecycle: daemon UDS ownership,
// the shared resident host (device.db, every bound library, per-library
// background runtime and periodic maintenance, backup/restore), the
// daemon-owned loopback HTTP/MCP listener, and the main window. The desktop
// UI targets one "current" library of that host at a time (SwitchLibrary).
type DesktopRuntime struct {
	mu                sync.Mutex
	bridge            HostBridge
	configPath        string
	secrets           *secret.Store
	secretReadTimeout time.Duration
	appVersion        string
	host              *resident.Host
	cfgMgr            *config.Manager
	active            *resident.Library
	switchMu          sync.Mutex // serializes SwitchLibrary against itself and shutdown
	eventBus          *event.Bus
	mcpToolDefaults   map[string]bool
	daemonSrv         *daemon.Server
	quickPaste        *quickPasteManager
	tray              *trayController
	lifecycle         *Lifecycle
	stoppedEarly      bool

	httpMu   sync.Mutex
	httpSrv  HTTPListenerHandle
	httpAddr string

	launchMu     sync.Mutex
	launchAccept bool
	launchCtx    context.Context
	launchCancel context.CancelFunc
	launchWg     sync.WaitGroup
	// pendingLaunch holds launch import paths that arrived before the first
	// library existed; the wizard consumes them once. In memory only.
	pendingLaunch []string
}

// NewDesktopRuntime creates a DesktopRuntime ready to be started on App.WhenReady.
func NewDesktopRuntime(bridge ...HostBridge) *DesktopRuntime {
	rt := &DesktopRuntime{}
	if len(bridge) > 0 {
		rt.bridge = bridge[0]
	}
	return rt
}

func (d *DesktopRuntime) refreshTray(locale string) {
	d.mu.Lock()
	tray := d.tray
	d.mu.Unlock()
	tray.refresh(locale)
}

// Host returns the shared resident host once started.
func (d *DesktopRuntime) Host() *resident.Host {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.host
}

// Container returns the current library's *resident.Container once started.
func (d *DesktopRuntime) Container() *resident.Container {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active == nil {
		return nil
	}
	return d.active.Container
}

// ActiveLibraryID returns the canonical device.db library binding ID of the
// current library, or "" if the runtime is not started.
func (d *DesktopRuntime) ActiveLibraryID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active == nil {
		return ""
	}
	return strings.TrimSpace(d.active.ID)
}

// OpRegistry returns the current library's *op.Registry once started.
func (d *DesktopRuntime) OpRegistry() *op.Registry {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active == nil {
		return nil
	}
	return d.active.Reg
}

// Scheduler returns the current library's periodic *resident.Scheduler once started.
func (d *DesktopRuntime) Scheduler() *resident.Scheduler {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active == nil {
		return nil
	}
	return d.active.Scheduler
}

// QuickPaste returns the active Quick Paste panel manager when the window component is started.
func (d *DesktopRuntime) QuickPaste() *quickPasteManager {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.quickPaste
}

// EventBus returns the active *event.Bus once started.
func (d *DesktopRuntime) EventBus() *event.Bus {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.eventBus
}

// DaemonServer returns the embedded resident *daemon.Server once started.
func (d *DesktopRuntime) DaemonServer() *daemon.Server {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.daemonSrv
}

type containerHostBackend struct {
	d *DesktopRuntime
}

func (b containerHostBackend) ResolveAttachmentPath(ctx context.Context, attachmentID string) (string, error) {
	c := b.d.Container()
	if c == nil || c.DB == nil {
		return "", errors.New("shell: desktop runtime is not ready")
	}
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		return "", err
	}
	att, err := files.GetAttachment(ctx, c.DB, attachmentID)
	if err != nil {
		return "", err
	}
	return files.ResolvePath(*att, libDir)
}

func (b containerHostBackend) LookupAttachment(ctx context.Context, attachmentID string) (string, string, error) {
	c := b.d.Container()
	if c == nil || c.DB == nil || c.Library == nil {
		return "", "", errors.New("shell: desktop runtime is not ready")
	}
	att, err := files.GetAttachment(ctx, c.DB, attachmentID)
	if err != nil {
		return "", "", err
	}
	paper, err := c.Library.GetPaper(ctx, att.PaperID)
	if err != nil {
		return "", "", err
	}
	if paper.DeletedAt != nil {
		return "", "", files.ErrNotFound
	}
	return att.PaperID, att.SHA256, nil
}

func (b containerHostBackend) ResolveAttachmentDownload(ctx context.Context, attachmentID string) (pdfserve.DownloadAttachment, error) {
	c := b.d.Container()
	if c == nil || c.DB == nil || c.Library == nil {
		return pdfserve.DownloadAttachment{}, errors.New("shell: desktop runtime is not ready")
	}
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		return pdfserve.DownloadAttachment{}, err
	}
	owner := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		AllowPrivate: true,
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent),
	}
	return resident.ResolveAttachmentDownload(ctx, c.DB, c.Library, libDir, owner, attachmentID)
}

func (b containerHostBackend) BackupLibrary(ctx context.Context, destDir string, includeLinked bool) (BackupSummary, error) {
	h, id := b.d.Host(), b.d.ActiveLibraryID()
	if h == nil || id == "" {
		return BackupSummary{}, errors.New("shell: desktop runtime is not ready")
	}
	b.d.mu.Lock()
	ver := b.d.appVersion
	b.d.mu.Unlock()
	raw, err := json.Marshal(daemon.ResidentBackupRequest{DestDir: destDir, IncludeLinked: includeLinked, AppVersion: ver})
	if err != nil {
		return BackupSummary{}, err
	}
	// A trash purge or attachment rename holds the exclusive maintenance lock for
	// a moment; wait it out instead of reporting a backup that is not running.
	out, err := retryWhileLockBusy(ctx, backupBusyWait, func() ([]byte, error) {
		return h.HandleResidentBackup(ctx, id, raw)
	})
	if err != nil {
		return BackupSummary{}, err
	}
	var m struct {
		Verification struct {
			Total    int `json:"total"`
			Verified int `json:"verified"`
			Missing  int `json:"missing"`
			Changed  int `json:"changed"`
		} `json:"verification"`
	}
	if err := json.Unmarshal(out, &m); err != nil {
		return BackupSummary{}, fmt.Errorf("shell: decode backup manifest: %w", err)
	}
	return BackupSummary{Files: m.Verification.Total, Verified: m.Verification.Verified, Missing: m.Verification.Missing, Changed: m.Verification.Changed}, nil
}

func (b containerHostBackend) RestoreBackup(ctx context.Context, backupDir, newDataDir string) (RestoreSummary, error) {
	h, id := b.d.Host(), b.d.ActiveLibraryID()
	if h == nil || id == "" {
		return RestoreSummary{}, errors.New("shell: desktop runtime is not ready")
	}
	raw, err := json.Marshal(daemon.ResidentRestoreRequest{BackupDir: backupDir, NewDataDir: newDataDir})
	if err != nil {
		return RestoreSummary{}, err
	}
	out, err := h.HandleResidentRestore(ctx, id, raw)
	if err != nil {
		return RestoreSummary{}, err
	}
	var r struct {
		NewDataDir string `json:"newDataDir"`
		LibraryDir string `json:"libraryDir"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return RestoreSummary{}, fmt.Errorf("shell: decode restore result: %w", err)
	}
	return RestoreSummary{DataDir: r.NewDataDir, LibraryDir: r.LibraryDir}, nil
}

// Start executes the desktop startup sequence:
//  1. Acquire resident daemon UDS ownership (RoleDesktop; standby or step down RoleAuto)
//  2. Open config, secrets and the shared resident.Host: device.db, every bound
//     library (wire.Open + 22 op groups via resident.Host), each library's River runtime, service
//     prober, periodic maintenance scheduler and DB watcher
//  3. Start optional daemon-owned loopback HTTP API + /mcp listener
//  4. Bind desktop host services and open main window
func (d *DesktopRuntime) Start(ctx context.Context, appVersion string, openWindow bool) error {
	if ctx == nil {
		ctx = context.Background()
	}

	lc := NewLifecycle(
		Component{
			Name: "daemon",
			Start: func(ctx context.Context) error {
				return d.startDaemonServer(ctx, appVersion)
			},
			Stop: func(ctx context.Context) error {
				return d.stopDaemonServer(ctx)
			},
		},
		Component{
			Name: "host",
			Start: func(ctx context.Context) error {
				return d.startResidentHost(ctx, appVersion)
			},
			Stop: func(ctx context.Context) error {
				return d.stopResidentHost()
			},
		},
		Component{
			Name: "http-listener",
			Start: func(ctx context.Context) error {
				return d.reconcileHTTPListener(ctx)
			},
			Stop: func(ctx context.Context) error {
				return d.stopHTTPListener(ctx)
			},
		},
		Component{
			Name: "window",
			Start: func(ctx context.Context) error {
				d.mu.Lock()
				c := d.activeContainerLocked()
				reg := d.activeRegLocked()
				bus := d.eventBus
				host := d.host
				cfg := d.cfgMgr
				d.mu.Unlock()
				if d.bridge.SetHostBackend != nil && c != nil {
					d.bridge.SetHostBackend(containerHostBackend{d: d})
				}
				if d.bridge.SetLibraryResolver != nil {
					d.bridge.SetLibraryResolver(d.ActiveLibraryID)
				}
				if d.bridge.SetSetupBackend != nil {
					d.bridge.SetSetupBackend(d)
				}
				if d.bridge.SetOps != nil {
					d.bridge.SetOps(reg, bus)
				}
				if host != nil {
					if dev := host.DeviceStore(); dev != nil {
						mygo.App.SetWindowStateStore(newDeviceWindowStateStore(dev))
					}
				}
				if cfg != nil && mygo.App.IsReady() {
					applyConfiguredUILanguage(cfg, mygo.App.SetLocale)
				}
				if openWindow && os.Getenv("ARMARI_V1") != "1" {
					openMainWindow()
					qp := newQuickPasteManager(nil, d.bridge.EmitQuickPasteShown)
					qp.InitWindow()
					d.mu.Lock()
					d.quickPaste = qp
					d.mu.Unlock()
					if d.bridge.SetQuickPasteController != nil {
						d.bridge.SetQuickPasteController(setupGatedQuickPaste{inner: qp, pending: d.SetupPending})
					}
					if cfg != nil {
						d.syncQuickPasteShortcut(qp, cfg.Snapshot().Config.UI.Keymap)
					} else {
						d.syncQuickPasteShortcut(qp, nil)
					}
					if mygo.App.IsReady() {
						installAppMenuWith(ctx, d, d.bridge.EmitAppAction)
						tray := installTray(trayActionsFor(d))
						d.mu.Lock()
						d.tray = tray
						d.mu.Unlock()
					}
				}
				return nil
			},
			Stop: func(_ context.Context) error {
				d.mu.Lock()
				qp := d.quickPaste
				d.quickPaste = nil
				tray := d.tray
				d.tray = nil
				d.mu.Unlock()
				tray.destroy()
				if d.bridge.SetQuickPasteController != nil {
					d.bridge.SetQuickPasteController(nil)
				}
				if qp != nil {
					qp.Stop()
				}
				d.unbindBridge()
				return nil
			},
		},
	)

	d.mu.Lock()
	if d.stoppedEarly {
		d.mu.Unlock()
		return context.Canceled
	}
	d.lifecycle = lc
	d.mu.Unlock()

	if err := lc.Start(ctx); err != nil {
		return err
	}

	launchCtx, launchCancel := context.WithCancel(ctx)
	d.launchMu.Lock()
	d.launchCtx = launchCtx
	d.launchCancel = launchCancel
	d.launchAccept = true
	d.launchMu.Unlock()
	return nil
}

// SubmitLaunchImport schedules a CLI/second-instance file import in the runtime's
// tracked task group so shutdown stops accepting new imports, cancels, and waits
// before closing the database (I26). Returns false if not started or shutting down.
func (d *DesktopRuntime) SubmitLaunchImport(paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	return d.submitLaunchTask(func(ctx context.Context) {
		importLaunchPaths(ctx, d, paths)
	})
}

// SubmitLaunchURL schedules a deep-link open in the runtime's tracked task group.
func (d *DesktopRuntime) SubmitLaunchURL(rawURL string) bool {
	if strings.TrimSpace(rawURL) == "" {
		return false
	}
	return d.submitLaunchTask(func(ctx context.Context) {
		openDeepLink(ctx, d.bridge.OpenDeepLink, rawURL)
	})
}

func (d *DesktopRuntime) submitLaunchTask(fn func(ctx context.Context)) bool {
	d.launchMu.Lock()
	if !d.launchAccept || d.launchCtx == nil {
		d.launchMu.Unlock()
		return false
	}
	ctx := d.launchCtx
	d.launchWg.Add(1)
	d.launchMu.Unlock()

	go func() {
		defer d.launchWg.Done()
		fn(ctx)
	}()
	return true
}

// Stop stops accepting new launch tasks, cancels and waits for in-flight launch
// imports/links (bounded by ctx), and then shuts down all desktop components
// in reverse startup order (canceling any in-flight Start in standby).
func (d *DesktopRuntime) Stop(ctx context.Context) error {
	d.launchMu.Lock()
	d.launchAccept = false
	launchCancel := d.launchCancel
	d.launchCancel = nil
	d.launchMu.Unlock()

	if launchCancel != nil {
		launchCancel()
	}

	waitDone := make(chan struct{})
	go func() {
		d.launchWg.Wait()
		close(waitDone)
	}()

	var drainErr error
	if ctx != nil {
		select {
		case <-waitDone:
		case <-ctx.Done():
			drainErr = fmt.Errorf("app: wait for in-flight launch tasks: %w", ctx.Err())
		}
	} else {
		<-waitDone
	}

	d.mu.Lock()
	d.stoppedEarly = true
	lc := d.lifecycle
	d.mu.Unlock()
	if lc == nil {
		return drainErr
	}

	stopCtx := ctx
	var fallbackCancel context.CancelFunc
	if stopCtx == nil || stopCtx.Err() != nil {
		stopCtx, fallbackCancel = context.WithTimeout(context.Background(), 3*time.Second)
	}
	if fallbackCancel != nil {
		defer fallbackCancel()
	}
	stopErr := lc.Stop(stopCtx)
	return errors.Join(drainErr, stopErr)
}

func isOnBatterySafe() bool {
	if !mygo.App.IsReady() {
		return false
	}
	return mygo.Power.IsOnBattery()
}

// ApplyBatteryPausePolicy pauses River's parse and embed queues on battery
// while preserving explicit user PauseAll across AC power transitions.
func ApplyBatteryPausePolicy(ctx context.Context, c *resident.Container, onBattery bool, batteryPaused *bool) {
	if c == nil || c.Sched == nil {
		return
	}
	if onBattery {
		_ = c.Sched.PauseQueue(ctx, sched.QueueParse)
		_ = c.Sched.PauseQueue(ctx, sched.QueueEmbed)
		if batteryPaused != nil {
			*batteryPaused = true
		}
		return
	}
	if batteryPaused != nil && *batteryPaused {
		*batteryPaused = false
		if userPaused, err := c.Sched.IsUserPaused(ctx); err == nil && !userPaused {
			_ = c.Sched.ResumeQueue(ctx, sched.QueueParse)
			_ = c.Sched.ResumeQueue(ctx, sched.QueueEmbed)
		}
	}
}

// EnvSecretStore selects the secret backend ("memory" for tests; see platform/secret.EnvSecretStore).
const EnvSecretStore = secret.EnvSecretStore

// backupBusyWait bounds how long a desktop backup waits for the maintenance lock.
const backupBusyWait = 5 * time.Second

// retryWhileLockBusy runs fn, retrying for up to wait while it fails with
// store.ErrLockBusy.
func retryWhileLockBusy(ctx context.Context, wait time.Duration, fn func() ([]byte, error)) ([]byte, error) {
	deadline := time.Now().Add(wait)
	for {
		out, err := fn()
		if err == nil || !errors.Is(err, store.ErrLockBusy) || time.Now().After(deadline) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

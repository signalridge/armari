package shell

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

// activeContainerLocked returns the current library's container; d.mu must be held.
func (d *DesktopRuntime) activeContainerLocked() *resident.Container {
	if d.active == nil {
		return nil
	}
	return d.active.Container
}

// activeRegLocked returns the current library's op registry; d.mu must be held.
func (d *DesktopRuntime) activeRegLocked() *op.Registry {
	if d.active == nil {
		return nil
	}
	return d.active.Reg
}

// unbindBridge detaches the desktop transport from the host. It is idempotent.
func (d *DesktopRuntime) unbindBridge() {
	if d.bridge.SetLibraryResolver != nil {
		d.bridge.SetLibraryResolver(nil)
	}
	if d.bridge.SetOps != nil {
		d.bridge.SetOps(nil, nil)
	}
	if d.bridge.SetHostBackend != nil {
		d.bridge.SetHostBackend(nil)
	}
	if d.bridge.SetSetupBackend != nil {
		d.bridge.SetSetupBackend(nil)
	}
}

// startResidentHost opens config, secrets and the shared resident.Host that
// serves every library bound on this machine, then selects the desktop's
// current library (the "default" binding, else the oldest bound library).
func (d *DesktopRuntime) startResidentHost(ctx context.Context, appVersion string) error {
	notifier := newJobNotifier(ctx, d.bridge.EmitAppAction)
	bus := event.NewBus(event.Options{})
	d.mu.Lock()
	secrets := d.secrets
	secretTimeout := d.secretReadTimeout
	cfgPathOverride := d.configPath
	srv := d.daemonSrv
	d.mu.Unlock()

	cfgPath, explicitCfg, err := config.ResolveConfigPath(cfgPathOverride)
	if err != nil {
		return fmt.Errorf("app: resolve config path: %w", err)
	}
	var mcpDefaults map[string]bool
	if d.bridge.MCPToolDefaults != nil {
		if contractReg, cerr := ops.ContractRegistry(); cerr == nil {
			mcpDefaults = d.bridge.MCPToolDefaults(contractReg)
		}
	}
	cfgMgr, err := config.Open(config.Options{
		ConfigPath:      cfgPath,
		MustExist:       explicitCfg && cfgPathOverride == "",
		Validator:       actions.ValidateConfig,
		MCPToolDefaults: mcpDefaults,
		EventBus:        bus,
	})
	if err != nil {
		return fmt.Errorf("app: open config: %w", err)
	}
	// An invalid or newer config.toml does not stop the app (spec M-C-19): say so once in
	// the log; the desktop UI shows the same notices through setting.get.
	for _, n := range cfgMgr.Snapshot().Notices() {
		log.Printf("armari: config: %s", n.Message)
	}
	if werr := cfgMgr.StartWatch(ctx); werr != nil {
		_ = cfgMgr.Close()
		return fmt.Errorf("app: start config watch: %w", werr)
	}

	if secrets == nil {
		secStore, serr := openDesktopSecretStore(cfgMgr.Snapshot().Config.Secrets, secretTimeout)
		if serr != nil {
			_ = cfgMgr.Close()
			return fmt.Errorf("app: open secret store: %w", serr)
		}
		secrets = secStore
	}

	dataDir, err := config.DataDir()
	if err != nil {
		_ = cfgMgr.Close()
		return fmt.Errorf("app: resolve data dir: %w", err)
	}
	var clipReader ops.ClipboardReader
	if d.bridge.ReadClipboard != nil {
		clipReader = desktopClipboardReader{readFn: d.bridge.ReadClipboard}
	}
	exePath, _ := os.Executable()
	var onOpened func()
	if srv != nil {
		onOpened = srv.NotifyExternalChanged
	}

	host, err := resident.NewHost(ctx, dataDir, "", appVersion, resident.HostOptions{
		CfgMgr:          cfgMgr,
		SecStore:        secrets,
		Bus:             bus,
		MCPCLIPath:      exePath,
		MCPConfigGen:    d.bridge.MCPConfigGen,
		OnLibraryOpened: onOpened,
		// The desktop never policed network filesystems for the data directory;
		// `armari library init` is where that check lives.
		AllowNetworkFS: true,
		Headless:       false,
		StartRuntime:   true,
		// A fresh data directory opens empty and waits for the first-run
		// wizard, which creates the library through the `library init` path.
		FirstRun:   true,
		AppNotices: d.bridge.AppNotices,
		// Every library publishes on its own tagged view of the bus so the
		// UI can drop events from a library it is not showing.
		CallbacksFor: func(libBus *event.Bus) resident.EventCallbacks {
			return resident.EventCallbacks{
				OnPapersChanged: func(ids []string) {
					libBus.Publish(event.DomainPaper, ids...)
				},
				OnJobsProgress: func(ev resident.JobsProgressEvent) {
					// The job id lets the bus keep progress of private work
					// away from remote callers (M-R-09) without changing what
					// the local UI receives.
					subjects := ev.Subjects
					if ev.Job != nil && ev.Job.ID != "" {
						subjects = append(append([]string(nil), subjects...), ev.Job.ID)
					}
					if len(subjects) > 0 {
						libBus.PublishAbout(event.DomainJob, subjects)
					} else {
						libBus.Publish(event.DomainJob)
					}
					// Only the library on screen raises OS notifications:
					// deep links into another library would not resolve.
					if id, active := libBus.LibraryID(), d.ActiveLibraryID(); id == "" || active == "" || id == active {
						notifier.HandleProgress(ctx, ev)
					}
				},
			}
		},
		LibrarySwitcher:       d,
		OnBeforeLibraryDelete: d.handleBeforeLibraryDelete,
		Shell:                 desktopHostShell{},
		Clipboard:             clipReader,
		Locale:                desktopLocaleBackend{},
		RuntimeOptionsFor:     d.runtimeOptionsFor,
	})
	if err != nil {
		_ = cfgMgr.Close()
		return err
	}

	var lib *resident.Library
	if !host.NeedsSetup() {
		lib, err = defaultDesktopLibrary(ctx, host)
		if err != nil {
			host.CloseAll()
			_ = cfgMgr.Close()
			return err
		}
	}

	d.mu.Lock()
	d.appVersion = appVersion
	d.host = host
	d.cfgMgr = cfgMgr
	d.active = lib
	d.eventBus = bus
	d.mcpToolDefaults = mcpDefaults
	d.mu.Unlock()
	return nil
}

// defaultDesktopLibrary picks the library the desktop opens on: the library
// shown last time when it is still bound and opens, else the "default" binding
// when present, otherwise the oldest bound library. Only the desktop follows
// the remembered library; CLI and MCP keep resolving the default (M-I-35).
func defaultDesktopLibrary(ctx context.Context, host *resident.Host) (*resident.Library, error) {
	if dev := host.DeviceStore(); dev != nil {
		if id, err := dev.DesktopLastLibraryID(ctx); err == nil && id != "" {
			if lib, rerr := host.Resolve(ctx, id); rerr == nil {
				return lib, nil
			}
		}
	}
	lib, err := host.Resolve(ctx, "")
	if err == nil {
		return lib, nil
	}
	bindings, lerr := host.Bindings(ctx)
	if lerr != nil || len(bindings) == 0 {
		return nil, err
	}
	var lastErr error
	for _, b := range bindings {
		if lib, rerr := host.Resolve(ctx, b.ID); rerr == nil {
			return lib, nil
		} else {
			lastErr = rerr
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, err
}

func (d *DesktopRuntime) stopResidentHost() error {
	// switchMu keeps a concurrent SwitchLibrary from re-binding the transport
	// to a registry after shutdown has detached it.
	d.switchMu.Lock()
	defer d.switchMu.Unlock()
	d.unbindBridge()
	d.mu.Lock()
	host := d.host
	cfgMgr := d.cfgMgr
	d.host = nil
	d.cfgMgr = nil
	d.active = nil
	d.eventBus = nil
	d.mu.Unlock()
	if host != nil {
		host.CloseAll()
	}
	if cfgMgr != nil {
		return cfgMgr.Close()
	}
	return nil
}

// runtimeOptionsFor builds the per-library background runtime hooks: the
// desktop's config-change reactions run once (from the current library's
// runtime, since config.toml is shared) and every library gets its own
// battery pause guard.
func (d *DesktopRuntime) runtimeOptionsFor(c *resident.Container) resident.RuntimeOptions {
	var batteryPaused bool
	return resident.RuntimeOptions{
		OnConfigChanged: func(cbCtx context.Context) {
			if c.Config == nil || c.LibraryID == "" || c.LibraryID != d.ActiveLibraryID() {
				return
			}
			if mygo.App.IsReady() {
				km := c.Config.Snapshot().Config.UI.Keymap
				chosen := applyConfiguredUILanguage(c.Config, mygo.App.SetLocale)
				installAppMenuForLocale(cbCtx, chosen, d, d.bridge.EmitAppAction)
				d.syncQuickPasteShortcut(d.QuickPaste(), km)
			}
			_ = d.reconcileHTTPListener(cbCtx)
		},
		BatteryInterval: 30 * time.Second,
		OnBatteryTick: func(cbCtx context.Context) {
			if c.Config == nil {
				return
			}
			pausePref := c.Config.Snapshot().Config.Runtime.PauseOnBattery
			onBattery := pausePref && isOnBatterySafe()
			ApplyBatteryPausePolicy(cbCtx, c, onBattery, &batteryPaused)
		},
	}
}

// SwitchLibrary retargets the desktop UI at another bound library by id, name
// or library uuid. The library is opened through the shared host on first use
// and then stays open for the host's lifetime; the process never restarts.
func (d *DesktopRuntime) SwitchLibrary(ctx context.Context, selector string) error {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return errs.New(errs.CodeInvalidArgument, "library selector is required")
	}
	// Serialize with other switches and with shutdown so active and the
	// transport's registry always change together against a live host.
	d.switchMu.Lock()
	defer d.switchMu.Unlock()
	return d.switchLibraryLocked(ctx, sel)
}

func (d *DesktopRuntime) switchLibraryLocked(ctx context.Context, sel string) error {
	d.mu.Lock()
	host := d.host
	bus := d.eventBus
	d.mu.Unlock()
	if host == nil {
		return errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
	}
	lib, err := host.Resolve(ctx, sel)
	if err != nil {
		return err
	}
	d.mu.Lock()
	if d.host != host {
		d.mu.Unlock()
		return errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
	}
	changed := d.active != lib
	d.active = lib
	d.mu.Unlock()
	if !changed {
		return nil
	}
	if dev := host.DeviceStore(); dev != nil {
		// Best effort: failing to remember the library must not block the switch.
		_ = dev.SetDesktopLastLibraryID(ctx, lib.ID)
	}
	if d.bridge.SetOps != nil {
		d.bridge.SetOps(lib.Reg, bus)
	}
	if bus != nil {
		// Open windows re-query the newly current library.
		scoped := bus.Scoped(lib.ID)
		scoped.Publish(event.DomainPaper)
		scoped.Publish(event.DomainJob)
	}
	return nil
}

// handleBeforeLibraryDelete runs while deletingID is already marked deleting on
// the host (so no concurrent switch can re-enter it). Under switchMu it either
// refuses external deletion of the displayed library (protecting unsaved edits)
// or switches the desktop cleanly to a live fallback library.
func (d *DesktopRuntime) handleBeforeLibraryDelete(ctx context.Context, deletingID, fallbackID string, callerIsDesktop, dryRun bool) (string, error) {
	d.switchMu.Lock()
	defer d.switchMu.Unlock()

	activeID := d.ActiveLibraryID()
	if activeID != deletingID {
		return activeID, nil
	}
	if !callerIsDesktop {
		return "", errs.New(errs.CodeConflict, "cannot delete the library currently open in the desktop app; switch libraries first or delete it from the desktop app").
			WithCommitState(errs.CommitNotCommitted)
	}
	if dryRun {
		return fallbackID, nil
	}
	if strings.TrimSpace(fallbackID) != "" {
		if err := d.switchLibraryLocked(ctx, fallbackID); err == nil {
			return fallbackID, nil
		}
	}
	host := d.Host()
	if host == nil {
		return "", errs.New(errs.CodeUnavailable, "desktop runtime is not ready").
			WithCommitState(errs.CommitNotCommitted)
	}
	bindings, err := host.Bindings(ctx)
	if err != nil {
		return "", err
	}
	for _, b := range bindings {
		if b.ID == deletingID || b.ID == fallbackID {
			continue
		}
		if serr := d.switchLibraryLocked(ctx, b.ID); serr == nil {
			return b.ID, nil
		}
	}
	return "", errs.New(errs.CodeConflict, "cannot delete the active library because no other available library can be opened").
		WithCommitState(errs.CommitNotCommitted)
}

// resolveLibrary returns the open library for selector ("" means the stable default library).
func (d *DesktopRuntime) resolveLibrary(ctx context.Context, selector string) (*resident.Library, error) {
	host := d.Host()
	if host == nil {
		return nil, errs.New(errs.CodeUnavailable, "desktop runtime is not ready")
	}
	// An empty selector means the stable default library, never the one the
	// desktop UI currently shows (M-I-35): CLI, MCP and local HTTP callers are
	// non-interactive and must be deterministic.
	return host.Resolve(ctx, selector)
}

// invoke dispatches name on the library selected by caller.LibraryID through
// that library's registry. MCP callers get their effective permissions (tool
// switches, private visibility, import directories) from the library's
// device.db policy via resident.PrepareMCPCaller.
func (d *DesktopRuntime) invoke(ctx context.Context, caller op.Caller, name string, input []byte) (op.InvokeResult, error) {
	lib, err := d.resolveLibrary(ctx, caller.LibraryID)
	if err != nil {
		return op.InvokeResult{}, err
	}
	caller.LibraryID = lib.ID
	defaults, overrides := d.mcpToolBase()
	caller, err = resident.PrepareMCPCaller(ctx, d.mcpPolicySource(), lib.Reg, caller, name, defaults, overrides)
	if err != nil {
		return op.InvokeResult{}, err
	}
	return lib.Reg.Invoke(ctx, caller, name, input)
}

// mcpToolBase returns the registry default tool switches and the device-wide
// config.toml overrides.
func (d *DesktopRuntime) mcpToolBase() (defaults, overrides map[string]bool) {
	d.mu.Lock()
	cfg := d.cfgMgr
	defaults = d.mcpToolDefaults
	d.mu.Unlock()
	if cfg != nil {
		overrides = cfg.Snapshot().Config.MCP.Tools
	}
	return defaults, overrides
}

// mcpPolicySource returns the shared device.db policy reader. A nil host yields
// a nil source, which resolves to the fail-closed default policy.
func (d *DesktopRuntime) mcpPolicySource() resident.MCPPolicySource {
	host := d.Host()
	if host == nil {
		return nil
	}
	if store := host.DeviceStore(); store != nil {
		return store
	}
	return nil
}

// liveMCPTools answers tools/list for local MCP clients of libSelector with the
// same per-library policy invoke enforces.
func (d *DesktopRuntime) liveMCPTools(ctx context.Context, libSelector string) (map[string]bool, error) {
	lib, err := d.resolveLibrary(ctx, libSelector)
	if err != nil {
		return nil, err
	}
	defaults, overrides := d.mcpToolBase()
	return resident.MCPToolTogglesFor(ctx, d.mcpPolicySource(), lib.ID, defaults, overrides), nil
}

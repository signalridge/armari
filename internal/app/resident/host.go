package resident

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

// Library represents a single open library wired into a resident Host.
type Library struct {
	ID        string
	Name      string
	DataDir   string
	DB        *store.DB
	Container *wire.Container
	Runtime   *wire.ContainerRuntime
	Scheduler *Scheduler
	LibDir    string
	Reg       *op.Registry
}

// HostOptions configures a multi-library resident Host.
type HostOptions struct {
	CfgMgr           *config.Manager
	SecStore         *secret.Store
	Bus              *event.Bus
	MCPCLIPath       string
	MCPConfigGen     func(opts ops.MCPClientGenOptions) []ops.MCPClientSnippetDTO
	OnTokenRevoked   func(tokenID string)
	OnFamilyRevoked  func(familyID string)
	OnPasskeyRevoked func(passkeyID string)
	OnLibraryOpened  func()
	OnLibraryDeleted func(libraryID string)
	AllowNetworkFS   bool
	Headless         bool
	StartRuntime     bool
	AppNotices       string
	Logger           *slog.Logger

	// FirstRun lets a data directory that holds no library yet open as an
	// empty host that waits for the desktop first-run wizard to create the
	// first library (M-H-05: the wizard is the only place besides
	// `armari library init` that creates one). Nothing is written (not even
	// device.db) until CreateFirstLibrary runs. A data
	// directory whose parent is missing (an unmounted volume) still fails
	// closed. Headless serve leaves it off.
	FirstRun bool

	// CallbacksFor builds the UI-facing change callbacks of one library
	// container (desktop wires paper/job/service events to its bus). bus is a
	// view of Bus that tags every envelope with that library's id, so a
	// consumer showing another library can drop the event; publish on it
	// rather than on Bus. nil means no callbacks.
	CallbacksFor func(bus *event.Bus) wire.EventCallbacks

	// Shell, Clipboard and Locale supply desktop-only host capabilities to
	// every library's operation registry; nil for headless hosts.
	Shell     ops.HostShell
	Clipboard ops.ClipboardReader
	Locale    ops.LocaleBackend

	// RuntimeOptionsFor optionally customizes the per-library background
	// runtime (config-change hook, battery guard). It is called once for each
	// opened container when StartRuntime is set.
	RuntimeOptionsFor func(c *wire.Container) wire.RuntimeOptions

	// LibrarySwitcher backs the desktop-only library.switch op; nil on
	// headless hosts, where the op reports unavailable.
	LibrarySwitcher ops.LibrarySwitcher

	// OnBeforeLibraryDelete is called before DeleteLibrary closes deletingID.
	// The desktop runtime uses it to reject external deletion of the displayed
	// library, or (when callerIsDesktop is true and !dryRun) switch away from
	// deletingID to fallbackID and return the resulting active library ID.
	OnBeforeLibraryDelete func(ctx context.Context, deletingID, fallbackID string, callerIsDesktop, dryRun bool) (string, error)

	// testOpenHook seeds Host.testOpenHook before startup opens begin.
	testOpenHook func(id string)
}

// Host manages the set of bound libraries open inside a resident process.
type Host struct {
	runtimeCtx    context.Context
	dataDir       string
	defaultLibDir string
	version       string
	opts          HostOptions
	devStore      *device.Store

	mu         sync.Mutex
	manageMu   sync.Mutex
	byID       map[string]*Library
	defaultLib *Library
	schemaReg  *op.Registry
	schedSnap  atomic.Pointer[[]*sched.Scheduler]
	// skipped records non-default bindings that could not be opened (missing
	// or unmounted database, schema mismatch, ...) keyed by binding ID. They
	// stay out of byID so the rest of the host keeps serving; Resolve retries
	// the open lazily so a remounted library recovers without a restart.
	skipped map[string]skippedLibrary
	// deleting tracks binding IDs currently being torn down by DeleteLibrary so
	// concurrent Resolve, Catalog and SwitchLibrary calls cannot reopen them.
	deleting map[string]struct{}
	// opening tracks per-library singleflight opens in flight outside h.mu so
	// lazy opens do not stall other libraries or concurrent waiters.
	opening map[string]*openCall
	// upgrading maps binding IDs to names of libraries whose database is being
	// upgraded in the background after startup. Resolve reports them as
	// unavailable at once instead of blocking for minutes.
	upgrading map[string]string
	closed    bool
	// needsSetup is true while the host runs without any library, waiting for
	// the first-run wizard (HostOptions.FirstRun).
	needsSetup bool

	// testOpenHook is an optional test-only callback invoked right before
	// openLibraryAt inside Resolve's singleflight goroutine.
	testOpenHook func(id string)
}

type openCall struct {
	done chan struct{}
	// cancel aborts the open while it is still in flight.
	cancel context.CancelFunc
	lib    *Library
	err    error
}

// skippedLibrary describes a bound library the host could not open.
type skippedLibrary struct {
	Name   string
	Reason string
	// Code is the errs code of the open failure ("" when it has none).
	Code string
}

// newSkippedLibrary records why name could not be opened.
func newSkippedLibrary(name string, err error) skippedLibrary {
	sk := skippedLibrary{Name: name, Reason: err.Error()}
	if e, ok := errs.As(err); ok {
		sk.Code = string(e.Code)
	}
	return sk
}

// NewHost opens device.db under dataDir and loads all bound libraries into a resident Host.
func NewHost(ctx context.Context, dataDir, defaultLibDir, version string, opts HostOptions) (*Host, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.CfgMgr == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "config manager is required")
	}
	if opts.SecStore == nil {
		return nil, errs.New(errs.CodeInvalidArgument, "secret store is required")
	}
	if !opts.AllowNetworkFS {
		if err := store.CheckNotNetworkFS(dataDir); err != nil {
			return nil, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
	}

	h := &Host{
		runtimeCtx:    ctx,
		dataDir:       dataDir,
		defaultLibDir: defaultLibDir,
		version:       version,
		opts:          opts,
		byID:          make(map[string]*Library),
		skipped:       make(map[string]skippedLibrary),
		deleting:      make(map[string]struct{}),
		opening:       make(map[string]*openCall),
		upgrading:     make(map[string]string),
		testOpenHook:  opts.testOpenHook,
	}

	devPath := filepath.Join(dataDir, device.DBFileName)
	devFI, statErr := os.Stat(devPath)
	if opts.FirstRun && os.IsNotExist(statErr) {
		state, serr := ClassifyDataDir(dataDir)
		if serr != nil {
			return nil, serr
		}
		if state == DataDirFresh {
			// Fresh install: nothing is written until the user confirms the wizard.
			h.needsSetup = true
			return h, nil
		}
	}
	devExisted := false
	switch {
	case statErr == nil:
		devExisted = true
		if devFI.Size() == 0 {
			return nil, errs.New(errs.CodeUnavailable, fmt.Sprintf("device database %s is empty/uninitialized", devPath))
		}
		checkDev, err := device.OpenExisting(ctx, dataDir, device.Options{AppVersion: version})
		if err != nil {
			if errors.Is(err, store.ErrSchemaMismatch) || errors.Is(err, device.ErrSchemaMismatch) {
				return nil, errs.Wrap(errs.CodeSchemaMismatch, err.Error(), err)
			}
			return nil, errs.Wrap(errs.CodeUnavailable, "open device database", err)
		}
		_ = checkDev.Close()
		ds, err := device.Open(ctx, dataDir, device.Options{AppVersion: version})
		if err != nil {
			if errors.Is(err, store.ErrSchemaMismatch) || errors.Is(err, device.ErrSchemaMismatch) {
				return nil, errs.Wrap(errs.CodeSchemaMismatch, err.Error(), err)
			}
			return nil, errs.Wrap(errs.CodeUnavailable, "open device database", err)
		}
		h.devStore = ds
	case os.IsNotExist(statErr):
		// Legacy or test single-library directory without device.db yet:
		// verify armari.db exists and is non-empty first so empty directories
		// fail closed without creating any databases, then open device.db once
		// so Host and wire.Container share a single device store.
		dbPath := filepath.Join(dataDir, "armari.db")
		fi, err := os.Stat(dbPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, errs.New(errs.CodeUnavailable, fmt.Sprintf("library database does not exist at %s", dbPath))
			}
			return nil, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("stat library database %s", dbPath), err)
		}
		if fi.Size() == 0 {
			return nil, errs.New(errs.CodeUnavailable, fmt.Sprintf("library database %s is empty/uninitialized", dbPath))
		}
		ds, err := device.Open(ctx, dataDir, device.Options{AppVersion: version})
		if err != nil {
			return nil, errs.Wrap(errs.CodeUnavailable, "open device database", err)
		}
		h.devStore = ds
	default:
		return nil, errs.Wrap(errs.CodeUnavailable, "stat device database", statErr)
	}

	if err := h.initLibraries(ctx, devExisted); err != nil {
		h.CloseAll()
		return nil, err
	}
	return h, nil
}

func (h *Host) initLibraries(ctx context.Context, devExisted bool) error {
	libs, lerr := h.devStore.ListLibraries(ctx)
	if lerr != nil {
		return errs.Wrap(errs.CodeUnavailable, "list bound libraries", lerr)
	}
	if len(libs) == 0 && devExisted && h.opts.FirstRun {
		// device.db existed with no library bound: the wizard never finished
		// (or never started). Leftover database files are adopted by it. A data
		// directory with an armari.db but no device.db yet (a single-library
		// install from before bindings) is not this case and is bound below.
		h.needsSetup = true
		return nil
	}
	if len(libs) == 0 {
		if devExisted {
			return errs.New(errs.CodeUnavailable, "library is not initialized: no bound libraries found")
		}
		// Unbound single-library store: wire.Open registers the
		// "default" binding in h.devStore with a generated library UUID.
		lib, err := h.openLibraryAt(ctx, "", "default", h.dataDir, "armari.db", h.defaultLibDir)
		if err != nil {
			return err
		}
		h.byID[lib.ID] = lib
		h.defaultLib = lib
		h.schemaReg = lib.Reg
		h.refreshSchedSnapLocked()
		return nil
	}

	var firstErr error
	open := func(b device.LibraryBinding) error {
		lib, oerr := h.openLibraryAt(ctx, b.ID, b.Name, filepath.Dir(b.DBPath), filepath.Base(b.DBPath), b.AttachmentDir)
		if oerr != nil {
			// The default / data-dir library fails closed (spec M-H-05); any
			// other binding is skipped so one stale library cannot take the
			// whole resident down (M-R-13 per-library isolation).
			if h.isDefaultBinding(b) {
				return oerr
			}
			if firstErr == nil {
				firstErr = oerr
			}
			h.skipped[b.ID] = newSkippedLibrary(b.Name, oerr)
			if h.opts.Logger != nil {
				h.opts.Logger.Warn("skipping unavailable library binding", "library", b.Name, "error", oerr)
			}
			return nil
		}
		h.byID[lib.ID] = lib
		// The binding named "default" wins; otherwise the one whose database
		// sits in the data directory is the default (spec l.436).
		if h.isDefaultBinding(b) && (h.defaultLib == nil || b.Name == "default") {
			h.defaultLib = lib
		}
		if h.schemaReg == nil {
			h.schemaReg = lib.Reg
		}
		return nil
	}

	// Upgrading a large database takes minutes, so libraries that need it open
	// in the background while the others already serve.
	var upgrades []device.LibraryBinding
	for _, b := range libs {
		if !h.isDefaultBinding(b) {
			// An unreadable database is reported by the normal open below.
			if old, err := store.NeedsUpgrade(ctx, b.DBPath); err == nil && old {
				upgrades = append(upgrades, b)
				continue
			}
		}
		if err := open(b); err != nil {
			return err
		}
	}
	if len(h.byID) == 0 {
		// Nothing else can serve meanwhile: wait for the upgrades.
		for _, b := range upgrades {
			if err := open(b); err != nil {
				return err
			}
		}
		upgrades = nil
	}
	if len(h.byID) == 0 && firstErr != nil {
		return firstErr
	}
	h.refreshSchedSnapLocked()
	if len(upgrades) > 0 {
		for _, b := range upgrades {
			h.upgrading[b.ID] = b.Name
		}
		go h.openUpgrades(upgrades)
	}
	return nil
}

// upgradingReason explains why a library in h.upgrading cannot be used yet.
const upgradingReason = "its database is being upgraded for this version of armari; it opens by itself when the upgrade finishes"

// openUpgrades opens libs one after another; opening runs their migrations.
func (h *Host) openUpgrades(libs []device.LibraryBinding) {
	log := h.opts.Logger
	if log == nil {
		log = slog.Default()
	}
	for _, b := range libs {
		start := time.Now()
		log.Info("upgrading library database in the background", "library", b.Name)
		_, err := h.openOrJoin(h.runtimeCtx, b, true)
		h.mu.Lock()
		delete(h.upgrading, b.ID)
		closed := h.closed
		h.mu.Unlock()
		if closed {
			return
		}
		if err != nil {
			log.Warn("library database upgrade failed", "library", b.Name, "error", err)
		} else {
			log.Info("library database upgraded", "library", b.Name, "duration", time.Since(start).Round(time.Second))
		}
	}
}

// isDefaultBinding reports whether b is the default library: the binding named
// "default" or the one whose database lives in the data directory.
func (h *Host) isDefaultBinding(b device.LibraryBinding) bool {
	return b.Name == "default" || sameDir(filepath.Dir(b.DBPath), h.dataDir)
}

func (h *Host) openLibraryAt(ctx context.Context, id, name, dbDir, dbFile, attDir string) (*Library, error) {
	if !h.opts.AllowNetworkFS {
		if err := store.CheckNotNetworkFS(dbDir); err != nil {
			return nil, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
	}
	dbPath := filepath.Join(dbDir, dbFile)
	fi, statErr := os.Stat(dbPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return nil, errs.New(errs.CodeUnavailable, fmt.Sprintf("library database does not exist at %s", dbPath))
		}
		return nil, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("stat library database %s", dbPath), statErr)
	}
	if fi.Size() == 0 {
		return nil, errs.New(errs.CodeUnavailable, fmt.Sprintf("library database %s is empty/uninitialized", dbPath))
	}

	// Verify the database already exists and matches schema without creating or
	// initializing an uninitialized directory, then open read-write for ops.
	checkDB, err := store.OpenExisting(ctx, dbDir, store.Options{
		DBFileName: dbFile,
		AppVersion: h.version,
	})
	if err != nil {
		if errors.Is(err, store.ErrSchemaMismatch) {
			return nil, errs.Wrap(errs.CodeSchemaMismatch, err.Error(), err)
		}
		if errors.Is(err, store.ErrStoreNotFound) {
			return nil, errs.New(errs.CodeUnavailable, err.Error())
		}
		return nil, errs.Wrap(errs.CodeUnavailable, "open library database", err)
	}
	// Spec §20.3 / M-C-13: the database must carry the UUID device.db recorded
	// for this binding. Checked on the read-only handle so a database swapped
	// in under a bound path is refused before anything is written to it.
	if id != "" && h.devStore != nil {
		b, berr := h.devStore.GetLibrary(ctx, id)
		if berr != nil {
			_ = checkDB.Close()
			return nil, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("look up library binding %q", id), berr)
		}
		if cerr := wire.VerifyLibraryBinding(ctx, h.devStore, checkDB, b); cerr != nil {
			_ = checkDB.Close()
			return nil, cerr
		}
	}
	_ = checkDB.Close()

	db, err := store.Open(ctx, dbDir, store.Options{
		DBFileName: dbFile,
		AppVersion: h.version,
	})
	if err != nil {
		if errors.Is(err, store.ErrSchemaMismatch) {
			return nil, errs.Wrap(errs.CodeSchemaMismatch, err.Error(), err)
		}
		return nil, errs.Wrap(errs.CodeUnavailable, "open library database", err)
	}

	resolvedAttDir := strings.TrimSpace(attDir)
	if resolvedAttDir == "" {
		resolvedAttDir = h.defaultLibDir
	}

	// Events are published through a per-library view of the shared bus so
	// every envelope carries the library it came from. The id is bound again
	// after Open for libraries whose id wire generates (first-run default).
	libBus := h.opts.Bus.Scoped(id)
	var callbacks wire.EventCallbacks
	if h.opts.CallbacksFor != nil {
		callbacks = h.opts.CallbacksFor(libBus)
	}
	c, err := wire.Open(ctx, db, wire.ContainerOptions{
		LibraryDir: resolvedAttDir,
		AppVersion: h.version,
		Config:     h.opts.CfgMgr,
		Device:     h.devStore,
		LibraryID:  id,
		Secrets:    h.opts.SecStore,
		Events:     libBus,
		Callbacks:  callbacks,
		Logger:     h.opts.Logger,
	})
	if err != nil {
		_ = db.Close()
		if errors.Is(err, store.ErrLibraryMismatch) {
			return nil, errs.Wrap(errs.CodeConflict, err.Error(), err)
		}
		return nil, errs.Wrap(errs.CodeInternal, fmt.Sprintf("initialize library container: %v", err), err)
	}
	resolvedID := strings.TrimSpace(c.LibraryID)
	if resolvedID == "" {
		_ = c.Close(context.Background())
		return nil, errs.New(errs.CodeUnavailable, fmt.Sprintf("library %q has no device.db binding ID", name))
	}

	libBus.BindLibrary(resolvedID)

	reg := op.NewRegistry()
	opsDeps, err := c.BuildOpsDeps(ctx, wire.OpsDepsOptions{
		AppVersion:       h.version,
		AppNotices:       h.opts.AppNotices,
		Headless:         h.opts.Headless,
		Shell:            h.opts.Shell,
		Clipboard:        h.opts.Clipboard,
		Locale:           h.opts.Locale,
		MCPCLIPath:       h.opts.MCPCLIPath,
		MCPConfigGen:     h.opts.MCPConfigGen,
		OnTokenRevoked:   h.opts.OnTokenRevoked,
		OnFamilyRevoked:  h.opts.OnFamilyRevoked,
		OnPasskeyRevoked: h.opts.OnPasskeyRevoked,
	})
	if err == nil {
		// library.list / library.switch / library.rename / library.delete need
		// host-wide state no single container has.
		opsDeps.Library.Catalog = hostLibraryCatalog{h}
		opsDeps.Library.Switcher = h.opts.LibrarySwitcher
		opsDeps.Library.Manager = hostLibraryManager{h}
		if opsDeps.Library.Mover != nil {
			opsDeps.Library.Mover = hostLibraryMover{
				h:     h,
				libID: resolvedID,
				inner: opsDeps.Library.Mover,
			}
		}
		err = ops.RegisterAll(reg, opsDeps)
	}
	if err != nil {
		_ = c.Close(context.Background())
		return nil, errs.Wrap(errs.CodeInternal, "register operations", err)
	}

	var rt *wire.ContainerRuntime
	var scheduler *Scheduler
	if h.opts.StartRuntime {
		rtCtx := h.runtimeCtx
		if rtCtx == nil {
			rtCtx = ctx
		}
		var rerr error
		var rtOpts wire.RuntimeOptions
		if h.opts.RuntimeOptionsFor != nil {
			rtOpts = h.opts.RuntimeOptionsFor(c)
		}
		rt, rerr = c.StartRuntime(rtCtx, rtOpts)
		if rerr != nil {
			_ = c.Close(context.Background())
			return nil, errs.Wrap(errs.CodeInternal, "start library runtime", rerr)
		}
		s, serr := NewScheduler(db, c.Sched)
		if serr != nil {
			_ = rt.Stop(context.Background())
			_ = c.Close(context.Background())
			return nil, errs.Wrap(errs.CodeInternal, "initialize periodic scheduler", serr)
		}
		if terr := RegisterDefaultTasks(s, c); terr != nil {
			_ = rt.Stop(context.Background())
			_ = c.Close(context.Background())
			return nil, errs.Wrap(errs.CodeInternal, "register periodic tasks", terr)
		}
		if serr := s.Start(rtCtx); serr != nil {
			_ = rt.Stop(context.Background())
			_ = c.Close(context.Background())
			return nil, errs.Wrap(errs.CodeInternal, "start periodic scheduler", serr)
		}
		scheduler = s
	}

	return &Library{
		ID:        resolvedID,
		Name:      name,
		DataDir:   dbDir,
		DB:        db,
		Container: c,
		Runtime:   rt,
		Scheduler: scheduler,
		LibDir:    resolvedAttDir,
		Reg:       reg,
	}, nil
}

// LookupBinding resolves selector against id, name, or unique non-empty
// library_uuid, failing closed if duplicate restored bindings share the UUID.
func (h *Host) LookupBinding(ctx context.Context, selector string) (device.LibraryBinding, error) {
	sel := strings.TrimSpace(selector)
	h.mu.Lock()
	dev := h.devStore
	h.mu.Unlock()
	if dev == nil {
		return device.LibraryBinding{}, errs.New(errs.CodeUnavailable, "device store is not initialized")
	}
	libs, err := dev.ListLibraries(ctx)
	if err != nil {
		return device.LibraryBinding{}, errs.Wrap(errs.CodeUnavailable, "lookup library binding", err)
	}
	var uuidMatches []device.LibraryBinding
	// Exact binding ID always wins over name so a library named after another
	// binding's ID can never hijack resolution or authorization.
	for _, b := range libs {
		if b.ID == sel {
			return b, nil
		}
	}
	for _, b := range libs {
		if b.Name == sel {
			return b, nil
		}
		if b.LibraryUUID != "" && b.LibraryUUID == sel {
			uuidMatches = append(uuidMatches, b)
		}
	}
	if len(uuidMatches) > 1 {
		return device.LibraryBinding{}, errs.New(errs.CodePolicyDenied, fmt.Sprintf("ambiguous library selector %q: duplicate library_uuid bindings", sel))
	}
	if len(uuidMatches) == 1 {
		return uuidMatches[0], nil
	}
	return device.LibraryBinding{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q is not found", sel))
}

// NeedsSetup reports whether the host runs without any library and waits for
// CreateFirstLibrary (the desktop first-run wizard).
func (h *Host) NeedsSetup() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.needsSetup
}

// DataDir returns the device data directory the host was opened on.
func (h *Host) DataDir() string { return h.dataDir }

// CreateFirstLibrary creates and opens the first library of a host started with
// HostOptions.FirstRun, through the same InitLibrary path as `armari library
// init`. On failure nothing stays bound: the binding is removed again if the
// library cannot be opened. in.DataDir, AppVersion and PlaceInDataDir are set
// by the host.
func (h *Host) CreateFirstLibrary(ctx context.Context, in InitLibraryInput) (*Library, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.needsSetup {
		return nil, errs.New(errs.CodeAlreadyExists, "a library is already set up on this device")
	}
	if h.devStore == nil {
		ds, derr := device.Open(ctx, h.dataDir, device.Options{AppVersion: h.version})
		if derr != nil {
			return nil, errs.Wrap(errs.CodeUnavailable, "open device database", derr)
		}
		h.devStore = ds
	}
	in.DataDir = h.dataDir
	in.AppVersion = h.version
	in.PlaceInDataDir = true
	in.AdoptUnbound = true
	binding, err := InitLibrary(ctx, h.devStore, in)
	if err != nil {
		return nil, err
	}
	lib, err := h.openLibraryAt(ctx, binding.ID, binding.Name, filepath.Dir(binding.DBPath), filepath.Base(binding.DBPath), binding.AttachmentDir)
	if err != nil {
		_ = h.devStore.DeleteLibrary(ctx, binding.ID)
		return nil, err
	}
	h.byID[lib.ID] = lib
	h.defaultLib = lib // the first library lives in the data directory: it is the default
	h.schemaReg = lib.Reg
	h.needsSetup = false
	h.refreshSchedSnapLocked()
	return lib, nil
}

// Resolve returns the open Library matching selector (or the default library when empty).
func (h *Host) Resolve(ctx context.Context, selector string) (*Library, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sel := strings.TrimSpace(selector)

	if sel == "" {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return nil, errs.New(errs.CodeUnavailable, "host is closed")
		}
		if h.defaultLib != nil {
			lib := h.defaultLib
			h.mu.Unlock()
			return lib, nil
		}
		dev := h.devStore
		h.mu.Unlock()

		if dev == nil {
			return nil, errs.New(errs.CodeUnavailable, "library backend is not initialized")
		}
		libs, lerr := dev.ListLibraries(ctx)
		if lerr != nil {
			return nil, errs.Wrap(errs.CodeUnavailable, "list bound libraries", lerr)
		}
		names := make([]string, 0, len(libs))
		for _, b := range libs {
			names = append(names, b.Name)
		}
		if len(names) == 0 {
			return nil, errs.New(errs.CodeUnavailable, "no bound libraries found")
		}
		if len(libs) == 1 {
			return h.openOrJoin(ctx, libs[0], false)
		}
		return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("no library specified (-L) and no 'default' binding found; available libraries: %s", strings.Join(names, ", ")))
	}

	b, err := h.LookupBinding(ctx, sel)
	if err != nil {
		return nil, err
	}
	if h.isUpgrading(b.ID) {
		return nil, errs.New(errs.CodeUnavailable, fmt.Sprintf("library %q is not available yet: %s", b.Name, upgradingReason))
	}
	return h.openOrJoin(ctx, b, true)
}

func (h *Host) openOrJoin(ctx context.Context, b device.LibraryBinding, recordSkippedOnErr bool) (*Library, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, errs.New(errs.CodeUnavailable, "host is closed")
	}
	if _, isDel := h.deleting[b.ID]; isDel {
		h.mu.Unlock()
		return nil, errs.New(errs.CodeConflict, fmt.Sprintf("library %q is being deleted", b.Name))
	}
	if cached, ok := h.byID[b.ID]; ok {
		h.mu.Unlock()
		return cached, nil
	}
	call, inFlight := h.opening[b.ID]
	if !inFlight {
		// Canceled only to abort an unfinished open: an opened library keeps
		// using openCtx for its lifetime.
		openCtx, cancel := context.WithCancel(h.runtimeCtx)
		call = &openCall{done: make(chan struct{}), cancel: cancel}
		h.opening[b.ID] = call
		hook := h.testOpenHook
		h.mu.Unlock()

		go func(b device.LibraryBinding) {
			if hook != nil {
				hook(b.ID)
			}
			// The caller looked b up before registering this open, so the library
			// may have been renamed or deleted since. Never reopen (and recreate
			// the files of) a deleted one.
			var lib *Library
			current, openErr := h.LookupBinding(h.runtimeCtx, b.ID)
			gone := openErr != nil
			if openErr == nil {
				b = current
				lib, openErr = h.openLibraryAt(openCtx, b.ID, b.Name, filepath.Dir(b.DBPath), filepath.Base(b.DBPath), b.AttachmentDir)
			}

			var discardLib *Library
			var onOpened func()
			var retLib *Library
			var retErr error

			if openErr != nil {
				cancel()
			}

			h.mu.Lock()
			if openErr != nil {
				if recordSkippedOnErr && !gone {
					if _, wasSkipped := h.skipped[b.ID]; wasSkipped || !h.isDefaultBinding(b) {
						h.skipped[b.ID] = newSkippedLibrary(b.Name, openErr)
						retErr = errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("library %q is unavailable: %s", b.Name, openErr.Error()), openErr)
					} else {
						retErr = openErr
					}
				} else {
					retErr = openErr
				}
			} else if h.closed {
				discardLib = lib
				retErr = errs.New(errs.CodeUnavailable, "host is closed")
			} else if _, isDel := h.deleting[b.ID]; isDel {
				discardLib = lib
				retErr = errs.New(errs.CodeConflict, fmt.Sprintf("library %q is being deleted", b.Name))
			} else {
				delete(h.skipped, b.ID)
				h.byID[b.ID] = lib
				h.refreshSchedSnapLocked()
				onOpened = h.opts.OnLibraryOpened
				retLib = lib
			}
			h.mu.Unlock()

			if discardLib != nil {
				h.closeLibrary(context.Background(), discardLib)
			} else if onOpened != nil {
				onOpened()
			}

			h.mu.Lock()
			call.lib = retLib
			call.err = retErr
			delete(h.opening, b.ID)
			close(call.done)
			h.mu.Unlock()
		}(b)
	} else {
		h.mu.Unlock()
	}

	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return nil, errs.New(errs.CodeUnavailable, "host is closed")
		}
		if _, isDel := h.deleting[b.ID]; isDel {
			h.mu.Unlock()
			return nil, errs.New(errs.CodeConflict, fmt.Sprintf("library %q is being deleted", b.Name))
		}
		lib := h.byID[b.ID]
		h.mu.Unlock()
		if lib != nil {
			return lib, nil
		}
		return nil, errs.New(errs.CodeConflict, fmt.Sprintf("library %q is no longer available", b.Name))
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *Host) closeLibrary(ctx context.Context, lib *Library) {
	if lib == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if lib.Scheduler != nil {
		_ = lib.Scheduler.Stop(stopCtx)
	}
	if lib.Runtime != nil {
		_ = lib.Runtime.Stop(stopCtx)
	}
	if lib.Container != nil {
		_ = lib.Container.Close(stopCtx)
	} else if lib.DB != nil {
		_ = lib.DB.Close()
	}
}

// Ready verifies config, secret store, device.db, and that every bound library is open and healthy.
func (h *Host) Ready(ctx context.Context) error {
	h.mu.Lock()
	cfgMgr := h.opts.CfgMgr
	secStore := h.opts.SecStore
	dev := h.devStore
	byID := make(map[string]*Library, len(h.byID))
	for k, v := range h.byID {
		byID[k] = v
	}
	h.mu.Unlock()

	if cfgMgr == nil || secStore == nil || dev == nil {
		return errs.New(errs.CodeUnavailable, "config, secret, or device backend is not initialized")
	}
	libs, err := dev.ListLibraries(ctx)
	if err != nil {
		return errs.Wrap(errs.CodeUnavailable, "list bound libraries", err)
	}
	if len(libs) == 0 || len(byID) == 0 {
		return errs.New(errs.CodeUnavailable, "no bound libraries are open")
	}
	skipped := h.skippedSnapshot()
	for _, b := range libs {
		if _, ok := skipped[b.ID]; ok {
			continue // reported as degraded in ExternalStatus, not a host failure
		}
		if h.isUpgrading(b.ID) {
			continue // likewise: it opens when its upgrade finishes
		}
		lib := byID[b.ID]
		if !isOpenLibHealthy(lib) {
			return errs.New(errs.CodeUnavailable, fmt.Sprintf("bound library %q is not ready", b.Name))
		}
	}
	return nil
}

func isOpenLibHealthy(lib *Library) bool {
	return lib != nil &&
		lib.DB != nil &&
		lib.DB.Reader() != nil &&
		lib.Reg != nil &&
		lib.Container != nil &&
		lib.Container.Library != nil &&
		lib.Container.Sched != nil &&
		lib.Container.SearcherInstance() != nil
}

// ExternalStatus reports summary counts for daemon status inspection.
func (h *Host) ExternalStatus(_ context.Context) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]any{
		"openLibraries": len(h.byID),
	}
	if tasks := h.periodicTaskNamesLocked(); len(tasks) > 0 {
		out["periodicTasks"] = tasks
	}
	// Attachment directory per open library (keyed by name and ID; "" is the
	// default library), so a client passing --library-dir to a running daemon
	// can compare it with the library it targets (M-I-34).
	dirs := make(map[string]string, 2*len(h.byID)+1)
	for _, lib := range h.byID {
		if lib != nil && strings.TrimSpace(lib.LibDir) != "" {
			dirs[lib.ID] = lib.LibDir
			dirs[lib.Name] = lib.LibDir
		}
	}
	if h.defaultLib != nil && strings.TrimSpace(h.defaultLib.LibDir) != "" {
		dirs[""] = h.defaultLib.LibDir
	}
	if len(dirs) > 0 {
		out["attachmentDirs"] = dirs
	}
	if len(h.skipped)+len(h.upgrading) > 0 {
		ids := make([]string, 0, len(h.skipped)+len(h.upgrading))
		for id := range h.skipped {
			ids = append(ids, id)
		}
		for id := range h.upgrading {
			if _, skipped := h.skipped[id]; !skipped && h.byID[id] == nil {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		list := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			sk, ok := h.skipped[id]
			if !ok {
				sk = skippedLibrary{Name: h.upgrading[id], Reason: upgradingReason, Code: string(errs.CodeUnavailable)}
			}
			entry := map[string]any{"id": id, "name": sk.Name, "reason": sk.Reason}
			if sk.Code != "" {
				entry["code"] = sk.Code
			}
			list = append(list, entry)
		}
		if len(list) > 0 {
			out["unavailableLibraries"] = list
		}
	}
	if h.defaultLib != nil && h.defaultLib.Container != nil && h.defaultLib.Container.ServiceMgr != nil {
		out["servicesCount"] = len(h.defaultLib.Container.ServiceStatuses())
	} else {
		for _, lib := range h.byID {
			if lib != nil && lib.Container != nil && lib.Container.ServiceMgr != nil {
				out["servicesCount"] = len(lib.Container.ServiceStatuses())
				break
			}
		}
	}
	return out
}

// cachedLibraryState reports what the host already knows about a binding
// without opening anything: the open library, or the recorded reason it was
// skipped. known is false for a binding the host has not tried to open yet.
func (h *Host) cachedLibraryState(id string) (lib *Library, skipReason string, known bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if l, ok := h.byID[id]; ok {
		return l, "", true
	}
	if sk, ok := h.skipped[id]; ok {
		return nil, sk.Reason, true
	}
	return nil, "", false
}

// isUpgrading reports whether id's database is still being upgraded in the
// background and the library is not open yet.
func (h *Host) isUpgrading(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, upgrading := h.upgrading[id]
	return upgrading && h.byID[id] == nil
}

// skippedSnapshot copies the skipped-binding map under the host lock.
func (h *Host) skippedSnapshot() map[string]skippedLibrary {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]skippedLibrary, len(h.skipped))
	for k, v := range h.skipped {
		out[k] = v
	}
	return out
}

// periodicTaskNamesLocked returns the sorted union of periodic maintenance task
// names registered across all open libraries. Callers must hold h.mu.
func (h *Host) periodicTaskNamesLocked() []string {
	seen := make(map[string]struct{})
	for _, lib := range h.byID {
		if lib == nil || lib.Scheduler == nil {
			continue
		}
		for _, name := range lib.Scheduler.TaskNames() {
			seen[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Bindings lists every library bound in device.db, oldest first.
func (h *Host) Bindings(ctx context.Context) ([]device.LibraryBinding, error) {
	dev := h.DeviceStore()
	if dev == nil {
		if h.NeedsSetup() {
			return nil, nil // fresh install: device.db is not written before the wizard completes
		}
		return nil, errs.New(errs.CodeUnavailable, "device store is not initialized")
	}
	libs, err := dev.ListLibraries(ctx)
	if err != nil {
		return nil, errs.Wrap(errs.CodeUnavailable, "list bound libraries", err)
	}
	return libs, nil
}

// DefaultRegistry returns the operation registry of the default library (or first opened schema registry).
func (h *Host) DefaultRegistry() *op.Registry {
	h.mu.Lock()
	def := h.defaultLib
	schemaReg := h.schemaReg
	h.mu.Unlock()
	if def != nil && def.Reg != nil {
		return def.Reg
	}
	return schemaReg
}

// DeviceStore returns the Host's shared device.db store.
func (h *Host) DeviceStore() *device.Store {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.devStore
}

func (h *Host) refreshSchedSnapLocked() {
	scheds := make([]*sched.Scheduler, 0, len(h.byID))
	for _, lib := range h.byID {
		if lib != nil && lib.Container != nil && lib.Container.Sched != nil {
			scheds = append(scheds, lib.Container.Sched)
		}
	}
	h.schedSnap.Store(&scheds)
}

// InFlightCount sums currently executing River job attempts across all open
// libraries using a lock-free scheduler snapshot.
func (h *Host) InFlightCount() int {
	if h == nil {
		return 0
	}
	snap := h.schedSnap.Load()
	if snap == nil {
		return 0
	}
	total := 0
	for _, s := range *snap {
		total += s.InFlightCount()
	}
	return total
}

// BusyCount sums running and queued (available/pending/running) River jobs
// across all open libraries using a lock-free scheduler snapshot.
func (h *Host) BusyCount(ctx context.Context) int {
	if h == nil {
		return 0
	}
	snap := h.schedSnap.Load()
	if snap == nil {
		return 0
	}
	total := 0
	for _, s := range *snap {
		total += s.ActiveOrQueuedCount(ctx)
	}
	return total
}

// CloseAll stops schedulers, runtimes, containers, and device.db across all open libraries.
func (h *Host) CloseAll() {
	h.CloseAllContext(context.Background())
}

// CloseAllContext stops schedulers, runtimes, containers, and device.db across
// all open libraries while respecting ctx's deadline (capped at 5 seconds).
func (h *Host) CloseAllContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	// One shared deadline and parallel teardown keep total shutdown within the
	// app's budget regardless of how many libraries are open.
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	h.mu.Lock()
	h.closed = true
	inflight := make([]*openCall, 0, len(h.opening))
	for _, call := range h.opening {
		call.cancel() // an upgrade rolls back and runs again on the next start
		inflight = append(inflight, call)
	}
	h.mu.Unlock()

	for _, call := range inflight {
		select {
		case <-call.done:
		case <-stopCtx.Done():
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	var empty []*sched.Scheduler
	h.schedSnap.Store(&empty)
	var wg sync.WaitGroup
	for k, lib := range h.byID {
		if lib != nil {
			wg.Add(1)
			go func(lib *Library) {
				defer wg.Done()
				if lib.Scheduler != nil {
					_ = lib.Scheduler.Stop(stopCtx)
				}
				if lib.Runtime != nil {
					_ = lib.Runtime.Stop(stopCtx)
				}
				if lib.Container != nil {
					_ = lib.Container.Close(stopCtx)
				} else if lib.DB != nil {
					_ = lib.DB.Close()
				}
			}(lib)
		}
		delete(h.byID, k)
	}
	wg.Wait()
	h.defaultLib = nil
	if h.devStore != nil {
		_ = h.devStore.Close()
		h.devStore = nil
	}
}

type hostLibraryMover struct {
	h     *Host
	libID string
	inner ops.LibraryMover
}

func (m hostLibraryMover) ChangeLibraryDir(ctx context.Context, newDir string, moveFiles bool) error {
	if err := m.inner.ChangeLibraryDir(ctx, newDir, moveFiles); err != nil {
		return err
	}
	resolved := strings.TrimSpace(newDir)
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	m.h.updateLibraryDir(m.libID, resolved)
	return nil
}

func (h *Host) updateLibraryDir(id, dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if lib, ok := h.byID[id]; ok && lib != nil {
		lib.LibDir = dir
	}
	if h.defaultLib != nil && h.defaultLib.ID == id {
		h.defaultLib.LibDir = dir
	}
}

func (h *Host) libraryDirFor(ctx context.Context, lib *Library) string {
	if lib == nil {
		return ""
	}
	if lib.Container != nil {
		if d, err := lib.Container.LibraryDir(ctx); err == nil && strings.TrimSpace(d) != "" {
			return d
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return lib.LibDir
}

// IsLibraryRemoteAllowed reports whether selector permits remote access
// (i.e. is uniquely bound in device.db and not in offline network mode, M-R-13).
func (h *Host) IsLibraryRemoteAllowed(ctx context.Context, librarySel string) error {
	sel := strings.TrimSpace(librarySel)
	if sel == "" {
		return errs.New(errs.CodePolicyDenied, "library binding is required for remote access")
	}
	b, err := h.LookupBinding(ctx, sel)
	if err != nil {
		if coded, ok := errs.As(err); ok && coded.Code == errs.CodeNotFound {
			return errs.New(errs.CodeNotFound, "library not found")
		}
		return err
	}
	if b.NetworkMode == device.NetworkOffline {
		return errs.New(errs.CodePolicyDenied, "library is in offline mode")
	}
	return nil
}

// SyncRemoteBindings cancels any active remote contexts on offline libraries
// via cancelLibrary and returns the active online bindings, preferred default
// online library ID (for OAuth/session flows), and whether any library is online.
func (h *Host) SyncRemoteBindings(ctx context.Context, cancelLibrary func(string)) (online []device.LibraryBinding, defaultOnlineID string, anyOnline bool) {
	h.mu.Lock()
	dev := h.devStore
	h.mu.Unlock()
	if dev == nil {
		return nil, "", false
	}
	libs, err := dev.ListLibraries(ctx)
	if err != nil {
		return nil, "", false
	}
	for _, b := range libs {
		if b.NetworkMode == device.NetworkOffline {
			if cancelLibrary != nil {
				cancelLibrary(b.ID)
			}
			continue
		}
		online = append(online, b)
		if b.Name == "default" {
			defaultOnlineID = b.ID
		}
	}
	if defaultOnlineID == "" && len(online) == 1 {
		defaultOnlineID = online[0].ID
	}
	return online, defaultOnlineID, len(online) > 0
}

// BuildModelDownloadClient builds a fail-closed consent-enforcing HTTP client
// for explicit CLI model downloads.
func BuildModelDownloadClient(ctx context.Context, cfgPathArg, dataDirArg, libraryIDArg, appVersion string) (context.Context, *http.Client, error) {
	return wire.BuildModelDownloadClient(ctx, cfgPathArg, dataDirArg, libraryIDArg, appVersion)
}

package wire

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/pdfannot"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	// KeyTargetEmbeddingModel stores the model ID currently being built in the
	// background during an embedding model switch (spec.md §9.4).
	KeyTargetEmbeddingModel = "embedding_target_model_id"

	// KeyServingEmbeddingConfig stores non-secret endpoint metadata for the
	// currently active serving model so it can be restored across restarts.
	KeyServingEmbeddingConfig = "embedding_serving_config"

	defaultIdlePDFiumTimeout = 10 * time.Second
)

// JobsProgressEvent is emitted via the "jobs.progress" mygo event when a job
// transitions state or the queue pauses/resumes.
type JobsProgressEvent struct {
	Type      string         `json:"type"`
	Job       *model.Job     `json:"job,omitempty"`
	Stats     model.JobStats `json:"stats"`
	Message   string         `json:"message,omitempty"`
	Timestamp int64          `json:"timestamp"`
	// Subjects names what the event is about ("river:<id>", "paper:<id>",
	// "queue") so the bus can keep progress of private work off remote streams.
	Subjects []string `json:"-"`
}

// ServicesStatusEvent is emitted via the "services.status" mygo event when an
// external service changes status.
type ServicesStatusEvent struct {
	Changed  *model.ServiceStatusInfo  `json:"changed,omitempty"`
	Services []model.ServiceStatusInfo `json:"services"`
}

// EventCallbacks receives domain and pipeline events from Container without
// importing mygo in internal/wire.
type EventCallbacks struct {
	OnPapersChanged  func(ids []string)
	OnJobsProgress   func(ev JobsProgressEvent)
	OnServicesStatus func(ev ServicesStatusEvent)
}

// ContainerOptions configures Open.
type ContainerOptions struct {
	DataDir       string
	LibraryDir    string
	AppVersion    string
	Config        *config.Manager
	ConfigPath    string
	Device        *device.Store
	Quota         *device.QuotaTracker
	LibraryID     string
	Secrets       *secret.Store
	Events        *event.Bus
	Callbacks     EventCallbacks
	IdlePDFium    *scrape.IdlePDFium
	Logger        *slog.Logger
	HTTPTransport http.RoundTripper
	// MinerUCloudJobTimeout shortens the MinerU cloud job deadline in tests (0 = default).
	MinerUCloudJobTimeout time.Duration
	ReadOnlyOnly          bool                      // true for non-executing read-only containers
	GraphProviders        map[string]graph.Provider // optional override for citation graph expansion providers in tests
}

// Container holds the wired domain services and coordinates dynamic
// reconfiguration when config.toml or device.db state changes.
type Container struct {
	DB            *store.DB
	Config        *config.Manager
	Device        *device.Store
	Quota         *device.QuotaTracker
	LibraryID     string
	Secrets       *secret.Store
	Events        *event.Bus
	Privacy       *privacy.Manager
	Library       *library.Store
	Sched         *sched.Scheduler
	Extract       *extract.Service
	Subscriptions *subscription.Store
	Graph         *graph.Service
	ServiceMgr    *parse.ServiceManager
	IdlePDFium    *scrape.IdlePDFium
	RenderPDFium  *scrape.IdlePDFium
	PDFFetcher    *scrape.PDFFetcher

	bodyReadDB *sql.DB

	pdfAnnotMu sync.Mutex
	pdfAnnot   *pdfannot.Engine

	// ScrapersOverride optionally replaces scrape.NewDefaultScrapers in tests.
	ScrapersOverride func(scrape.AllSourcesConfig) []scrape.Scraper
	// DiscoverBaseURLOverride optionally rewrites discover source URLs in tests.
	DiscoverBaseURLOverride func(*discover.AllSourcesConfig)
	// AlphaXivResourceURL optionally replaces the alphaXiv MCP endpoint (tests, self-hosting).
	AlphaXivResourceURL string

	ownsConfig         bool
	ownsDevice         bool
	ownsQuota          bool
	dataDirOverride    string
	appVersion         string
	libraryDirOverride string
	loggerVal          *slog.Logger
	callbacks          EventCallbacks
	httpTransport      http.RoundTripper
	mineruCloudTimeout time.Duration
	readOnly           bool

	maintCancel context.CancelFunc // background stored-creator repair (creators_maintenance.go)
	maintDone   chan struct{}

	discoverMu      sync.Mutex
	discoverSvc     *discover.Service
	discoverCfgHash string

	alphaxivOnce sync.Once
	alphaxivAuth *alphaXivAuth

	retractionMu sync.Mutex
	retraction   *retraction.Checker
	retractionFP string

	scrapersMu      sync.Mutex
	scrapers        []scrape.Scraper
	scrapersCfgHash string

	// reconfigMu serialises reconfiguration (services, embedder, library
	// directory, model switch). Lock order: reconfigMu, then embedState.mu.
	reconfigMu sync.Mutex
	// embedState holds the embedder/reranker/searcher state guarded by its mu
	// (see embed_state.go); its fields are promoted, so c.mu, c.embedder, etc.
	// keep working unchanged.
	embedState
	backupState backupCoordinator
	syncState   syncEngineState

	unsubCommitHook           func()
	modelDl                   *modelDownloadManager
	testBeforeSearcherRebuild func(context.Context) error
}

type backupCoordinator struct {
	mu             sync.Mutex
	leases         []io.Closer
	fallbackActive int
}

// TryBeginBackup acquires a cross-process shared backup lock so trash purge
// and physical file deletion are paused during backup (spec.md §13.2).
func (c *Container) TryBeginBackup() error {
	c.backupState.mu.Lock()
	defer c.backupState.mu.Unlock()
	if c.DB != nil {
		lease, err := c.DB.AcquireBackupLock()
		if err != nil {
			return err
		}
		c.backupState.leases = append(c.backupState.leases, lease)
		return nil
	}
	c.backupState.fallbackActive++
	return nil
}

// EndBackup releases one active backup lock/reference.
func (c *Container) EndBackup() {
	var lease io.Closer
	c.backupState.mu.Lock()
	if n := len(c.backupState.leases); n > 0 {
		lease = c.backupState.leases[n-1]
		c.backupState.leases = c.backupState.leases[:n-1]
	} else if c.backupState.fallbackActive > 0 {
		c.backupState.fallbackActive--
	}
	c.backupState.mu.Unlock()
	if lease != nil {
		_ = lease.Close()
	}
}

// IsBackupActive reports whether at least one backup lock is currently held.
func (c *Container) IsBackupActive() bool {
	c.backupState.mu.Lock()
	active := len(c.backupState.leases) > 0 || c.backupState.fallbackActive > 0
	c.backupState.mu.Unlock()
	if active {
		return true
	}
	return c.DB != nil && c.DB.IsBackupActive()
}

// Open wires all domain services into a Container, the single composition
// entry point shared by the resident host (desktop and headless serve) and
// tests. When db is non-nil it is an already-open library store and, if Open
// fails, is left open for the caller to close. When db is nil Open opens the
// library store under opts.DataDir (falling back to the configured data
// directory) and closes it again on failure. On success Container.Close
// closes the store in both cases.
func Open(ctx context.Context, db *store.DB, opts ContainerOptions) (*Container, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		dataDir := strings.TrimSpace(opts.DataDir)
		if dataDir == "" {
			var err error
			dataDir, err = config.DataDir()
			if err != nil {
				return nil, fmt.Errorf("wire: resolve dataDir: %w", err)
			}
		}
		opened, err := store.Open(ctx, dataDir, store.Options{AppVersion: opts.AppVersion})
		if err != nil {
			return nil, fmt.Errorf("wire: open store: %w", err)
		}
		c, err := openWithDB(ctx, opened, opts)
		if err != nil {
			_ = opened.Close()
			return nil, err
		}
		return c, nil
	}
	return openWithDB(ctx, db, opts)
}

// openWithDB wires all domain services around an already-open *store.DB.
func openWithDB(ctx context.Context, db *store.DB, opts ContainerOptions) (*Container, error) {
	if db == nil {
		return nil, errors.New("wire: nil store.DB")
	}
	if db.Writer() == nil {
		opts.ReadOnlyOnly = true
	}
	if ctx == nil {
		ctx = context.Background()
	}

	bus := opts.Events
	if bus == nil {
		bus = event.NewBus(event.Options{})
	}

	cfgMgr := opts.Config
	ownsConfig := false
	if cfgMgr == nil {
		cfgPath := strings.TrimSpace(opts.ConfigPath)
		if cfgPath == "" {
			if dd := strings.TrimSpace(db.DataDir()); dd != "" {
				cfgPath = filepath.Join(dd, "config.toml")
			}
		}
		var err error
		cfgMgr, err = config.Open(config.Options{
			ConfigPath: cfgPath,
			Validator:  actions.ValidateConfig,
			EventBus:   bus,
		})
		if err != nil {
			return nil, fmt.Errorf("wire: open config: %w", err)
		}
		ownsConfig = true
	}
	cleanupOwned := func() {
		if ownsConfig && cfgMgr != nil {
			_ = cfgMgr.Close()
		}
	}

	var libOverride string
	if rawLib := strings.TrimSpace(opts.LibraryDir); rawLib != "" {
		absLib, err := filepath.Abs(rawLib)
		if err != nil {
			cleanupOwned()
			return nil, fmt.Errorf("wire: resolve libraryDir %q: %w", rawLib, err)
		}
		libOverride = absLib
	}

	devStore := opts.Device
	ownsDevice := false
	if devStore == nil && strings.TrimSpace(db.DataDir()) != "" {
		var err error
		devStore, err = device.Open(ctx, db.DataDir(), device.Options{AppVersion: opts.AppVersion})
		if err != nil {
			cleanupOwned()
			return nil, fmt.Errorf("wire: open device store: %w", err)
		}
		ownsDevice = true
	}
	cleanupAllOwned := func() {
		if ownsDevice && devStore != nil {
			_ = devStore.Close()
		}
		cleanupOwned()
	}

	libraryID := strings.TrimSpace(opts.LibraryID)
	if devStore != nil {
		resolvedID, err := ensureDeviceLibraryBinding(ctx, devStore, db, libraryID, libOverride)
		if err != nil {
			cleanupAllOwned()
			return nil, fmt.Errorf("wire: bind library in device.db: %w", err)
		}
		libraryID = resolvedID
	}

	secStore := opts.Secrets
	if secStore == nil {
		secStore = secret.NewStore(secret.NewMemoryBackend())
	}

	policy, policyRev, err := BuildPrivacyPolicySnapshot(ctx, cfgMgr, devStore, libraryID)
	if err != nil {
		cleanupAllOwned()
		return nil, err
	}
	privMgr := privacy.NewDynamicManager(policy, policyRev, &configPolicySource{
		cfgMgr:    cfgMgr,
		devStore:  devStore,
		libraryID: libraryID,
	})

	var containerRef atomic.Pointer[Container]
	baseNotifier := libraryNotifierFunc(func(ids []string) {
		if opts.Callbacks.OnPapersChanged != nil {
			opts.Callbacks.OnPapersChanged(ids)
		}
	})
	libNotifier := libraryNotifierFunc(func(ids []string) {
		if cRef := containerRef.Load(); cRef != nil {
			cRef.notifyLibraryPapersChanged(ids)
			return
		}
		baseNotifier.PapersChanged(ids)
	})

	libStore, err := library.New(db, library.WithNotifier(libNotifier))
	if err != nil {
		return nil, fmt.Errorf("wire: init library: %w", err)
	}
	extractSvc, err := extract.NewService(db, extract.ServiceConfig{
		ContextWithPaper: func(c context.Context, paperID string, isPrivate bool) context.Context {
			return privacy.WithRequestMeta(c, privacy.RequestMeta{
				Kind:    privacy.KindLLM,
				PaperID: paperID,
				Private: isPrivate,
				Source:  "extract",
			})
		},
	})
	if err != nil {
		return nil, fmt.Errorf("wire: init extract service: %w", err)
	}
	if !opts.ReadOnlyOnly {
		if err := extractSvc.EnsureBuiltinSchemas(ctx); err != nil {
			return nil, fmt.Errorf("wire: seed builtin extraction schemas: %w", err)
		}
		// One-shot startup backfill for papers with existing annotations after
		// 0002_paper_index.sql (consumes settings['index.annotations_fts_backfill_v2']).
		if _, bfErr := libStore.BackfillAnnotatedPapersFTS(ctx); bfErr != nil && opts.Logger != nil {
			opts.Logger.Warn("wire: annotations FTS backfill failed", "error", bfErr)
		}
	}

	parseWorkers := max(1, runtime.NumCPU()/4)
	if cfgMgr != nil {
		if configured := cfgMgr.Snapshot().Config.Runtime.ParseConcurrency; configured > 0 {
			parseWorkers = configured
		}
	}
	idlePDFium := opts.IdlePDFium
	ownsIdlePDFium := false
	if idlePDFium == nil {
		idlePDFium = scrape.NewIdlePDFiumWithOptions(defaultIdlePDFiumTimeout, pdftext.WithMaxWorkers(parseWorkers))
		ownsIdlePDFium = true
	}
	renderPDFium := scrape.NewIdlePDFiumWithOptions(defaultIdlePDFiumTimeout, pdftext.WithMaxWorkers(1))

	bodyReadDB, bodyErr := db.OpenReadPool(ctx, db.AdaptiveBodyCacheKiB(), 2)
	if bodyErr != nil && opts.Logger != nil {
		opts.Logger.Warn("wire: dedicated body FTS reader pool unavailable; falling back to primary reader", "error", bodyErr)
	}

	// Minor 9: ensure owned startup resources (bodyReadDB, PDFium pools, config/device/quota)
	// are closed on any error return before openWithDB succeeds.
	openOK := false
	defer func() {
		if openOK {
			return
		}
		if bodyReadDB != nil {
			_ = bodyReadDB.Close()
		}
		if renderPDFium != nil {
			_ = renderPDFium.Close()
		}
		if ownsIdlePDFium && idlePDFium != nil {
			_ = idlePDFium.Close()
		}
		cleanupAllOwned()
	}()

	svcMgr := parse.NewServiceManager(parse.ServiceManagerOptions{
		MinerUCloudToken: func(c context.Context) (string, error) {
			return secStore.Get(c, secret.SlotMinerUAPIToken)
		},
		PaddleOCRCloudToken: func(c context.Context) (string, error) {
			return secStore.Get(c, secret.SlotPaddleOCRAPIToken)
		},
		Authorizer: &PrivacyEndpointAuthorizer{Privacy: privMgr},
		HTTPClient: privacy.WrapClient(&http.Client{
			Timeout:   5 * time.Second,
			Transport: opts.HTTPTransport,
		}, privMgr),
		PrepareProbeContext: func(c context.Context, svc parse.ServiceKind) context.Context {
			return privacy.WithRequestMeta(c, privacy.RequestMeta{
				Kind:   privacy.KindParse,
				Source: string(svc),
			})
		},
	})

	vecIdx := vindex.NewFlat(0)
	pdfFetcher := scrape.NewPDFFetcher(scrape.FetcherConfig{
		Privacy: privMgr,
		HTTPClient: &http.Client{
			Transport: opts.HTTPTransport,
		},
	})

	quotaTracker := opts.Quota
	ownsQuota := false
	if quotaTracker == nil && devStore != nil {
		qt, qerr := device.NewQuotaTracker(ctx, devStore)
		if qerr != nil {
			cleanupAllOwned()
			return nil, fmt.Errorf("wire: init quota tracker: %w", qerr)
		}
		quotaTracker = qt
		ownsQuota = true
	}

	c := &Container{
		DB:                 db,
		Config:             cfgMgr,
		Device:             devStore,
		Quota:              quotaTracker,
		LibraryID:          libraryID,
		Secrets:            secStore,
		Events:             bus,
		Privacy:            privMgr,
		Library:            libStore,
		Extract:            extractSvc,
		ServiceMgr:         svcMgr,
		IdlePDFium:         idlePDFium,
		RenderPDFium:       renderPDFium,
		PDFFetcher:         pdfFetcher,
		bodyReadDB:         bodyReadDB,
		ownsConfig:         ownsConfig,
		ownsDevice:         ownsDevice,
		ownsQuota:          ownsQuota,
		dataDirOverride:    strings.TrimSpace(opts.DataDir),
		appVersion:         opts.AppVersion,
		libraryDirOverride: libOverride,
		loggerVal:          opts.Logger,
		callbacks:          opts.Callbacks,
		httpTransport:      opts.HTTPTransport,
		mineruCloudTimeout: opts.MinerUCloudJobTimeout,
		readOnly:           opts.ReadOnlyOnly,
		embedState:         embedState{vecIndex: vecIdx},
	}
	c.modelDl = newModelDownloadManager(c)
	containerRef.Store(c)
	if bus != nil {
		// Mark events about private items so the remote stream can drop them (M-R-09).
		bus.SetPrivacyClassifier(c.classifyEventPrivacy)
	}

	if err := c.initSyncStartup(ctx, opts.ReadOnlyOnly); err != nil {
		return nil, err
	}

	initSched := true
	if opts.ReadOnlyOnly {
		var hasRiverTable int
		if err := db.Reader().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'river_job')`).Scan(&hasRiverTable); err == nil && hasRiverTable == 0 {
			initSched = false
		}
	}
	if initSched {
		s, err := c.initScheduler(ctx, opts.ReadOnlyOnly)
		if err != nil {
			return nil, fmt.Errorf("wire: init sched: %w", err)
		}
		c.Sched = s
	}

	if !opts.ReadOnlyOnly {
		// One-shot startup import of current non-builtin external DocJSONs
		// captured by 0002_paper_index.sql before dropping parsed_docs (MF-4).
		if resolvedLibDir, lErr := c.LibraryDir(ctx); lErr == nil && resolvedLibDir != "" {
			if _, _, impErr := ImportLegacyExternalParses(ctx, db, resolvedLibDir, opts.Logger); impErr != nil && opts.Logger != nil {
				opts.Logger.Warn("wire: legacy external parses import failed", "error", impErr)
			}
		}
		svcMgr.OnStatusChange(func(prev, curr parse.ServiceStatus) {
			if c.callbacks.OnServicesStatus != nil {
				changed := toModelServiceStatus(curr)
				all := c.ServiceStatuses()
				c.callbacks.OnServicesStatus(ServicesStatusEvent{
					Changed:  &changed,
					Services: all,
				})
			}
			if !prev.Available && curr.Available && c.Sched != nil {
				switch curr.Service {
				case parse.ServiceGROBID:
					_, _ = c.Sched.RequeueSkippedByKind(context.Background(), model.JobParseGROBID)
				case parse.ServiceDocling, parse.ServiceMinerU, parse.ServicePaddleOCR:
					_, _ = c.Sched.RequeueSkippedByKind(context.Background(), model.JobParseLayout)
				}
			}
		})
	}

	// Configure parser services, embedder, LLM, reranker, and initial Searcher (best-effort on unavailable services).
	_ = c.configureParserServices(ctx)
	_ = c.configureEmbedder(ctx)
	_ = c.configureLLM(ctx)
	_ = c.configureReranker(ctx)
	if err := c.rebuildSearcher(ctx); err != nil {
		return nil, fmt.Errorf("wire: init searcher: %w", err)
	}

	subHTTP := &http.Client{Timeout: 20 * time.Second}
	if opts.HTTPTransport != nil {
		subHTTP.Transport = opts.HTTPTransport
	}
	subStore, err := subscription.New(db, subscription.Options{
		HTTPClient:   subHTTP,
		OutboundGate: &privacySubscriptionGate{c: c, privacy: privMgr},
		QueryRunner:  &containerSubscriptionQueryRunner{c: c},
	})
	if err != nil {
		return nil, fmt.Errorf("wire: init subscriptions: %w", err)
	}
	c.Subscriptions = subStore
	c.Graph = c.initGraph(opts)

	if !opts.ReadOnlyOnly {
		c.startCreatorNormalization(libStore)
	}
	openOK = true
	return c, nil
}

// VerifyLibraryBinding refuses to open a library whose database carries a
// different UUID than its device.db binding (spec §20.3, M-C-13). A mismatch is
// a conflict (CLI exit 5). A database without a UUID is a schema mismatch. A
// binding registered without any UUID adopts the database's, which is the only
// case in which the binding is written; it never overwrites an existing UUID.
func VerifyLibraryBinding(ctx context.Context, dev *device.Store, db *store.DB, b device.LibraryBinding) error {
	if db == nil || db.Reader() == nil {
		return nil
	}
	dbUUID, err := db.LibraryUUID(ctx)
	if err != nil {
		if errors.Is(err, store.ErrSchemaMismatch) {
			return errs.Wrap(errs.CodeSchemaMismatch, err.Error(), err)
		}
		return errs.Wrap(errs.CodeUnavailable, "read library uuid", err)
	}
	if strings.TrimSpace(b.LibraryUUID) == "" && dev != nil {
		if _, aerr := dev.AdoptLibraryUUID(ctx, b.ID, dbUUID); aerr != nil {
			return errs.Wrap(errs.CodeUnavailable, "record library uuid in device.db", aerr)
		}
		return nil
	}
	if err := db.CheckLibraryUUID(ctx, b.LibraryUUID); err != nil {
		return errs.Wrap(errs.CodeConflict, fmt.Sprintf("library %q: %v; the database file does not belong to this library binding", b.Name, err), err)
	}
	return nil
}

func sameCanonicalDBPath(boundPath, canonTarget string) bool {
	if canonTarget == "" || strings.TrimSpace(boundPath) == "" {
		return false
	}
	resolved, err := device.ResolveCanonicalPath(boundPath)
	if err != nil {
		resolved = filepath.Clean(boundPath)
	}
	return filepath.Clean(resolved) == filepath.Clean(canonTarget)
}

func ensureDeviceLibraryBinding(ctx context.Context, devStore *device.Store, db *store.DB, requestedID, overrideAttDir string) (string, error) {
	if devStore == nil {
		return requestedID, nil
	}
	if requestedID != "" {
		b, err := devStore.GetLibrary(ctx, requestedID)
		if err == nil {
			if verr := VerifyLibraryBinding(ctx, devStore, db, b); verr != nil {
				return "", verr
			}
			return b.ID, nil
		}
		if !errors.Is(err, device.ErrNotFound) {
			return "", fmt.Errorf("lookup requested library %q: %w", requestedID, err)
		}
	}

	dbPath := ""
	if db != nil {
		dbPath = strings.TrimSpace(db.DBPath())
		if dbPath == "" && strings.TrimSpace(db.DataDir()) != "" {
			dbPath = filepath.Join(db.DataDir(), "armari.db")
		}
	}
	canonDB := ""
	if dbPath != "" {
		resolved, err := device.ResolveCanonicalPath(dbPath)
		if err != nil {
			return "", fmt.Errorf("resolve library db path %q: %w", dbPath, err)
		}
		canonDB = resolved
	}

	libs, err := devStore.ListLibraries(ctx)
	if err != nil {
		return "", fmt.Errorf("list device libraries: %w", err)
	}
	hasDefaultName := false
	for _, b := range libs {
		if b.Name == "default" {
			hasDefaultName = true
		}
		if canonDB != "" && sameCanonicalDBPath(b.DBPath, canonDB) {
			if verr := VerifyLibraryBinding(ctx, devStore, db, b); verr != nil {
				return "", verr
			}
			return b.ID, nil
		}
	}
	if canonDB == "" && requestedID == "" {
		for _, b := range libs {
			if b.Name == "default" {
				if verr := VerifyLibraryBinding(ctx, devStore, db, b); verr != nil {
					return "", verr
				}
				return b.ID, nil
			}
		}
	}

	// Registered name: the first library is "default"; later ones are
	// "library-<uuid8>" unless the caller named them.
	// The binding adopts the UUID the library database carries (restored
	// copies keep theirs); only a database-less binding mints a new one.
	var libUUID string
	if db != nil && db.Reader() != nil {
		dbUUID, uerr := db.LibraryUUID(ctx)
		if uerr != nil {
			if errors.Is(uerr, store.ErrSchemaMismatch) {
				return "", errs.Wrap(errs.CodeSchemaMismatch, uerr.Error(), uerr)
			}
			return "", uerr
		}
		libUUID = dbUUID
	} else {
		u, uerr := uuid.NewV7()
		if uerr != nil {
			return "", fmt.Errorf("generate library uuid: %w", uerr)
		}
		libUUID = u.String()
	}
	name := requestedID
	if name == "" {
		if !hasDefaultName {
			name = "default"
		} else {
			name = "library-" + libUUID[:8]
		}
	}

	attDir := strings.TrimSpace(overrideAttDir)
	if attDir == "" {
		// A restored library carries the attachment directory chosen at
		// restore time; the first open binds it so the copied files are the
		// ones this device uses.
		attDir = restoredLibraryDir(ctx, db)
	}
	if attDir == "" {
		// ARMARI_LIBRARY_DIR and the platform default seed the default
		// library only (spec M-C-13/14); every other library gets its own
		// directory next to its database so libraries never share files.
		if name == "default" {
			if envDir, ok := config.EnvLibraryDirOverride(); ok {
				attDir = envDir
			} else if d, err := config.DefaultLibraryDir(); err == nil {
				attDir = d
			}
		}
		if attDir == "" && db != nil && db.DataDir() != "" {
			attDir = filepath.Join(db.DataDir(), "library")
		}
	}
	if dbPath == "" || attDir == "" {
		return "", nil
	}

	b, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          name,
		LibraryUUID:   libUUID,
		DBPath:        dbPath,
		AttachmentDir: attDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		if errors.Is(err, device.ErrAlreadyExists) && canonDB != "" {
			if latest, lerr := devStore.ListLibraries(ctx); lerr == nil {
				for _, cur := range latest {
					if sameCanonicalDBPath(cur.DBPath, canonDB) {
						return cur.ID, nil
					}
				}
			}
		}
		return "", err
	}
	return b.ID, nil
}

// restoredLibraryDir returns settings.library_dir from db, or "" when unset,
// unreadable, not absolute, or an existing non-directory. A path that does not
// exist right now is kept and logged: it is most likely an unmounted or renamed
// volume, and binding the restored path lets attachments reappear once it is
// back (until then they show as missing) instead of silently rebinding the
// library to the platform default. Restore and `library create` write it; an
// unbound library consumes it once when its device binding is created.
func restoredLibraryDir(ctx context.Context, db *store.DB) string {
	if db == nil || db.Reader() == nil {
		return ""
	}
	var raw string
	if err := db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'library_dir'`).Scan(&raw); err != nil {
		return ""
	}
	var dir string
	if json.Unmarshal([]byte(raw), &dir) != nil {
		return ""
	}
	dir = strings.TrimSpace(dir)
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	fi, err := os.Stat(dir)
	if err == nil && !fi.IsDir() {
		return ""
	}
	if err != nil {
		slog.Warn("restored library directory is not available; keeping it, attachments will show as missing until it is back",
			"dir", dir, "error", err)
	}
	return dir
}

func (c *Container) isClosed() bool {
	if c == nil {
		return true
	}
	return c.embedState.isClosed()
}

// notifyLibraryPapersChanged handles library mutation notifications before
// forwarding changed paper IDs to UI callbacks (isolated for B6).
func (c *Container) notifyLibraryPapersChanged(ids []string) {
	if c == nil {
		return
	}
	// Offload reverse reference rematching onto the background rematch_refs job
	// instead of synchronously scanning/writing inside interactive mutations (A-15/E-08).
	if len(ids) > 0 && c.Sched != nil {
		if _, err := pipeline.EnqueueRematchRefs(context.Background(), c.Sched, "library_changed"); err != nil {
			c.logger().Debug("wire: enqueue rematch_refs failed", "error", err)
		}
	}
	if c.callbacks.OnPapersChanged != nil {
		c.callbacks.OnPapersChanged(ids)
	}
}

// Notifier returns a library.Notifier forwarding to Container's PapersChanged callback.
func (c *Container) Notifier() library.Notifier {
	return libraryNotifierFunc(func(ids []string) {
		if c.callbacks.OnPapersChanged != nil {
			c.callbacks.OnPapersChanged(ids)
		}
	})
}

// SearcherInstance returns the current Searcher under read lock.
func (c *Container) SearcherInstance() *search.Searcher {
	return c.embedState.searcherInstance()
}

func (c *Container) logger() *slog.Logger {
	if c != nil && c.loggerVal != nil {
		return c.loggerVal
	}
	return slog.Default()
}

// ServiceStatuses returns the current snapshot of external parser service statuses.
func (c *Container) ServiceStatuses() []model.ServiceStatusInfo {
	raw := c.ServiceMgr.Statuses()
	out := make([]model.ServiceStatusInfo, 0, len(raw))
	for _, st := range raw {
		out = append(out, toModelServiceStatus(st))
	}
	return out
}

// ReconfigureNetwork reloads the privacy policy from Settings, updates
// Privacy, and re-queues any skipped network/service jobs when permitted.
func (c *Container) ReconfigureNetwork(ctx context.Context) error {
	p, rev, err := BuildPrivacyPolicySnapshot(ctx, c.Config, c.Device, c.LibraryID)
	if err != nil {
		c.Privacy.FailClosed(err)
		return err
	}
	c.Privacy.SetPolicyWithRevision(p, rev)

	if c.Sched != nil && !c.readOnly {
		if p.Mode != privacy.ModeOffline {
			if p.IsKindEnabled(privacy.KindScrapeIdentifier) || p.IsKindEnabled(privacy.KindScrapeTitle) {
				_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobScrape)
				_, _ = c.Sched.RequeueSkippedByKind(ctx, pipeline.KindPreprintRecheck)
				_, _ = c.Sched.RequeueSkippedByKind(ctx, pipeline.KindRetractionCheck)
			}
			if p.IsKindEnabled(privacy.KindScrapeTitle) {
				_, _ = c.Sched.RequeueSkippedByKind(ctx, pipeline.KindSubscriptionRefresh)
			}
			if p.IsKindEnabled(privacy.KindFetchPDF) {
				_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobFetchPDF)
			}
		}
		if p.IsKindEnabled(privacy.KindParse) {
			_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobParseGROBID)
			_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobParseLayout)
		}
		if p.Mode != privacy.ModeOffline && (p.IsKindEnabled(privacy.KindEmbed) || p.IsKindEnabled(privacy.KindModelDownload)) {
			if p.IsKindEnabled(privacy.KindModelDownload) || p.IsKindEnabled(privacy.KindEmbed) {
				_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobEmbed)
			}
			c.mu.RLock()
			specPtr := c.embedSpec
			prio := c.backgroundEmbedPriority()
			if c.targetModelID != "" {
				prio = sched.PriorityLow
			}
			c.mu.RUnlock()
			if specPtr != nil {
				_ = c.enqueueMissingEmbedJobs(ctx, *specPtr, prio)
			}
		} else if p.IsKindEnabled(privacy.KindEmbed) {
			c.mu.RLock()
			specPtr := c.embedSpec
			prio := c.backgroundEmbedPriority()
			if c.targetModelID != "" {
				prio = sched.PriorityLow
			}
			c.mu.RUnlock()
			// Remote loopback (e.g. local Ollama) may still run in offline mode if not disabled.
			if specPtr != nil && specPtr.Provider != "builtin" {
				_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobEmbed)
				_ = c.enqueueMissingEmbedJobs(ctx, *specPtr, prio)
			}
		}
		if p.IsKindEnabled(privacy.KindLLM) {
			_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobExtract)
		}
	}
	return nil
}

// ReconfigureServices reloads parser services, embedding, LLM, and reranker providers.
// One unapproved or misconfigured service never aborts configuration of sibling
// services or leaves stale Searcher pointers behind (spec.md §13.3).
func (c *Container) ReconfigureServices(ctx context.Context) error {
	var reconfigErrs []error
	if err := c.ReconfigureNetwork(ctx); err != nil {
		reconfigErrs = append(reconfigErrs, err)
	}
	if err := c.configureParserServices(ctx); err != nil {
		reconfigErrs = append(reconfigErrs, err)
	}

	c.reconfigMu.Lock()
	if c.isClosed() {
		c.reconfigMu.Unlock()
		return errors.Join(reconfigErrs...)
	}
	retiredEmbs, err := c.configureEmbedderLocked(ctx)
	if err != nil {
		reconfigErrs = append(reconfigErrs, err)
	}
	if err := c.configureLLM(ctx); err != nil {
		reconfigErrs = append(reconfigErrs, err)
	}
	retiredRR, err := c.configureRerankerLocked(ctx)
	if err != nil {
		reconfigErrs = append(reconfigErrs, err)
	}
	if err := c.rebuildSearcher(ctx); err != nil {
		reconfigErrs = append(reconfigErrs, err)
	}
	c.mu.RLock()
	keepEmb, keepServ, keepRR := c.embedder, c.servingEmbedder, c.reranker
	hasEmbedder := c.embedder != nil
	specPtr := c.embedSpec
	prio := c.backgroundEmbedPriority()
	if c.targetModelID != "" {
		prio = sched.PriorityLow
	}
	hasLLM := c.llmClient != nil
	closedNow := c.closed
	c.mu.RUnlock()
	c.reconfigMu.Unlock()

	embedlife.CloseRetired(keepEmb, keepServ, retiredEmbs...)
	embedlife.CloseRetired(keepRR, nil, retiredRR)

	if !closedNow && c.Sched != nil && !c.readOnly {
		if hasEmbedder && specPtr != nil {
			canEnqueue := true
			if specPtr.Provider == "builtin" {
				if _, lErr := modelstore.CheckPreparedLocal(c.resolveModelsVaultRoot(), specPtr.Name, false); lErr != nil {
					canEnqueue = false
				}
			}
			if canEnqueue {
				_ = c.enqueueMissingEmbedJobs(ctx, *specPtr, prio)
			}
		}
		if hasLLM {
			_, _ = c.Sched.RequeueSkippedByKind(ctx, model.JobExtract)
		}
	}
	if !closedNow {
		c.ServiceMgr.ProbeAll(ctx)
		if c.Events != nil {
			c.Events.Publish(event.DomainJob)
		}
	}
	return errors.Join(reconfigErrs...)
}

// Close releases background pools and database locks.
func (c *Container) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.stopCreatorNormalization()
	if c.ServiceMgr != nil {
		c.ServiceMgr.Stop()
	}
	if c.unsubCommitHook != nil {
		c.unsubCommitHook()
		c.unsubCommitHook = nil
	}
	if c.Sched != nil {
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = c.Sched.Stop(stopCtx)
		cancel()
	}
	if c.IdlePDFium != nil {
		_ = c.IdlePDFium.Close()
	}
	if c.RenderPDFium != nil {
		_ = c.RenderPDFium.Close()
	}
	c.closePDFAnnotEngine()
	if c.modelDl != nil {
		c.modelDl.Close()
	}
	var errs []error
	if drainErr := c.closeEmbeddingResources(ctx); drainErr != nil {
		errs = append(errs, drainErr)
	}
	c.backupState.mu.Lock()
	leakedLeases := append([]io.Closer(nil), c.backupState.leases...)
	c.backupState.leases = nil
	c.backupState.fallbackActive = 0
	c.backupState.mu.Unlock()
	for _, l := range leakedLeases {
		_ = l.Close()
	}
	if c.ownsQuota && c.Quota != nil {
		if err := c.Quota.Stop(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if c.ownsDevice && c.Device != nil {
		if err := c.Device.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.ownsConfig && c.Config != nil {
		if err := c.Config.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	c.mu.Lock()
	bodyDB := c.bodyReadDB
	c.bodyReadDB = nil
	c.mu.Unlock()
	if bodyDB != nil {
		if err := bodyDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.DB != nil {
		if err := c.DB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Container) isOutboundApproved(ctx context.Context, purpose, rawURL string) bool {
	if c == nil || c.Device == nil || c.LibraryID == "" || strings.TrimSpace(rawURL) == "" {
		return false
	}
	ok, err := c.Device.IsOutboundApproved(ctx, c.LibraryID, purpose, rawURL)
	return err == nil && ok
}

func (c *Container) configureParserServices(ctx context.Context) error {
	if c.Config == nil {
		return nil
	}
	svc := c.Config.Snapshot().Config.Services

	configs := []struct {
		kind  parse.ServiceKind
		cfg   config.ParserServiceSettings
		cloud bool
		model string
	}{
		{parse.ServiceGROBID, svc.GROBID, false, ""},
		{parse.ServiceDocling, svc.Docling, false, ""},
		{parse.ServiceMinerU, config.ParserServiceSettings{Enabled: svc.MinerU.Enabled, URL: svc.MinerU.URL}, svc.MinerU.IsCloud(), svc.MinerU.CloudModel},
		{parse.ServicePaddleOCR, config.ParserServiceSettings{Enabled: svc.PaddleOCR.Enabled, URL: svc.PaddleOCR.URL}, svc.PaddleOCR.IsCloud(), svc.PaddleOCR.CloudModel},
	}
	for _, item := range configs {
		u := strings.TrimSpace(item.cfg.URL)
		enabled := item.cfg.Enabled && u != ""
		mode := ""
		if item.cloud {
			// The cloud has a fixed address; its origin is what the user approves.
			u, mode, enabled = parse.CloudURL(item.kind), parse.ServiceModeCloud, item.cfg.Enabled
		} else if u == "" {
			u = parse.DefaultServiceURL(item.kind)
		}
		confirmed := c.isOutboundApproved(ctx, device.PurposeParse, u)
		_ = c.ServiceMgr.Configure(ctx, parse.ServiceConfig{
			Service:   item.kind,
			URL:       u,
			Enabled:   enabled,
			Confirmed: confirmed,
			Mode:      mode,
			Model:     item.model,
			PaddleOCR: paddleOptions(item.kind, svc.PaddleOCR),
		})
	}
	return nil
}

// paddleOptions returns the PaddleOCR request options of settings for the
// paddleocr service and the zero value for every other service.
func paddleOptions(kind parse.ServiceKind, p config.PaddleOCRServiceSettings) parse.PaddleOCROptions {
	if kind != parse.ServicePaddleOCR {
		return parse.PaddleOCROptions{}
	}
	var labels []string
	for _, l := range p.MarkdownIgnoreLabels {
		if t := strings.TrimSpace(l); t != "" {
			labels = append(labels, t)
		}
	}
	return parse.PaddleOCROptions{
		ChartRecognition:     p.ChartRecognition,
		RestructurePages:     p.RestructurePages,
		MarkdownIgnoreLabels: labels,
	}
}

type libraryNotifierFunc func(ids []string)

func (f libraryNotifierFunc) PapersChanged(ids []string) {
	if f != nil {
		f(ids)
	}
}

func toModelServiceStatus(st parse.ServiceStatus) model.ServiceStatusInfo {
	return model.ServiceStatusInfo{
		Service:      string(st.Service),
		URL:          st.URL,
		Loopback:     st.Loopback,
		Confirmed:    st.Confirmed,
		Enabled:      st.Enabled,
		Mode:         st.Mode,
		Available:    st.Available,
		Version:      st.Version,
		Error:        st.Error,
		CheckedAt:    st.CheckedAt,
		Capabilities: st.Capabilities,
		Generation:   st.Generation,
	}
}

package wire

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
)

// OpsDepsOptions supplies optional transport- or host-specific hooks when
// wiring a Container into an ops.Deps bundle.
type OpsDepsOptions struct {
	AppVersion          string
	AppSourceURL        string
	AppNotices          string
	Headless            bool
	Shell               ops.HostShell
	Clipboard           ops.ClipboardReader
	Locale              ops.LocaleBackend
	AllowedImportDirs   []string
	MCPCLIPath          string
	MCPConfigGen        func(opts ops.MCPClientGenOptions) []ops.MCPClientSnippetDTO
	Discover            ops.DiscoverBackend
	Scrapers            []scrape.Scraper
	OutboundGate        ops.SiteOutboundGate
	HTTPClient          *http.Client
	RemoteDownloader    func(ctx context.Context, attachmentID string) error
	ShortWait           time.Duration
	AuthAllowWriteScope bool
	AuthAllowOnline     bool
	OnTokenRevoked      func(tokenID string)
	OnFamilyRevoked     func(familyID string)
	OnPasskeyRevoked    func(passkeyID string)
	EnableRemoteSync    bool
}

// HasLLM reports whether an LLM client is currently configured.
func (c *Container) HasLLM() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmClient != nil
}

// HasEmbedder reports whether an active or serving embedder is configured.
func (c *Container) HasEmbedder() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.embedder != nil || c.servingEmbedder != nil
}

// BuildOpsDeps constructs a complete ops.Deps wiring all 26 operation groups
// against this Container and optional transport/host callbacks.
func (c *Container) BuildOpsDeps(ctx context.Context, opts OpsDepsOptions) (ops.Deps, error) {
	if c == nil || c.DB == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container is not initialized")
	}
	if c.Config == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container config manager is not initialized")
	}
	if c.Secrets == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container secret store is not initialized")
	}
	if c.Library == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container library store is not initialized")
	}
	if c.Extract == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container extract service is not initialized")
	}
	if c.Subscriptions == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container subscription store is not initialized")
	}
	if c.ServiceMgr == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container service manager is not initialized")
	}
	if !c.readOnly && c.Sched == nil {
		return ops.Deps{}, errs.New(errs.CodeUnavailable, "container scheduler is not initialized")
	}
	libDirFn := func(callCtx context.Context) string {
		if callCtx == nil {
			callCtx = context.Background()
		}
		dir, err := c.LibraryDir(callCtx)
		if err != nil {
			return ""
		}
		return dir
	}
	libNameFn := func(callCtx context.Context, libID string) string {
		if c.Device == nil {
			return ""
		}
		target := strings.TrimSpace(libID)
		if target == "" {
			target = c.LibraryID
		}
		if target == "" {
			return ""
		}
		if callCtx == nil {
			callCtx = context.Background()
		}
		if lb, err := c.Device.GetLibrary(callCtx, target); err == nil && strings.TrimSpace(lb.Name) != "" {
			return lb.Name
		}
		return target
	}
	dataDir := c.DB.DataDir()
	// Generated MCP client config must point at the device root (where
	// device.db and the library bindings live), not at a named library's own
	// database directory under <root>/libraries/<name>.
	deviceRoot := dataDir
	if c.Device != nil {
		if dd := strings.TrimSpace(c.Device.DataDir()); dd != "" {
			deviceRoot = dd
		}
	}

	var receipts op.ReceiptStore
	if c.DB.Writer() != nil {
		receipts = op.NewSQLiteReceiptStore(c.DB)
	}

	var jobBackend ops.JobBackend
	var syncPool ops.SyncPoolController
	if c.Sched != nil {
		jobBackend = &ops.SchedJobBackend{Sched: c.Sched, Lane: c.jobLane}
		syncPool = c.SyncPoolController()
	}

	var deleteVectors func([]int64)
	if c.vecIndex != nil {
		deleteVectors = c.vecIndex.DeleteBatch
	}

	var libLookup ops.LibraryBindingLookup
	if c.Device != nil {
		libLookup = c.Device
	}

	common := ops.CommonDeps{
		DB:             c.DB,
		DataDir:        dataDir,
		LibraryDirFn:   libDirFn,
		BoundLibraryID: c.LibraryID,
		LibraryLookup:  libLookup,
		Queue:          c.OpsJobEnqueuer(),
		Events:         c.Events,
		Privacy:        c.Privacy,
		Receipts:       receipts,
		DeleteVectors:  deleteVectors,
	}

	discoverBackend := opts.Discover
	if discoverBackend == nil {
		discoverBackend = c.NewDiscoverBackend()
	}

	scrapersFn := func(callCtx context.Context) []scrape.Scraper {
		if opts.Scrapers != nil {
			return opts.Scrapers
		}
		return c.buildScrapers(callCtx)
	}

	outboundGate := opts.OutboundGate
	if outboundGate == nil {
		outboundGate = &DeviceSiteOutboundGate{
			Privacy:   c.Privacy,
			Device:    c.Device,
			LibraryID: c.LibraryID,
		}
	}

	var bibStore ops.CollectionBibStore
	if c.Device != nil {
		bibStore = c.Device
	}

	var sitePool *sched.ProviderPool
	if c.Sched != nil {
		sitePool = c.Sched.Pool()
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Transport: c.httpTransport,
			Timeout:   20 * time.Second,
		}
	}

	if opts.EnableRemoteSync {
		c.SetRemoteSyncEnabled(true)
	}
	remoteSyncEnabledFn := c.RemoteSyncEnabled

	remoteDownloader := opts.RemoteDownloader
	if remoteDownloader == nil && !c.readOnly {
		remoteDownloader = func(dlCtx context.Context, attachmentID string) error {
			if !remoteSyncEnabledFn() {
				return errs.New(errs.CodePolicyDenied, "remote_sync feature is disabled")
			}
			return c.DownloadRemoteAttachment(dlCtx, attachmentID)
		}
	}

	mcpConfigGen := opts.MCPConfigGen
	if mcpConfigGen == nil {
		mcpConfigGen = ops.GenerateMCPClientSnippets
	}

	var authDevice ops.AuthDeviceStore
	if c.Device != nil {
		authDevice = c.Device
	}

	syncCommon := common
	syncCommon.Privacy = syncOpPrivacy{c: c, next: c.Privacy}

	return ops.Deps{
		Common: common,
		App: ops.AppDeps{
			Version:      opts.AppVersion,
			SourceURL:    opts.AppSourceURL,
			Notices:      opts.AppNotices,
			DataDir:      dataDir,
			LibraryDirFn: libDirFn,
			Config:       c.Config,
			HasLLMFn:     c.HasLLM,
			HasEmbedFn:   c.HasEmbedder,
			HasQueue:     c.Sched != nil,
			Headless:     opts.Headless,
			RemoteSyncFn: remoteSyncEnabledFn,
		},
		Annotations: ops.AnnotationDeps{
			CommonDeps:        common,
			AllowedImportDirs: opts.AllowedImportDirs,
			PDFAnnotFn:        c.PDFAnnotEngine,
		},
		Attachments: ops.AttachmentDeps{
			CommonDeps:        common,
			Papers:            c.Library,
			Shell:             opts.Shell,
			RemoteDownloader:  remoteDownloader,
			AllowedImportDirs: opts.AllowedImportDirs,
			FilenameTemplate: func(callCtx context.Context) string {
				tpl, _ := LibraryFilenameTemplate(callCtx, c.DB)
				return tpl
			},
			LayoutParser: c.layoutParserForOps,
		},
		Auth: ops.AuthDeps{
			Device:           authDevice,
			DB:               c.DB,
			Receipts:         receipts,
			AllowWriteScope:  opts.AuthAllowWriteScope,
			AllowOnline:      opts.AuthAllowOnline,
			OnTokenRevoked:   opts.OnTokenRevoked,
			OnFamilyRevoked:  opts.OnFamilyRevoked,
			OnPasskeyRevoked: opts.OnPasskeyRevoked,
		},
		Cite: ops.CiteDeps{
			CommonDeps:        common,
			Settings:          wireCiteTemplateStore{c: c},
			Styles:            cite.NewUserStyles(filepath.Join(deviceRoot, "styles")),
			AllowedImportDirs: opts.AllowedImportDirs,
		},
		Collections: ops.CollectionDeps{
			CommonDeps: common,
			BibStore:   bibStore,
		},
		Discover: ops.DiscoverDeps{
			Discover: discoverBackend,
			DB:       c.DB,
			Cache:    ops.NewDiscoverCache(ops.DefaultDiscoverCacheMaxBytes, ops.DefaultDiscoverCacheTTL),
			AlphaXiv: c.NewAlphaXivAuth(),
			Shell:    opts.Shell,
		},
		Extract: ops.ExtractDeps{
			Extract:   c.Extract,
			Jobs:      jobBackend,
			DB:        c.DB,
			Receipts:  receipts,
			Config:    c.Config,
			Bus:       c.Events,
			ShortWait: opts.ShortWait,
		},
		Graph: ops.GraphDeps{
			CommonDeps: common,
			Graph:      c.Graph,
			Jobs:       jobBackend,
			Bus:        c.Events,
			ShortWait:  opts.ShortWait,
		},
		Imports: ops.ImportDeps{
			CommonDeps:        common,
			Papers:            c.Library,
			Jobs:              jobBackend,
			Bus:               c.Events,
			ShortWait:         opts.ShortWait,
			Clipboard:         opts.Clipboard,
			AllowedImportDirs: opts.AllowedImportDirs,
			FilenameTemplate: func(callCtx context.Context) string {
				tpl, _ := LibraryFilenameTemplate(callCtx, c.DB)
				return tpl
			},
		},
		Jobs: ops.JobDeps{
			Jobs:      jobBackend,
			DB:        c.DB,
			Receipts:  receipts,
			Bus:       c.Events,
			ShortWait: opts.ShortWait,
		},
		Library: ops.LibraryDeps{
			CommonDeps: common,
			Mover:      c,
		},
		Locale: ops.LocaleDeps{
			Config:   c.Config,
			Locale:   opts.Locale,
			DB:       c.DB,
			Receipts: receipts,
			Bus:      c.Events,
		},
		Metadata: ops.MetadataDeps{
			CommonDeps: common,
			Papers:     c.Library,
			Scrapers:   scrapersFn,
		},
		Models: ops.ModelDeps{
			CommonDeps: common,
			Models:     c,
			LLMTester:  c,
		},
		Notes: ops.NoteDeps{
			CommonDeps: common,
			Papers:     c.Library,
		},
		Paper: ops.PaperDeps{
			CommonDeps: common,
			Papers:     c.Library,
		},
		Privacy: ops.PrivacyDeps{
			Config:   c.Config,
			Device:   c.Device,
			DB:       c.DB,
			Receipts: receipts,
			Bus:      c.Events,
		},
		References: ops.ReferenceDeps{CommonDeps: common},
		Scrape: ops.ScrapeDeps{
			CommonDeps:   common,
			ScrapersFn:   scrapersFn,
			SiteRegistry: NewSiteRegistry(c.Privacy, sitePool, httpClient),
			Papers:       c.Library,
			OutboundGate: outboundGate,
			HTTPClient:   httpClient,
			Shell:        opts.Shell,
			Jobs:         jobBackend,
			ShortWait:    opts.ShortWait,
		},
		Search: ops.SearchDeps{
			Searcher:      wireDynamicSearcher{c: c},
			PageRenderer:  c.RenderPDFium,
			DB:            c.DB,
			LibraryDirFn:  libDirFn,
			IndexBuilding: c.embeddingIndexBuilding,
		},
		Secrets: ops.SecretDeps{
			Secrets:   c.Secrets,
			DB:        c.DB,
			Receipts:  receipts,
			Bus:       c.Events,
			OnChanged: c.onSecretChanged,
		},
		Settings: ops.SettingDeps{
			Config:        c.Config,
			DB:            c.DB,
			Receipts:      receipts,
			Prober:        wireServiceProber{c: c},
			Secrets:       c.Secrets.Service(),
			Bus:           c.Events,
			LibraryDirFn:  libDirFn,
			LibraryNameFn: libNameFn,
			DataDir:       deviceRoot,
			MCPCLIPath:    opts.MCPCLIPath,
			MCPConfigGen:  mcpConfigGen,
		},
		Skill:        ops.SkillDeps{CommonDeps: common},
		SmartFilters: ops.SmartFilterDeps{CommonDeps: common},
		Subscription: ops.SubscriptionDeps{
			Subscriptions: c.Subscriptions,
			Jobs:          jobBackend,
			PaperAdder:    c.NewFeedPaperAdder(),
			DB:            c.DB,
			Receipts:      receipts,
			Bus:           c.Events,
			ShortWait:     opts.ShortWait,
		},
		Sync: ops.SyncDeps{
			CommonDeps: syncCommon,
			GetEngine: func(callCtx context.Context) (ops.SyncBackend, error) {
				if callCtx == nil {
					callCtx = context.Background()
				}
				return c.SyncEngine(callCtx)
			},
			Jobs:           jobBackend,
			Approvals:      c.Device,
			LibraryID:      c.LibraryID,
			Pool:           syncPool,
			ShortWait:      opts.ShortWait,
			ProbeTools:     gitremote.ProbeTools,
			FeatureEnabled: remoteSyncEnabledFn,
		},
		Tags: ops.TagDeps{CommonDeps: common},
	}, nil
}

// RegisterOps builds all operation dependencies for c and registers every
// operation handler on reg.
func (c *Container) RegisterOps(ctx context.Context, reg *op.Registry, opts OpsDepsOptions) error {
	if reg == nil {
		return errs.New(errs.CodeInvalidArgument, "registry is required")
	}
	deps, err := c.BuildOpsDeps(ctx, opts)
	if err != nil {
		return err
	}
	return ops.RegisterAll(reg, deps)
}

type wireCiteTemplateStore struct {
	c *Container
}

func (s wireCiteTemplateStore) CitekeyTemplate(ctx context.Context) (string, error) {
	return LibraryCitekeyTemplate(ctx, s.c.DB)
}

func (s wireCiteTemplateStore) SetCitekeyTemplate(ctx context.Context, tmpl string) error {
	if s.c == nil || s.c.DB == nil || s.c.DB.Writer() == nil {
		return errs.New(errs.CodeUnavailable, "library database is not writable")
	}
	return dbSettingSet(ctx, s.c.DB.Writer(), libKeyCitekeyTemplate, strings.TrimSpace(tmpl))
}

type wireDynamicSearcher struct {
	c *Container
}

func (s wireDynamicSearcher) SearchPapers(ctx context.Context, req search.PaperSearchRequest) (*search.PaperSearchResult, error) {
	inst := s.c.SearcherInstance()
	if inst == nil {
		return nil, errs.New(errs.CodeUnavailable, "searcher is not initialized")
	}
	return inst.SearchPapers(ctx, req)
}

func (s wireDynamicSearcher) FindRelated(ctx context.Context, req search.RelatedRequest) (*search.RelatedResult, error) {
	inst := s.c.SearcherInstance()
	if inst == nil {
		return nil, errs.New(errs.CodeUnavailable, "searcher is not initialized")
	}
	return inst.FindRelated(ctx, req)
}

func (s wireDynamicSearcher) Outline(ctx context.Context, req search.OutlineRequest) (*search.OutlineResult, error) {
	inst := s.c.SearcherInstance()
	if inst == nil {
		return nil, errs.New(errs.CodeUnavailable, "searcher is not initialized")
	}
	return inst.Outline(ctx, req)
}

func (s wireDynamicSearcher) GetContent(ctx context.Context, req search.ContentRequest) (*search.ContentResult, error) {
	inst := s.c.SearcherInstance()
	if inst == nil {
		return nil, errs.New(errs.CodeUnavailable, "searcher is not initialized")
	}
	return inst.GetContent(ctx, req)
}

func (s wireDynamicSearcher) Grep(ctx context.Context, req search.GrepRequest) (*search.GrepResult, error) {
	inst := s.c.SearcherInstance()
	if inst == nil {
		return nil, errs.New(errs.CodeUnavailable, "searcher is not initialized")
	}
	return inst.Grep(ctx, req)
}

type wireServiceProber struct {
	c *Container
}

func (p wireServiceProber) ProbeServices(ctx context.Context) ([]model.ServiceStatusInfo, error) {
	if p.c == nil || p.c.ServiceMgr == nil {
		return nil, errs.New(errs.CodeUnavailable, "service manager is not initialized")
	}
	return p.c.ProbeAllServices(ctx), nil
}

// syncOpPrivacy is the privacy checker of the sync operations. It names an
// offline or no_upstream library mode (and the fix) before the generic policy
// check, which would answer "request category is disabled" while no sync
// remote is approved yet, the same order as checkSyncAllowed on the job path.
type syncOpPrivacy struct {
	c    *Container
	next ops.PrivacyChecker
}

// Check implements ops.PrivacyChecker.
func (p syncOpPrivacy) Check(meta privacy.RequestMeta, target *url.URL) error {
	if meta.Kind == privacy.KindSync && target != nil {
		if err := p.c.checkSyncNetworkMode(context.Background(), target); err != nil {
			return err
		}
	}
	return p.next.Check(meta, target)
}

// layoutParserForOps resolves the external layout parser attachment.parse would use and applies
// the same privacy gate the parse.layout job applies before a PDF leaves the machine.
func (c *Container) layoutParserForOps(ctx context.Context, paperPrivate bool) (ops.LayoutParserInfo, error) {
	kind, st, ok := c.pipelineDeps().LayoutService()
	if !ok {
		return ops.LayoutParserInfo{}, errs.New(errs.CodeUnavailable, "no layout parser (MinerU, PaddleOCR or Docling) is enabled and reachable")
	}
	if err := c.ServiceMgr.CheckSendAllowed(ctx, kind, paperPrivate); err != nil {
		return ops.LayoutParserInfo{}, errs.Wrap(errs.CodePolicyDenied, fmt.Sprintf("sending this PDF to %s is not approved: %v", kind, err), err)
	}
	return ops.LayoutParserInfo{Service: string(kind), Remote: !st.Loopback || st.Mode == parse.ServiceModeCloud}, nil
}

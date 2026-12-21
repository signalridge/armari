package serve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/logging"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/httpapi"
	"github.com/signalridge/armari/internal/transport/httpapi/webui"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/oauth"
)

type remoteListenerKey struct {
	addr            string
	publicURL       string
	sourceURL       string
	tlsCert         string
	tlsKey          string
	trustedProxies  string
	webUIEnabled    bool
	allowDCR        bool
	defaultOnlineID string
}

// Run executes the headless resident daemon host, loopback HTTP/MCP listener,
// and remote TLS/OAuth listener reconciliation until ctx is canceled.
func Run(ctx context.Context, contractReg *op.Registry, global *cli.GlobalFlags, opts Options) error {
	// Resolve data directory and runtime directory independently (M-H-05):
	// explicit --runtime-dir never shadows configured data location.
	dataDir := cli.ResolveDataDir(global)
	if dataDir == "" {
		return errs.Wrap(errs.CodeInternal, "resolve data dir", errors.New("empty data directory"))
	}
	rtDir := cli.ResolveRuntimeDir(global, dataDir)

	libDir := ""
	if global != nil {
		libDir = strings.TrimSpace(global.LibraryDir)
	}
	// No platform default here: only an explicit --library-dir overrides the
	// binding; an unbound library resolves its own directory when first bound.

	cfgFlag := ""
	if global != nil {
		cfgFlag = global.ConfigPath
	}
	cfgPath, explicitCfg, err := config.ResolveConfigPath(cfgFlag)
	if err != nil {
		return errs.Wrap(errs.CodeInvalidArgument, "resolve config path", err)
	}

	bus := event.NewBus(event.Options{})
	defaults := mcpserver.MCPToolDefaults(contractReg)
	cfgMgr, err := config.Open(config.Options{
		ConfigPath:      cfgPath,
		MustExist:       explicitCfg,
		Validator:       actions.ValidateConfig,
		MCPToolDefaults: defaults,
		EventBus:        bus,
	})
	if err != nil {
		return err
	}
	defer func() { _ = cfgMgr.Close() }()
	if werr := cfgMgr.StartWatch(ctx); werr != nil {
		// Allow read-only rootfs containers where no explicit config path exists
		// and the default ~/.config/armari parent directory cannot be created.
		if explicitCfg || cfgMgr.Snapshot().FileExists {
			return errs.Wrap(errs.CodeInternal, "start config watcher", werr)
		}
		fmt.Fprintf(os.Stderr, "armari: warning: config watcher disabled: %v\n", werr)
	}

	snap := cfgMgr.Snapshot()
	srvLogger, lerr := logging.New(logging.Options{
		Path:     filepath.Join(rtDir, "logs", "daemon.log"),
		Settings: snap.Config.Logging,
	})
	if lerr != nil {
		return errs.Wrap(errs.CodeInternal, "initialize daemon logger", lerr)
	}
	defer func() { _ = srvLogger.Close() }()
	// M-C-19: an invalid or newer config.toml never stops serve; report it on stderr
	// and in the log, and keep running on defaults / known fields.
	for _, n := range snap.Notices() {
		fmt.Fprintf(os.Stderr, "armari: config: %s\n", n.Message)
		srvLogger.Slog().Warn("config", "code", n.Code, "message", n.Message)
	}

	var ptOpts secret.PlaintextFileOptions
	if snap.Config.Secrets.Backend == string(secret.BackendPlaintextFile) && snap.Config.Secrets.FilePath != "" {
		ptOpts = secret.PlaintextFileOptions{
			Dir:      filepath.Dir(snap.Config.Secrets.FilePath),
			FileName: filepath.Base(snap.Config.Secrets.FilePath),
			OptIn:    true,
		}
	}
	secStore, secErr := secret.Open(secret.OpenOptions{
		Mode:          secret.ModeHeadless,
		Backend:       secret.BackendKind(snap.Config.Secrets.Backend),
		PlaintextFile: ptOpts,
	})
	if secErr != nil || secStore == nil {
		return errs.Wrap(errs.CodeUnavailable, "open headless secret store", secErr)
	}

	ver := opts.Version
	if ver == "" {
		ver = opts.AppVersion
	}
	if ver == "" {
		ver = "0.1.0"
	}
	exePath, _ := os.Executable()

	role := daemon.RoleServe
	if opts.Auto {
		role = daemon.RoleAuto
	}

	pinnedListenAddr := strings.TrimSpace(opts.HTTPListen)
	// liveToggles is the device-wide toggle map used by remote MCP, whose
	// permissions never come from the per-library local MCP policy.
	liveToggles := func() map[string]bool {
		return resident.MergeMCPToolToggles(defaults, cfgMgr.Snapshot().Config.MCP.Tools)
	}

	resolveRemoteAddr := func(s config.Snapshot) string {
		if !s.Capabilities.RemoteAllowed || !s.Config.Remote.Enabled {
			return ""
		}
		if addr := config.ResolveServeListen(opts.RemoteListen); addr != "" {
			return addr
		}
		return strings.TrimSpace(s.Config.Remote.Listen)
	}

	var (
		routerMu  sync.RWMutex
		libRouter *resident.Host

		httpMu           sync.Mutex
		httpSrv          HTTPListenerHandle
		httpAddr         string
		remoteSrv        *httpapi.Server
		remoteKey        remoteListenerKey
		remoteSkipLogged bool
	)
	getRouter := func() (*resident.Host, error) {
		routerMu.RLock()
		lr := libRouter
		routerMu.RUnlock()
		if lr == nil {
			return nil, errs.New(errs.CodeUnavailable, "daemon is starting")
		}
		return lr, nil
	}
	closeRouter := func(drainCtx context.Context) {
		routerMu.Lock()
		lr := libRouter
		libRouter = nil
		routerMu.Unlock()
		if lr != nil {
			lr.CloseAllContext(drainCtx)
		}
	}
	defer closeRouter(context.Background())

	webUIFS, _ := webui.FS()
	revHub := authn.NewRevocationHub()
	var ownerAuthRef atomic.Pointer[authn.OwnerAuthService]
	rateLimiter := authn.NewRateLimiter(authn.RateLimitConfig{})

	invokeResident := func(invCtx context.Context, caller op.Caller, libSelector, name string, input []byte) (op.InvokeResult, error) {
		lr, err := getRouter()
		if err != nil {
			return op.InvokeResult{}, err
		}
		target, err := lr.Resolve(invCtx, libSelector)
		if err != nil {
			return op.InvokeResult{}, err
		}
		if caller.IsRemote() {
			if rerr := lr.IsLibraryRemoteAllowed(invCtx, target.ID); rerr != nil {
				return op.InvokeResult{}, rerr
			}
		}
		caller.LibraryID = target.ID
		caller, err = resident.PrepareMCPCaller(invCtx, lr.DeviceStore(), target.Reg, caller, name, defaults, cfgMgr.Snapshot().Config.MCP.Tools)
		if err != nil {
			return op.InvokeResult{}, err
		}
		return target.Reg.Invoke(invCtx, caller, name, input)
	}

	// localMCPToggles answers tools/list for local MCP clients of libSelector
	// with the same per-library policy PrepareMCPCaller enforces on calls.
	localMCPToggles := func(tctx context.Context, libSelector string) (map[string]bool, error) {
		lr, err := getRouter()
		if err != nil {
			return nil, err
		}
		target, err := lr.Resolve(tctx, libSelector)
		if err != nil {
			return nil, err
		}
		return resident.MCPToolTogglesFor(tctx, lr.DeviceStore(), target.ID, defaults, cfgMgr.Snapshot().Config.MCP.Tools), nil
	}

	admitFn := func(srv *daemon.Server) func(context.Context) (context.Context, func(), bool) {
		return func(parent context.Context) (context.Context, func(), bool) {
			opCtx, done, ok := srv.TryAdmitRequest()
			if !ok {
				return parent, nil, false
			}
			if opCtx == nil {
				return parent, done, true
			}
			reqCtx, cancel := context.WithCancel(parent)
			stopWatch := context.AfterFunc(opCtx, cancel)
			return reqCtx, func() {
				stopWatch()
				cancel()
				done()
			}, true
		}
	}

	readyCheckFn := func(srv *daemon.Server) func(context.Context) error {
		return func(checkCtx context.Context) error {
			if srv.Draining() {
				return errs.New(errs.CodeUnavailable, "daemon is draining")
			}
			lr, err := getRouter()
			if err != nil {
				return err
			}
			return lr.Ready(checkCtx)
		}
	}

	stopListeners := func(drainCtx context.Context) error {
		httpMu.Lock()
		hs := httpSrv
		rs := remoteSrv
		httpSrv = nil
		httpAddr = ""
		remoteSrv = nil
		remoteKey = remoteListenerKey{}
		httpMu.Unlock()

		var errsOut []error
		if hs != nil {
			if err := hs.Close(drainCtx); err != nil {
				errsOut = append(errsOut, err)
			}
		}
		if rs != nil {
			if err := rs.Close(drainCtx); err != nil {
				errsOut = append(errsOut, err)
			}
		}
		return errors.Join(errsOut...)
	}

	reconcileHTTPListener := func(_ context.Context, srv *daemon.Server) error {
		desired := pinnedListenAddr
		if desired == "" {
			desired = resident.ListenAddrFromConfig(cfgMgr.Snapshot().Config)
		}

		httpMu.Lock()
		defer httpMu.Unlock()

		if desired == httpAddr && (desired == "" || httpSrv != nil) {
			return nil
		}
		if httpSrv != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = httpSrv.Close(closeCtx)
			cancel()
			httpSrv = nil
			httpAddr = ""
		}
		if desired == "" || srv == nil || srv.Draining() {
			return nil
		}
		lr, err := getRouter()
		if err != nil {
			return err
		}
		hs, herr := StartLoopbackHTTPListener(LoopbackHTTPConfig{
			Registry:     lr.DefaultRegistry(),
			Bus:          bus,
			Config:       cfgMgr,
			Secrets:      secStore,
			Addr:         desired,
			Version:      ver,
			LiveMCPTools: localMCPToggles,
			Invoke: func(mCtx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error) {
				return invokeResident(mCtx, caller, caller.LibraryID, name, raw)
			},
			PDFResolver:      lr,
			DownloadResolver: lr,
			ReadyCheck:       readyCheckFn(srv),
			Admit:            admitFn(srv),
			Logger:           srvLogger.Slog(),
		})
		if herr != nil {
			return herr
		}
		httpSrv = hs
		httpAddr = desired
		return nil
	}

	reconcileRemote := func(rctx context.Context, srv *daemon.Server) error {
		curSnap := cfgMgr.Snapshot()
		remoteCfg := curSnap.Config.Remote
		desired := resolveRemoteAddr(curSnap)

		lr, err := getRouter()
		if err != nil {
			return err
		}
		_, defaultOnlineID, anyOnline := lr.SyncRemoteBindings(rctx, revHub.CancelLibrary)
		shouldRun := desired != "" && srv != nil && !srv.Draining() && anyOnline

		sourceURL := curSnap.Config.EffectiveSourceURL()
		nextKey := remoteListenerKey{
			addr:            desired,
			publicURL:       strings.TrimSpace(remoteCfg.PublicURL),
			sourceURL:       sourceURL,
			tlsCert:         strings.TrimSpace(remoteCfg.TLSCert),
			tlsKey:          strings.TrimSpace(remoteCfg.TLSKey),
			trustedProxies:  strings.Join(remoteCfg.TrustedProxies, ","),
			webUIEnabled:    remoteCfg.WebUIEnabled,
			allowDCR:        remoteCfg.AllowDynamicRegistration,
			defaultOnlineID: defaultOnlineID,
		}

		httpMu.Lock()
		if !shouldRun {
			cur := remoteSrv
			remoteSrv = nil
			remoteKey = remoteListenerKey{}
			shouldLogSkip := desired != "" && srv != nil && !srv.Draining() && !anyOnline && !remoteSkipLogged
			if shouldLogSkip {
				remoteSkipLogged = true
			} else if desired == "" || srv == nil || srv.Draining() {
				remoteSkipLogged = false
			}
			httpMu.Unlock()
			if shouldLogSkip {
				srvLogger.Slog().Warn("remote listener skipped: all libraries are in offline network mode; set at least one library to a non-offline network mode to enable remote access", "listen", desired)
			}
			if cur != nil {
				closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				cerr := cur.Close(closeCtx)
				cancel()
				return cerr
			}
			return nil
		}
		if remoteSrv != nil && remoteKey == nextKey {
			httpMu.Unlock()
			return nil
		}
		prev := remoteSrv
		remoteSrv = nil
		remoteKey = remoteListenerKey{}
		httpMu.Unlock()

		if prev != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = prev.Close(closeCtx)
			cancel()
		}

		devStore := lr.DeviceStore()
		if devStore == nil {
			return errs.New(errs.CodeUnavailable, "device store is not initialized for remote auth")
		}
		trustedProxies, err := authn.ParseTrustedProxies(remoteCfg.TrustedProxies)
		if err != nil {
			return errs.Wrap(errs.CodeInvalidArgument, "parse remote.trusted_proxies", err)
		}
		for _, wide := range authn.WideTrustedProxies(trustedProxies) {
			slog.Warn("remote.trusted_proxies range is too wide to trust X-Forwarded-For from; it is only used for the listener peer check, and rate limits key on the proxy address", "prefix", wide.String())
		}
		tokenMgr, err := authn.NewTokenManager(authn.TokenManagerConfig{
			Device:      devStore,
			Policy:      authn.RemoteScopePolicy{},
			RateLimiter: rateLimiter,
			Revocations: revHub,
		})
		if err != nil {
			return err
		}
		ownerAuth, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{
			Device:      devStore,
			PublicURL:   remoteCfg.PublicURL,
			SourceURL:   sourceURL,
			RateLimiter: rateLimiter,
			Revocations: revHub,
			// X-Forwarded-For is believed only from these proxies when keying rate limits.
			TrustedProxies: trustedProxies,
		})
		if err != nil {
			return err
		}
		ownerAuthRef.Store(ownerAuth)
		oauthSrv, err := oauth.NewServer(oauth.Config{
			Tokens:           tokenMgr,
			OwnerAuth:        ownerAuth,
			PublicURL:        remoteCfg.PublicURL,
			SourceURL:        sourceURL,
			EnableDCR:        remoteCfg.AllowDynamicRegistration,
			DefaultLibraryID: defaultOnlineID,
			ResourceResolver: func(resCtx context.Context, rawRes string) (string, string, bool) {
				return oauth.ResolveOAuthResource(resCtx, lr, defaultOnlineID, remoteCfg.PublicURL, rawRes)
			},
		})
		if err != nil {
			return err
		}

		opInvoker := func(opCtx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error) {
			return invokeResident(opCtx, caller, caller.LibraryID, name, raw)
		}
		mcpSrv, merr := mcpserver.NewRegistryServer(lr.DefaultRegistry(), mcpserver.OpInvokerFunc(opInvoker), mcpserver.RegistryConfig{
			ServerVersion: ver,
			SourceURL:     sourceURL,
			Logger:        srvLogger.Slog(),
			ToolToggles:   func() map[string]bool { return liveToggles() },
		})
		if merr != nil {
			return merr
		}
		remoteMCP := mcpserver.NewRemoteRegistryHTTPHandler(mcpSrv, httpapi.CallerFromRequest, nil)

		rs, rerr := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
			Listen: authn.RemoteListenConfig{
				Addr:           desired,
				PublicURL:      remoteCfg.PublicURL,
				TLSCertFile:    remoteCfg.TLSCert,
				TLSKeyFile:     remoteCfg.TLSKey,
				TrustedProxies: trustedProxies,
			},
			API: httpapi.Config{
				Registry:         lr.DefaultRegistry(),
				OpInvoker:        opInvoker,
				Bus:              bus,
				Logger:           srvLogger.Slog(),
				MCPHandler:       remoteMCP,
				PDFResolver:      lr,
				DownloadResolver: lr,
				ReadyCheck:       readyCheckFn(srv),
				Admit:            admitFn(srv),
				Remote: &httpapi.RemoteConfig{
					LibraryID:      defaultOnlineID,
					MultiLibrary:   true,
					PublicURL:      remoteCfg.PublicURL,
					TrustedProxies: trustedProxies,
					Tokens:         tokenMgr,
					OwnerAuth:      ownerAuth,
					WebUIFS:        webUIFS,
					WebUIEnabled:   remoteCfg.WebUIEnabled,
					MCPToolToggles: func() map[string]bool { return liveToggles() },
					PublicMux: func(mux *http.ServeMux) {
						oauthSrv.RegisterRoutes(mux)
						mux.Handle("/auth/", ownerAuth.Handler())
					},
				},
				AuditRecorder: func(auditCtx context.Context, ev authn.AuditEvent) {
					authn.RecordAudit(auditCtx, devStore, ev)
				},
			},
		})
		if rerr != nil {
			return rerr
		}

		_, _, stillOnline := lr.SyncRemoteBindings(rctx, revHub.CancelLibrary)
		curSnapNow := cfgMgr.Snapshot()
		httpMu.Lock()
		if srv.Draining() || !stillOnline || resolveRemoteAddr(curSnapNow) != desired || remoteSrv != nil {
			httpMu.Unlock()
			_ = rs.Close(context.Background())
			return nil
		}
		remoteSrv = rs
		remoteKey = nextKey
		remoteSkipLogged = false
		httpMu.Unlock()
		rs.Start()
		return nil
	}

	watchCtx, cancelWatch := context.WithCancel(ctx)
	var watchWg sync.WaitGroup
	defer func() {
		cancelWatch()
		watchWg.Wait()
	}()

	return daemon.RunServe(ctx, daemon.ServerOptions{
		RuntimeDir:      rtDir,
		Version:         ver,
		Role:            role,
		IdleTimeout:     opts.IdleTimeout,
		DrainLinger:     opts.DrainLinger,
		StandbyInterval: opts.StandbyInterval,
		Logging:         snap.Config.Logging,
		SlogLogger:      srvLogger.Slog(),
		Logger:          srvLogger.StdLogger(slog.LevelInfo),
		BusyCount: func() int {
			lr, err := getRouter()
			if err != nil {
				return 0
			}
			return lr.BusyCount(context.Background())
		},
		ReadyCheck: func(rctx context.Context) error {
			lr, err := getRouter()
			if err != nil {
				return err
			}
			return lr.Ready(rctx)
		},
		ExternalStatus: func(rctx context.Context) map[string]any {
			lr, err := getRouter()
			if err != nil {
				return nil
			}
			return lr.ExternalStatus(rctx)
		},
		MCPTools: localMCPToggles,
		OnStarted: func(startCtx context.Context, srv *daemon.Server) error {
			// Open the library router and start background workers only AFTER
			// acquiring UDS ownership, so standby/stepped-down serve processes
			// never touch SQLite/device.db or run River jobs.
			lr, lerr := resident.NewHost(startCtx, dataDir, libDir, ver, resident.HostOptions{
				CfgMgr:          cfgMgr,
				SecStore:        secStore,
				Bus:             bus,
				MCPCLIPath:      exePath,
				MCPConfigGen:    mcpserver.GenerateClientSnippetDTOs,
				OnTokenRevoked:  revHub.CancelToken,
				OnFamilyRevoked: revHub.CancelFamily,
				OnPasskeyRevoked: func(passkeyID string) {
					revHub.CancelPasskey(passkeyID)
					// Revoking a passkey also revokes every OAuth grant in the store.
					revHub.CancelAllOAuth()
					if oa := ownerAuthRef.Load(); oa != nil {
						oa.ClearFreshAuth()
					}
				},
				OnLibraryOpened: srv.NotifyExternalChanged,
				OnLibraryDeleted: func(libID string) {
					revHub.CancelLibrary(libID)
					bus.Publish(event.DomainConfig)
				},
				AllowNetworkFS: opts.AllowNetworkFS,
				Headless:       true,
				StartRuntime:   true,
				AppNotices:     opts.AppNotices,
				Logger:         srvLogger.Slog(),
			})
			if lerr != nil {
				return lerr
			}
			routerMu.Lock()
			libRouter = lr
			routerMu.Unlock()
			srv.NotifyExternalChanged()

			if herr := reconcileHTTPListener(startCtx, srv); herr != nil {
				_ = stopListeners(context.Background())
				closeRouter(context.Background())
				return herr
			}
			if rerr := reconcileRemote(startCtx, srv); rerr != nil {
				_ = stopListeners(context.Background())
				closeRouter(context.Background())
				return rerr
			}

			sub := bus.Subscribe(32)
			watchWg.Add(1)
			go func() {
				defer watchWg.Done()
				defer sub.Close()
				for {
					select {
					case <-watchCtx.Done():
						return
					case env, ok := <-sub.C():
						if !ok {
							return
						}
						if env.Domain != event.DomainConfig {
							continue
						}
						if err := srvLogger.ApplySettings(cfgMgr.Snapshot().Config.Logging); err != nil {
							srvLogger.Slog().Warn("apply logging settings", "error", err)
						}
						if herr := reconcileHTTPListener(watchCtx, srv); herr != nil {
							srvLogger.Slog().Warn("reconcile HTTP listener", "error", herr)
						}
						if rerr := reconcileRemote(watchCtx, srv); rerr != nil {
							srvLogger.Slog().Warn("reconcile remote listener", "error", rerr)
						}
						srv.NotifyExternalChanged()
					}
				}
			}()
			return nil
		},
		OnBeginDrain: func() {
			httpMu.Lock()
			hs := httpSrv
			rs := remoteSrv
			httpMu.Unlock()
			if hs != nil {
				hs.CloseSSE()
			}
			if rs != nil {
				rs.CloseSSE()
			}
		},
		OnDrain: func(drainCtx context.Context) error {
			cancelWatch()
			watchWg.Wait()
			err := stopListeners(drainCtx)
			closeRouter(drainCtx)
			return err
		},
		Invoker: daemon.RichInvokerFunc(func(invCtx context.Context, dc daemon.Caller, name string, input []byte) (daemon.InvokeResponse, error) {
			lr, err := getRouter()
			if err != nil {
				return daemon.InvokeResponse{}, err
			}
			switch name {
			case "resident.backup":
				out, err := lr.HandleResidentBackup(invCtx, dc.LibraryID, input)
				return daemon.InvokeResponse{JSON: out}, err
			case "resident.restore":
				out, err := lr.HandleResidentRestore(invCtx, dc.LibraryID, input)
				return daemon.InvokeResponse{JSON: out}, err
			}
			caller := resident.DaemonCallerToOpCaller(dc, "")
			res, err := invokeResident(invCtx, caller, dc.LibraryID, name, input)
			if err != nil {
				return daemon.InvokeResponse{}, err
			}
			out := daemon.InvokeResponse{JSON: res.JSON}
			if res.Attachment != nil {
				out.AttachmentMIME = res.Attachment.MIME
				out.AttachmentData = res.Attachment.Data
			}
			return out, nil
		}),
	})
}

package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/logging"
)

const (
	defaultAutoIdleTimeout = 5 * time.Minute
	defaultDrainTimeout    = 7 * time.Second
	defaultDrainLinger     = 2 * time.Second
	defaultStandbyInterval = 15 * time.Second
	defaultFollowTick      = 30 * time.Second
	defaultIdleSettle      = 10 * time.Second
	defaultRestartSettle   = 150 * time.Millisecond
	defaultMaxOpBodyBytes  = 16 << 20 // 16 MiB
	envDrainTimeout        = "ARMARI_DRAIN"
)

// Caller describes the identity and transport context of an operation call.
type Caller struct {
	Transport string   `json:"transport,omitempty"`
	LibraryID string   `json:"libraryId,omitempty"`
	Subject   string   `json:"subject,omitempty"`
	ClientID  string   `json:"clientId,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
}

// Invoker executes a named operation on behalf of caller. R1a's operation
// registry implements this interface in R2.
type Invoker interface {
	Invoke(ctx context.Context, caller Caller, name string, input []byte) ([]byte, error)
}

// InvokeResponse holds the JSON metadata payload and optional out-of-band binary
// attachment returned by RichInvoker across the local daemon IPC boundary.
type InvokeResponse struct {
	JSON           []byte
	AttachmentMIME string
	AttachmentData []byte
}

// RichInvoker extends Invoker for operations that may return binary attachments
// alongside compact JSON metadata (such as paper.render PNG responses).
type RichInvoker interface {
	Invoker
	InvokeRich(ctx context.Context, caller Caller, name string, input []byte) (InvokeResponse, error)
}

// RichInvokerFunc adapts a function returning InvokeResponse to both Invoker and RichInvoker.
type RichInvokerFunc func(ctx context.Context, caller Caller, name string, input []byte) (InvokeResponse, error)

// Invoke calls f and returns its JSON payload.
func (f RichInvokerFunc) Invoke(ctx context.Context, caller Caller, name string, input []byte) ([]byte, error) {
	resp, err := f(ctx, caller, name, input)
	if err != nil {
		return nil, err
	}
	return resp.JSON, nil
}

// InvokeRich calls f(ctx, caller, name, input).
func (f RichInvokerFunc) InvokeRich(ctx context.Context, caller Caller, name string, input []byte) (InvokeResponse, error) {
	return f(ctx, caller, name, input)
}

const headerAttachmentMetaJSON = "X-Armari-Meta-Json"

// InvokerFunc is a function adapter implementing Invoker.
type InvokerFunc func(ctx context.Context, caller Caller, name string, input []byte) ([]byte, error)

// Invoke calls f(ctx, caller, name, input).
func (f InvokerFunc) Invoke(ctx context.Context, caller Caller, name string, input []byte) ([]byte, error) {
	return f(ctx, caller, name, input)
}

// HealthStatus is returned by GET /healthz.
type HealthStatus struct {
	Alive      bool   `json:"alive"`
	Status     string `json:"status"`
	PID        int    `json:"pid"`
	Version    string `json:"version"`
	Role       Role   `json:"role"`
	InstanceID string `json:"instanceId"`
	Started    string `json:"started"`
	Draining   bool   `json:"draining,omitempty"`
	Busy       int    `json:"busy"`
}

// ReadyStatus is returned by GET /readyz.
type ReadyStatus struct {
	Ready    bool           `json:"ready"`
	Draining bool           `json:"draining,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	External map[string]any `json:"external,omitempty"`
}

// RestartReply is returned by POST /admin/restart.
type RestartReply struct {
	State   string `json:"state"`
	Version string `json:"version"`
	Busy    int    `json:"busy"`
}

// StatusReport summarizes daemon runtime state for `armari daemon status` and
// GET /admin/status.
type StatusReport struct {
	Running     bool           `json:"running"`
	Ready       bool           `json:"ready"`
	Draining    bool           `json:"draining,omitempty"`
	Role        Role           `json:"role,omitempty"`
	PID         int            `json:"pid,omitempty"`
	Version     string         `json:"version,omitempty"`
	InstanceID  string         `json:"instanceId,omitempty"`
	Started     string         `json:"started,omitempty"`
	Socket      string         `json:"socket,omitempty"`
	Busy        int            `json:"busy"`
	RuntimeFile string         `json:"runtimeFile"`
	LogFile     string         `json:"logFile,omitempty"`
	External    map[string]any `json:"external,omitempty"`
}

// ServerOptions configures a resident daemon Server.
type ServerOptions struct {
	RuntimeDir              string
	LogPath                 string
	Version                 string
	Role                    Role
	SocketPath              string
	Invoker                 Invoker
	ReadyCheck              func(context.Context) error
	ExternalStatus          func(context.Context) map[string]any
	BusyCount               func() int
	OnDrain                 func(context.Context) error
	OnStarted               func(context.Context, *Server) error
	OnBeginDrain            func()
	MCPTools                func(ctx context.Context, library string) (map[string]bool, error)
	OnStandby               func(RuntimeInfo)
	OnRestart               func() error
	IdleTimeout             time.Duration // Auto-exit timeout for RoleAuto; <0 disables.
	DrainTimeout            time.Duration
	DrainLinger             time.Duration // Initial 503 linger before closing listener; <0 disables.
	StandbyInterval         time.Duration
	FollowBinary            bool // Enabled automatically for RoleServe unless DisableFollowBinary is set.
	DisableFollowBinary     bool
	ExecutablePath          string // Optional executable path override for FollowBinary (primarily for tests).
	FollowTick              time.Duration
	IdleSettle              time.Duration
	RestartSettle           time.Duration // Settle window after last activity before /admin/restart drains; <0 disables.
	ExternalRefreshInterval time.Duration // Optional fallback refresh interval for ExternalStatus; 0 = event-driven only.
	MaxBodyBytes            int64
	Logging                 config.LoggingSettings
	SlogLogger              *slog.Logger
	Logger                  *log.Logger
}

// Server hosts the resident daemon HTTP endpoint and manages its lifecycle.
type Server struct {
	opts       ServerOptions
	instanceID string
	started    string

	mu       sync.Mutex
	startedB bool
	stopped  bool
	bound    *boundTransport
	httpSrv  *http.Server
	info     RuntimeInfo

	// stateMu serializes draining transitions, operation admission, busy
	// accounting, idle tracking, and pending restart state.
	stateMu        sync.Mutex
	draining       bool
	inFlight       int64
	pendingRestart bool
	lastActivity   time.Time
	exeDue         time.Time

	extMu   sync.RWMutex
	extSnap map[string]any

	opCtx    context.Context
	opCancel context.CancelFunc
	opWg     sync.WaitGroup

	exePath string
	exeStat os.FileInfo

	ownedLogger *logging.Logger
	slog        *slog.Logger

	stopOnce      sync.Once
	restartOnce   sync.Once
	stopReqOnce   sync.Once
	drainHookOnce sync.Once
	stopErr       error

	stopCh       chan struct{}
	doneCh       chan struct{}
	restartCh    chan struct{}
	extRefreshCh chan struct{}
	monitorCh    chan struct{}
	wg           sync.WaitGroup
}

// NewServer creates a daemon Server configured with opts.
func NewServer(opts ServerOptions) (*Server, error) {
	if opts.Role == "" {
		opts.Role = RoleServe
	}
	if opts.RuntimeDir == "" {
		d, err := config.DataDir()
		if err != nil {
			return nil, fmt.Errorf("resolve runtime dir: %w", err)
		}
		opts.RuntimeDir = d
	}
	if opts.LogPath == "" {
		opts.LogPath = filepath.Join(opts.RuntimeDir, "logs", "daemon.log")
	}
	if opts.Role == RoleAuto && opts.IdleTimeout == 0 {
		opts.IdleTimeout = defaultAutoIdleTimeout
	}
	if opts.DrainTimeout <= 0 {
		opts.DrainTimeout = resolveDrainTimeout()
	}
	if opts.DrainLinger < 0 {
		opts.DrainLinger = 0
	} else if opts.DrainLinger == 0 {
		if opts.DrainTimeout >= 4*time.Second {
			opts.DrainLinger = defaultDrainLinger
		} else if opts.DrainTimeout >= 300*time.Millisecond {
			opts.DrainLinger = opts.DrainTimeout / 4
		}
	}
	if opts.StandbyInterval <= 0 {
		opts.StandbyInterval = defaultStandbyInterval
	}
	if opts.Role == RoleServe && !opts.DisableFollowBinary {
		opts.FollowBinary = true
	}
	if opts.FollowTick <= 0 {
		opts.FollowTick = defaultFollowTick
	}
	if opts.IdleSettle <= 0 {
		opts.IdleSettle = defaultIdleSettle
	}
	if opts.RestartSettle < 0 {
		opts.RestartSettle = 0
	} else if opts.RestartSettle == 0 {
		opts.RestartSettle = defaultRestartSettle
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = defaultMaxOpBodyBytes
	}
	var ownedLogger *logging.Logger
	slogLogger := opts.SlogLogger
	if slogLogger == nil && opts.Logger == nil && opts.LogPath != "" {
		lg, lerr := logging.New(logging.Options{
			Path:     opts.LogPath,
			Settings: opts.Logging,
		})
		if lerr == nil {
			ownedLogger = lg
			slogLogger = lg.Slog()
			opts.Logger = lg.StdLogger(slog.LevelInfo)
		}
	}
	if opts.Logger == nil {
		if slogLogger != nil {
			opts.Logger = slog.NewLogLogger(slogLogger.Handler(), slog.LevelInfo)
		} else {
			opts.Logger = log.Default()
		}
	}

	instID, err := newRandomHex(12)
	if err != nil {
		if ownedLogger != nil {
			_ = ownedLogger.Close()
		}
		return nil, err
	}

	var exePath string
	var exeStat os.FileInfo
	if opts.FollowBinary {
		p := strings.TrimSpace(opts.ExecutablePath)
		if p == "" {
			p, _ = os.Executable()
		}
		if p != "" {
			if st, serr := os.Stat(p); serr == nil {
				exePath = p
				exeStat = st
			}
		}
	}

	opCtx, opCancel := context.WithCancel(context.Background())

	return &Server{
		opts:         opts,
		instanceID:   instID,
		started:      nowRFC3339(),
		lastActivity: time.Now(),
		opCtx:        opCtx,
		opCancel:     opCancel,
		exePath:      exePath,
		exeStat:      exeStat,
		ownedLogger:  ownedLogger,
		slog:         slogLogger,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
		restartCh:    make(chan struct{}, 1),
		extRefreshCh: make(chan struct{}, 1),
		monitorCh:    make(chan struct{}, 1),
	}, nil
}

func resolveDrainTimeout() time.Duration {
	v := strings.TrimSpace(os.Getenv(envDrainTimeout))
	if v == "" {
		return defaultDrainTimeout
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return d
	}
	return defaultDrainTimeout
}

func (s *Server) localBusyLocked() int {
	n := int(s.inFlight)
	if n < 0 {
		return 0
	}
	return n
}

func (s *Server) externalBusy() int {
	if s.opts.BusyCount == nil {
		return 0
	}
	n := s.opts.BusyCount()
	if n < 0 {
		return 0
	}
	return n
}

// Busy returns the total count of active HTTP operations.
func (s *Server) Busy() int {
	ext := s.externalBusy()
	s.stateMu.Lock()
	local := s.localBusyLocked()
	s.stateMu.Unlock()
	return local + ext
}

// TryAdmitRequest atomically checks draining state and admits an inbound
// operation or HTTP/MCP request under the daemon's activity and shutdown tracking.
// Callers must invoke the returned release function when handling completes.
func (s *Server) TryAdmitRequest() (context.Context, func(), bool) {
	s.stateMu.Lock()
	if s.draining {
		s.stateMu.Unlock()
		return nil, nil, false
	}
	s.inFlight++
	s.lastActivity = time.Now()
	s.opWg.Add(1)
	s.stateMu.Unlock()

	var once sync.Once
	done := func() {
		once.Do(func() {
			s.stateMu.Lock()
			if s.inFlight > 0 {
				s.inFlight--
			}
			s.lastActivity = time.Now()
			s.stateMu.Unlock()
			s.opWg.Done()
			s.wakeMonitor()
		})
	}
	return s.opCtx, done, true
}

// Draining reports whether the server has begun draining for shutdown or restart.
func (s *Server) Draining() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.draining
}

// RuntimeInfo returns a copy of the active runtime metadata.
func (s *Server) RuntimeInfo() RuntimeInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// Done returns a channel closed once the server has completely drained and exited.
func (s *Server) Done() <-chan struct{} {
	return s.doneCh
}

// Client returns a local Client connected directly to this Server.
func (s *Server) Client() (*Client, error) {
	info := s.RuntimeInfo()
	if info.Socket == "" {
		return nil, ErrNotRunning
	}
	return newClientFromRuntime(info, 0)
}

// Start binds the local UDS transport (waiting in standby if another daemon owns
// it for RoleServe/RoleDesktop), writes daemon.json, and begins serving HTTP.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.startedB {
		s.mu.Unlock()
		return errors.New("daemon server already started")
	}
	if s.stopped {
		s.mu.Unlock()
		return errors.New("daemon server already stopped")
	}
	s.mu.Unlock()

	bound, err := s.acquireTransport(ctx)
	if err != nil {
		return err
	}

	info := RuntimeInfo{
		PID:        os.Getpid(),
		Version:    s.opts.Version,
		Role:       s.opts.Role,
		InstanceID: s.instanceID,
		Socket:     bound.socket,
		Started:    s.started,
		Host:       currentHost,
	}

	if err := writeRuntimeAtomic(s.opts.RuntimeDir, info); err != nil {
		bound.close()
		return err
	}

	srv := &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return s.opCtx },
		ErrorLog:          s.opts.Logger,
	}

	s.mu.Lock()
	s.bound = bound
	s.httpSrv = srv
	s.info = info
	s.startedB = true
	s.mu.Unlock()

	if s.opts.OnStarted != nil {
		if err := s.opts.OnStarted(ctx, s); err != nil {
			_ = s.Stop(context.Background())
			return err
		}
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := srv.Serve(bound.listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.opts.Logger.Printf("daemon: http serve error: %v", err)
		}
	}()

	if s.opts.ExternalStatus != nil {
		s.wg.Add(1)
		go s.externalRefreshLoop()
	}

	s.wg.Add(1)
	go s.monitorLoop(ctx)

	return nil
}

func (s *Server) acquireTransport(ctx context.Context) (*boundTransport, error) {
	notified := false
	askedAutoStepDown := false
	for {
		bound, err := bindLocalTransport(s.opts.RuntimeDir, s.opts.SocketPath)
		if err == nil {
			return bound, nil
		}
		if !errors.Is(err, ErrAlreadyRunning) {
			return nil, err
		}
		if s.opts.Role == RoleAuto {
			return nil, ErrAlreadyRunning
		}

		existing, readErr := ReadRuntime(s.opts.RuntimeDir)
		hasInfo := readErr == nil
		if !notified {
			notified = true
			if s.opts.OnStandby != nil {
				s.opts.OnStandby(existing)
			}
		}

		// Desktop app takes over from an auto-started windowless daemon.
		if s.opts.Role == RoleDesktop && hasInfo && existing.Role == RoleAuto && !askedAutoStepDown {
			askedAutoStepDown = true
			if c, _, derr := Discover(ctx, s.opts.RuntimeDir); derr == nil {
				_ = c.Shutdown(ctx)
				_ = c.Close()
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-s.stopCh:
				return nil, errors.New("daemon server stopped while waiting")
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}

		waitDur := s.opts.StandbyInterval
		if askedAutoStepDown {
			waitDur = min(waitDur, 150*time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.stopCh:
			return nil, errors.New("daemon server stopped while waiting")
		case <-time.After(waitDur):
		}
	}
}

// Serve starts the daemon and blocks until ctx is canceled, shutdown/restart is
// requested, or an auto-started daemon exits due to inactivity.
func (s *Server) Serve(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.Start(ctx); err != nil {
		return err
	}

	var restartRequested bool
	select {
	case <-ctx.Done():
	case <-s.stopCh:
	case <-s.restartCh:
		restartRequested = true
	}

	stopErr := s.Stop(context.Background())

	if restartRequested {
		if err := s.performRestart(); err != nil {
			return errors.Join(stopErr, err)
		}
	}
	return stopErr
}

// RunServe runs a headless daemon server wired to OS signals (SIGTERM triggers
// readyz=503 linger followed by graceful drain; SIGINT/SIGHUP trigger drain).
func RunServe(ctx context.Context, opts ServerOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	srv, err := NewServer(opts)
	if err != nil {
		return err
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGTERM {
				srv.BeginDrain()
			}
			cancel()
		case <-runCtx.Done():
		case <-srv.Done():
		}
	}()

	return srv.Serve(runCtx)
}

// BeginDrain atomically marks the server as draining so /readyz immediately
// returns 503 and no new operations or background work are admitted.
func (s *Server) BeginDrain() {
	s.stateMu.Lock()
	s.draining = true
	s.stateMu.Unlock()
	s.wakeMonitor()
	if s.opts.OnBeginDrain != nil {
		s.drainHookOnce.Do(s.opts.OnBeginDrain)
	}
}

// Stop transitions readyz to 503, drains in-flight requests and OnDrain within a
// single hard deadline (DrainTimeout), force-closes expired operations before
// releasing socket/runtime ownership, and unblocks concurrent callers on their
// own context deadline.
func (s *Server) Stop(ctx context.Context) error {
	s.BeginDrain()
	s.requestStop()

	go s.runStopOnce(ctx)

	if ctx == nil {
		<-s.doneCh
		return s.stopErr
	}
	select {
	case <-s.doneCh:
		return s.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) runStopOnce(initialCtx context.Context) {
	s.stopOnce.Do(func() {
		defer close(s.doneCh)

		base := context.Background()
		if initialCtx != nil && initialCtx.Err() == nil {
			base = initialCtx
		}
		drainCtx, cancel := context.WithTimeout(base, s.opts.DrainTimeout)
		defer cancel()

		s.mu.Lock()
		srv := s.httpSrv
		bound := s.bound
		s.stopped = true
		s.mu.Unlock()

		var errs []error
		if s.opts.DrainLinger > 0 {
			select {
			case <-time.After(s.opts.DrainLinger):
			case <-drainCtx.Done():
			}
		}

		if srv != nil {
			if err := srv.Shutdown(drainCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, fmt.Errorf("shutdown http server: %w", err))
				// Hard expiry: cancel all admitted operations and force-close active
				// connections before tearing down backends and releasing the socket.
				s.opCancel()
				_ = srv.Close()
			}
		}
		s.opCancel()

		// Wait briefly for canceled handlers to exit their Invoke callbacks before
		// running OnDrain (which closes library containers/databases) and before
		// removing daemon.json and releasing the socket to a successor.
		opDone := make(chan struct{})
		go func() {
			s.opWg.Wait()
			close(opDone)
		}()
		select {
		case <-opDone:
		case <-time.After(150 * time.Millisecond):
		}

		if s.opts.OnDrain != nil {
			hookCtx := drainCtx
			var cancelHook context.CancelFunc
			if hookCtx.Err() != nil {
				hookCtx, cancelHook = context.WithTimeout(context.Background(), 3*time.Second)
			}
			hookErrCh := make(chan error, 1)
			go func() {
				hookErrCh <- s.opts.OnDrain(hookCtx)
			}()
			select {
			case herr := <-hookErrCh:
				if herr != nil {
					errs = append(errs, fmt.Errorf("daemon drain hook: %w", herr))
				}
			case <-hookCtx.Done():
				errs = append(errs, fmt.Errorf("daemon drain hook: %w", hookCtx.Err()))
			}
			if cancelHook != nil {
				cancelHook()
			}
		}

		s.wg.Wait()
		forgetRuntimeIfMine(s.opts.RuntimeDir, s.instanceID)
		if bound != nil {
			bound.close()
		}
		if s.ownedLogger != nil {
			_ = s.ownedLogger.Close()
		}
		s.stopErr = errors.Join(errs...)
	})
}

func (s *Server) requestStop() {
	s.stopReqOnce.Do(func() {
		close(s.stopCh)
	})
}

func (s *Server) requestRestart() {
	s.restartOnce.Do(func() {
		select {
		case s.restartCh <- struct{}{}:
		default:
		}
	})
}

func (s *Server) performRestart() error {
	if s.opts.OnRestart != nil {
		return s.opts.OnRestart()
	}
	if s.opts.Role == RoleAuto {
		return nil
	}
	exe := s.exePath
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable for restart: %w", err)
		}
	}
	return reexecBinary(exe, os.Args[1:], os.Environ())
}

// NotifyExternalChanged schedules an asynchronous background refresh of
// ExternalStatus without blocking the caller or running synchronously on /readyz.
func (s *Server) NotifyExternalChanged() {
	if s == nil || s.extRefreshCh == nil {
		return
	}
	select {
	case s.extRefreshCh <- struct{}{}:
	default:
	}
}

func (s *Server) wakeMonitor() {
	if s == nil || s.monitorCh == nil {
		return
	}
	select {
	case s.monitorCh <- struct{}{}:
	default:
	}
}

func (s *Server) externalRefreshLoop() {
	defer s.wg.Done()
	refresh := func() {
		ctx, cancel := context.WithTimeout(s.opCtx, 5*time.Second)
		snap := s.opts.ExternalStatus(ctx)
		cancel()
		s.extMu.Lock()
		s.extSnap = snap
		s.extMu.Unlock()
	}
	refresh()

	var fallbackC <-chan time.Time
	var fallbackTicker *time.Ticker
	if s.opts.ExternalRefreshInterval > 0 {
		fallbackTicker = time.NewTicker(s.opts.ExternalRefreshInterval)
		defer fallbackTicker.Stop()
		fallbackC = fallbackTicker.C
	}
	for {
		select {
		case <-s.opCtx.Done():
			return
		case <-s.stopCh:
			return
		case <-s.extRefreshCh:
			refresh()
		case <-fallbackC:
			refresh()
		}
	}
}

func (s *Server) cachedExternal() map[string]any {
	s.extMu.RLock()
	defer s.extMu.RUnlock()
	if len(s.extSnap) == 0 {
		return nil
	}
	cp := make(map[string]any, len(s.extSnap))
	for k, v := range s.extSnap {
		cp[k] = v
	}
	return cp
}

func (s *Server) monitorLoop(ctx context.Context) {
	defer s.wg.Done()

	var lastFollowCheck time.Time
	for {
		now := time.Now()
		replaced := false
		var nextWait time.Duration
		minWait := func(d time.Duration) {
			if d < 10*time.Millisecond {
				d = 10 * time.Millisecond
			}
			if nextWait == 0 || d < nextWait {
				nextWait = d
			}
		}

		if s.opts.FollowBinary && s.exePath != "" && s.exeStat != nil {
			if lastFollowCheck.IsZero() {
				lastFollowCheck = now
			}
			elapsed := now.Sub(lastFollowCheck)
			if elapsed >= s.opts.FollowTick {
				lastFollowCheck = now
				replaced = binaryReplaced(s.exePath, s.exeStat)
				elapsed = 0
			}
			if !replaced {
				minWait(s.opts.FollowTick - elapsed)
			}
		}

		ext := s.externalBusy()
		var action int // 0=none, 1=stop, 2=restart
		s.stateMu.Lock()
		if s.draining {
			s.stateMu.Unlock()
			return
		}
		if replaced && s.exeDue.IsZero() {
			s.exeDue = now
			s.opts.Logger.Printf("daemon: executable %s replaced; will restart when idle", s.exePath)
		}

		busy := s.localBusyLocked() + ext
		if busy > 0 {
			s.lastActivity = now
		}
		switch {
		case s.pendingRestart && busy == 0 && now.Sub(s.lastActivity) >= s.opts.RestartSettle:
			s.draining = true
			action = 2
		case !s.exeDue.IsZero() && busy == 0 && now.Sub(s.lastActivity) >= s.opts.IdleSettle:
			s.draining = true
			action = 2
		case s.opts.Role == RoleAuto && s.opts.IdleTimeout > 0 && busy == 0 && now.Sub(s.lastActivity) >= s.opts.IdleTimeout:
			s.draining = true
			action = 1
		}

		if action == 0 {
			if s.pendingRestart && busy == 0 && s.opts.RestartSettle > 0 {
				minWait(s.opts.RestartSettle - now.Sub(s.lastActivity))
			}
			if !s.exeDue.IsZero() && busy == 0 {
				minWait(s.opts.IdleSettle - now.Sub(s.lastActivity))
			}
			if s.opts.Role == RoleAuto && s.opts.IdleTimeout > 0 && busy == 0 {
				minWait(s.opts.IdleTimeout - now.Sub(s.lastActivity))
			}
			// Only poll external BusyCount while actively waiting for a drain/idle transition.
			if s.opts.BusyCount != nil && busy > 0 && (s.pendingRestart || !s.exeDue.IsZero() || (s.opts.Role == RoleAuto && s.opts.IdleTimeout > 0)) {
				if s.pendingRestart || !s.exeDue.IsZero() {
					minWait(100 * time.Millisecond)
				} else {
					// The idle timeout is minutes long; a coarse poll is enough.
					minWait(time.Second)
				}
			}
		}
		s.stateMu.Unlock()

		switch action {
		case 1:
			s.requestStop()
			return
		case 2:
			s.requestRestart()
			return
		}

		if nextWait > 0 {
			timer := time.NewTimer(nextWait)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-s.stopCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-s.monitorCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			case <-timer.C:
			}
		} else {
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			case <-s.monitorCh:
			}
		}
	}
}

func binaryReplaced(exe string, started os.FileInfo) bool {
	now, err := os.Stat(exe)
	if err != nil || started == nil {
		return false
	}
	return now.Size() != started.Size() || !now.ModTime().Equal(started.ModTime())
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("POST /api/v1/ops/{name}", s.handleInvokeOp)
	mux.HandleFunc("POST /admin/shutdown", s.handleAdminShutdown)
	mux.HandleFunc("POST /admin/restart", s.handleAdminRestart)
	mux.HandleFunc("GET /admin/status", s.handleAdminStatus)
	mux.HandleFunc("GET /admin/mcp-tools", s.handleAdminMCPTools)
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	ext := s.externalBusy()
	s.stateMu.Lock()
	draining := s.draining
	busy := s.localBusyLocked() + ext
	s.stateMu.Unlock()

	writeJSON(w, http.StatusOK, HealthStatus{
		Alive:      true,
		Status:     "ok",
		PID:        os.Getpid(),
		Version:    s.opts.Version,
		Role:       s.opts.Role,
		InstanceID: s.instanceID,
		Started:    s.started,
		Draining:   draining,
		Busy:       busy,
	})
}

func (s *Server) checkLocalReady(ctx context.Context) (ready bool, draining bool, reason string) {
	if s.Draining() {
		return false, true, "draining"
	}
	if s.opts.Invoker == nil {
		return false, false, "no operation invoker registered"
	}
	if s.opts.ReadyCheck == nil {
		return false, false, "no readiness check registered"
	}
	if err := s.opts.ReadyCheck(ctx); err != nil {
		return false, false, err.Error()
	}
	return true, false, ""
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ready, draining, reason := s.checkLocalReady(r.Context())
	ext := s.cachedExternal()
	if !ready {
		writeJSON(w, http.StatusServiceUnavailable, ReadyStatus{
			Ready:    false,
			Draining: draining,
			Reason:   reason,
			External: ext,
		})
		return
	}
	writeJSON(w, http.StatusOK, ReadyStatus{
		Ready:    true,
		External: ext,
	})
}

func (s *Server) handleInvokeOp(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeLocalRequest(w, r) {
		return
	}

	opName := strings.TrimSpace(r.PathValue("name"))
	if opName == "" || strings.Contains(opName, "/") {
		writeErrResponse(w, errs.New(errs.CodeInvalidArgument, "invalid operation name"))
		return
	}

	// Atomically check draining and admit this operation under stateMu.
	_, releaseOp, ok := s.TryAdmitRequest()
	if !ok {
		writeErrResponse(w, errs.New(errs.CodeUnavailable, "daemon is shutting down"))
		return
	}
	defer releaseOp()

	body, err := io.ReadAll(io.LimitReader(r.Body, s.opts.MaxBodyBytes+1))
	if err != nil {
		writeErrResponse(w, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("read request body: %v", err)))
		return
	}
	if int64(len(body)) > s.opts.MaxBodyBytes {
		writeErrResponse(w, errs.New(errs.CodeInvalidArgument, "request body exceeds size limit"))
		return
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		body = []byte("{}")
	} else if !json.Valid(body) {
		writeErrResponse(w, errs.New(errs.CodeInvalidArgument, "request body must be valid JSON"))
		return
	}

	if s.opts.Invoker == nil {
		writeErrResponse(w, errs.New(errs.CodeUnavailable, "no operation invoker registered"))
		return
	}

	caller := callerFromRequest(r)
	if rich, ok := s.opts.Invoker.(RichInvoker); ok {
		resp, err := rich.InvokeRich(r.Context(), caller, opName, body)
		if err != nil {
			writeErrResponse(w, err)
			return
		}
		meta := resp.JSON
		if len(meta) == 0 {
			meta = []byte("{}")
		}
		if len(resp.AttachmentData) > 0 {
			mimeType := strings.TrimSpace(resp.AttachmentMIME)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			w.Header().Set("Content-Type", mimeType)
			w.Header().Set(headerAttachmentMetaJSON, base64.StdEncoding.EncodeToString(meta))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(resp.AttachmentData)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(meta)
		return
	}

	out, err := s.opts.Invoker.Invoke(r.Context(), caller, opName, body)
	if err != nil {
		writeErrResponse(w, err)
		return
	}
	if len(out) == 0 {
		out = []byte("{}")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (s *Server) handleAdminShutdown(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeLocalRequest(w, r) {
		return
	}
	if s.opts.Role == RoleDesktop {
		writeErrResponse(w, errs.New(errs.CodePolicyDenied, "desktop app owns this daemon; quit the desktop app to stop it"))
		return
	}
	s.BeginDrain()
	writeJSON(w, http.StatusOK, map[string]any{
		"state": "stopping",
	})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	s.requestStop()
}

func (s *Server) handleAdminRestart(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeLocalRequest(w, r) {
		return
	}
	if s.opts.Role == RoleDesktop {
		writeErrResponse(w, errs.New(errs.CodePolicyDenied, "desktop app owns this daemon; quit the desktop app to restart it"))
		return
	}

	ext := s.externalBusy()
	now := time.Now()
	s.stateMu.Lock()
	if s.draining {
		busy := s.localBusyLocked() + ext
		s.stateMu.Unlock()
		writeJSON(w, http.StatusOK, RestartReply{
			State:   "restarting",
			Version: s.opts.Version,
			Busy:    busy,
		})
		return
	}
	busy := s.localBusyLocked() + ext
	if busy > 0 {
		s.lastActivity = now
	}
	settling := s.opts.RestartSettle > 0 && now.Sub(s.lastActivity) < s.opts.RestartSettle
	if busy > 0 || settling {
		s.pendingRestart = true
		s.stateMu.Unlock()
		s.wakeMonitor()
		writeJSON(w, http.StatusOK, RestartReply{
			State:   "waiting",
			Version: s.opts.Version,
			Busy:    busy,
		})
		return
	}
	s.draining = true
	s.stateMu.Unlock()

	writeJSON(w, http.StatusOK, RestartReply{
		State:   "restarting",
		Version: s.opts.Version,
		Busy:    0,
	})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	s.requestRestart()
}

func (s *Server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeLocalRequest(w, r) {
		return
	}
	ready, draining, _ := s.checkLocalReady(r.Context())
	info := s.RuntimeInfo()
	writeJSON(w, http.StatusOK, StatusReport{
		Running:     true,
		Ready:       ready,
		Draining:    draining,
		Role:        s.opts.Role,
		PID:         os.Getpid(),
		Version:     s.opts.Version,
		InstanceID:  s.instanceID,
		Started:     s.started,
		Socket:      info.Socket,
		Busy:        s.Busy(),
		RuntimeFile: RuntimePath(s.opts.RuntimeDir),
		LogFile:     s.opts.LogPath,
		External:    s.cachedExternal(),
	})
}

func (s *Server) authorizeLocalRequest(w http.ResponseWriter, r *http.Request) bool {
	if hasBrowserHeaders(r) {
		writeErrResponse(w, errs.New(errs.CodeForbidden, "browser cross-origin requests are rejected on local daemon endpoints"))
		return false
	}
	return true
}

func hasBrowserHeaders(r *http.Request) bool {
	if r.Header.Get("Origin") != "" {
		return true
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "sec-fetch-") {
			return true
		}
	}
	return false
}

func (s *Server) handleAdminMCPTools(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeLocalRequest(w, r) {
		return
	}
	if s.opts.MCPTools == nil {
		writeErrResponse(w, errs.New(errs.CodeUnavailable, "mcp tool policy is not configured on daemon"))
		return
	}
	tools, err := s.opts.MCPTools(r.Context(), strings.TrimSpace(r.URL.Query().Get("library")))
	if err != nil {
		writeErrResponse(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tools": tools,
	})
}

func callerFromRequest(r *http.Request) Caller {
	transport := strings.TrimSpace(r.Header.Get("X-Armari-Transport"))
	var scopes []string
	if raw := strings.TrimSpace(r.Header.Get("X-Armari-Scopes")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if p := strings.TrimSpace(part); p != "" {
				scopes = append(scopes, p)
			}
		}
	}
	return Caller{
		Transport: transport,
		LibraryID: strings.TrimSpace(r.Header.Get("X-Armari-Library")),
		Subject:   strings.TrimSpace(r.Header.Get("X-Armari-Subject")),
		ClientID:  strings.TrimSpace(r.Header.Get("X-Armari-Client-Id")),
		Scopes:    scopes,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErrResponse(w http.ResponseWriter, err error) {
	e := errs.FromError(err)
	status, _ := errs.HTTPStatus(e)
	writeJSON(w, status, map[string]any{
		"error": e,
	})
}

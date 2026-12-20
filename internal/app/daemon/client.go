package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gofrs/flock"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/logging"
)

const (
	defaultStartTimeout = 8 * time.Second
	defaultProbeTimeout = 700 * time.Millisecond
)

// SpawnedProcess tracks an auto-started background daemon process.
type SpawnedProcess struct {
	PID    int
	Exited <-chan error
}

// ClientOptions configures daemon discovery, version reconciliation, and
// automatic background startup for CLI and stdio MCP clients.
type ClientOptions struct {
	RuntimeDir   string
	LogPath      string
	LogMaxSizeMB int
	LogMaxFiles  int
	Version      string
	StartTimeout time.Duration
	HTTPTimeout  time.Duration
	Executable   string
	SpawnArgs    []string
	// LibraryDir is the --library-dir the caller asked for. It only takes
	// effect when this client starts the daemon; EnsureRunning rejects it when
	// a daemon is already running instead of silently ignoring it.
	LibraryDir string
	// Library is the -L target used for the LibraryDir check ("" = default).
	Library   string
	SpawnEnv  []string
	SpawnFunc func(ctx context.Context, logPath string) (*SpawnedProcess, error)
	// AllowReadOnlyVersionMismatch permits reusing a running RoleDesktop daemon
	// whose version differs from Version for read-only operations instead of
	// requesting a desktop restart.
	AllowReadOnlyVersionMismatch bool
	// WarningWriter optionally receives non-fatal compatibility notices.
	WarningWriter io.Writer
}

func (o *ClientOptions) withDefaults() (ClientOptions, error) {
	out := *o
	if out.RuntimeDir == "" {
		d, err := config.DataDir()
		if err != nil {
			return out, fmt.Errorf("resolve runtime dir: %w", err)
		}
		out.RuntimeDir = d
	}
	if out.LogPath == "" {
		out.LogPath = filepath.Join(out.RuntimeDir, "logs", "daemon.log")
	}
	if out.StartTimeout <= 0 {
		out.StartTimeout = defaultStartTimeout
	}
	if len(out.SpawnArgs) == 0 {
		out.SpawnArgs = []string{"serve", "--auto"}
	}
	return out, nil
}

// Client communicates with a running local resident daemon over Unix domain sockets.
type Client struct {
	httpClient   *http.Client
	baseURL      string
	info         RuntimeInfo
	maxBodyBytes int64
}

func newClientFromRuntime(info RuntimeInfo, timeout time.Duration) (*Client, error) {
	hc, baseURL, err := newLocalHTTPClient(info, timeout)
	if err != nil {
		return nil, err
	}
	return &Client{
		httpClient:   hc,
		baseURL:      baseURL,
		info:         info,
		maxBodyBytes: defaultMaxOpBodyBytes,
	}, nil
}

// Close closes idle connections held by the underlying HTTP transport.
func (c *Client) Close() error {
	if c == nil || c.httpClient == nil {
		return nil
	}
	c.httpClient.CloseIdleConnections()
	return nil
}

// RuntimeInfo returns the runtime metadata discovered for this daemon.
func (c *Client) RuntimeInfo() RuntimeInfo {
	return c.info
}

// HTTPClient returns the underlying HTTP client configured for the daemon's
// socket endpoint (for streaming/SSE in R2).
func (c *Client) HTTPClient() *http.Client {
	return c.httpClient
}

// BaseURL returns the base URL for requests sent through HTTPClient().
func (c *Client) BaseURL() string {
	return c.baseURL
}

// Discover reads daemon.json from runtimeDir and verifies via GET /healthz that
// the recorded process is alive and answering as itself. Missing or dead
// daemons return ErrNotRunning; cancellation or indeterminate read/probe errors
// are preserved.
func Discover(ctx context.Context, runtimeDir string) (*Client, RuntimeInfo, error) {
	c, info, _, err := discoverWithTimeout(ctx, runtimeDir, 0)
	return c, info, err
}

func discoverWithTimeout(ctx context.Context, runtimeDir string, httpTimeout time.Duration) (*Client, RuntimeInfo, HealthStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, RuntimeInfo{}, HealthStatus{}, err
	}
	if runtimeDir == "" {
		d, err := config.DataDir()
		if err != nil {
			return nil, RuntimeInfo{}, HealthStatus{}, err
		}
		runtimeDir = d
	}

	info, err := ReadRuntime(runtimeDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, RuntimeInfo{}, HealthStatus{}, ErrNotRunning
		}
		return nil, RuntimeInfo{}, HealthStatus{}, err
	}

	client, err := newClientFromRuntime(info, httpTimeout)
	if err != nil {
		return nil, RuntimeInfo{}, HealthStatus{}, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()

	health, err := client.Health(probeCtx)
	if err != nil {
		_ = client.Close()
		if ctx.Err() != nil {
			return nil, RuntimeInfo{}, HealthStatus{}, ctx.Err()
		}
		if isLocalDialGone(err) || !processAlive(info.PID) {
			return nil, RuntimeInfo{}, HealthStatus{}, ErrNotRunning
		}
		return nil, RuntimeInfo{}, HealthStatus{}, fmt.Errorf("probe daemon health: %w", err)
	}
	if !health.Alive || health.PID != info.PID {
		_ = client.Close()
		return nil, RuntimeInfo{}, HealthStatus{}, ErrNotRunning
	}
	if info.InstanceID != "" && health.InstanceID != "" && health.InstanceID != info.InstanceID {
		_ = client.Close()
		return nil, RuntimeInfo{}, HealthStatus{}, ErrNotRunning
	}
	return client, info, health, nil
}

func isLocalDialGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		isPlatformDialGone(err)
}

// EnsureRunning discovers a running local daemon, reconciles version mismatches
// by requesting a restart when idle, or auto-starts a windowless daemon if none
// is running. Auto-start failures return *Error wrapping ErrUnavailable (exit
// code 6) along with the daemon log file path.
func EnsureRunning(ctx context.Context, rawOpts ClientOptions) (*Client, error) {
	if err := rejectLibraryDirForRunningDaemon(ctx, rawOpts); err != nil {
		return nil, err
	}
	return ensureRunning(ctx, rawOpts, nil)
}

// rejectLibraryDirForRunningDaemon fails when --library-dir was given but a
// daemon is already running: the attachment directory is fixed by the library's
// device binding when the daemon opens it, so the flag cannot be applied to a
// running daemon (M-I-34). Use `library move` to change a bound directory.
func rejectLibraryDirForRunningDaemon(ctx context.Context, opts ClientOptions) error {
	if strings.TrimSpace(opts.LibraryDir) == "" {
		return nil
	}
	timeout := opts.HTTPTimeout
	client, _, health, err := discoverWithTimeout(ctx, opts.RuntimeDir, timeout)
	if err != nil {
		return nil // not running (or unreachable): the normal path decides
	}
	defer client.Close()
	if health.Draining {
		return nil
	}
	want := strings.TrimSpace(opts.LibraryDir)
	rep, serr := client.Status(ctx)
	if serr != nil {
		return fmt.Errorf("check --library-dir against the running daemon: %w", serr)
	}
	target := strings.TrimSpace(opts.Library)
	dirs, _ := rep.External["attachmentDirs"].(map[string]any)
	have, _ := dirs[target].(string)
	if have != "" {
		if same, _ := config.SameDirectoryIdentity(want, have); same {
			return nil
		}
	}
	return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("--library-dir %q does not match the attachment directory of the target library (%q) in the running armari daemon, which cannot change it; stop the daemon first, or change a bound directory with `armari library move`", want, have))
}

func ensureRunning(ctx context.Context, rawOpts ClientOptions, beforePostLockDiscover func()) (*Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts, err := rawOpts.withDefaults()
	if err != nil {
		return nil, unavailableError(rawOpts.LogPath, err.Error(), err)
	}

	deadline := time.Now().Add(opts.StartTimeout)
	spawnedOnce := false

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		client, info, health, derr := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
		if derr == nil {
			if health.Draining {
				_ = client.Close()
				if err := waitUntilNonDrainingOrGone(ctx, opts, info, deadline); err != nil {
					return nil, err
				}
				continue
			}

			if !versionMismatches(opts.Version, info.Version) {
				return client, nil
			}
			if opts.AllowReadOnlyVersionMismatch && info.Role == RoleDesktop {
				if opts.WarningWriter != nil {
					_, _ = fmt.Fprintf(opts.WarningWriter,
						"warning: desktop daemon version (%s) differs from CLI (%s); proceeding in read-only compatibility mode (quit desktop app to upgrade)\n",
						info.Version, opts.Version,
					)
				}
				return client, nil
			}
			cmp, comparable := CompareVersions(info.Version, opts.Version)
			if comparable && cmp > 0 {
				_ = client.Close()
				return nil, unavailableError(
					opts.LogPath,
					fmt.Sprintf("running daemon version %s is newer than client %s; upgrade armari", info.Version, opts.Version),
					ErrVersionMismatch,
				)
			}

			// Daemon is older (or mismatched non-release build): request idle restart
			// and wait for replacement or exit.
			_, rerr := client.Restart(ctx)
			_ = client.Close()
			if rerr != nil {
				return nil, unavailableError(
					opts.LogPath,
					fmt.Sprintf("request daemon restart on version mismatch (%s -> %s): %v", info.Version, opts.Version, rerr),
					rerr,
				)
			}

			replaced, waitErr := waitForReplacement(ctx, opts, info, deadline)
			if waitErr != nil {
				return nil, waitErr
			}
			if replaced != nil {
				return replaced, nil
			}
			// Old daemon exited cleanly (e.g. RoleAuto); proceed to auto-start.
			derr = ErrNotRunning
		} else {
			retry, herr := interpretDiscoveryError(ctx, opts.LogPath, derr, deadline)
			if herr != nil {
				return nil, herr
			}
			if retry {
				if err := sleepWithContext(ctx, 40*time.Millisecond); err != nil {
					return nil, err
				}
				continue
			}
		}

		if spawnedOnce {
			return nil, unavailableWithLog(opts.LogPath, "daemon failed to become reachable after startup")
		}
		if time.Now().After(deadline) {
			return nil, unavailableWithLog(opts.LogPath, "timed out waiting for daemon")
		}

		unlockAutostart, lerr := acquireAutostartLock(ctx, opts.RuntimeDir, deadline)
		if lerr != nil {
			if errors.Is(lerr, context.Canceled) {
				return nil, lerr
			}
			return nil, unavailableWithLog(opts.LogPath, lerr.Error())
		}

		// Re-check discovery after acquiring the autostart lock: a concurrent
		// contender may have finished starting the daemon while we waited.
		if beforePostLockDiscover != nil {
			beforePostLockDiscover()
		}
		client, info, health, derr = discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
		if derr == nil {
			if !health.Draining {
				if !versionMismatches(opts.Version, info.Version) {
					unlockAutostart()
					return client, nil
				}
				if opts.AllowReadOnlyVersionMismatch && info.Role == RoleDesktop {
					unlockAutostart()
					if opts.WarningWriter != nil {
						_, _ = fmt.Fprintf(opts.WarningWriter,
							"warning: desktop daemon version (%s) differs from CLI (%s); proceeding in read-only compatibility mode (quit desktop app to upgrade)\n",
							info.Version, opts.Version,
						)
					}
					return client, nil
				}
			}
			_ = client.Close()
			unlockAutostart()
			continue
		}
		if client != nil {
			_ = client.Close()
		}
		retry, herr := interpretDiscoveryError(ctx, opts.LogPath, derr, deadline)
		if herr != nil {
			unlockAutostart()
			return nil, herr
		}
		if retry {
			unlockAutostart()
			if err := sleepWithContext(ctx, 40*time.Millisecond); err != nil {
				return nil, err
			}
			continue
		}

		spawnedOnce = true
		proc, serr := startBackgroundDaemon(ctx, opts)
		if serr != nil {
			unlockAutostart()
			if client, info, health, derr := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout); derr == nil && !health.Draining && !versionMismatches(opts.Version, info.Version) {
				return client, nil
			} else if client != nil {
				_ = client.Close()
			}
			return nil, unavailableWithLog(opts.LogPath, fmt.Sprintf("auto-start daemon: %v", serr))
		}

		c, werr := waitForAutoStart(ctx, opts, proc, deadline)
		unlockAutostart()
		return c, werr
	}
}

func interpretDiscoveryError(ctx context.Context, logPath string, derr error, deadline time.Time) (retry bool, err error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if errors.Is(derr, context.Canceled) {
		return false, derr
	}
	if errors.Is(derr, context.DeadlineExceeded) && time.Now().Before(deadline) {
		// Probe timed out while a freshly started or busy daemon was becoming
		// responsive; retry until StartTimeout rather than aborting immediately.
		return true, nil
	}
	if !errors.Is(derr, ErrNotRunning) {
		return false, unavailableError(logPath, derr.Error(), derr)
	}
	return false, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func acquireAutostartLock(ctx context.Context, runtimeDir string, deadline time.Time) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !time.Now().Before(deadline) {
		return nil, errors.New("timed out waiting for autostart lock")
	}
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create runtime dir: %w", err)
	}
	fl := flock.New(filepath.Join(runtimeDir, "autostart.lock"))
	lockCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	locked, err := fl.TryLockContext(lockCtx, 25*time.Millisecond)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("timed out waiting for autostart lock")
		}
		return nil, fmt.Errorf("acquire autostart lock: %w", err)
	}
	if !locked {
		return nil, errors.New("timed out waiting for autostart lock")
	}
	return func() {
		_ = fl.Unlock()
	}, nil
}

func waitUntilNonDrainingOrGone(ctx context.Context, opts ClientOptions, drainingInfo RuntimeInfo, deadline time.Time) error {
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	for {
		c, info, health, err := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
		if err == nil {
			same := info.InstanceID == drainingInfo.InstanceID
			_ = c.Close()
			if !health.Draining && (!same || !health.Draining) {
				return nil
			}
		} else if errors.Is(err, ErrNotRunning) {
			return nil
		}

		if !time.Now().Before(deadline) {
			return unavailableWithLog(opts.LogPath, "timed out waiting for draining daemon to finish")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func versionMismatches(clientVer, daemonVer string) bool {
	c := strings.TrimSpace(strings.TrimPrefix(clientVer, "v"))
	d := strings.TrimSpace(strings.TrimPrefix(daemonVer, "v"))
	if c == "" || d == "" {
		return false
	}
	if cmp, ok := CompareVersions(clientVer, daemonVer); ok {
		return cmp != 0
	}
	return c != d
}

func waitForReplacement(ctx context.Context, opts ClientOptions, oldInfo RuntimeInfo, deadline time.Time) (*Client, error) {
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	for {
		client, info, health, err := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
		if err == nil {
			if !health.Draining && info.InstanceID != oldInfo.InstanceID && !versionMismatches(opts.Version, info.Version) {
				return client, nil
			}
			_ = client.Close()
		} else if errors.Is(err, ErrNotRunning) {
			if _, rerr := ReadRuntime(opts.RuntimeDir); errors.Is(rerr, os.ErrNotExist) && !processAlive(oldInfo.PID) {
				return nil, nil
			}
		}

		if !time.Now().Before(deadline) {
			return nil, unavailableWithLog(opts.LogPath, fmt.Sprintf("timed out waiting for daemon version %s to restart into %s", oldInfo.Version, opts.Version))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func waitForAutoStart(ctx context.Context, opts ClientOptions, proc *SpawnedProcess, deadline time.Time) (*Client, error) {
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	var exitedCh <-chan error
	if proc != nil {
		exitedCh = proc.Exited
	}

	var lastErr error
	for {
		client, info, health, err := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
		if err == nil {
			if !health.Draining && !versionMismatches(opts.Version, info.Version) {
				return client, nil
			}
			_ = client.Close()
		} else {
			lastErr = err
		}

		if exitedCh != nil {
			select {
			case exitErr, ok := <-exitedCh:
				// Stop observing proc.Exited once received. If the spawned child
				// exited cleanly (exitErr == nil), it may have lost a simultaneous
				// auto-start race whose winner has not yet finished publishing
				// daemon.json; continue polling until the startup deadline.
				exitedCh = nil
				if ok && exitErr != nil {
					if client, info, health, derr := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout); derr == nil && !health.Draining && !versionMismatches(opts.Version, info.Version) {
						return client, nil
					} else if client != nil {
						_ = client.Close()
					}
					return nil, unavailableWithLog(opts.LogPath, fmt.Sprintf("auto-started daemon exited (%v)", exitErr))
				}
			default:
			}
		}

		if !time.Now().Before(deadline) {
			msg := "timed out waiting for auto-started daemon"
			if lastErr != nil {
				msg = fmt.Sprintf("%s (%v)", msg, lastErr)
			}
			return nil, unavailableWithLog(opts.LogPath, msg)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func startBackgroundDaemon(ctx context.Context, opts ClientOptions) (*SpawnedProcess, error) {
	if opts.SpawnFunc != nil {
		return opts.SpawnFunc(ctx, opts.LogPath)
	}
	exe := opts.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(opts.LogPath), 0o700); err != nil {
		return nil, fmt.Errorf("create daemon log dir: %w", err)
	}
	_ = os.Chmod(filepath.Dir(opts.LogPath), 0o700)
	_ = logging.RotateFileIfNeeded(opts.LogPath, opts.LogMaxSizeMB, opts.LogMaxFiles)
	logFile, err := logging.OpenAppendFile(opts.LogPath)
	if err != nil {
		return nil, fmt.Errorf("open daemon log %s: %w", opts.LogPath, err)
	}

	cmd := exec.Command(exe, opts.SpawnArgs...)
	if len(opts.SpawnEnv) > 0 {
		cmd.Env = opts.SpawnEnv
	}
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detachCmd(cmd)

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, err
	}
	_ = logFile.Close()

	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
		close(exited)
	}()
	return &SpawnedProcess{
		PID:    cmd.Process.Pid,
		Exited: exited,
	}, nil
}

func unavailableWithLog(logPath, msg string) error {
	tail := readLogTail(logPath, 2048)
	if tail != "" {
		msg = fmt.Sprintf("%s: %s", msg, tail)
	}
	return unavailableError(logPath, msg, nil)
}

func readLogTail(logPath string, maxBytes int64) string {
	if logPath == "" {
		return ""
	}
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return ""
	}
	if info.Size() > maxBytes {
		_, _ = f.Seek(info.Size()-maxBytes, io.SeekStart)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Health queries GET /healthz.
func (c *Client) Health(ctx context.Context) (HealthStatus, error) {
	var out HealthStatus
	if err := c.doJSON(ctx, http.MethodGet, "/healthz", nil, nil, &out); err != nil {
		return HealthStatus{}, err
	}
	return out, nil
}

// Ready queries GET /readyz. On 503 it still decodes ReadyStatus and returns an error.
func (c *Client) Ready(ctx context.Context) (ReadyStatus, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/readyz", nil, nil)
	if err != nil {
		return ReadyStatus{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ReadyStatus{}, err
	}
	defer resp.Body.Close()

	var out ReadyStatus
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(b, &out)
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("daemon not ready (HTTP %d): %s", resp.StatusCode, out.Reason)
	}
	return out, nil
}

// CheckReady probes an already-running daemon in runtimeDir without starting one
// and verifies it is ready and not draining (spec.md §23).
func CheckReady(ctx context.Context, runtimeDir string) (ReadyStatus, error) {
	c, _, err := Discover(ctx, runtimeDir)
	if err != nil {
		return ReadyStatus{}, err
	}
	defer c.Close()

	ready, err := c.Ready(ctx)
	if err != nil {
		return ready, err
	}
	if !ready.Ready || ready.Draining {
		return ready, fmt.Errorf("daemon not ready (ready=%v draining=%v reason=%s)", ready.Ready, ready.Draining, ready.Reason)
	}
	return ready, nil
}

// Status queries GET /admin/status.
func (c *Client) Status(ctx context.Context) (StatusReport, error) {
	var out StatusReport
	if err := c.doJSON(ctx, http.MethodGet, "/admin/status", nil, nil, &out); err != nil {
		return StatusReport{}, err
	}
	return out, nil
}

// Shutdown asks the daemon to drain and stop via POST /admin/shutdown.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/admin/shutdown", map[string]any{}, nil, nil)
}

// MCPTools queries the live MCP tool enablement for library (a name or ID; ""
// means the daemon's default library) from GET /admin/mcp-tools. Write tools
// follow that library's device.db policy.
func (c *Client) MCPTools(ctx context.Context, library string) (map[string]bool, error) {
	var out struct {
		Tools map[string]bool `json:"tools"`
	}
	path := "/admin/mcp-tools"
	if lib := strings.TrimSpace(library); lib != "" {
		path += "?library=" + url.QueryEscape(lib)
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	return out.Tools, nil
}

// Restart asks the daemon to restart when idle via POST /admin/restart.
func (c *Client) Restart(ctx context.Context) (RestartReply, error) {
	var out RestartReply
	if err := c.doJSON(ctx, http.MethodPost, "/admin/restart", map[string]any{}, nil, &out); err != nil {
		return RestartReply{}, err
	}
	return out, nil
}

// Invoke calls POST /api/v1/ops/<name> on the daemon with JSON input and
// returns the raw JSON response body.
func (c *Client) Invoke(ctx context.Context, caller Caller, name string, input []byte) ([]byte, error) {
	resp, err := c.InvokeRich(ctx, caller, name, input)
	if err != nil {
		return nil, err
	}
	return resp.JSON, nil
}

// InvokeRich calls POST /api/v1/ops/<name> on the daemon and returns both the
// JSON metadata payload and any out-of-band binary attachment carried by the response.
func (c *Client) InvokeRich(ctx context.Context, caller Caller, name string, input []byte) (InvokeResponse, error) {
	if len(bytes.TrimSpace(input)) == 0 {
		input = []byte("{}")
	}
	headers := map[string]string{}
	if caller.Transport != "" {
		headers["X-Armari-Transport"] = caller.Transport
	}
	if caller.LibraryID != "" {
		headers["X-Armari-Library"] = caller.LibraryID
	}
	if caller.Subject != "" {
		headers["X-Armari-Subject"] = caller.Subject
	}
	if caller.ClientID != "" {
		headers["X-Armari-Client-Id"] = caller.ClientID
	}
	if len(caller.Scopes) > 0 {
		headers["X-Armari-Scopes"] = strings.Join(caller.Scopes, ",")
	}

	req, err := c.newRequest(ctx, http.MethodPost, "/api/v1/ops/"+name, input, headers)
	if err != nil {
		return InvokeResponse{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return InvokeResponse{}, fmt.Errorf("invoke %s: %w", name, err)
	}
	defer resp.Body.Close()

	limit := c.maxBodyBytes
	if limit <= 0 {
		limit = defaultMaxOpBodyBytes
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return InvokeResponse{}, fmt.Errorf("read response for %s: %w", name, err)
	}
	if int64(len(body)) > limit {
		return InvokeResponse{}, errs.New(errs.CodeBudgetTooSmall, fmt.Sprintf("response for %s exceeds %d byte local transfer limit", name, limit))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if encodedMeta := strings.TrimSpace(resp.Header.Get(headerAttachmentMetaJSON)); encodedMeta != "" {
			metaJSON, decErr := base64.StdEncoding.DecodeString(encodedMeta)
			if decErr != nil {
				return InvokeResponse{}, fmt.Errorf("decode attachment metadata for %s: %w", name, decErr)
			}
			return InvokeResponse{
				JSON:           metaJSON,
				AttachmentMIME: resp.Header.Get("Content-Type"),
				AttachmentData: body,
			}, nil
		}
		return InvokeResponse{JSON: body}, nil
	}

	var errWrap struct {
		Error errs.Error `json:"error"`
	}
	if json.Unmarshal(body, &errWrap) == nil && errWrap.Error.Code != "" {
		e := errWrap.Error
		return InvokeResponse{}, &e
	}
	return InvokeResponse{}, errs.New(errs.CodeInternal, strings.TrimSpace(string(body)))
}

func (c *Client) newRequest(ctx context.Context, method, path string, body []byte, headers map[string]string) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, headers map[string]string, out any) error {
	var raw []byte
	if reqBody != nil {
		var err error
		raw, err = json.Marshal(reqBody)
		if err != nil {
			return err
		}
	}
	req, err := c.newRequest(ctx, method, path, raw, headers)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errWrap struct {
			Error errs.Error `json:"error"`
		}
		if json.Unmarshal(body, &errWrap) == nil && errWrap.Error.Code != "" {
			e := errWrap.Error
			return &e
		}
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if out != nil && len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("decode %s response: %w", path, err)
		}
	}
	return nil
}

// BuildServeAutoArgs constructs standard `serve --auto` spawn arguments shared
// across CLI and stdio MCP auto-start clients.
func BuildServeAutoArgs(dataDir, runtimeDir, configPath, libraryDir string) []string {
	args := []string{"serve", "--auto"}
	if v := strings.TrimSpace(dataDir); v != "" {
		args = append(args, "--data", v)
	}
	if v := strings.TrimSpace(runtimeDir); v != "" {
		args = append(args, "--runtime-dir", v)
	}
	if v := strings.TrimSpace(configPath); v != "" {
		args = append(args, "--config", v)
	}
	if v := strings.TrimSpace(libraryDir); v != "" {
		args = append(args, "--library-dir", v)
	}
	return args
}

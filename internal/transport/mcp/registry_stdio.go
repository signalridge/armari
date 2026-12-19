package mcpserver

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/logging"
)

// DaemonInvoker forwards operation calls to the resident daemon via its local UDS
// connection without opening SQLite, loading models, or reading configuration directly.
// If Client is nil, Connect resolves a fresh client per request via daemon.EnsureRunning
// so stdio MCP survives daemon idle exits and restarts cleanly.
type DaemonInvoker struct {
	Client  *daemon.Client
	Connect func(ctx context.Context) (*daemon.Client, error)
}

// Invoke forwards name and rawInput to the resident daemon via its local UDS connection.
func (d DaemonInvoker) Invoke(ctx context.Context, caller op.Caller, name string, rawInput []byte) (op.InvokeResult, error) {
	client := d.Client
	if client == nil {
		if d.Connect == nil {
			return op.InvokeResult{}, errs.New(errs.CodeUnavailable, "daemon client is not connected")
		}
		var err error
		client, err = d.Connect(ctx)
		if err != nil {
			return op.InvokeResult{}, err
		}
		defer client.Close()
	}
	scopes := make([]string, 0, len(caller.Scopes))
	for sc, ok := range caller.Scopes {
		if ok {
			scopes = append(scopes, string(sc))
		}
	}
	sort.Strings(scopes)

	resp, err := client.InvokeRich(ctx, daemon.Caller{
		Transport: string(caller.Transport),
		LibraryID: caller.LibraryID,
		Subject:   caller.Principal,
		ClientID:  caller.ClientID,
		Scopes:    scopes,
	}, name, rawInput)
	if err != nil {
		return op.InvokeResult{}, err
	}
	res := op.InvokeResult{JSON: resp.JSON}
	if len(resp.AttachmentData) > 0 {
		res.Attachment = &op.Attachment{
			MIME: resp.AttachmentMIME,
			Data: resp.AttachmentData,
		}
	}
	return res, nil
}

// StdioOptions configures the registry-driven `armari mcp` stdio thin client.
type StdioOptions struct {
	DataDir       string
	RuntimeDir    string
	Library       string
	LibraryDir    string
	ConfigPath    string
	Version       string
	SourceURL     string
	LogFile       string
	ClientOptions *daemon.ClientOptions
	Transport     mcp.Transport
}

// RunRegistryStdio connects to (or auto-starts) the resident daemon, builds the
// registry-driven MCP server with DaemonInvoker, and serves MCP over stdio
// (or opts.Transport for tests) without opening any database or config file directly.
func RunRegistryStdio(ctx context.Context, reg *op.Registry, opts StdioOptions) error {
	if reg == nil {
		return errs.New(errs.CodeInvalidArgument, "mcp: op registry is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	logCfg := config.ReadLoggingSettings(opts.ConfigPath)
	logger, logCloser, err := openFileLogger(opts.LogFile, opts.DataDir, logCfg)
	if err != nil {
		return fmt.Errorf("mcp: open log file: %w", err)
	}
	if logCloser != nil {
		defer logCloser.Close()
	}

	clientOpts := daemon.ClientOptions{
		RuntimeDir:   opts.RuntimeDir,
		LogMaxSizeMB: logCfg.MaxSizeMB,
		LogMaxFiles:  logCfg.MaxFiles,
		Version:      opts.Version,
	}
	if opts.ClientOptions != nil {
		clientOpts = *opts.ClientOptions
		if clientOpts.LogMaxSizeMB <= 0 {
			clientOpts.LogMaxSizeMB = logCfg.MaxSizeMB
		}
		if clientOpts.LogMaxFiles <= 0 {
			clientOpts.LogMaxFiles = logCfg.MaxFiles
		}
	}
	if clientOpts.RuntimeDir == "" {
		clientOpts.RuntimeDir = opts.DataDir
	}
	if clientOpts.LibraryDir == "" {
		clientOpts.LibraryDir = opts.LibraryDir
		clientOpts.Library = opts.Library
	}
	if len(clientOpts.SpawnArgs) == 0 {
		clientOpts.SpawnArgs = daemon.BuildServeAutoArgs(opts.DataDir, opts.RuntimeDir, opts.ConfigPath, opts.LibraryDir)
	}

	connect := func(cctx context.Context) (*daemon.Client, error) {
		return daemon.EnsureRunning(cctx, clientOpts)
	}

	libID := strings.TrimSpace(opts.Library)

	rs, err := NewRegistryServer(reg, DaemonInvoker{Connect: connect}, RegistryConfig{
		ServerVersion: opts.Version,
		SourceURL:     opts.SourceURL,
		Logger:        logger,
		ToolTogglesCtx: func(tctx context.Context, caller op.Caller) (map[string]bool, error) {
			client, cerr := connect(tctx)
			if cerr != nil {
				return nil, cerr
			}
			defer client.Close()
			// The daemon resolves the library and applies its device.db policy.
			return client.MCPTools(tctx, caller.LibraryID)
		},
		DefaultCaller: func(_ context.Context) op.Caller {
			return op.Caller{
				Transport:    op.TransportMCPStdio,
				Locality:     op.LocalityLocal,
				LibraryID:    libID,
				Principal:    "local-mcp",
				ClientID:     "armari-mcp-stdio",
				Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
				Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: false},
				AllowPrivate: false, // granted per library by the daemon (device.db policy)
				AllowTrash:   false,
			}
		},
	})
	if err != nil {
		return err
	}

	transport := opts.Transport
	if transport == nil {
		transport = &mcp.StdioTransport{}
	}
	return rs.MCP().Run(ctx, transport)
}

func openFileLogger(logFile, dataDir string, settings config.LoggingSettings) (*slog.Logger, io.Closer, error) {
	path := strings.TrimSpace(logFile)
	if path == "" && strings.TrimSpace(dataDir) != "" {
		path = filepath.Join(dataDir, "logs", "mcp.log")
	}
	if path == "" {
		return slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil
	}
	lg, err := logging.New(logging.Options{
		Path:     path,
		Settings: settings,
	})
	if err != nil {
		return nil, nil, err
	}
	return lg.Slog(), lg, nil
}

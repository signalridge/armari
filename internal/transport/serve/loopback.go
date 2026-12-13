package serve

import (
	"context"
	"log/slog"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/transport/httpapi"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
)

// HTTPListenerHandle controls a daemon-owned loopback HTTP API + /mcp listener.
type HTTPListenerHandle interface {
	CloseSSE()
	Close(ctx context.Context) error
}

// LoopbackHTTPConfig supplies runtime dependencies for the daemon-owned
// loopback HTTP API + /mcp listener.
type LoopbackHTTPConfig struct {
	Addr                 string
	Version              string
	Registry             *op.Registry
	Bus                  *event.Bus
	Config               *config.Manager
	Secrets              *secret.Store
	PDFResolver          httpapi.PDFResolver
	DownloadResolver     httpapi.DownloadResolver
	AnnotatedPDFExporter pdfserve.AnnotatedPDFExporter
	ReadyCheck           func(context.Context) error
	Admit                func(ctx context.Context) (context.Context, func(), bool)
	// LiveMCPTools returns the tool switches for libSelector ("" = default library).
	LiveMCPTools func(ctx context.Context, libSelector string) (map[string]bool, error)
	Invoke       func(ctx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error)
	Logger       *slog.Logger
}

// StartLoopbackHTTPListener starts the loopback HTTP API and /mcp listener.
func StartLoopbackHTTPListener(cfg LoopbackHTTPConfig) (HTTPListenerHandle, error) {
	mcpInvoker := mcpserver.OpInvokerFunc(func(mCtx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error) {
		return cfg.Invoke(mCtx, caller, name, raw)
	})
	sourceURL := config.DefaultSourceURL
	if cfg.Config != nil {
		sourceURL = cfg.Config.Snapshot().Config.EffectiveSourceURL()
	}
	mcpSrv, err := mcpserver.NewRegistryServer(cfg.Registry, mcpInvoker, mcpserver.RegistryConfig{
		ServerVersion: cfg.Version,
		SourceURL:     sourceURL,
		Logger:        cfg.Logger,
		ToolTogglesCtx: func(tctx context.Context, caller op.Caller) (map[string]bool, error) {
			if cfg.LiveMCPTools == nil {
				return nil, errs.New(errs.CodeUnavailable, "mcp tool policy is not configured")
			}
			return cfg.LiveMCPTools(tctx, caller.LibraryID)
		},
	})
	if err != nil {
		return nil, err
	}
	var resolver config.SecretResolver
	if cfg.Secrets != nil {
		resolver = config.NewSecretStoreResolver(cfg.Secrets)
	}
	hs, err := httpapi.NewServer(httpapi.Config{
		Registry:               cfg.Registry,
		OpInvoker:              cfg.Invoke,
		Bus:                    cfg.Bus,
		Addr:                   cfg.Addr,
		MCPTokenProvider:       httpapi.NewConfigTokenProvider(cfg.Config, resolver),
		AllowedOriginsProvider: httpapi.NewConfigOriginsProvider(cfg.Config),
		MCPHandler:             mcpserver.NewRegistryHTTPHandler(mcpSrv, nil, nil),
		PDFResolver:            cfg.PDFResolver,
		DownloadResolver:       cfg.DownloadResolver,
		AnnotatedPDFExporter:   cfg.AnnotatedPDFExporter,
		ReadyCheck:             cfg.ReadyCheck,
		Admit:                  cfg.Admit,
		Logger:                 cfg.Logger,
	})
	if err != nil {
		return nil, err
	}
	hs.Start()
	return hs, nil
}

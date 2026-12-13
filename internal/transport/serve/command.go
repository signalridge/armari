package serve

import (
	"context"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/transport/cli"
)

// BuildModelDownloadClient builds a fail-closed consent-enforcing HTTP client
// for explicit CLI model downloads.
func BuildModelDownloadClient(ctx context.Context, cfgPathArg, dataDirArg, libraryIDArg, appVersion string) (context.Context, *http.Client, error) {
	return resident.BuildModelDownloadClient(ctx, cfgPathArg, dataDirArg, libraryIDArg, appVersion)
}

// Options configures the headless resident `armari serve` runner.
type Options struct {
	Auto            bool
	Version         string
	AppVersion      string
	AppNotices      string
	IdleTimeout     time.Duration
	DrainLinger     time.Duration
	StandbyInterval time.Duration
	HTTPListen      string
	RemoteListen    string
	AllowNetworkFS  bool
}

// NewCommand constructs the `armari serve` Cobra subcommand.
func NewCommand(contractReg *op.Registry, global *cli.GlobalFlags, appVersion, appNotices string) *cobra.Command {
	var (
		auto            bool
		version         string
		idleTimeout     time.Duration
		drainLinger     time.Duration
		standbyInterval time.Duration
		httpListen      string
		remoteListen    string
		allowNetworkFS  bool
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the headless resident armari daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return Run(cmd.Context(), contractReg, global, Options{
				Auto:            auto,
				Version:         version,
				AppVersion:      appVersion,
				AppNotices:      appNotices,
				IdleTimeout:     idleTimeout,
				DrainLinger:     drainLinger,
				StandbyInterval: standbyInterval,
				HTTPListen:      httpListen,
				RemoteListen:    remoteListen,
				AllowNetworkFS:  allowNetworkFS,
			})
		},
	}
	f := cmd.Flags()
	f.BoolVar(&auto, "auto", false, "run as an auto-started windowless daemon")
	f.StringVar(&version, "version", "", "override daemon version")
	f.DurationVar(&idleTimeout, "idle-timeout", 0, "override idle exit timeout for --auto")
	f.DurationVar(&drainLinger, "drain-linger", 0, "override initial 503 drain linger")
	f.DurationVar(&standbyInterval, "standby-interval", 0, "override standby retry interval when another daemon is active")
	f.StringVar(&httpListen, "http-listen", "", "override loopback HTTP API/MCP listen address")
	f.StringVar(&remoteListen, "remote-listen", "", "override remote HTTPS/reverse-proxy listen address")
	f.BoolVar(&allowNetworkFS, "allow-network-fs", false, "allow SQLite data directory on NFS/SMB network filesystems")
	return cmd
}

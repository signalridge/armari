package mcpserver

import (
	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
)

// CommandOptions configures the `armari mcp` Cobra command.
type CommandOptions struct {
	Version     string
	BaseOptions func() StdioOptions
}

// NewCommand constructs the `armari mcp` stdio thin-client Cobra command.
func NewCommand(contractReg *op.Registry, opts CommandOptions) *cobra.Command {
	var (
		logFile string
	)
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the stdio MCP thin client forwarding to the resident daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var stdioOpts StdioOptions
			if opts.BaseOptions != nil {
				stdioOpts = opts.BaseOptions()
			}
			if stdioOpts.Version == "" {
				stdioOpts.Version = opts.Version
			}
			if stdioOpts.SourceURL == "" {
				stdioOpts.SourceURL = config.ReadEffectiveSourceURL(stdioOpts.ConfigPath)
			}
			stdioOpts.LogFile = logFile
			return RunRegistryStdio(cmd.Context(), contractReg, stdioOpts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&logFile, "log-file", "", "path to MCP log file (stdout is reserved for MCP protocol)")
	return cmd
}

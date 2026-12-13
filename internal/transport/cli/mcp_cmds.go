package cli

import (
	"github.com/spf13/cobra"

	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
)

func addMCPCommand(root *cobra.Command, opts Options, flags *GlobalFlags) {
	root.AddCommand(mcpserver.NewCommand(opts.Registry, mcpserver.CommandOptions{
		Version: opts.Version,
		BaseOptions: func() mcpserver.StdioOptions {
			return mcpserver.StdioOptions{
				DataDir:    flags.DataDir,
				RuntimeDir: flags.RuntimeDir,
				Library:    flags.Library,
				LibraryDir: flags.LibraryDir,
				ConfigPath: flags.ConfigPath,
				Version:    opts.Version,
			}
		},
	}))
}

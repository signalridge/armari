// Command armari is a local-first literature manager.
//
// Without arguments it starts the desktop app (or prints CLI help on headless
// Linux without a display). Subcommands run via the registry-driven Cobra CLI
// thin client, resident daemon host (`serve`), stdio MCP client (`mcp`),
// library management, backup, restore, and eval. See spec.md §3, §11, §21, §23.
package main

import (
	"context"
	_ "embed"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/procguard"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/desktop"
	"github.com/signalridge/armari/internal/transport/serve"
)

var appVersion = "0.0.0-dev"

func resolveAppVersion(injected string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	v := strings.TrimSpace(injected)
	if v != "" && v != "0.0.0-dev" {
		return v
	}
	if readBuildInfo != nil {
		if info, ok := readBuildInfo(); ok && info != nil {
			mv := strings.TrimSpace(info.Main.Version)
			if mv != "" && mv != "(devel)" {
				return strings.TrimPrefix(mv, "v")
			}
		}
	}
	return "0.0.0-dev"
}

//go:embed THIRD_PARTY_NOTICES.md
var embeddedThirdPartyNotices string

func main() {
	procguard.ExitWithParent()
	pdftext.MaybeRunWorker()
	ver := resolveAppVersion(appVersion, debug.ReadBuildInfo)

	args := os.Args[1:]
	if hasHealthcheckSubcommand(args) {
		os.Exit(cli.RunHealthcheck(context.Background(), cli.Options{
			Version: ver,
		}, args))
	}
	if len(args) == 0 {
		if isHeadlessNoDisplay() {
			os.Exit(runCLI([]string{"--help"}, ver))
		}
		if err := desktop.Run(embeddedThirdPartyNotices); err != nil {
			cli.PrintError(err)
			os.Exit(1)
		}
		return
	}

	if shouldLaunchDesktopArgs(args) {
		if err := desktop.Run(embeddedThirdPartyNotices); err != nil {
			cli.PrintError(err)
			os.Exit(1)
		}
		return
	}

	if code := runCLI(args, ver); code != 0 {
		os.Exit(code)
	}
}

func isHeadlessNoDisplay() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	return strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == ""
}

func shouldLaunchDesktopArgs(args []string) bool {
	if len(args) == 0 {
		return true
	}
	first := args[0]
	if strings.HasPrefix(first, "-") {
		return strings.HasPrefix(first, "-psn_") && shell.ShouldLaunchDesktop(args)
	}
	if shell.IsSubcommand(first) || isBuiltinCLICommand(first) {
		return false
	}
	return shell.ShouldLaunchDesktop(args)
}

func isBuiltinCLICommand(name string) bool {
	switch name {
	case "serve", "mcp", "daemon", "healthcheck", "library", "config", "embed", "doctor", "backup", "restore", "eval", "help", "completion":
		return true
	}
	reg, err := ops.ContractRegistry()
	if err != nil {
		return false
	}
	for _, entry := range reg.List() {
		if noun, _, ok := op.ParseName(entry.Spec.Name); ok && noun == name {
			return true
		}
		for _, mapping := range entry.Spec.CLICommands {
			if mapping.Noun == name {
				return true
			}
		}
	}
	return false
}

func runCLI(args []string, ver string) int {
	reg, err := ops.ContractRegistry()
	if err != nil {
		cli.PrintError(err)
		return errs.CLIExitCode(err)
	}

	return cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Version:  ver,
		ModelDownloadClient: func(ctx context.Context, flags *cli.GlobalFlags) (context.Context, *http.Client, error) {
			return serve.BuildModelDownloadClient(ctx, flags.ConfigPath, flags.DataDir, flags.Library, ver)
		},
		ExtraCommands: func(root *cobra.Command, flags *cli.GlobalFlags) {
			root.AddCommand(serve.NewCommand(reg, flags, ver, embeddedThirdPartyNotices))
		},
	}, args)
}

func hasHealthcheckSubcommand(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return i+1 < len(args) && args[i+1] == "healthcheck"
		}
		switch a {
		case "-L", "--library", "--library-dir", "--config", "--data", "--runtime-dir":
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a == "healthcheck"
	}
	return false
}

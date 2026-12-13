package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
)

func addDaemonCommands(root *cobra.Command, opts Options, flags *GlobalFlags) {
	daemonCmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the resident armari daemon",
		Args:  cobra.ArbitraryArgs,
		RunE:  RunParentHelpOrUnknown,
	}

	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start the resident daemon if not already running",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			rep, err := daemon.StartDaemon(cmd.Context(), buildDaemonClientOptions(opts, flags))
			if err != nil {
				return err
			}
			raw, err := op.Marshal(rep)
			if err != nil {
				return err
			}
			return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, raw)
		},
	}

	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the running resident daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := daemon.StopDaemon(cmd.Context(), buildDaemonClientOptions(opts, flags)); err != nil {
				return err
			}
			raw, err := op.Marshal(map[string]any{"stopped": true})
			if err != nil {
				return err
			}
			return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, raw)
		},
	}

	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart the resident daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			rep, err := daemon.RestartDaemon(cmd.Context(), buildDaemonClientOptions(opts, flags))
			if err != nil {
				return err
			}
			raw, err := op.Marshal(rep)
			if err != nil {
				return err
			}
			return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, raw)
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show resident daemon status (exits 0 with running:false when stopped)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rep, err := daemon.DaemonStatus(cmd.Context(), buildDaemonClientOptions(opts, flags))
			if err != nil {
				return err
			}
			raw, err := op.Marshal(rep)
			if err != nil {
				return err
			}
			return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, raw)
		},
	}

	daemonCmd.AddCommand(startCmd, stopCmd, restartCmd, statusCmd)
	root.AddCommand(daemonCmd)
}

func addHealthcheckCommand(root *cobra.Command, opts Options, flags *GlobalFlags) {
	cmd := &cobra.Command{
		Use:   "healthcheck",
		Short: "Check whether the resident daemon is ready without starting it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clientOpts := buildDaemonClientOptions(opts, flags)
			ready, err := daemon.CheckReady(cmd.Context(), clientOpts.RuntimeDir)
			if err != nil {
				return errs.Wrap(errs.CodeInternal, fmt.Sprintf("daemon healthcheck failed: %v", err), err)
			}
			raw, err := op.Marshal(ready)
			if err != nil {
				return err
			}
			return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, raw)
		},
	}
	root.AddCommand(cmd)
}

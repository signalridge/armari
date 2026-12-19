package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

func addLibraryCommands(root *cobra.Command, opts Options, flags *GlobalFlags) {
	libCmd := &cobra.Command{
		Use:   "library",
		Short: "Initialize and manage local library storage",
		Args:  cobra.ArbitraryArgs,
		RunE:  RunParentHelpOrUnknown,
	}
	var allowNetworkFS bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize a new empty armari library in the data directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dataDir := ResolveDataDir(flags)
			if dataDir == "" {
				return errs.New(errs.CodeInvalidArgument, "data directory is required")
			}
			absData, err := filepath.Abs(dataDir)
			if err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "resolve data directory", err)
			}
			if !allowNetworkFS {
				if err := store.CheckNotNetworkFS(absData); err != nil {
					return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
				}
			}

			libName := strings.TrimSpace(flags.Library)
			if libName == "" {
				libName = resident.DefaultLibraryName
			}
			appVer := strings.TrimSpace(opts.Version)

			dev, err := device.Open(cmd.Context(), absData, device.Options{AppVersion: appVer})
			if err != nil {
				if errors.Is(err, store.ErrSchemaMismatch) || errors.Is(err, device.ErrSchemaMismatch) {
					return errs.Wrap(errs.CodeSchemaMismatch, err.Error(), err)
				}
				return errs.Wrap(errs.CodeUnavailable, "open device database", err)
			}
			defer dev.Close()

			binding, err := resident.InitLibrary(cmd.Context(), dev, resident.InitLibraryInput{
				DataDir:    absData,
				Name:       libName,
				LibraryDir: flags.LibraryDir,
				AppVersion: appVer,
			})
			if err != nil {
				return err
			}
			dbDir := filepath.Dir(binding.DBPath)
			absLibDir := binding.AttachmentDir
			libUUID := binding.LibraryUUID

			cloudSynced := config.IsCloudSyncedDir(absLibDir)
			if flags.JSON {
				result := map[string]any{
					"initialized": true,
					"dataDir":     dbDir,
					"libraryDir":  absLibDir,
					"bindingId":   binding.ID,
					"name":        libName,
					"libraryUuid": libUUID,
				}
				if cloudSynced {
					result["warning"] = config.CloudSyncWarning
				}
				out, merr := op.Marshal(result)
				if merr != nil {
					return merr
				}
				_, _ = cmd.OutOrStdout().Write(append(out, '\n'))
				return nil
			}
			if !flags.Quiet {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "initialized library at %s (attachments: %s)\n", dbDir, absLibDir)
			}
			if cloudSynced {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", config.CloudSyncWarning)
			}
			return nil
		},
	}
	initCmd.Flags().BoolVar(&allowNetworkFS, "allow-network-fs", false, "allow initializing SQLite data directory on NFS/SMB network filesystems")
	libCmd.AddCommand(initCmd)
	libCmd.AddCommand(newLibrarySyncOrganizedCmd(opts, flags))
	root.AddCommand(libCmd)
}

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

func addBackupCommands(root *cobra.Command, opts Options, flags *GlobalFlags) {
	root.AddCommand(newBackupCmd(opts, flags))
	root.AddCommand(newRestoreCmd(opts, flags))
}

func hasInitializedStoreAt(dataDir string) bool {
	if strings.TrimSpace(dataDir) == "" {
		return false
	}
	for _, name := range []string{"armari.db", "device.db"} {
		fi, err := os.Stat(filepath.Join(dataDir, name))
		if err == nil && fi.Size() > 0 {
			return true
		}
	}
	return false
}

func newBackupCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var (
		includeLinked bool
		destFlag      string
	)
	cmd := &cobra.Command{
		Use:   "backup [dest-dir]",
		Short: "Back up a library database and files via the resident daemon (dest-dir must not exist yet)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dest := strings.TrimSpace(destFlag)
			if len(args) > 0 {
				if dest != "" {
					return errs.New(errs.CodeInvalidArgument, "specify destination either as argument or --dest, not both")
				}
				dest = strings.TrimSpace(args[0])
			}
			if dest == "" {
				return errs.New(errs.CodeInvalidArgument, "backup destination directory is required")
			}
			absDest, err := filepath.Abs(dest)
			if err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "resolve destination path", err)
			}

			client, err := daemon.EnsureRunning(cmd.Context(), payloadLibraryDirOptions(opts, flags))
			if err != nil {
				return err
			}
			defer client.Close()

			appVer := strings.TrimSpace(opts.Version)
			if appVer == "" {
				appVer = "0.1.0"
			}
			payload, err := json.Marshal(daemon.ResidentBackupRequest{
				DestDir:       absDest,
				LibraryDir:    strings.TrimSpace(flags.LibraryDir),
				IncludeLinked: includeLinked,
				AppVersion:    appVer,
			})
			if err != nil {
				return err
			}
			out, err := client.Invoke(cmd.Context(), daemon.Caller{
				Transport: string(op.TransportCLI),
				LibraryID: strings.TrimSpace(flags.Library),
				Subject:   "local-owner",
				ClientID:  "armari-cli",
			}, "resident.backup", payload)
			if err != nil {
				return err
			}
			if flags.JSON {
				_, _ = cmd.OutOrStdout().Write(append(out, '\n'))
				return nil
			}
			if !flags.Quiet {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "backup completed: %s\n", absDest)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&includeLinked, "include-linked", false, "copy linked attachments into the backup")
	f.StringVar(&destFlag, "dest", "", "backup destination directory (must not exist yet)")
	return cmd
}

func newRestoreCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "restore <backup-dir> <new-data-dir>",
		Short: "Restore a library backup into an empty directory",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			backupDir, err := filepath.Abs(strings.TrimSpace(args[0]))
			if err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "resolve backup dir", err)
			}
			newDataDir, err := filepath.Abs(strings.TrimSpace(args[1]))
			if err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "resolve new data dir", err)
			}

			dataDir := ResolveDataDir(flags)
			rtDir := ResolveRuntimeDir(flags, dataDir)
			hasLib := hasInitializedStoreAt(dataDir)
			liveClient, _, derr := daemon.Discover(cmd.Context(), rtDir)
			if derr == nil && liveClient != nil {
				_ = liveClient.Close()
			}

			// When no active library exists at dataDir and no resident daemon is
			// running, run restore directly in-process so uninitialized machines
			// can restore a backup without starting a daemon.
			if !hasLib && errors.Is(derr, daemon.ErrNotRunning) {
				targetLibDir := strings.TrimSpace(flags.LibraryDir)
				if targetLibDir == "" {
					targetLibDir = filepath.Join(newDataDir, "library")
				}
				if rerr := store.Restore(cmd.Context(), backupDir, newDataDir, store.RestoreOptions{
					LibraryDir:    targetLibDir,
					ActiveDataDir: dataDir,
				}); rerr != nil {
					if errors.Is(rerr, store.ErrSchemaMismatch) {
						return errs.Wrap(errs.CodeSchemaMismatch, fmt.Sprintf("restore failed: backup schema does not match this armari version: %v", rerr), rerr)
					}
					return errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("restore into %s failed: %v (ensure the backup directory is valid and the target directory is empty)", newDataDir, rerr), rerr)
				}
				out, merr := json.Marshal(map[string]any{
					"ok":         true,
					"newDataDir": newDataDir,
					"libraryDir": targetLibDir,
				})
				if merr != nil {
					return merr
				}
				if flags.JSON {
					_, _ = cmd.OutOrStdout().Write(append(out, '\n'))
					return nil
				}
				if !flags.Quiet {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "restored into %s\n", newDataDir)
				}
				return nil
			}

			client, err := daemon.EnsureRunning(cmd.Context(), payloadLibraryDirOptions(opts, flags))
			if err != nil {
				return err
			}
			defer client.Close()

			payload, err := json.Marshal(daemon.ResidentRestoreRequest{
				BackupDir:  backupDir,
				NewDataDir: newDataDir,
				LibraryDir: strings.TrimSpace(flags.LibraryDir),
			})
			if err != nil {
				return err
			}
			out, err := client.Invoke(cmd.Context(), daemon.Caller{
				Transport: string(op.TransportCLI),
				LibraryID: strings.TrimSpace(flags.Library),
				Subject:   "local-owner",
				ClientID:  "armari-cli",
			}, "resident.restore", payload)
			if err != nil {
				return err
			}
			if flags.JSON {
				_, _ = cmd.OutOrStdout().Write(append(out, '\n'))
				return nil
			}
			if !flags.Quiet {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "restored into %s\n", newDataDir)
			}
			return nil
		},
	}
}

// payloadLibraryDirOptions builds daemon client options for commands where
// --library-dir is a request payload (the backup source or the restore target),
// not a request to reconfigure the daemon, so the running-daemon check is off.
func payloadLibraryDirOptions(opts Options, flags *GlobalFlags) daemon.ClientOptions {
	co := buildDaemonClientOptions(opts, flags)
	co.LibraryDir = ""
	return co
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

type offlineLibraryTarget struct {
	DataDir    string
	DBDir      string
	LibraryDir string
}

// resolveOfflineLibraryTarget refuses execution while a resident daemon is running
// and resolves the target library's DB directory and attachment directory.
func resolveOfflineLibraryTarget(ctx context.Context, opts Options, flags *GlobalFlags, readOnly bool) (offlineLibraryTarget, error) {
	dataDir := ResolveDataDir(flags)
	if dataDir == "" {
		return offlineLibraryTarget{}, errs.New(errs.CodeInvalidArgument, "data directory is required")
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return offlineLibraryTarget{}, errs.Wrap(errs.CodeInvalidArgument, "resolve data directory", err)
	}
	rtDir := ResolveRuntimeDir(flags, absData)

	// Guard: refuse offline SQLite write commands while a resident daemon is alive.
	if client, _, dErr := daemon.Discover(ctx, rtDir); dErr == nil && client != nil {
		_ = client.Close()
		return offlineLibraryTarget{}, errs.New(
			errs.CodeConflict,
			"resident daemon is currently running; stop it (`armari daemon stop`) before running offline commands",
		)
	}

	dbDir := absData
	libDir := strings.TrimSpace(flags.LibraryDir)

	devDBPath := filepath.Join(absData, device.DBFileName)
	selector := strings.TrimSpace(flags.Library)
	if _, statErr := os.Stat(devDBPath); statErr == nil {
		var (
			dev     *device.Store
			openErr error
		)
		if readOnly {
			dev, openErr = device.OpenExisting(ctx, absData, device.Options{AppVersion: strings.TrimSpace(opts.Version)})
		} else {
			dev, openErr = device.Open(ctx, absData, device.Options{AppVersion: strings.TrimSpace(opts.Version)})
		}
		if openErr != nil {
			return offlineLibraryTarget{}, errs.Wrap(errs.CodeUnavailable, "open device database", openErr)
		}
		defer func() { _ = dev.Close() }()

		var binding device.LibraryBinding
		if selector != "" {
			b, gErr := dev.GetLibrary(ctx, selector)
			if gErr != nil {
				if errors.Is(gErr, device.ErrNotFound) {
					return offlineLibraryTarget{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q not found", selector))
				}
				return offlineLibraryTarget{}, errs.Wrap(errs.CodeUnavailable, "lookup library binding", gErr)
			}
			binding = b
		} else {
			libs, lErr := dev.ListLibraries(ctx)
			if lErr != nil {
				return offlineLibraryTarget{}, errs.Wrap(errs.CodeUnavailable, "list libraries", lErr)
			}
			switch len(libs) {
			case 0:
			case 1:
				binding = libs[0]
			default:
				// P2-5: prefer the library whose DB sits directly in absData;
				// otherwise fail loudly instead of silently picking libs[0].
				var matched []device.LibraryBinding
				cleanData := filepath.Clean(absData)
				for _, lb := range libs {
					if filepath.Clean(filepath.Dir(lb.DBPath)) == cleanData {
						matched = append(matched, lb)
					}
				}
				if len(matched) == 1 {
					binding = matched[0]
				} else {
					return offlineLibraryTarget{}, errs.New(
						errs.CodeInvalidArgument,
						fmt.Sprintf("multiple libraries registered (%d); specify --library <id> to choose target library", len(libs)),
					)
				}
			}
		}
		if binding.DBPath != "" {
			dbDir = filepath.Dir(binding.DBPath)
			if libDir == "" {
				libDir = binding.AttachmentDir
			}
		}
	} else if selector != "" {
		return offlineLibraryTarget{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q not found (no device registry in %s)", selector, absData))
	}

	if libDir == "" {
		libDir = filepath.Join(dbDir, "files")
	}
	dbPath := filepath.Join(dbDir, "armari.db")
	if _, statErr := os.Stat(dbPath); statErr != nil {
		if os.IsNotExist(statErr) {
			return offlineLibraryTarget{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library database not found at %s", dbPath))
		}
		return offlineLibraryTarget{}, errs.Wrap(errs.CodeUnavailable, "stat library database", statErr)
	}

	return offlineLibraryTarget{
		DataDir:    absData,
		DBDir:      dbDir,
		LibraryDir: libDir,
	}, nil
}

// attachIndexOfflineFlags extends `armari index rebuild` with offline parallel
// rebuild flags without altering the online `index.rebuild` op contract.
func attachIndexOfflineFlags(cmd *cobra.Command, opts Options, flags *GlobalFlags) {
	var (
		offline       bool
		excludeVenues []string
		workers       int
		dropDerived   bool
		retryFailed   bool
		semantic      bool
	)

	cmd.Flags().BoolVar(&offline, "offline", false, "run high-throughput parallel rebuild directly on SQLite (requires daemon stopped)")
	cmd.Flags().StringSliceVar(&excludeVenues, "exclude-venue", nil, "comma-separated venue tokens to skip during offline rebuild (e.g. ICASSP,TASLP)")
	cmd.Flags().IntVar(&workers, "workers", resident.DefaultOfflineRebuildWorkers(), "number of parallel PDFium parser workers in offline mode")
	cmd.Flags().BoolVar(&dropDerived, "drop-derived", false, "clear builtin paper_docs, paper_embeddings and VACUUM before offline rebuild (preserves cloud parses)")
	cmd.Flags().BoolVar(&retryFailed, "retry-failed", false, "re-parse attachments whose existing paper_docs row has status='failed'")
	cmd.Flags().BoolVar(&semantic, "semantic", false, "explicitly enable (--semantic=true) or disable (--semantic=false) per-library paper embeddings")

	origRunE := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if !offline {
			for _, name := range []string{"exclude-venue", "workers", "drop-derived", "retry-failed", "semantic"} {
				if c.Flags().Changed(name) {
					return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("flag --%s requires --offline", name))
				}
			}
			return origRunE(c, args)
		}
		if err := validateExplicitConfigFile(flags); err != nil {
			return err
		}
		if flags.DryRun {
			return errs.New(errs.CodeUnsupported, "offline index rebuild does not support --dry-run")
		}
		target, err := resolveOfflineLibraryTarget(c.Context(), opts, flags, false)
		if err != nil {
			return err
		}

		var semPtr *bool
		if c.Flags().Changed("semantic") {
			v := semantic
			semPtr = &v
		}

		var progressFn func(resident.OfflineRebuildProgress)
		if !flags.JSON && !flags.Quiet {
			progressFn = func(p resident.OfflineRebuildProgress) {
				_, _ = fmt.Fprintf(
					opts.Stderr,
					"[offline-rebuild:%s] %d/%d (ok=%d fail=%d embedded=%d, %.1fs)\n",
					p.Stage, p.Done, p.Total, p.ParsedOK, p.Failed, p.Embedded, p.ElapsedSec,
				)
			}
		}

		rep, err := resident.RunOfflineRebuild(c.Context(), resident.OfflineRebuildOptions{
			DBDir:         target.DBDir,
			LibraryDir:    target.LibraryDir,
			DataDir:       target.DataDir,
			ConfigPath:    flags.ConfigPath,
			Workers:       workers,
			ExcludeVenues: excludeVenues,
			DropDerived:   dropDerived,
			RetryFailed:   retryFailed,
			Semantic:      semPtr,
			Progress:      progressFn,
		})
		if err != nil {
			return err
		}

		return writeJSONOrHuman(flags, opts.Stdout, rep, func() error {
			_, wErr := fmt.Fprintf(
				opts.Stdout,
				"offline rebuild complete: parsed=%d failed=%d fresh=%d excluded=%d missing=%d embedded=%d semantic=%v (%d ms)\n",
				rep.ParsedOK, rep.ParseFailed, rep.SkippedFresh, rep.SkippedExcluded,
				rep.SkippedMissing, rep.Embedded, rep.SemanticEnabled, rep.ElapsedMS,
			)
			return wErr
		})
	}
}

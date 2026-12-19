package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/resident"
)

func newLibrarySyncOrganizedCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var (
		csvPath       string
		rootDir       string
		linkMode      string
		role          string
		createMissing bool
	)

	cmd := &cobra.Command{
		Use:   "sync-organized",
		Short: "Sync pre-organized PDF files from a CSV manifest into the library's attachments table (offline)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			target, err := resolveOfflineLibraryTarget(c.Context(), opts, flags, flags.DryRun)
			if err != nil {
				return err
			}

			rep, err := resident.RunOrganizedCSVSync(c.Context(), resident.OrganizedSyncOptions{
				DBDir:         target.DBDir,
				LibraryDir:    target.LibraryDir,
				CSVPath:       csvPath,
				RootDir:       rootDir,
				LinkMode:      linkMode,
				Role:          role,
				CreateMissing: createMissing,
				DryRun:        flags.DryRun,
			})
			if err != nil {
				return err
			}

			return writeJSONOrHuman(flags, opts.Stdout, rep, func() error {
				prefix := "organized sync complete"
				if rep.DryRun {
					prefix = "organized sync dry-run"
				}
				_, wErr := fmt.Fprintf(
					opts.Stdout,
					"%s: rows=%d matched=%d created=%d inserted=%d updated=%d unchanged=%d missingFile=%d noPaper=%d (%d ms)\n",
					prefix, rep.RowsTotal, rep.Matched, rep.PapersCreated,
					rep.Inserted, rep.Updated, rep.Unchanged,
					rep.SkippedMissingFile, rep.SkippedNoPaper, rep.ElapsedMS,
				)
				return wErr
			})
		},
	}

	cmd.Flags().StringVar(&csvPath, "csv", "", "path to organized-files CSV manifest (required)")
	cmd.Flags().StringVar(&rootDir, "root", "", "base directory for resolving relative paths in the CSV (defaults to CSV directory)")
	cmd.Flags().StringVar(&linkMode, "link-mode", "linked", "attachment link mode: linked or managed")
	cmd.Flags().StringVar(&role, "role", "main", "default attachment role: main, supplement, or other")
	cmd.Flags().BoolVar(&createMissing, "create-missing", false, "create missing paper rows when a CSV row includes a title")
	return cmd
}

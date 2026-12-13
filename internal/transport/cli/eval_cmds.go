package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/eval/metadataeval"
	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/platform/errs"
)

func addEvalCommands(root *cobra.Command, flags *GlobalFlags) {
	evalCmd := &cobra.Command{
		Use:   "eval",
		Short: "Run retrieval quality/performance and metadata evaluation suites",
		Args:  cobra.ArbitraryArgs,
		RunE:  RunParentHelpOrUnknown,
	}

	var (
		mode             string
		papers           int
		fulltext         int
		chunksPaper      int
		dim              int
		iters            int
		dbPath           string
		reuseDB          bool
		datasetPath      string
		ollamaURL        string
		ollamaModel      string
		embedURL         string
		embedModel       string
		embedAPIKey      string
		allowNonLoopback bool
	)
	searchCmd := &cobra.Command{
		Use:   "search",
		Short: "Evaluate retrieval quality and latency targets",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch mode {
			case "all", "quality", "perf":
			default:
				return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid --mode %q (want all, quality, or perf)", mode))
			}
			if reuseDB && strings.TrimSpace(dbPath) == "" {
				return errs.New(errs.CodeInvalidArgument, "--reuse-db requires --db")
			}
			if reuseDB && strings.TrimSpace(datasetPath) != "" {
				return errs.New(errs.CodeInvalidArgument, "--reuse-db cannot be combined with --dataset")
			}
			if strings.TrimSpace(dbPath) != "" {
				if reuseDB {
					if _, err := os.Stat(dbPath); err != nil {
						if os.IsNotExist(err) {
							return errs.New(errs.CodeNotFound, fmt.Sprintf("database does not exist: %s", dbPath))
						}
						return errs.Wrap(errs.CodeInvalidArgument, "stat --db", err)
					}
				} else if _, err := os.Stat(dbPath); err == nil {
					return errs.New(errs.CodeAlreadyExists, fmt.Sprintf("database %s already exists; pass --reuse-db or use a new path", dbPath))
				}
			}

			apiKey := strings.TrimSpace(embedAPIKey)
			if apiKey == "" {
				apiKey = os.Getenv("ARMARI_EMBED_API_KEY")
			}

			rep, err := searcheval.Run(cmd.Context(), searcheval.Options{
				Mode:             mode,
				Papers:           papers,
				Fulltext:         fulltext,
				ChunksPaper:      chunksPaper,
				Dim:              dim,
				Iters:            iters,
				DBPath:           dbPath,
				ReuseDB:          reuseDB,
				DatasetPath:      datasetPath,
				OllamaURL:        ollamaURL,
				OllamaModel:      ollamaModel,
				EmbedURL:         embedURL,
				EmbedModel:       embedModel,
				EmbedAPIKey:      apiKey,
				AllowNonLoopback: allowNonLoopback,
			})
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return errs.Wrap(errs.CodeNotFound, err.Error(), err)
				}
				return errs.Wrap(errs.CodeInternal, err.Error(), err)
			}
			if flags.JSON {
				raw, merr := json.MarshalIndent(rep, "", "  ")
				if merr != nil {
					return errs.Wrap(errs.CodeInternal, "encode search eval JSON", merr)
				}
				_, werr := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", raw)
				return werr
			}
			if !flags.Quiet {
				searcheval.PrintReport(cmd.OutOrStdout(), rep)
			}
			return nil
		},
	}
	sf := searchCmd.Flags()
	sf.StringVar(&mode, "mode", "all", "evaluation mode: all, quality, perf")
	sf.IntVar(&papers, "papers", 10_000, "total papers in generated standard library")
	sf.IntVar(&fulltext, "fulltext", 5_000, "papers with fulltext chunks")
	sf.IntVar(&chunksPaper, "chunks-per-paper", 80, "chunks per fulltext paper")
	sf.IntVar(&dim, "dim", 0, "embedding vector dimension (0 = model default, or 256 for synthetic)")
	sf.IntVar(&iters, "iters", 40, "iterations per latency benchmark")
	sf.StringVar(&dbPath, "db", "", "optional SQLite DB path (defaults to temp dir removed on exit)")
	sf.BoolVar(&reuseDB, "reuse-db", false, "reuse existing --db without regenerating")
	sf.StringVar(&datasetPath, "dataset", "", "optional external JSON dataset file (LitSearch/custom)")
	sf.StringVar(&ollamaURL, "ollama-url", "", "optional Ollama base URL for quality seeding and/or perf timing")
	sf.StringVar(&ollamaModel, "ollama-model", "", "Ollama embedding model name")
	sf.StringVar(&embedURL, "embed-url", "", "optional OpenAI-compatible base URL (/v1/embeddings) for quality seeding and/or perf timing")
	sf.StringVar(&embedModel, "embed-model", "", "OpenAI-compatible embedding model name")
	sf.StringVar(&embedAPIKey, "embed-api-key", "", "optional Bearer API key for --embed-url (falls back to ARMARI_EMBED_API_KEY)")
	sf.BoolVar(&allowNonLoopback, "allow-non-loopback", false, "allow non-loopback --ollama-url / --embed-url endpoints")

	var testdataDir string
	metadataCmd := &cobra.Command{
		Use:   "metadata",
		Short: "Evaluate offline scrape pipeline against recorded metadata fixtures",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir := strings.TrimSpace(testdataDir)
			if dir == "" {
				dir = metadataeval.DefaultTestdataDir()
			}
			ds, err := metadataeval.LoadDataset(dir)
			if err != nil {
				if os.IsNotExist(err) {
					return errs.Wrap(errs.CodeNotFound, fmt.Sprintf("metadata dataset not found in %s", dir), err)
				}
				return errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("load metadata dataset %s", dir), err)
			}
			rep, err := metadataeval.EvaluateDataset(cmd.Context(), ds, dir)
			if err != nil {
				return errs.Wrap(errs.CodeInternal, "evaluate metadata dataset", err)
			}
			if !rep.MeetsTargets() {
				return errs.New(errs.CodeInternal, fmt.Sprintf(
					"metadata eval failed targets: allFourRate=%.3f falseAutoMatches=%d",
					rep.AllFourRate, rep.FalseAutoMatches,
				)).WithDetail("report", rep)
			}
			if flags.JSON {
				raw, merr := json.MarshalIndent(rep, "", "  ")
				if merr != nil {
					return errs.Wrap(errs.CodeInternal, "encode metadata eval JSON", merr)
				}
				_, werr := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", raw)
				return werr
			}
			if !flags.Quiet {
				metadataeval.PrintReport(cmd.OutOrStdout(), rep)
			}
			return nil
		},
	}
	metadataCmd.Flags().StringVar(&testdataDir, "testdata", "", "path to testdata/metadata")

	evalCmd.AddCommand(searchCmd, metadataCmd)
	root.AddCommand(evalCmd)
}

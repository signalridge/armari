// Command search evaluates retrieval quality (§9.5) and 10k-paper / 400k-chunk
// latency targets (§9.6) for internal/domain/search.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/domain/embed"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fatalf("%v", err)
	}
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("eval/search", flag.ContinueOnError)
	var (
		mode             = fs.String("mode", "all", "evaluation mode: all, quality, perf")
		papers           = fs.Int("papers", 10_000, "total papers in generated standard library")
		fulltext         = fs.Int("fulltext", 5_000, "papers with fulltext chunks")
		chunksPaper      = fs.Int("chunks-per-paper", 80, "chunks per fulltext paper")
		dim              = fs.Int("dim", 0, "embedding vector dimension (0 = model default, or 256 for synthetic)")
		iters            = fs.Int("iters", 40, "iterations per latency benchmark")
		dbPath           = fs.String("db", "", "optional SQLite DB path (defaults to temp dir removed on exit)")
		reuseDB          = fs.Bool("reuse-db", false, "reuse existing --db without regenerating")
		datasetPath      = fs.String("dataset", "", "optional external JSON dataset file or directory (LitSearch/bilingual_arxiv)")
		distractors      = fs.String("distractors", "", "optional distractor manifest (eval/datasets/bilingual_arxiv/distractors.json): extra unlabeled papers added to the corpus")
		distractorChunks = fs.String("distractor-chunks", "", "chunk cache directory with <arxiv_id>.json per distractor (written by parse_pdfs.go; required with -distractors)")
		builtinProfile   = fs.String("builtin-profile", "", "optional built-in embedding profile: fast (potion), quality (e5-small), max (bge-m3)")
		vaultRoot        = fs.String("vault-root", "", "optional modelstore vault root directory (or ARMARI_MODELS_DIR)")
		downloadModels   = fs.Bool("download-models", false, "download missing built-in models to --vault-root via modelstore")
		rerank           = fs.Bool("rerank", false, "enable built-in bge-reranker-base cross-encoder reranking")
		rerankModel      = fs.String("rerank-model", "", "optional built-in reranker model ID")
		rerankTopK       = fs.Int("rerank-top-k", 0, "number of top fused candidates to rerank (default 10, max 30)")
		compareProfiles  = fs.String("compare", "", "comma-separated profile comparison list (e.g. fast,quality,max,fast+rerank,quality+rerank,max+rerank)")
		queryIDs         = fs.String("query-ids", "", "optional comma-separated query IDs subset to evaluate")
		queryLimit       = fs.Int("query-limit", 0, "optional cap on number of queries (balanced across languages when > 0)")
		ollamaURL        = fs.String("ollama-url", "", "optional Ollama base URL for quality seeding and/or perf timing")
		ollamaModel      = fs.String("ollama-model", embed.DefaultModelName, "Ollama embedding model name")
		embedURL         = fs.String("embed-url", "", "optional OpenAI-compatible base URL (/v1/embeddings) for quality seeding and/or perf timing")
		embedModel       = fs.String("embed-model", embed.DefaultModelName, "OpenAI-compatible embedding model name")
		embedAPIKey      = fs.String("embed-api-key", "", "optional Bearer API key for -embed-url (falls back to ARMARI_EMBED_API_KEY)")
		allowNonLoopback = fs.Bool("allow-non-loopback", false, "allow non-loopback -ollama-url / -embed-url / -download-models endpoints")
		jsonOut          = fs.Bool("json", false, "emit JSON report")
		jsonFile         = fs.String("json-out", "", "optional file path to write JSON report")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	apiKey := *embedAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("ARMARI_EMBED_API_KEY")
	}

	var compareList []string
	for _, part := range strings.Split(*compareProfiles, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			compareList = append(compareList, trimmed)
		}
	}
	var queryIDList []string
	for _, part := range strings.Split(*queryIDs, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			queryIDList = append(queryIDList, trimmed)
		}
	}

	rep, err := searcheval.Run(ctx, searcheval.Options{
		Mode:             *mode,
		Papers:           *papers,
		Fulltext:         *fulltext,
		ChunksPaper:      *chunksPaper,
		Dim:              *dim,
		Iters:            *iters,
		DBPath:           *dbPath,
		ReuseDB:          *reuseDB,
		DatasetPath:      *datasetPath,
		Distractors:      searcheval.DistractorSpec{ManifestPath: *distractors, ChunksDir: *distractorChunks},
		BuiltinProfile:   *builtinProfile,
		VaultRoot:        *vaultRoot,
		DownloadModels:   *downloadModels,
		Rerank:           *rerank,
		RerankModel:      *rerankModel,
		RerankTopK:       *rerankTopK,
		CompareProfiles:  compareList,
		QueryIDs:         queryIDList,
		QueryLimit:       *queryLimit,
		OllamaURL:        *ollamaURL,
		OllamaModel:      *ollamaModel,
		EmbedURL:         *embedURL,
		EmbedModel:       *embedModel,
		EmbedAPIKey:      apiKey,
		AllowNonLoopback: *allowNonLoopback,
	})
	if err != nil {
		return err
	}

	if *jsonFile != "" {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal json: %w", err)
		}
		if err := os.WriteFile(*jsonFile, append(raw, '\n'), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", *jsonFile, err)
		}
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return fmt.Errorf("encode json: %w", err)
		}
		return nil
	}

	searcheval.PrintReport(os.Stdout, rep)
	return nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "eval/search: "+format+"\n", args...)
	os.Exit(1)
}

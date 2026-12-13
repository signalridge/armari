// Command extract evaluates structured extraction quality on the 20-paper
// manually annotated baseline dataset (spec.md §10.7).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
)

func main() {
	var (
		datasetPath      = flag.String("dataset", DefaultDatasetPath(), "path to annotated JSON dataset")
		provider         = flag.String("provider", "replay", "LLM provider: replay, opencodego, ollama, openai, openai-compatible, anthropic, gemini")
		preset           = flag.String("preset", "", "optional openai-compatible preset (e.g. opencodego)")
		baseURL          = flag.String("base-url", "", "optional LLM endpoint base URL")
		model            = flag.String("model", "", "optional LLM model name")
		apiKey           = flag.String("api-key", "", "optional API key (falls back to OPENCODE_API_KEY / OPENAI_API_KEY / ANTHROPIC_API_KEY / GEMINI_API_KEY)")
		limit            = flag.Int("limit", 0, "optional maximum number of papers to evaluate (0 = all)")
		paperTimeout     = flag.Duration("paper-timeout", DefaultPaperTimeout, "per-paper extraction timeout (e.g. 300s, 5m)")
		allowNonLoopback = flag.Bool("allow-non-loopback", false, "allow non-loopback remote LLM endpoints for ollama/openai-compatible")
		jsonOut          = flag.Bool("json", false, "emit JSON report to stdout")
		jsonFile         = flag.String("json-out", "", "optional file path to write incremental/final JSON report")
		resume           = flag.Bool("resume", false, "resume from -json-out, skipping papers that already succeeded")
		rescore          = flag.String("rescore", "", "optional saved JSON report path to re-score offline (0 LLM calls)")
	)
	flag.Parse()

	ds, err := LoadDataset(*datasetPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eval/extract: %v\n", err)
		os.Exit(1)
	}

	var rep *EvalReport
	if strings.TrimSpace(*rescore) != "" {
		rep, err = RescoreReport(ds, *rescore, *jsonFile)
	} else {
		resolvedAPIKey := resolveAPIKey(*provider, *apiKey)
		rep, err = EvaluateDataset(context.Background(), ds, EvalOptions{
			Provider:         *provider,
			Preset:           *preset,
			BaseURL:          *baseURL,
			Model:            *model,
			APIKey:           resolvedAPIKey,
			Limit:            *limit,
			PaperTimeout:     *paperTimeout,
			AllowNonLoopback: *allowNonLoopback,
			JSONOutPath:      *jsonFile,
			Resume:           *resume,
		})
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "eval/extract: %v\n", err)
		os.Exit(1)
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(os.Stderr, "eval/extract: encode json: %v\n", err)
			os.Exit(1)
		}
		return
	}

	printReport(rep)
}

func printReport(r *EvalReport) {
	fmt.Printf("=== Structured Extraction Baseline ===\n")
	fmt.Printf("Provider: %s | Model: %s | Papers: %d (succeeded=%d failed=%d) | Macro Accuracy/F1: %.1f%% | Total: %d ms (Mean: %.1f ms/paper)\n\n",
		r.Provider, r.Model, r.Papers, r.SucceededPapers, r.FailedPapers, r.MacroAccuracy*100, r.TotalDurationMS, r.MeanDurationMS)

	fmt.Printf("%-20s %9s %10s\n", "Field", "Evaluated", "Accuracy/F1")
	fmt.Println(strings.Repeat("-", 42))
	for _, f := range r.Fields {
		fmt.Printf("%-20s %9d %9.1f%%\n", f.Field, f.Evaluated, f.Score*100)
	}

	fmt.Println("\n=== Evidence Verification Distribution ===")
	printDist("All evidence", r.EvidenceAll)
	printDist("Results only", r.EvidenceResults)

	if r.FailedPapers > 0 {
		fmt.Printf("\n=== Failed Papers (%d) ===\n", r.FailedPapers)
		for _, p := range r.Results {
			if p.Error != "" {
				fmt.Printf("- %s (%s): %s\n", p.ID, p.Title, p.Error)
			}
		}
	}
}

func printDist(label string, d EvidenceDistribution) {
	fmt.Printf("%-14s total=%-3d  no_quote=%-3d (%.1f%%)  quote_found=%-3d (%.1f%%)  value_in_quote=%-3d (%.1f%%)  confirmed=%-3d (%.1f%%)\n",
		label, d.Total,
		d.NoQuote, d.NoQuotePct,
		d.QuoteFound, d.QuoteFoundPct,
		d.ValueInQuote, d.ValueInQuotePct,
		d.Confirmed, d.ConfirmedPct,
	)
}

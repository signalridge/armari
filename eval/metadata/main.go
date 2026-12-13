// Command metadata evaluates the offline scrape pipeline against recorded
// real-world fixtures in testdata/metadata/ (spec.md §6.2). When built with
// `-tags recording` and invoked with `-record`, it fetches live PDFs (cached
// outside git) and records real API responses without user identity.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/signalridge/armari/internal/app/eval/metadataeval"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/privacy"
)

var recordHook func(ctx context.Context, testdataDir, cacheDir string) error

func main() {
	pdftext.MaybeRunWorker()
	var (
		testdataDir      = flag.String("testdata", metadataeval.DefaultTestdataDir(), "path to testdata/metadata")
		cacheDir         = flag.String("cache", filepath.Join("eval", "metadata", "cache"), "cache directory for downloaded PDFs during recording")
		record           = flag.Bool("record", false, "record real PDFs and HTTP responses (requires -tags recording)")
		unpaywall        = flag.Bool("unpaywall", false, "run offline Unpaywall OA gain evaluation instead of metadata eval")
		unpaywallDataset = flag.String("unpaywall-dataset", DefaultUnpaywallDatasetPath(), "path to Unpaywall probe dataset JSON")
		unpaywallEmail   = flag.String("unpaywall-email", "", "contact email override for Unpaywall probe")
		jsonOut          = flag.Bool("json", false, "print JSON report")
	)
	flag.Parse()

	ctx := context.Background()
	if *unpaywall {
		ds, err := LoadUnpaywallDataset(*unpaywallDataset)
		if err != nil {
			fmt.Fprintf(os.Stderr, "load unpaywall dataset: %v\n", err)
			os.Exit(1)
		}
		email := *unpaywallEmail
		if email == "" {
			email = ds.Email
		}
		rep, err := EvaluateUnpaywallGain(ctx, ds, UnpaywallEvalOptions{
			ResponsesDir: filepath.Join(filepath.Dir(*unpaywallDataset), "responses"),
			Email:        email,
			Privacy:      privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "evaluate unpaywall: %v\n", err)
			os.Exit(1)
		}
		if *jsonOut {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(rep)
		} else {
			PrintUnpaywallGainReport(os.Stdout, rep)
		}
		return
	}
	if *record {
		if recordHook == nil {
			fmt.Fprintln(os.Stderr, "recording requires building with `-tags recording`")
			os.Exit(2)
		}
		if err := recordHook(ctx, *testdataDir, *cacheDir); err != nil {
			fmt.Fprintf(os.Stderr, "record failed: %v\n", err)
			os.Exit(1)
		}
	}

	ds, err := metadataeval.LoadDataset(*testdataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load dataset: %v\n", err)
		os.Exit(1)
	}
	report, err := metadataeval.EvaluateDataset(ctx, ds, *testdataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "evaluate dataset: %v\n", err)
		os.Exit(1)
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		metadataeval.PrintReport(os.Stdout, report)
	}

	if !report.MeetsTargets() {
		os.Exit(1)
	}
}

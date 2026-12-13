// Command discover queries all configured academic data sources concurrently
// against live endpoints and reports per-source counts, latency, and status.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func main() {
	var (
		keywords   = flag.String("q", "", "search keywords (required unless -author is set)")
		author     = flag.String("author", "", "optional author filter")
		yearFrom   = flag.Int("from", 0, "optional start year")
		yearTo     = flag.Int("to", 0, "optional end year")
		limit      = flag.Int("limit", 5, "max results per provider")
		timeoutSec = flag.Int("timeout", 8, "per-provider timeout in seconds")
		offline    = flag.Bool("offline", false, "run in offline privacy mode (no network)")
		oaKey      = flag.String("openalex-key", os.Getenv("OPENALEX_API_KEY"), "optional OpenAlex API key")
		s2Key      = flag.String("s2-key", os.Getenv("S2_API_KEY"), "optional Semantic Scholar API key")
		mailto     = flag.String("mailto", os.Getenv("CROSSREF_MAILTO"), "optional Crossref polite-pool mailto")
		showTop    = flag.Int("show", 10, "number of deduplicated top results to display")
	)
	flag.Parse()

	if strings.TrimSpace(*keywords) == "" && strings.TrimSpace(*author) == "" {
		fmt.Fprintln(os.Stderr, "usage: go run ./eval/discover -q \"attention is all you need\"")
		flag.PrintDefaults()
		os.Exit(2)
	}

	mode := privacy.ModeIdentifiersAndTitle
	if *offline {
		mode = privacy.ModeOffline
	}
	checker := privacy.NewManager(privacy.DefaultPolicy(mode))

	cfg := discover.DefaultAllSourcesConfig(checker)
	cfg.ProviderTimeout = time.Duration(*timeoutSec) * time.Second
	cfg.Crossref.CrossrefMailto = *mailto
	cfg.OpenAlex.OpenAlexAPIKey = *oaKey
	cfg.SemanticScholar.SemanticScholarAPIKey = *s2Key

	svc := discover.NewService(cfg)

	q := discover.Query{
		Keywords: *keywords,
		Author:   *author,
		Limit:    *limit,
	}
	if *yearFrom > 0 {
		q.YearFrom = yearFrom
	}
	if *yearTo > 0 {
		q.YearTo = yearTo
	}

	start := time.Now()
	resp, err := svc.Search(context.Background(), q)
	if err != nil {
		fmt.Fprintf(os.Stderr, "discover search failed: %v\n", err)
		os.Exit(1)
	}
	totalElapsed := time.Since(start)

	fmt.Printf("=== Discover Live Evaluation ===\n")
	fmt.Printf("Query: keywords=%q author=%q year=%v..%v limit=%d\n",
		resp.Query.Keywords, resp.Query.Author, formatYearPtr(resp.Query.YearFrom), formatYearPtr(resp.Query.YearTo), resp.Query.Limit)
	fmt.Printf("Total wall time: %s | Deduplicated results: %d\n\n", totalElapsed.Round(time.Millisecond), len(resp.Results))

	fmt.Printf("%-18s %-13s %6s %8s  %s\n", "SOURCE", "STATUS", "COUNT", "TIME_MS", "DETAIL")
	fmt.Println(strings.Repeat("-", 78))
	for _, p := range resp.Providers {
		detail := ""
		if p.RateLimit != nil {
			var parts []string
			if p.RateLimit.Remaining != nil && p.RateLimit.Limit != nil {
				parts = append(parts, fmt.Sprintf("rem=%d/%d", *p.RateLimit.Remaining, *p.RateLimit.Limit))
			}
			if p.RateLimit.RemainingUSD != nil {
				parts = append(parts, fmt.Sprintf("usd_rem=%.4f", *p.RateLimit.RemainingUSD))
			}
			if p.RateLimit.Exhausted {
				parts = append(parts, "EXHAUSTED")
			}
			if p.RateLimit.QuotaNotice != "" {
				parts = append(parts, p.RateLimit.QuotaNotice)
			}
			detail = strings.Join(parts, " ")
		}
		if p.Error != "" {
			if detail != "" {
				detail += " | "
			}
			detail += p.Error
		}
		fmt.Printf("%-18s %-13s %6d %8d  %s\n", p.Source, p.Status, p.Count, p.DurationMs, detail)
	}

	if *showTop > 0 && len(resp.Results) > 0 {
		fmt.Printf("\n=== Top Deduplicated Results ===\n")
		n := *showTop
		if n > len(resp.Results) {
			n = len(resp.Results)
		}
		for i := 0; i < n; i++ {
			r := resp.Results[i]
			fmt.Printf("%2d. [%s] %s (%s) — sources=%v doi=%q arxiv=%q pmid=%q pdf=%v\n",
				i+1, r.Type, r.Title, formatYearPtr(r.Year), r.Sources, r.DOI, r.ArXivID, r.PMID, r.CanDownloadPDF)
		}
	}
}

func formatYearPtr(y *int) string {
	if y == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *y)
}

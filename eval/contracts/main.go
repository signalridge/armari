// Command contracts probes live upstream academic APIs (scrape, discover, graph)
// and verifies response shapes against armari's adapters (spec.md §13.4).
//
// Failures are classified into distinct categories so upstream outages do not
// masquerade as schema drift:
//   - auth:          authentication/authorization failure (HTTP 401/402/403 or quota/key rejection)
//   - rate_limit:    upstream rate limiting or anti-bot challenge (HTTP 429, Retry-After, HTML challenge)
//   - schema_change: response shape changed, decode failed, or required fields missing
//   - network:       DNS, TLS, timeout, or upstream 5xx transient error
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
)

// ContractStatus classifies the outcome of a single upstream contract check (§13.4).
type ContractStatus string

const (
	StatusOK           ContractStatus = "ok"
	StatusAuth         ContractStatus = "auth"
	StatusRateLimit    ContractStatus = "rate_limit"
	StatusSchemaChange ContractStatus = "schema_change"
	StatusNetwork      ContractStatus = "network"
)

// CheckResult records the outcome of probing one upstream adapter endpoint.
type CheckResult struct {
	Family     string         `json:"family"`   // scrape | discover | graph
	Provider   string         `json:"provider"` // crossref | arxiv | openalex | dblp | semanticscholar | openreview | europepmc | pubmed
	Check      string         `json:"check"`
	Status     ContractStatus `json:"status"`
	DurationMS int64          `json:"durationMs"`
	Detail     string         `json:"detail,omitempty"`
}

// ContractReport summarizes all upstream contract checks and counts by status.
type ContractReport struct {
	TimestampUTC string                 `json:"timestampUtc"`
	Total        int                    `json:"total"`
	Counts       map[ContractStatus]int `json:"counts"`
	Results      []CheckResult          `json:"results"`
}

// ProbeConfig configures base URLs (for httptest or live endpoints), timeouts, and credentials.
type ProbeConfig struct {
	Timeout         time.Duration
	Only            map[string]bool // optional filter by provider or "family:provider"
	OpenAlexKey     string
	S2Key           string
	CrossrefMailto  string
	PubMedKey       string
	HTTPClient      *http.Client
	ScrapeBaseURLs  map[string]string
	DiscoverURLs    map[string]string
	GraphBaseURLs   map[string]string
	DisableRateWait bool
}

func main() {
	var (
		timeoutSec = flag.Int("timeout", 20, "per-check timeout in seconds")
		providers  = flag.String("providers", "", "comma-separated provider filter (e.g. arxiv,crossref,openalex)")
		failOn     = flag.String("fail-on", "schema_change", "comma-separated statuses that trigger exit code 1 (ok ignored; valid: auth,rate_limit,schema_change,network)")
		jsonOut    = flag.Bool("json", false, "emit JSON report to stdout")
		jsonFile   = flag.String("json-out", "", "optional file path to write JSON report")
		oaKey      = flag.String("openalex-key", os.Getenv("OPENALEX_API_KEY"), "optional OpenAlex API key")
		s2Key      = flag.String("s2-key", os.Getenv("S2_API_KEY"), "optional Semantic Scholar API key")
		mailto     = flag.String("mailto", os.Getenv("CROSSREF_MAILTO"), "optional Crossref polite mailto")
		pubmedKey  = flag.String("pubmed-key", os.Getenv("PUBMED_API_KEY"), "optional PubMed API key")
	)
	flag.Parse()

	cfg := ProbeConfig{
		Timeout:        time.Duration(*timeoutSec) * time.Second,
		Only:           parseCSVSet(*providers),
		OpenAlexKey:    strings.TrimSpace(*oaKey),
		S2Key:          strings.TrimSpace(*s2Key),
		CrossrefMailto: strings.TrimSpace(*mailto),
		PubMedKey:      strings.TrimSpace(*pubmedKey),
	}

	failSet, err := parseFailOnSet(*failOn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "contracts: %v\n", err)
		os.Exit(2)
	}

	rep := RunAllChecks(context.Background(), cfg)
	if strings.TrimSpace(*jsonFile) != "" {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "contracts: marshal json: %v\n", err)
			os.Exit(1)
		}
		if err := os.WriteFile(*jsonFile, append(raw, '\n'), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "contracts: write %s: %v\n", *jsonFile, err)
			os.Exit(1)
		}
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(os.Stderr, "contracts: encode json: %v\n", err)
			os.Exit(1)
		}
	} else {
		printReport(rep)
	}

	for _, r := range rep.Results {
		if r.Status != StatusOK && failSet[string(r.Status)] {
			os.Exit(1)
		}
	}
}

func parseFailOnSet(raw string) (map[string]bool, error) {
	out := parseCSVSet(raw)
	for k := range out {
		switch ContractStatus(k) {
		case StatusAuth, StatusRateLimit, StatusSchemaChange, StatusNetwork:
		default:
			return nil, fmt.Errorf("invalid -fail-on status %q (want auth, rate_limit, schema_change, or network)", k)
		}
	}
	return out, nil
}

func parseCSVSet(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		if s := strings.ToLower(strings.TrimSpace(part)); s != "" {
			out[s] = true
		}
	}
	return out
}

func (c ProbeConfig) wants(family, provider string) bool {
	if len(c.Only) == 0 {
		return true
	}
	return c.Only[strings.ToLower(provider)] || c.Only[strings.ToLower(family+":"+provider)]
}

type probeCheck struct {
	family   string
	provider string
	name     string
	run      func(ctx context.Context) (ContractStatus, string)
}

// RunAllChecks executes all configured scrape, discover, and graph contract probes.
func RunAllChecks(ctx context.Context, cfg ProbeConfig) ContractReport {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	checker := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	checks := buildChecks(cfg, checker)
	rep := ContractReport{
		TimestampUTC: time.Now().UTC().Format(time.RFC3339),
		Counts: map[ContractStatus]int{
			StatusOK:           0,
			StatusAuth:         0,
			StatusRateLimit:    0,
			StatusSchemaChange: 0,
			StatusNetwork:      0,
		},
	}

	for _, ch := range checks {
		if !cfg.wants(ch.family, ch.provider) {
			continue
		}
		cCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		t0 := time.Now()
		status, detail := ch.run(cCtx)
		dur := time.Since(t0).Milliseconds()
		cancel()

		rep.Results = append(rep.Results, CheckResult{
			Family:     ch.family,
			Provider:   ch.provider,
			Check:      ch.name,
			Status:     status,
			DurationMS: dur,
			Detail:     detail,
		})
		rep.Total++
		rep.Counts[status]++
	}
	return rep
}

func buildChecks(cfg ProbeConfig, checker privacy.Checker) []probeCheck {
	scrapeCfg := scrape.AllSourcesConfig{
		Privacy: checker,
		Crossref: scrape.SourceConfig{
			Enabled:        true,
			BaseURL:        cfg.ScrapeBaseURLs["crossref"],
			CrossrefMailto: cfg.CrossrefMailto,
			HTTPClient:     cfg.HTTPClient,
			MinInterval:    100 * time.Millisecond,
			Timeout:        cfg.Timeout,
			Privacy:        checker,
		},
		ArXiv: scrape.SourceConfig{
			Enabled:     true,
			BaseURL:     cfg.ScrapeBaseURLs["arxiv"],
			HTTPClient:  cfg.HTTPClient,
			MinInterval: 100 * time.Millisecond,
			Timeout:     cfg.Timeout,
			Privacy:     checker,
		},
		DBLP: scrape.SourceConfig{
			Enabled:     true,
			BaseURL:     cfg.ScrapeBaseURLs["dblp"],
			HTTPClient:  cfg.HTTPClient,
			MinInterval: 100 * time.Millisecond,
			Timeout:     cfg.Timeout,
			Privacy:     checker,
		},
		OpenAlex: scrape.SourceConfig{
			Enabled:     true,
			BaseURL:     cfg.ScrapeBaseURLs["openalex"],
			HTTPClient:  cfg.HTTPClient,
			MinInterval: 100 * time.Millisecond,
			Timeout:     cfg.Timeout,
			Privacy:     checker,
		},
		SemanticScholar: scrape.SourceConfig{
			Enabled:               true,
			BaseURL:               cfg.ScrapeBaseURLs["semanticscholar"],
			SemanticScholarAPIKey: cfg.S2Key,
			HTTPClient:            cfg.HTTPClient,
			MinInterval:           100 * time.Millisecond,
			Timeout:               cfg.Timeout,
			Privacy:               checker,
		},
	}
	if cfg.DisableRateWait {
		for _, sc := range []*scrape.SourceConfig{
			&scrapeCfg.Crossref,
			&scrapeCfg.ArXiv,
			&scrapeCfg.DBLP,
			&scrapeCfg.OpenAlex,
			&scrapeCfg.SemanticScholar,
		} {
			sc.MinInterval = 0
			sc.DisableRateLimit = true
			sc.MaxRetries = 0
		}
	}

	crID, _ := scrape.NewCrossrefScrapers(scrapeCfg.Crossref)
	axID, _ := scrape.NewArXivScrapers(scrapeCfg.ArXiv)
	_, dbTitle := scrape.NewDBLPScrapers(scrapeCfg.DBLP)
	oaID, _ := scrape.NewOpenAlexScrapers(scrapeCfg.OpenAlex)
	s2ID, _ := scrape.NewSemanticScholarScrapers(scrapeCfg.SemanticScholar)

	discBase := func(name string) discover.SourceConfig {
		sc := discover.SourceConfig{
			Enabled:               true,
			BaseURL:               cfg.DiscoverURLs[name],
			HTTPClient:            cfg.HTTPClient,
			Timeout:               cfg.Timeout,
			Privacy:               checker,
			DisableRateLimit:      cfg.DisableRateWait,
			CrossrefMailto:        cfg.CrossrefMailto,
			OpenAlexAPIKey:        cfg.OpenAlexKey,
			SemanticScholarAPIKey: cfg.S2Key,
			PubMedAPIKey:          cfg.PubMedKey,
		}
		return sc
	}

	discProviders := []struct {
		name string
		p    discover.Provider
		q    discover.Query
	}{
		{"arxiv", discover.NewArXivProvider(discBase("arxiv")), discover.Query{Keywords: "Attention Is All You Need", Limit: 3}},
		{"crossref", discover.NewCrossrefProvider(discBase("crossref")), discover.Query{Keywords: "Attention Is All You Need", Limit: 3}},
		{"openalex", discover.NewOpenAlexProvider(discBase("openalex")), discover.Query{Keywords: "Attention Is All You Need", Limit: 3}},
		{"openreview", discover.NewOpenReviewProvider(discBase("openreview")), discover.Query{Keywords: "language models", Limit: 3}},
		{"semanticscholar", discover.NewSemanticScholarProvider(discBase("semanticscholar")), discover.Query{Keywords: "Attention Is All You Need", Limit: 3}},
		{"dblp", discover.NewDBLPProvider(discBase("dblp")), discover.Query{Keywords: "Deep Residual Learning for Image Recognition", Limit: 3}},
		{"europepmc", discover.NewEuropePMCProvider(discBase("europepmc")), discover.Query{Keywords: "CRISPR", Limit: 3}},
		{"pubmed", discover.NewPubMedProvider(discBase("pubmed")), discover.Query{Keywords: "CRISPR", Limit: 3}},
	}

	var checks []probeCheck

	// Scrape checks.
	checks = append(checks,
		probeCheck{
			family:   "scrape",
			provider: "crossref",
			name:     "doi:10.1109/CVPR.2016.90",
			run: func(ctx context.Context) (ContractStatus, string) {
				p, err := crID.Scrape(ctx, scrape.Draft{DOI: "10.1109/CVPR.2016.90"})
				return evalScrapeResult(p, err, "Residual")
			},
		},
		probeCheck{
			family:   "scrape",
			provider: "arxiv",
			name:     "arxiv:1706.03762",
			run: func(ctx context.Context) (ContractStatus, string) {
				p, err := axID.Scrape(ctx, scrape.Draft{ArXivID: "1706.03762"})
				return evalScrapeResult(p, err, "Attention")
			},
		},
		probeCheck{
			family:   "scrape",
			provider: "openalex",
			name:     "doi:10.1109/CVPR.2016.90",
			run: func(ctx context.Context) (ContractStatus, string) {
				p, err := oaID.Scrape(ctx, scrape.Draft{DOI: "10.1109/CVPR.2016.90"})
				return evalScrapeResult(p, err, "Residual")
			},
		},
		probeCheck{
			family:   "scrape",
			provider: "dblp",
			name:     "title:Deep Residual Learning for Image Recognition",
			run: func(ctx context.Context) (ContractStatus, string) {
				p, err := dbTitle.Scrape(ctx, scrape.Draft{Title: "Deep Residual Learning for Image Recognition"})
				return evalScrapeResult(p, err, "Residual")
			},
		},
		probeCheck{
			family:   "scrape",
			provider: "semanticscholar",
			name:     "doi:10.1109/CVPR.2016.90",
			run: func(ctx context.Context) (ContractStatus, string) {
				p, err := s2ID.Scrape(ctx, scrape.Draft{DOI: "10.1109/CVPR.2016.90"})
				return evalScrapeResult(p, err, "Residual")
			},
		},
	)

	// Discover checks.
	for _, dp := range discProviders {
		dp := dp
		checks = append(checks, probeCheck{
			family:   "discover",
			provider: dp.name,
			name:     "search:" + dp.q.Keywords,
			run: func(ctx context.Context) (ContractStatus, string) {
				res, err := dp.p.Search(ctx, dp.q)
				return evalDiscoverResult(res, err)
			},
		})
	}

	// Graph checks.
	allowAll := allowOutboundAuth{}
	oaGraph := graph.NewOpenAlexProvider(graph.ProviderConfig{
		BaseURL:    cfg.GraphBaseURLs["openalex"],
		APIKeyFunc: func(context.Context) string { return cfg.OpenAlexKey },
		MailtoFunc: func(context.Context) string { return cfg.CrossrefMailto },
		HTTPClient: cfg.HTTPClient,
		Timeout:    cfg.Timeout,
		Privacy:    checker,
		Authorizer: allowAll,
	})
	s2Graph := graph.NewSemanticScholarProvider(graph.ProviderConfig{
		BaseURL:    cfg.GraphBaseURLs["semanticscholar"],
		APIKeyFunc: func(context.Context) string { return cfg.S2Key },
		HTTPClient: cfg.HTTPClient,
		Timeout:    cfg.Timeout,
		Privacy:    checker,
		Authorizer: allowAll,
	})
	seed := graph.SeedPaper{
		PaperID: "contract-seed-1",
		DOI:     "10.1109/CVPR.2016.90",
	}
	checks = append(checks,
		probeCheck{
			family:   "graph",
			provider: "openalex",
			name:     "expand:10.1109/CVPR.2016.90",
			run: func(ctx context.Context) (ContractStatus, string) {
				res, err := oaGraph.Fetch(ctx, graph.ProviderFetchRequest{
					LibraryID: "contracts",
					Seed:      seed,
					Direction: graph.DirectionReferences,
					Limit:     5,
				})
				return evalGraphResult(res, err)
			},
		},
		probeCheck{
			family:   "graph",
			provider: "semanticscholar",
			name:     "expand:10.1109/CVPR.2016.90",
			run: func(ctx context.Context) (ContractStatus, string) {
				res, err := s2Graph.Fetch(ctx, graph.ProviderFetchRequest{
					LibraryID: "contracts",
					Seed:      seed,
					Direction: graph.DirectionReferences,
					Limit:     5,
				})
				return evalGraphResult(res, err)
			},
		},
	)

	return checks
}

type allowOutboundAuth struct{}

func (allowOutboundAuth) Authorize(context.Context, graph.AuthRequest) error { return nil }

func evalScrapeResult(p scrape.Patch, err error, expectSubstr string) (ContractStatus, string) {
	if err != nil {
		return classifyError(err)
	}
	if strings.TrimSpace(p.Title) == "" {
		return StatusSchemaChange, "patch returned empty title"
	}
	if len(p.Creators) == 0 {
		return StatusSchemaChange, fmt.Sprintf("patch %q returned zero creators", p.Title)
	}
	if (expectSubstr != "" && !strings.Contains(strings.ToLower(p.Title), strings.ToLower(expectSubstr))) || p.Year == nil {
		return StatusSchemaChange, fmt.Sprintf("unexpected title/year payload: title=%q year=%v", p.Title, p.Year)
	}
	return StatusOK, fmt.Sprintf("title=%q creators=%d year=%v", p.Title, len(p.Creators), derefInt(p.Year))
}

func evalDiscoverResult(res []discover.Result, err error) (ContractStatus, string) {
	if err != nil {
		return classifyError(err)
	}
	if len(res) == 0 {
		return StatusSchemaChange, "provider returned 0 results for canonical query"
	}
	first := res[0]
	if strings.TrimSpace(first.Title) == "" {
		return StatusSchemaChange, "first discover result has empty title"
	}
	return StatusOK, fmt.Sprintf("results=%d first=%q", len(res), first.Title)
}

func evalGraphResult(res graph.ProviderFetchResult, err error) (ContractStatus, string) {
	if err != nil {
		return classifyError(err)
	}
	if len(res.Edges) == 0 || len(res.Nodes) < 2 {
		return StatusSchemaChange, fmt.Sprintf("graph expansion missing edges/neighbors for landmark paper (nodes=%d edges=%d)", len(res.Nodes), len(res.Edges))
	}
	return StatusOK, fmt.Sprintf("nodes=%d edges=%d", len(res.Nodes), len(res.Edges))
}

var httpStatusCodeRE = regexp.MustCompile(`(?i)\bhttp\s+(\d{3})\b`)

// classifyError distinguishes auth, rate_limit, schema_change, and network errors (§13.4).
func classifyError(err error) (ContractStatus, string) {
	if err == nil {
		return StatusOK, ""
	}

	var se *scrape.ScrapeError
	if errors.As(err, &se) {
		switch {
		case se.Code == http.StatusUnauthorized || se.Code == http.StatusForbidden || se.Code == http.StatusPaymentRequired:
			return StatusAuth, se.Error()
		case se.Code == http.StatusTooManyRequests || se.Code == http.StatusAccepted:
			return StatusRateLimit, se.Error()
		case se.Code >= 500 || se.Code == http.StatusRequestTimeout:
			return StatusNetwork, se.Error()
		case se.Class == model.ErrNeedsUser:
			low := strings.ToLower(se.Message)
			if strings.Contains(low, "bot") || strings.Contains(low, "captcha") || strings.Contains(low, "anubis") || strings.Contains(low, "challenge") {
				return StatusRateLimit, se.Error()
			}
			return StatusAuth, se.Error()
		case se.Class == model.ErrPermanent:
			return StatusSchemaChange, se.Error()
		case se.Class == model.ErrTransient:
			return StatusNetwork, se.Error()
		}
	}

	var pe *discover.ProviderError
	if errors.As(err, &pe) {
		switch {
		case pe.Code == http.StatusUnauthorized || pe.Code == http.StatusForbidden || pe.Code == http.StatusPaymentRequired:
			return StatusAuth, pe.Error()
		case pe.Code == http.StatusTooManyRequests || pe.Status == model.ProviderStatusRateLimited || errors.Is(err, discover.ErrRateLimited):
			return StatusRateLimit, pe.Error()
		case pe.Code >= 500 || pe.Code == http.StatusRequestTimeout:
			return StatusNetwork, pe.Error()
		case pe.Class == model.ErrNeedsUser:
			low := strings.ToLower(pe.Message)
			if strings.Contains(low, "bot") || strings.Contains(low, "captcha") || strings.Contains(low, "anubis") || strings.Contains(low, "challenge") {
				return StatusRateLimit, pe.Error()
			}
			return StatusAuth, pe.Error()
		case pe.Class == model.ErrPermanent:
			return StatusSchemaChange, pe.Error()
		case pe.Class == model.ErrTransient:
			return StatusNetwork, pe.Error()
		}
	}

	var rlErr *graph.RateLimitError
	if errors.As(err, &rlErr) {
		return StatusRateLimit, rlErr.Error()
	}
	var quotaErr *graph.QuotaExceededError
	if errors.As(err, &quotaErr) {
		return StatusAuth, quotaErr.Error()
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return StatusNetwork, err.Error()
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return StatusNetwork, err.Error()
	}

	if m := httpStatusCodeRE.FindStringSubmatch(err.Error()); len(m) == 2 {
		if code, convErr := strconv.Atoi(m[1]); convErr == nil {
			switch {
			case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusPaymentRequired:
				return StatusAuth, err.Error()
			case code == http.StatusTooManyRequests:
				return StatusRateLimit, err.Error()
			case code >= 500 || code == http.StatusRequestTimeout:
				return StatusNetwork, err.Error()
			}
		}
	}

	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "api key") || strings.Contains(low, "quota"):
		return StatusAuth, err.Error()
	case strings.Contains(low, "rate limit") || strings.Contains(low, "challenge") || strings.Contains(low, "bot"):
		return StatusRateLimit, err.Error()
	case strings.Contains(low, "decode") || strings.Contains(low, "unmarshal") || strings.Contains(low, "xml") || strings.Contains(low, "json") || strings.Contains(low, "parse") || strings.Contains(low, "unexpected") || errors.Is(err, scrape.ErrNotFound):
		return StatusSchemaChange, err.Error()
	default:
		return StatusNetwork, err.Error()
	}
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func printReport(rep ContractReport) {
	fmt.Printf("=== Upstream API Contract Check (%s) ===\n", rep.TimestampUTC)
	fmt.Printf("Total: %d | ok=%d auth=%d rate_limit=%d schema_change=%d network=%d\n\n",
		rep.Total,
		rep.Counts[StatusOK],
		rep.Counts[StatusAuth],
		rep.Counts[StatusRateLimit],
		rep.Counts[StatusSchemaChange],
		rep.Counts[StatusNetwork],
	)
	fmt.Printf("%-10s %-16s %-42s %-14s %7s  %s\n", "FAMILY", "PROVIDER", "CHECK", "STATUS", "TIME_MS", "DETAIL")
	fmt.Println(strings.Repeat("-", 112))
	sorted := slices.Clone(rep.Results)
	for _, r := range sorted {
		fmt.Printf("%-10s %-16s %-42s %-14s %7d  %s\n",
			r.Family, r.Provider, r.Check, r.Status, r.DurationMS, r.Detail)
	}
}

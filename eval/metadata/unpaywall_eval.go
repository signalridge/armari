package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/eval/metadataeval"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
)

const (
	defaultUnpaywallBaseURL = "https://api.unpaywall.org/v2"
	unpaywallMaxRedirects   = 5
)

var (
	// ErrUnpaywallEmailRequired indicates Unpaywall cannot be queried without an explicit contact email.
	ErrUnpaywallEmailRequired = errors.New("unpaywall: contact email is required before querying api.unpaywall.org")
	// ErrUnpaywallApprovalRequired indicates live outbound requests lack per-origin approval.
	ErrUnpaywallApprovalRequired = errors.New("unpaywall: outbound approval required")
)

// OutboundAuthRequest identifies a target URL and source for outbound approval checks.
type OutboundAuthRequest struct {
	PaperID   string
	Source    string
	TargetURL string
}

// OutboundAuthorizer enforces explicit outbound approval before HTTP requests and redirects.
type OutboundAuthorizer interface {
	Authorize(ctx context.Context, req OutboundAuthRequest) error
}

// OutboundAuthorizerFunc adapts a function to OutboundAuthorizer.
// A nil function fails closed with ErrUnpaywallApprovalRequired.
type OutboundAuthorizerFunc func(ctx context.Context, req OutboundAuthRequest) error

// Authorize calls f(ctx, req) or fails closed when f is nil.
func (f OutboundAuthorizerFunc) Authorize(ctx context.Context, req OutboundAuthRequest) error {
	if f == nil {
		return fmt.Errorf("%w: nil outbound authorizer", ErrUnpaywallApprovalRequired)
	}
	return f(ctx, req)
}

// UnpaywallLimiter optionally coordinates shared per-provider rate limiting.
type UnpaywallLimiter interface {
	Acquire(ctx context.Context, provider string, priority int) (release func(), err error)
	Pause(provider string, retryAfter time.Duration) time.Time
}

// UnpaywallCase identifies one DOI to probe across baseline (OpenAlex+S2) and Unpaywall.
type UnpaywallCase struct {
	ID    string `json:"id"`
	DOI   string `json:"doi"`
	Label string `json:"label,omitempty"`
}

// UnpaywallDataset holds the DOI sample set for offline/recorded Unpaywall gain evaluation.
type UnpaywallDataset struct {
	Version int             `json:"version"`
	Email   string          `json:"email,omitempty"`
	Cases   []UnpaywallCase `json:"cases"`
}

// UnpaywallEvalOptions configures EvaluateUnpaywallGain.
type UnpaywallEvalOptions struct {
	ResponsesDir     string
	OpenAlexBaseURL  string
	S2BaseURL        string
	UnpaywallBaseURL string
	Email            string
	Privacy          privacy.Checker
	Authorizer       OutboundAuthorizer
	Limiter          UnpaywallLimiter
	DisableRateLimit bool
	MinInterval      time.Duration
	HTTPClient       *http.Client
}

// UnpaywallCaseResult records per-DOI OA availability from baseline sources vs Unpaywall.
type UnpaywallCaseResult struct {
	ID                string                    `json:"id"`
	DOI               string                    `json:"doi"`
	Label             string                    `json:"label,omitempty"`
	BaselineOAURL     string                    `json:"baselineOaUrl,omitempty"`
	BaselineSource    string                    `json:"baselineSource,omitempty"`
	BaselineFailed    bool                      `json:"baselineFailed,omitempty"`
	UnpaywallOAURL    string                    `json:"unpaywallOaUrl,omitempty"`
	UnpaywallStatus   string                    `json:"unpaywallStatus,omitempty"`
	UnpaywallVersion  string                    `json:"unpaywallVersion,omitempty"`
	UnpaywallEvidence *model.OpenAccessEvidence `json:"unpaywallEvidence,omitempty"`
	IsIncremental     bool                      `json:"isIncremental,omitempty"`
	Error             string                    `json:"error,omitempty"`
}

// UnpaywallGainReport quantifies net incremental OA PDF discovery over OpenAlex+S2.
type UnpaywallGainReport struct {
	TotalDOIs              int                   `json:"totalDois"`
	BaselineOACount        int                   `json:"baselineOaCount"`
	BaselineFailedCount    int                   `json:"baselineFailedCount,omitempty"`
	UnpaywallOACount       int                   `json:"unpaywallOaCount"`
	CombinedOACount        int                   `json:"combinedOaCount"`
	IncrementalHits        int                   `json:"incrementalHits"`
	BaselineRate           float64               `json:"baselineRate"`
	CombinedRate           float64               `json:"combinedRate"`
	NetGainRate            float64               `json:"netGainRate"`
	NetGainOverMissingRate float64               `json:"netGainOverMissingRate"`
	RecommendEnable        bool                  `json:"recommendEnable"`
	BreakdownByOAStatus    map[string]int        `json:"breakdownByOaStatus,omitempty"`
	Results                []UnpaywallCaseResult `json:"results"`
}

type unpaywallResponse struct {
	DOI            string              `json:"doi"`
	IsOA           bool                `json:"is_oa"`
	OAStatus       string              `json:"oa_status"`
	BestOALocation *unpaywallLocation  `json:"best_oa_location"`
	OALocations    []unpaywallLocation `json:"oa_locations"`
}

type unpaywallLocation struct {
	URL               string `json:"url"`
	URLForPDF         string `json:"url_for_pdf"`
	URLForLandingPage string `json:"url_for_landing_page"`
	HostType          string `json:"host_type"`
	Version           string `json:"version"`
	License           string `json:"license"`
	IsBest            bool   `json:"is_best"`
}

// LoadUnpaywallDataset loads an Unpaywall probe dataset JSON file.
func LoadUnpaywallDataset(path string) (UnpaywallDataset, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return UnpaywallDataset{}, err
	}
	var ds UnpaywallDataset
	if err := json.Unmarshal(b, &ds); err != nil {
		return UnpaywallDataset{}, err
	}
	return ds, nil
}

// DefaultUnpaywallDatasetPath returns the default Unpaywall probe dataset path.
func DefaultUnpaywallDatasetPath() string {
	candidates := []string{
		filepath.Join("testdata", "unpaywall_cases.json"),
		filepath.Join("eval", "metadata", "testdata", "unpaywall_cases.json"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return filepath.Join("eval", "metadata", "testdata", "unpaywall_cases.json")
}

// EvaluateUnpaywallGain measures how many additional verified HTTPS OA PDFs
// Unpaywall discovers beyond existing OpenAlex + Semantic Scholar scrapers.
func EvaluateUnpaywallGain(ctx context.Context, ds UnpaywallDataset, opts UnpaywallEvalOptions) (UnpaywallGainReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	email := strings.TrimSpace(opts.Email)
	if email == "" {
		return UnpaywallGainReport{}, ErrUnpaywallEmailRequired
	}

	checker := opts.Privacy
	if checker == nil {
		checker = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}

	isDiskReplay := strings.TrimSpace(opts.ResponsesDir) != "" && opts.HTTPClient == nil
	var baseHTTP *http.Client
	if opts.HTTPClient != nil {
		cp := *opts.HTTPClient
		if cp.Timeout <= 0 {
			cp.Timeout = 15 * time.Second
		}
		baseHTTP = &cp
	} else if isDiskReplay {
		baseHTTP = &http.Client{
			Transport: metadataeval.NewReplayTransport(opts.ResponsesDir),
			Timeout:   5 * time.Second,
		}
	} else {
		baseHTTP = &http.Client{Timeout: 15 * time.Second}
	}

	// Enforce outbound approval (and per-hop redirect checks) whenever live HTTP
	// may occur, or whenever an Authorizer is explicitly supplied.
	requireAuth := !isDiskReplay || opts.Authorizer != nil
	if requireAuth {
		origTransport := baseHTTP.Transport
		if origTransport == nil {
			origTransport = http.DefaultTransport
		}
		origRedirect := baseHTTP.CheckRedirect
		baseHTTP.Transport = &outboundApprovalTransport{
			base:       origTransport,
			authorizer: opts.Authorizer,
		}
		baseHTTP.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= unpaywallMaxRedirects {
				return fmt.Errorf("stopped after %d redirects", unpaywallMaxRedirects)
			}
			if err := checkOutboundApproval(req.Context(), opts.Authorizer, req.URL); err != nil {
				return err
			}
			if origRedirect != nil {
				return origRedirect(req, via)
			}
			return nil
		}
	}

	disableRateLimit := opts.DisableRateLimit || isDiskReplay
	oaMinInterval := opts.MinInterval
	s2MinInterval := opts.MinInterval
	upMinInterval := opts.MinInterval
	if !disableRateLimit {
		if oaMinInterval == 0 {
			oaMinInterval = 150 * time.Millisecond
		}
		if s2MinInterval == 0 {
			s2MinInterval = 1100 * time.Millisecond
		}
		if upMinInterval == 0 {
			upMinInterval = 150 * time.Millisecond
		}
	}

	oaID, _ := scrape.NewOpenAlexScrapers(scrape.SourceConfig{
		Enabled:          true,
		BaseURL:          opts.OpenAlexBaseURL,
		DisableRateLimit: disableRateLimit,
		MinInterval:      oaMinInterval,
		MaxRetries:       0,
		HTTPClient:       baseHTTP,
		Privacy:          checker,
	})
	s2ID, _ := scrape.NewSemanticScholarScrapers(scrape.SourceConfig{
		Enabled:          true,
		BaseURL:          opts.S2BaseURL,
		DisableRateLimit: disableRateLimit,
		MinInterval:      s2MinInterval,
		MaxRetries:       0,
		HTTPClient:       baseHTTP,
		Privacy:          checker,
	})

	upBase := strings.TrimRight(strings.TrimSpace(opts.UnpaywallBaseURL), "/")
	if upBase == "" {
		upBase = defaultUnpaywallBaseURL
	}
	upClient := privacy.WrapClient(baseHTTP, checker)
	upPacer := &unpaywallRatePacer{
		disable:     disableRateLimit,
		minInterval: upMinInterval,
		limiter:     opts.Limiter,
	}

	report := UnpaywallGainReport{
		BreakdownByOAStatus: make(map[string]int),
	}

	for _, c := range ds.Cases {
		normDOI, ok := ident.NormalizeDOI(c.DOI)
		if !ok {
			report.Results = append(report.Results, UnpaywallCaseResult{
				ID:    c.ID,
				DOI:   c.DOI,
				Label: c.Label,
				Error: "invalid DOI",
			})
			continue
		}

		res := UnpaywallCaseResult{
			ID:    c.ID,
			DOI:   normDOI,
			Label: c.Label,
		}

		draft := scrape.Draft{PaperID: c.ID, DOI: normDOI}
		var baselineErrs []string

		if p, err := oaID.Scrape(ctx, draft); err == nil {
			if ev, ok := model.VerifiedExtraOpenAccessEvidence(p.OpenAccessPDFURL, p.Extra, p.OpenAccessEvidence); ok {
				res.BaselineOAURL = ev.URL
				res.BaselineSource = scrape.SourceOpenAlex
			}
		} else if !errors.Is(err, scrape.ErrNotFound) {
			baselineErrs = append(baselineErrs, "openalex: "+err.Error())
		}

		if res.BaselineOAURL == "" {
			if p, err := s2ID.Scrape(ctx, draft); err == nil {
				if ev, ok := model.VerifiedExtraOpenAccessEvidence(p.OpenAccessPDFURL, p.Extra, p.OpenAccessEvidence); ok {
					res.BaselineOAURL = ev.URL
					res.BaselineSource = scrape.SourceSemanticScholar
				}
			} else if !errors.Is(err, scrape.ErrNotFound) {
				baselineErrs = append(baselineErrs, "semanticscholar: "+err.Error())
			}
		}

		if res.BaselineOAURL == "" && len(baselineErrs) > 0 {
			res.BaselineFailed = true
			res.Error = redactEmailString(strings.Join(baselineErrs, "; "), email)
			report.BaselineFailedCount++
			report.Results = append(report.Results, res)
			continue
		}

		report.TotalDOIs++
		if res.BaselineOAURL != "" {
			report.BaselineOACount++
		}

		if err := upPacer.wait(ctx); err != nil {
			res.Error = redactEmailErr(err, email)
			report.Results = append(report.Results, res)
			continue
		}

		upURL := fmt.Sprintf("%s/%s?email=%s", upBase, url.PathEscape(normDOI), url.QueryEscape(email))
		upResp, upErr := queryUnpaywall(ctx, upClient, upURL, c.ID, email)
		if upErr != nil {
			res.Error = upErr.Error()
		} else {
			if upResp.OAStatus != "" {
				res.UnpaywallStatus = upResp.OAStatus
				report.BreakdownByOAStatus[upResp.OAStatus]++
			}
			pdfURL, version := pickUnpaywallPDF(upResp)
			if pdfURL != "" {
				ev := model.OpenAccessEvidence{
					URL:       pdfURL,
					Source:    "unpaywall",
					Criterion: model.OAEvidenceUnpaywall,
				}
				if verified, ok := model.IsVerifiedOpenAccessEvidence(pdfURL, &ev); ok {
					res.UnpaywallOAURL = verified.URL
					res.UnpaywallVersion = version
					res.UnpaywallEvidence = &verified
					report.UnpaywallOACount++
				}
			}
		}

		if res.BaselineOAURL != "" || res.UnpaywallOAURL != "" {
			report.CombinedOACount++
		}
		if res.BaselineOAURL == "" && res.UnpaywallOAURL != "" {
			res.IsIncremental = true
			report.IncrementalHits++
		}
		report.Results = append(report.Results, res)
	}

	if report.TotalDOIs > 0 {
		report.BaselineRate = float64(report.BaselineOACount) / float64(report.TotalDOIs)
		report.CombinedRate = float64(report.CombinedOACount) / float64(report.TotalDOIs)
		report.NetGainRate = float64(report.IncrementalHits) / float64(report.TotalDOIs)
	}
	missing := report.TotalDOIs - report.BaselineOACount
	if missing > 0 {
		report.NetGainOverMissingRate = float64(report.IncrementalHits) / float64(missing)
	}
	report.RecommendEnable = report.TotalDOIs > 0 && report.NetGainRate >= 0.05
	return report, nil
}

type outboundApprovalTransport struct {
	base       http.RoundTripper
	authorizer OutboundAuthorizer
}

func (t *outboundApprovalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("%w: nil request", ErrUnpaywallApprovalRequired)
	}
	if err := checkOutboundApproval(req.Context(), t.authorizer, req.URL); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

func checkOutboundApproval(ctx context.Context, auth OutboundAuthorizer, target *url.URL) error {
	if auth == nil || target == nil {
		return fmt.Errorf("%w: no outbound authorizer configured", ErrUnpaywallApprovalRequired)
	}
	meta, _ := privacy.RequestMetaFromContext(ctx)
	return auth.Authorize(ctx, OutboundAuthRequest{
		PaperID:   meta.PaperID,
		Source:    meta.Source,
		TargetURL: target.String(),
	})
}

type unpaywallRatePacer struct {
	disable     bool
	minInterval time.Duration
	limiter     UnpaywallLimiter
	mu          sync.Mutex
	nextAllowed time.Time
}

func (p *unpaywallRatePacer) wait(ctx context.Context) error {
	if p.limiter != nil {
		release, err := p.limiter.Acquire(ctx, "unpaywall", 2)
		if err != nil {
			return err
		}
		release()
	}
	if p.disable || p.minInterval <= 0 {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	var wait time.Duration
	if !p.nextAllowed.IsZero() && p.nextAllowed.After(now) {
		wait = p.nextAllowed.Sub(now)
		p.nextAllowed = p.nextAllowed.Add(p.minInterval)
	} else {
		p.nextAllowed = now.Add(p.minInterval)
	}
	p.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func queryUnpaywall(ctx context.Context, client *http.Client, reqURL, paperID, email string) (unpaywallResponse, error) {
	reqCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: paperID,
		Source:  "unpaywall",
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return unpaywallResponse{}, errors.New(redactEmailErr(err, email))
	}
	req.Header.Set("User-Agent", "armari/0.1 (local-reference-manager)")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return unpaywallResponse{}, errors.New(redactEmailErr(err, email))
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	resp.Body.Close()
	if readErr != nil {
		return unpaywallResponse{}, errors.New(redactEmailErr(readErr, email))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return unpaywallResponse{}, fmt.Errorf("unpaywall HTTP %d", resp.StatusCode)
	}
	var out unpaywallResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return unpaywallResponse{}, fmt.Errorf("decode unpaywall JSON: %w", err)
	}
	return out, nil
}

func redactEmailErr(err error, email string) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, privacy.ErrDenied) {
		return err.Error()
	}
	return redactEmailString(err.Error(), email)
}

func redactEmailString(s, email string) string {
	if s == "" || email == "" {
		return s
	}
	out := strings.ReplaceAll(s, email, "[redacted]")
	if enc := url.QueryEscape(email); enc != email {
		out = strings.ReplaceAll(out, enc, "[redacted]")
	}
	if penc := url.PathEscape(email); penc != email {
		out = strings.ReplaceAll(out, penc, "[redacted]")
	}
	return out
}

// pickUnpaywallPDF selects the highest-priority valid HTTPS url_for_pdf from
// Unpaywall (adapted from JabRef UnpaywallFetcher), never falling back to a landing page.
func pickUnpaywallPDF(r unpaywallResponse) (string, string) {
	if !r.IsOA {
		return "", ""
	}
	if r.BestOALocation != nil {
		if u := validHTTPSURL(r.BestOALocation.URLForPDF); u != "" {
			return u, strings.TrimSpace(r.BestOALocation.Version)
		}
	}
	if len(r.OALocations) == 0 {
		return "", ""
	}
	cands := make([]unpaywallLocation, len(r.OALocations))
	copy(cands, r.OALocations)
	sort.SliceStable(cands, func(i, j int) bool {
		vi, vj := unpaywallVersionRank(cands[i].Version), unpaywallVersionRank(cands[j].Version)
		if vi != vj {
			return vi > vj
		}
		hi, hj := unpaywallHostRank(cands[i].HostType), unpaywallHostRank(cands[j].HostType)
		if hi != hj {
			return hi > hj
		}
		return cands[i].IsBest && !cands[j].IsBest
	})
	for _, loc := range cands {
		if u := validHTTPSURL(loc.URLForPDF); u != "" {
			return u, strings.TrimSpace(loc.Version)
		}
	}
	return "", ""
}

func unpaywallVersionRank(v string) int {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "publishedversion":
		return 3
	case "acceptedversion":
		return 2
	case "submittedversion":
		return 1
	default:
		return 0
	}
}

func unpaywallHostRank(h string) int {
	switch strings.ToLower(strings.TrimSpace(h)) {
	case "publisher":
		return 2
	case "repository":
		return 1
	default:
		return 0
	}
}

func validHTTPSURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return ""
	}
	return u.String()
}

// PrintUnpaywallGainReport writes a human-readable Unpaywall gain report to w.
func PrintUnpaywallGainReport(w io.Writer, r UnpaywallGainReport) {
	fmt.Fprintf(w, "=== Unpaywall OA Gain Evaluation ===\n")
	fmt.Fprintf(w, "DOIs evaluated:      %d (failed baseline: %d)\n", r.TotalDOIs, r.BaselineFailedCount)
	fmt.Fprintf(w, "Baseline (OA+S2):    %d / %d (%.1f%%)\n", r.BaselineOACount, r.TotalDOIs, r.BaselineRate*100)
	fmt.Fprintf(w, "Unpaywall PDF hits:  %d / %d\n", r.UnpaywallOACount, r.TotalDOIs)
	fmt.Fprintf(w, "Combined OA PDF:     %d / %d (%.1f%%)\n", r.CombinedOACount, r.TotalDOIs, r.CombinedRate*100)
	fmt.Fprintf(w, "Incremental gain:    +%d / %d (%.1f%% overall, %.1f%% of missing) [enable >= 5.0%% -> %v]\n",
		r.IncrementalHits, r.TotalDOIs, r.NetGainRate*100, r.NetGainOverMissingRate*100, r.RecommendEnable)
}

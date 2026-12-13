package scrape

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

const (
	defaultUserAgent      = "armari/0.1 (local-reference-manager)"
	defaultRequestTimeout = 20 * time.Second
	maxResponseBytes      = 8 * 1024 * 1024
	maxErrorSnippetBytes  = 512
)

// SourceConfig configures a metadata source's HTTP client, rate limiting, and
// retry backoff.
type SourceConfig struct {
	// Enabled toggles the source; defaults to true when using NewSourceClient
	// via DefaultSourceConfigs unless explicitly set to false.
	Enabled bool
	// BaseURL overrides the default API endpoint (used in tests and replay).
	BaseURL string
	// MinInterval enforces a minimum spacing between consecutive requests to this source.
	MinInterval time.Duration
	// DisableRateLimit disables spacing between consecutive requests (for tests/replay).
	DisableRateLimit bool
	// MaxRetries caps automatic retries on transient errors (429, 5xx, timeouts).
	MaxRetries int
	// BaseBackoff sets the initial retry delay (doubled per attempt).
	BaseBackoff time.Duration
	// Timeout sets the per-request HTTP timeout.
	Timeout time.Duration
	// HTTPClient is an optional base client; it is always wrapped with privacy.WrapClient.
	HTTPClient *http.Client
	// Privacy enforces network mode and private-paper rules. Required for live requests;
	// if nil, privacy.DefaultPolicy(privacy.ModeOffline) is used (fail-closed).
	Privacy privacy.Checker
	// Optional Crossref contact email (spec.md §6.2: default empty, not sent).
	CrossrefMailto string
	// Optional Semantic Scholar API key (default empty, not sent).
	SemanticScholarAPIKey string
}

// SourceClient manages rate limiting, backoff, and privacy-checked HTTP calls
// for a single metadata source.
type SourceClient struct {
	name        string
	enabled     bool
	baseURL     string
	minInterval time.Duration
	maxRetries  int
	baseBackoff time.Duration
	client      *http.Client

	mu          sync.Mutex
	nextAllowed time.Time
}

// NewSourceClient creates a SourceClient whose HTTP transport is always wrapped
// with privacy.RoundTripper. If cfg.Privacy is nil, a fail-closed offline checker
// is installed.
func NewSourceClient(name string, defaultBaseURL string, cfg SourceConfig) *SourceClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = strings.TrimRight(defaultBaseURL, "/")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	baseClient := cfg.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: timeout}
	} else {
		cp := *baseClient
		if cp.Timeout <= 0 {
			cp.Timeout = timeout
		}
		baseClient = &cp
	}
	checker := cfg.Privacy
	if checker == nil {
		checker = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	wrapped := privacy.WrapClient(baseClient, checker)

	maxRetries := cfg.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	baseBackoff := cfg.BaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = 500 * time.Millisecond
	}

	minInterval := cfg.MinInterval
	if cfg.DisableRateLimit {
		minInterval = 0
	}
	return &SourceClient{
		name:        name,
		enabled:     cfg.Enabled,
		baseURL:     baseURL,
		minInterval: minInterval,
		maxRetries:  maxRetries,
		baseBackoff: baseBackoff,
		client:      wrapped,
	}
}

// Enabled reports whether this source is enabled.
func (s *SourceClient) Enabled() bool {
	return s != nil && s.enabled
}

// BaseURL returns the configured base URL for this source.
func (s *SourceClient) BaseURL() string {
	return s.baseURL
}

// DoGet performs a privacy-checked, rate-limited GET request with transient
// retry backoff and returns the response body bytes.
func (s *SourceClient) DoGet(ctx context.Context, rawURL string, meta privacy.RequestMeta, headers map[string]string) ([]byte, error) {
	if !s.Enabled() {
		return nil, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  s.name,
			Message: "source disabled",
			Err:     ErrSourceDisabled,
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	meta.Source = s.name
	reqCtx := privacy.WithRequestMeta(ctx, meta)

	var lastErr error
	for attempt := 0; attempt <= s.maxRetries; attempt++ {
		if attempt > 0 {
			delay := s.retryDelay(attempt-1, lastErr)
			if err := sleepCtx(ctx, delay); err != nil {
				return nil, &ScrapeError{
					Class:  model.ErrTransient,
					Source: s.name,
					Err:    err,
				}
			}
		}

		if err := s.waitRateLimit(ctx); err != nil {
			return nil, &ScrapeError{
				Class:  model.ErrTransient,
				Source: s.name,
				Err:    err,
			}
		}

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, &ScrapeError{
				Class:  model.ErrPermanent,
				Source: s.name,
				Err:    err,
			}
		}
		// Never include user identity by default; set a neutral client User-Agent.
		req.Header.Set("User-Agent", defaultUserAgent)
		for k, v := range headers {
			if v != "" {
				req.Header.Set(k, v)
			}
		}

		resp, err := s.client.Do(req)
		if err != nil {
			if errors.Is(err, privacy.ErrDenied) {
				return nil, err
			}
			lastErr = &ScrapeError{
				Class:  model.ErrTransient,
				Source: s.name,
				Err:    err,
			}
			if errors.Is(err, context.Canceled) {
				return nil, lastErr
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		resp.Body.Close()
		if readErr != nil {
			lastErr = &ScrapeError{
				Class:  model.ErrTransient,
				Source: s.name,
				Code:   resp.StatusCode,
				Err:    readErr,
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return body, nil
		}

		snippet := strings.TrimSpace(string(body))
		if len(snippet) > maxErrorSnippetBytes {
			snippet = snippet[:maxErrorSnippetBytes]
		}
		se := classifyHTTPStatus(s.name, resp, snippet)
		if se.Class != model.ErrTransient {
			return nil, se
		}
		lastErr = se
	}
	return nil, lastErr
}

func (s *SourceClient) waitRateLimit(ctx context.Context) error {
	if s.minInterval <= 0 {
		return nil
	}
	s.mu.Lock()
	now := time.Now()
	var wait time.Duration
	if !s.nextAllowed.IsZero() && s.nextAllowed.After(now) {
		wait = s.nextAllowed.Sub(now)
		s.nextAllowed = s.nextAllowed.Add(s.minInterval)
	} else {
		s.nextAllowed = now.Add(s.minInterval)
	}
	s.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	return sleepCtx(ctx, wait)
}

func (s *SourceClient) retryDelay(retryIndex int, lastErr error) time.Duration {
	delay := s.baseBackoff << retryIndex
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	var se *ScrapeError
	if errors.As(lastErr, &se) && se.RetryAfter > delay {
		if se.RetryAfter <= 60*time.Second {
			return se.RetryAfter
		}
		return 60 * time.Second
	}
	return delay
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func parseRetryAfter(val string) time.Duration {
	return retryafter.Parse(val, time.Now())
}

func selectTitleCandidates(d Draft, candidates []Patch) []Patch {
	if len(candidates) == 0 {
		return nil
	}
	type scoredPatch struct {
		patch    Patch
		sim      float64
		authHits int
		yearDist int
	}
	var valid []scoredPatch
	maxSim := -1.0
	for _, p := range candidates {
		if strings.TrimSpace(p.Title) == "" {
			continue
		}
		sim := TitleSimilarity(d.Title, p.Title)
		if sim > maxSim {
			maxSim = sim
		}
		valid = append(valid, scoredPatch{
			patch:    p,
			sim:      sim,
			authHits: countDraftAuthorHits(p.Creators, d.Authors),
			yearDist: draftYearDistance(p.Year, d.Year),
		})
	}
	if len(valid) == 0 || maxSim < 0 {
		return nil
	}

	var top []scoredPatch
	bestAuth := 0
	for _, sp := range valid {
		if maxSim-sp.sim > 0.01 {
			continue
		}
		if sp.authHits > bestAuth {
			bestAuth = sp.authHits
		}
		top = append(top, sp)
	}

	var authMatched []scoredPatch
	bestYear := 9999
	for _, sp := range top {
		if sp.authHits < bestAuth {
			continue
		}
		if sp.yearDist < bestYear {
			bestYear = sp.yearDist
		}
		authMatched = append(authMatched, sp)
	}

	var tied []scoredPatch
	for _, sp := range authMatched {
		if sp.yearDist <= bestYear {
			tied = append(tied, sp)
		}
	}

	// Drop same-author preprint/repository stubs (e.g. OpenAlex Underline Science
	// Inc. repository DOIs or arXiv preprints, patchTypeQuality == 2) when a formal
	// publication entry of the same paper is present in the tied set. Distinct
	// non-preprint works with conflicting formal identifiers (e.g. "dataset" vs
	// "journal-article") are never collapsed based on type priority alone.
	var filtered []scoredPatch
	for i, sp := range tied {
		q := patchTypeQuality(sp.patch)
		if q == 2 {
			superseded := false
			for j, other := range tied {
				if i == j || patchTypeQuality(other.patch) != 3 {
					continue
				}
				sameAuthors := len(sp.patch.Creators) > 0 && len(other.patch.Creators) > 0 && creatorsCompatible(sp.patch.Creators, other.patch.Creators)
				sameIdent := !patchesConflict(sp.patch, other.patch) && (sp.patch.DOI != "" || sp.patch.ArXivID != "" || sp.patch.PMID != "")
				if (sameAuthors || sameIdent) && compatibleStubYear(sp.patch.Year, other.patch.Year) {
					superseded = true
					break
				}
			}
			if superseded {
				continue
			}
		}
		filtered = append(filtered, sp)
	}
	if len(filtered) == 0 {
		filtered = tied
	}

	// Keep one representative per distinct conflicting work so non-conflicting
	// duplicates collapse to the higher-completeness patch while conflicting
	// works (distinct formal DOIs, arXiv IDs, PMIDs, or authors) are all preserved.
	var out []scoredPatch
	for _, sp := range filtered {
		merged := false
		for idx, existing := range out {
			if !patchesConflict(sp.patch, existing.patch) {
				if patchBetterTieBreak(d, sp.patch, sp.sim, existing.patch, existing.sim) {
					out[idx] = sp
				}
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, sp)
		}
	}

	res := make([]Patch, len(out))
	for i, sp := range out {
		res[i] = sp.patch
	}
	return res
}

func compatibleStubYear(a, b *int) bool {
	if a == nil || *a <= 0 || b == nil || *b <= 0 {
		return true
	}
	diff := *a - *b
	if diff < 0 {
		diff = -diff
	}
	return diff <= 1
}

func bestTitlePatch(d Draft, candidates []Patch) int {
	selected := selectTitleCandidates(d, candidates)
	if len(selected) == 0 {
		return -1
	}
	best := selected[0]
	for i := 1; i < len(selected); i++ {
		if patchBetterTieBreak(d, selected[i], TitleSimilarity(d.Title, selected[i].Title), best, TitleSimilarity(d.Title, best.Title)) {
			best = selected[i]
		}
	}
	bestDOI, bestAx, bestPMID := patchIdentifiers(best)
	for i, c := range candidates {
		cDOI, cAx, cPMID := patchIdentifiers(c)
		if c.Title == best.Title && cDOI == bestDOI && cAx == bestAx && cPMID == bestPMID && c.Venue == best.Venue && c.Abstract == best.Abstract {
			return i
		}
	}
	return -1
}

func patchBetterTieBreak(d Draft, a Patch, simA float64, b Patch, simB float64) bool {
	aAuth := countDraftAuthorHits(a.Creators, d.Authors)
	bAuth := countDraftAuthorHits(b.Creators, d.Authors)
	if aAuth != bAuth {
		return aAuth > bAuth
	}
	aYear := draftYearDistance(a.Year, d.Year)
	bYear := draftYearDistance(b.Year, d.Year)
	if aYear != bYear {
		return aYear < bYear
	}
	aKind := patchTypeQuality(a)
	bKind := patchTypeQuality(b)
	if aKind != bKind {
		return aKind > bKind
	}
	aVenue := strings.TrimSpace(a.Venue) != ""
	bVenue := strings.TrimSpace(b.Venue) != ""
	if aVenue != bVenue {
		return aVenue
	}
	_, aFormalDOI := normalizeFormalDOI(a.DOI)
	_, bFormalDOI := normalizeFormalDOI(b.DOI)
	if aFormalDOI != bFormalDOI {
		return aFormalDOI
	}
	return simA > simB
}

func patchTypeQuality(p Patch) int {
	if p.IsPreprint || p.Type == "preprint" {
		return 2
	}
	switch p.Type {
	case "article", "conference", "book", "chapter", "thesis", "report":
		return 3
	default:
		return 1
	}
}

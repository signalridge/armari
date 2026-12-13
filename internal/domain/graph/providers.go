package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider/openalex"
	"github.com/signalridge/armari/internal/domain/provider/semanticscholar"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

const (
	// DefaultOpenAlexBaseURL is the default OpenAlex Works API base URL.
	DefaultOpenAlexBaseURL = openalex.DefaultBaseURL
	// DefaultSemanticScholarBaseURL is the default Semantic Scholar Graph API base URL.
	DefaultSemanticScholarBaseURL = semanticscholar.DefaultBaseURL

	defaultProviderTimeout = 20 * time.Second
	defaultGraphUserAgent  = "armari/0.1 (local-citation-graph)"
	maxGraphResponseBytes  = 8 * 1024 * 1024
	defaultRateLimitPause  = 30 * time.Second
	perSecondRetryAfter    = time.Second
	openAlexBatchSize      = 50
)

type providerHTTP struct {
	name       string
	baseURL    string
	client     *http.Client
	authorizer OutboundAuthorizer
	limiter    ProviderLimiter
	now        func() time.Time
	// on429 lets a provider classify a 429 before the generic pause is applied.
	// A non-nil return is surfaced as-is and no provider-wide pause or persisted
	// cooldown is recorded. secrets carries the credentials used for the request.
	on429 func(body []byte, header http.Header, retryAfter time.Duration, secrets []string) error
}

func newProviderHTTP(name, defaultBaseURL string, cfg ProviderConfig) *providerHTTP {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = strings.TrimRight(defaultBaseURL, "/")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultProviderTimeout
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
	prevRedirect := wrapped.CheckRedirect
	wrapped.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if prevRedirect != nil {
			if err := prevRedirect(req, via); err != nil {
				return err
			}
		}
		if len(via) > 0 && via[0] != nil && !privacy.SameOrigin(via[0].URL, req.URL) {
			scrubCrossOriginRedirectRequest(req)
		}
		return nil
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &providerHTTP{
		name:       name,
		baseURL:    baseURL,
		client:     wrapped,
		authorizer: cfg.Authorizer,
		limiter:    cfg.Limiter,
		now:        nowFn,
	}
}

func scrubCrossOriginRedirectRequest(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Del("Authorization")
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Cookie")
	req.Header.Del("Referer")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	if req.URL != nil && req.URL.RawQuery != "" {
		q := req.URL.Query()
		changed := false
		for k := range q {
			switch strings.ToLower(k) {
			case "api_key", "apikey", "key", "token", "access_token", "mailto":
				q.Del(k)
				changed = true
			}
		}
		if changed {
			req.URL.RawQuery = q.Encode()
		}
	}
}

func sanitizeSecrets(s string, secrets ...string) string {
	out := s
	for _, sec := range secrets {
		if trimmed := strings.TrimSpace(sec); trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[redacted]")
			if q := url.QueryEscape(trimmed); q != trimmed {
				out = strings.ReplaceAll(out, q, "[redacted]")
			}
			if p := url.PathEscape(trimmed); p != trimmed {
				out = strings.ReplaceAll(out, p, "[redacted]")
			}
		}
	}
	return out
}

func stripURLQueryForAuth(rawURL string, secrets ...string) string {
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Scheme != "" && u.Host != "" {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
		rawURL = rawURL[:idx]
	}
	return sanitizeSecrets(rawURL, secrets...)
}

func (p *providerHTTP) doGet(ctx context.Context, req ProviderFetchRequest, rawURL string, headers map[string]string, secrets ...string) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if req.Seed.Private {
		return nil, 0, ErrPrivatePaper
	}
	if p.authorizer == nil {
		return nil, 0, fmt.Errorf("%w: no outbound authorizer configured for %s", ErrApprovalRequired, p.name)
	}
	if err := p.authorizer.Authorize(ctx, AuthRequest{
		LibraryID: req.LibraryID,
		PaperID:   req.Seed.PaperID,
		Private:   req.Seed.Private,
		Provider:  p.name,
		TargetURL: stripURLQueryForAuth(rawURL, secrets...),
	}); err != nil {
		return nil, 0, err
	}

	// Acquire provider concurrency slot FIRST, then reserve quota/pacing, and
	// deduct run request budget LAST immediately before firing HTTP Do.
	if p.limiter != nil {
		release, err := p.limiter.Acquire(ctx, p.name, req.Priority)
		if err != nil {
			return nil, 0, err
		}
		defer release()

		if err := p.limiter.ReserveQuota(ctx, p.name); err != nil {
			return nil, 0, err
		}
	}

	if req.Consume != nil {
		if err := req.Consume(); err != nil {
			return nil, 0, err
		}
	}

	meta := privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: req.Seed.PaperID,
		Private: req.Seed.Private,
		Source:  p.name,
		Purpose: privacy.PurposeGraph,
	}
	reqCtx := privacy.WithRequestMeta(ctx, meta)
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("graph: build request for %s: %s", p.name, sanitizeSecrets(err.Error(), secrets...))
	}
	httpReq.Header.Set("User-Agent", defaultGraphUserAgent)
	httpReq.Header.Set("Accept", "application/json")
	for k, v := range headers {
		if strings.TrimSpace(v) != "" {
			httpReq.Header.Set(k, v)
		}
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		safeMsg := sanitizeSecrets(err.Error(), secrets...)
		var ue *url.Error
		if errors.As(err, &ue) && ue != nil {
			cp := *ue
			cp.URL = stripURLQueryForAuth(cp.URL, secrets...)
			safeMsg = sanitizeSecrets(cp.Error(), secrets...)
		}
		if errors.Is(err, privacy.ErrPrivatePaper) {
			return nil, 0, fmt.Errorf("%w: %s", ErrPrivatePaper, safeMsg)
		}
		if errors.Is(err, privacy.ErrDenied) {
			return nil, 0, fmt.Errorf("%w: %s", ErrOutboundDenied, safeMsg)
		}
		return nil, 0, fmt.Errorf("graph: %s request failed: %s", p.name, safeMsg)
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxGraphResponseBytes+1))
	if readErr != nil {
		return nil, resp.StatusCode, fmt.Errorf("graph: read %s response: %w", p.name, readErr)
	}
	if len(body) > maxGraphResponseBytes {
		return nil, resp.StatusCode, fmt.Errorf("graph: %s response exceeded %d bytes", p.name, maxGraphResponseBytes)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), p.now())
		if p.on429 != nil {
			if err := p.on429(body, resp.Header, retryAfter, secrets); err != nil {
				return nil, resp.StatusCode, err
			}
		}
		// The budget path above may keep a long, deliberate reset; everything
		// else is bounded so a hostile or confused header cannot park the
		// provider for days.
		retryAfter = retryafter.Clamp(retryAfter)
		if retryAfter <= 0 {
			retryAfter = fallbackRetryAfter(body)
		}
		if p.limiter != nil {
			p.limiter.Pause(p.name, retryAfter)
			p.limiter.RecordRetryAfter(p.name, retryAfter)
		}
		return nil, resp.StatusCode, &RateLimitError{
			Provider:   p.name,
			StatusCode: resp.StatusCode,
			RetryAfter: retryAfter,
		}
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 256 {
			snippet = snippet[:256]
		}
		return nil, resp.StatusCode, fmt.Errorf("graph: %s HTTP %d: %s", p.name, resp.StatusCode, sanitizeSecrets(snippet, secrets...))
	}
	return body, resp.StatusCode, nil
}

// fallbackRetryAfter picks the pause for a 429 that carried no Retry-After. A
// per-second refusal (OpenAlex reason requests_per_second and friends) costs no
// budget and clears within about a second, so it gets a short backoff; anything
// else keeps the conservative default.
func fallbackRetryAfter(body []byte) time.Duration {
	var payload struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(body, &payload) == nil {
		switch payload.Reason {
		case "requests_per_second", "broad_boolean_query", "wide_or_filter", "semantic_search":
			return perSecondRetryAfter
		}
	}
	return defaultRateLimitPause
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	return retryafter.ParseUnclamped(raw, now)
}

// OpenAlexProvider expands 1-hop citations and references using the OpenAlex Works API.
// It only sends paper identifiers (DOI or OpenAlex ID), never titles.
type OpenAlexProvider struct {
	http       *providerHTTP
	apiKeyFunc func(context.Context) string
	mailtoFunc func(context.Context) string

	// budgetUntil records, per credential scope (index 1 = with API key), when
	// OpenAlex said that scope's daily credit budget resets. It is in-memory on
	// purpose: OpenAlex bills list requests only (single-work lookups cost 0) and
	// the free budget is shared per network address, so a persisted provider-wide
	// cooldown would block free lookups, keyed requests and a fresh instance.
	budgetMu    sync.Mutex
	budgetUntil [2]time.Time
}

// NewOpenAlexProvider constructs an OpenAlexProvider.
func NewOpenAlexProvider(cfg ProviderConfig) *OpenAlexProvider {
	p := &OpenAlexProvider{
		http:       newProviderHTTP(ProviderOpenAlex, DefaultOpenAlexBaseURL, cfg),
		apiKeyFunc: cfg.APIKeyFunc,
		mailtoFunc: cfg.MailtoFunc,
	}
	p.http.on429 = p.classify429
	return p
}

func budgetScope(hasKey bool) int {
	if hasKey {
		return 1
	}
	return 0
}

// classify429 turns OpenAlex's daily_budget 429 into a scoped quota error that
// follows the provider's own reset signal; other 429s (per-second limits, new
// account pacing) fall through to the generic Retry-After pause. Only a daily
// budget reads X-RateLimit-Reset: on a per-second 429 that header still counts
// down to midnight and would turn a one-second backoff into hours.
func (p *OpenAlexProvider) classify429(body []byte, header http.Header, retryAfter time.Duration, secrets []string) error {
	var payload struct {
		Reason     string `json:"reason"`
		Message    string `json:"message"`
		RetryAfter int64  `json:"retryAfter"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Reason != "daily_budget" {
		return nil
	}
	now := p.http.now()
	if retryAfter <= 0 && payload.RetryAfter > 0 {
		retryAfter = time.Duration(min(payload.RetryAfter, 366*24*3600)) * time.Second
	}
	if retryAfter <= 0 {
		if secs, err := strconv.Atoi(strings.TrimSpace(header.Get("X-RateLimit-Reset"))); err == nil && secs > 0 {
			retryAfter = time.Duration(min(secs, 366*24*3600)) * time.Second
		}
	}
	if retryAfter <= 0 {
		// OpenAlex documents the daily budget as resetting at midnight UTC.
		retryAfter = untilNextUTCMidnight(now)
	}
	// The budget is daily: a larger value is garbage (or a hostile server) and
	// would keep the in-memory budget "exhausted" for far too long.
	if limit := untilNextUTCMidnight(now) + time.Hour; retryAfter > limit {
		retryAfter = limit
	}
	hasKey := len(secrets) > 0 && strings.TrimSpace(secrets[0]) != ""
	p.budgetMu.Lock()
	p.budgetUntil[budgetScope(hasKey)] = now.Add(retryAfter)
	p.budgetMu.Unlock()
	return newBudgetError(now, retryAfter)
}

func untilNextUTCMidnight(now time.Time) time.Duration {
	u := now.UTC()
	next := time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
	return next.Sub(u)
}

func newBudgetError(now time.Time, retryAfter time.Duration) *QuotaExceededError {
	reset := now.Add(retryAfter).UTC().Truncate(time.Second)
	return &QuotaExceededError{
		Provider: ProviderOpenAlex,
		Message: fmt.Sprintf("%s (resets at %s)", OpenAlexBudgetMessage,
			reset.Format(time.RFC3339)),
		RetryAfter: retryAfter,
		ResetAt:    reset,
	}
}

// checkBudget fails fast, without a request, for billed (list) calls while the
// credential scope's budget is known to be exhausted.
func (p *OpenAlexProvider) checkBudget(hasKey bool) error {
	p.budgetMu.Lock()
	until := p.budgetUntil[budgetScope(hasKey)]
	p.budgetMu.Unlock()
	now := p.http.now()
	if rem := until.Sub(now); rem > 0 {
		return newBudgetError(now, rem)
	}
	return nil
}

// Name returns "openalex".
func (p *OpenAlexProvider) Name() string { return ProviderOpenAlex }

// BaseURL returns the configured OpenAlex base URL.
func (p *OpenAlexProvider) BaseURL() string { return p.http.baseURL }

func (p *OpenAlexProvider) resolveCreds(ctx context.Context) (apiKey, mailto string) {
	if p.apiKeyFunc != nil {
		apiKey = strings.TrimSpace(p.apiKeyFunc(ctx))
	}
	if p.mailtoFunc != nil {
		mailto = strings.TrimSpace(p.mailtoFunc(ctx))
	}
	return apiKey, mailto
}

const openAlexSelectFields = "id,doi,title,display_name,publication_year,cited_by_count,referenced_works,authorships,primary_location"

// Fetch retrieves 1-hop references and/or citations for req.Seed from OpenAlex.
func (p *OpenAlexProvider) Fetch(ctx context.Context, req ProviderFetchRequest) (ProviderFetchResult, error) {
	workLookupID := openAlexLookupKey(req.Seed)
	if workLookupID == "" {
		return ProviderFetchResult{}, ErrNoIdentifier
	}
	limit := req.Limit
	if limit <= 0 || limit > MaxPerDirectionLimit {
		limit = DefaultPerDirectionLimit
	}
	apiKey, mailto := p.resolveCreds(ctx)

	params := url.Values{}
	params.Set("select", openAlexSelectFields)
	if apiKey != "" {
		params.Set("api_key", apiKey)
	}
	if mailto != "" {
		params.Set("mailto", mailto)
	}
	seedURL := fmt.Sprintf("%s/works/%s?%s", p.http.baseURL, url.PathEscape(workLookupID), params.Encode())
	body, status, err := p.http.doGet(ctx, req, seedURL, nil, apiKey, mailto)
	if err != nil {
		return ProviderFetchResult{}, err
	}
	out := ProviderFetchResult{RequestsUsed: 1}
	if status == http.StatusNotFound || len(body) == 0 {
		return out, nil
	}

	var seedWork openalex.Work
	if err := json.Unmarshal(body, &seedWork); err != nil {
		return out, fmt.Errorf("graph: decode openalex seed work: %w", err)
	}
	seedNode := openAlexWorkToNode(seedWork)
	if seedNode.ID == "" {
		return out, nil
	}
	out.Nodes = append(out.Nodes, seedNode)
	oaSeedID := normalizeOpenAlexID(seedWork.ID)

	// Fetch references (outgoing edges: seed -> referenced work).
	if req.Direction == DirectionBoth || req.Direction == DirectionReferences {
		refIDs := make([]string, 0, min(len(seedWork.ReferencedWorks), limit))
		for _, rw := range seedWork.ReferencedWorks {
			if id := normalizeOpenAlexID(rw); id != "" {
				refIDs = append(refIDs, id)
				if len(refIDs) >= limit {
					break
				}
			}
		}
		for start := 0; start < len(refIDs); start += openAlexBatchSize {
			end := min(start+openAlexBatchSize, len(refIDs))
			chunk := refIDs[start:end]
			rParams := url.Values{}
			rParams.Set("filter", "openalex:"+strings.Join(chunk, "|"))
			rParams.Set("per-page", strconv.Itoa(len(chunk)))
			rParams.Set("select", "id,doi,title,display_name,publication_year,cited_by_count,authorships,primary_location")
			if apiKey != "" {
				rParams.Set("api_key", apiKey)
			}
			if mailto != "" {
				rParams.Set("mailto", mailto)
			}
			if err := p.checkBudget(apiKey != ""); err != nil {
				return out, err
			}
			refURL := fmt.Sprintf("%s/works?%s", p.http.baseURL, rParams.Encode())
			refBody, refStatus, rErr := p.http.doGet(ctx, req, refURL, nil, apiKey, mailto)
			if rErr != nil {
				return out, rErr
			}
			out.RequestsUsed++
			if refStatus == http.StatusNotFound || len(refBody) == 0 {
				continue
			}
			var list openalex.ListResponse
			if err := json.Unmarshal(refBody, &list); err != nil {
				return out, fmt.Errorf("graph: decode openalex references: %w", err)
			}
			for _, w := range list.Results {
				n := openAlexWorkToNode(w)
				if n.ID == "" || n.ID == seedNode.ID {
					continue
				}
				out.Nodes = append(out.Nodes, n)
				out.Edges = append(out.Edges, CachedEdge{
					CitingNodeID: seedNode.ID,
					CitedNodeID:  n.ID,
					Source:       SourceOpenAlex,
				})
			}
		}
	}

	// Fetch citations (incoming edges: citing work -> seed).
	if (req.Direction == DirectionBoth || req.Direction == DirectionCitations) && oaSeedID != "" {
		cParams := url.Values{}
		cParams.Set("filter", "cites:"+oaSeedID)
		cParams.Set("per-page", strconv.Itoa(limit))
		cParams.Set("sort", "cited_by_count:desc")
		cParams.Set("select", "id,doi,title,display_name,publication_year,cited_by_count,authorships,primary_location")
		if apiKey != "" {
			cParams.Set("api_key", apiKey)
		}
		if mailto != "" {
			cParams.Set("mailto", mailto)
		}
		if err := p.checkBudget(apiKey != ""); err != nil {
			return out, err
		}
		citeURL := fmt.Sprintf("%s/works?%s", p.http.baseURL, cParams.Encode())
		citeBody, citeStatus, cErr := p.http.doGet(ctx, req, citeURL, nil, apiKey, mailto)
		if cErr != nil {
			return out, cErr
		}
		out.RequestsUsed++
		if citeStatus != http.StatusNotFound && len(citeBody) > 0 {
			var list openalex.ListResponse
			if err := json.Unmarshal(citeBody, &list); err != nil {
				return out, fmt.Errorf("graph: decode openalex citations: %w", err)
			}
			for _, w := range list.Results {
				n := openAlexWorkToNode(w)
				if n.ID == "" || n.ID == seedNode.ID {
					continue
				}
				out.Nodes = append(out.Nodes, n)
				out.Edges = append(out.Edges, CachedEdge{
					CitingNodeID: n.ID,
					CitedNodeID:  seedNode.ID,
					Source:       SourceOpenAlex,
				})
			}
		}
	}

	return out, nil
}

func openAlexLookupKey(seed SeedPaper) string {
	if seed.OpenAlexID != "" {
		return normalizeOpenAlexID(seed.OpenAlexID)
	}
	if seed.DOI != "" {
		return "https://doi.org/" + seed.DOI
	}
	if seed.ArXivID != "" {
		return "https://doi.org/10.48550/arXiv." + seed.ArXivID
	}
	return ""
}

// openAlexWorkToNode builds a CachedNode strictly from upstream OpenAlex fields
// (never copying local library paper metadata).
func openAlexWorkToNode(w openalex.Work) CachedNode {
	normDOI, _ := ident.NormalizeDOI(w.DOI)
	var normArXiv string
	if normDOI != "" && ident.IsArXivDOI(normDOI) {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
			normArXiv = aid
		}
	}
	oaID := normalizeOpenAlexID(w.ID)

	title := strings.TrimSpace(w.Title)
	if title == "" {
		title = strings.TrimSpace(w.DisplayName)
	}
	var authors []string
	for _, a := range w.Authorships {
		if name := strings.TrimSpace(a.Author.DisplayName); name != "" {
			authors = append(authors, name)
		}
	}
	var venue, landingURL string
	if w.PrimaryLocation != nil {
		landingURL = strings.TrimSpace(w.PrimaryLocation.LandingURL)
		if w.PrimaryLocation.Source != nil {
			venue = strings.TrimSpace(w.PrimaryLocation.Source.DisplayName)
		}
	}
	if landingURL == "" && oaID != "" {
		landingURL = "https://openalex.org/" + oaID
	}

	id := CanonicalExternalNodeID(normDOI, normArXiv, oaID, "", "")
	return CachedNode{
		ID:            id,
		Title:         title,
		Authors:       authors,
		Year:          w.PublicationYear,
		Venue:         venue,
		DOI:           normDOI,
		ArXivID:       normArXiv,
		OpenAlexID:    oaID,
		URL:           landingURL,
		CitationCount: w.CitedByCount,
	}
}

// SemanticScholarProvider expands 1-hop citations and references using the
// Semantic Scholar Graph API, capturing citation contexts, intents, and influential flags.
type SemanticScholarProvider struct {
	http       *providerHTTP
	apiKeyFunc func(context.Context) string
}

// NewSemanticScholarProvider constructs a SemanticScholarProvider.
func NewSemanticScholarProvider(cfg ProviderConfig) *SemanticScholarProvider {
	return &SemanticScholarProvider{
		http:       newProviderHTTP(ProviderSemanticScholar, DefaultSemanticScholarBaseURL, cfg),
		apiKeyFunc: cfg.APIKeyFunc,
	}
}

// Name returns "semanticscholar".
func (p *SemanticScholarProvider) Name() string { return ProviderSemanticScholar }

// BaseURL returns the configured Semantic Scholar Graph API base URL.
func (p *SemanticScholarProvider) BaseURL() string { return p.http.baseURL }

func (p *SemanticScholarProvider) resolveAPIKey(ctx context.Context) string {
	if p.apiKeyFunc != nil {
		return strings.TrimSpace(p.apiKeyFunc(ctx))
	}
	return ""
}

const (
	s2RefFields  = "contexts,intents,isInfluential,citedPaper.paperId,citedPaper.title,citedPaper.year,citedPaper.venue,citedPaper.authors,citedPaper.externalIds,citedPaper.citationCount,citedPaper.url"
	s2CiteFields = "contexts,intents,isInfluential,citingPaper.paperId,citingPaper.title,citingPaper.year,citingPaper.venue,citingPaper.authors,citingPaper.externalIds,citingPaper.citationCount,citingPaper.url"
)

// Fetch retrieves 1-hop references and/or citations with contexts/intents from
// Semantic Scholar. Never copies local library metadata into graph_nodes, and
// caches nothing when upstream returns 404 or no edges.
func (p *SemanticScholarProvider) Fetch(ctx context.Context, req ProviderFetchRequest) (ProviderFetchResult, error) {
	paperKey := s2LookupKey(req.Seed)
	if paperKey == "" {
		return ProviderFetchResult{}, ErrNoIdentifier
	}
	limit := req.Limit
	if limit <= 0 || limit > MaxPerDirectionLimit {
		limit = DefaultPerDirectionLimit
	}
	apiKey := p.resolveAPIKey(ctx)
	headers := map[string]string{}
	if apiKey != "" {
		headers["x-api-key"] = apiKey
	}

	// Minimal identifier-only anchor node (no local title/venue/year); only
	// persisted when Semantic Scholar returns >= 1 upstream edge.
	anchorID := req.Seed.CanonicalSeedKey()
	anchorNode := CachedNode{
		ID:      anchorID,
		DOI:     req.Seed.DOI,
		ArXivID: req.Seed.ArXivID,
		S2ID:    req.Seed.S2ID,
	}
	var out ProviderFetchResult
	anchorAdded := false
	ensureAnchor := func() {
		if !anchorAdded && anchorID != "" {
			out.Nodes = append(out.Nodes, anchorNode)
			anchorAdded = true
		}
	}

	if req.Direction == DirectionBoth || req.Direction == DirectionReferences {
		params := url.Values{}
		params.Set("fields", s2RefFields)
		params.Set("limit", strconv.Itoa(limit))
		refURL := fmt.Sprintf("%s/paper/%s/references?%s", p.http.baseURL, url.PathEscape(paperKey), params.Encode())
		body, status, err := p.http.doGet(ctx, req, refURL, headers, apiKey)
		if err != nil {
			return out, err
		}
		out.RequestsUsed++
		if status != http.StatusNotFound && len(body) > 0 {
			var resp semanticscholar.RefsResponse
			if err := json.Unmarshal(body, &resp); err != nil {
				return out, fmt.Errorf("graph: decode s2 references: %w", err)
			}
			for _, item := range resp.Data {
				if item.CitedPaper == nil {
					continue
				}
				n := s2PaperToNode(*item.CitedPaper)
				if n.ID == "" || n.ID == anchorID {
					continue
				}
				ensureAnchor()
				out.Nodes = append(out.Nodes, n)
				out.Edges = append(out.Edges, CachedEdge{
					CitingNodeID:  anchorID,
					CitedNodeID:   n.ID,
					Source:        SourceSemanticScholar,
					Contexts:      cleanStrings(item.Contexts),
					Intents:       cleanStrings(item.Intents),
					IsInfluential: item.IsInfluential,
				})
			}
		}
	}

	if req.Direction == DirectionBoth || req.Direction == DirectionCitations {
		params := url.Values{}
		params.Set("fields", s2CiteFields)
		params.Set("limit", strconv.Itoa(limit))
		citeURL := fmt.Sprintf("%s/paper/%s/citations?%s", p.http.baseURL, url.PathEscape(paperKey), params.Encode())
		body, status, err := p.http.doGet(ctx, req, citeURL, headers, apiKey)
		if err != nil {
			return out, err
		}
		out.RequestsUsed++
		if status != http.StatusNotFound && len(body) > 0 {
			var resp semanticscholar.CitesResponse
			if err := json.Unmarshal(body, &resp); err != nil {
				return out, fmt.Errorf("graph: decode s2 citations: %w", err)
			}
			for _, item := range resp.Data {
				if item.CitingPaper == nil {
					continue
				}
				n := s2PaperToNode(*item.CitingPaper)
				if n.ID == "" || n.ID == anchorID {
					continue
				}
				ensureAnchor()
				out.Nodes = append(out.Nodes, n)
				out.Edges = append(out.Edges, CachedEdge{
					CitingNodeID:  n.ID,
					CitedNodeID:   anchorID,
					Source:        SourceSemanticScholar,
					Contexts:      cleanStrings(item.Contexts),
					Intents:       cleanStrings(item.Intents),
					IsInfluential: item.IsInfluential,
				})
			}
		}
	}

	return out, nil
}

func s2LookupKey(seed SeedPaper) string {
	if seed.S2ID != "" {
		return seed.S2ID
	}
	if seed.DOI != "" {
		return "DOI:" + seed.DOI
	}
	if seed.ArXivID != "" {
		return "ARXIV:" + seed.ArXivID
	}
	return ""
}

func s2PaperToNode(p semanticscholar.Paper) CachedNode {
	var normDOI, normArXiv string
	if p.ExternalIDs != nil {
		if p.ExternalIDs.DOI != "" {
			normDOI, _ = ident.NormalizeDOI(p.ExternalIDs.DOI)
		}
		if p.ExternalIDs.ArXiv != "" {
			normArXiv, _, _ = ident.NormalizeArXiv(p.ExternalIDs.ArXiv)
		}
	}
	if normArXiv == "" && normDOI != "" && ident.IsArXivDOI(normDOI) {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
			normArXiv = aid
		}
	}
	var authors []string
	for _, a := range p.Authors {
		if name := strings.TrimSpace(a.Name); name != "" {
			authors = append(authors, name)
		}
	}
	id := CanonicalExternalNodeID(normDOI, normArXiv, "", p.PaperID, "")
	return CachedNode{
		ID:            id,
		Title:         strings.TrimSpace(p.Title),
		Authors:       authors,
		Year:          p.Year,
		Venue:         strings.TrimSpace(p.Venue),
		DOI:           normDOI,
		ArXivID:       normArXiv,
		S2ID:          strings.TrimSpace(p.PaperID),
		URL:           strings.TrimSpace(p.URL),
		CitationCount: p.CitationCount,
	}
}

func cleanStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			addUniqueStr(&out, t)
		}
	}
	return out
}

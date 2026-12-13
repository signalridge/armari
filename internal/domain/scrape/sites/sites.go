package sites

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

//go:embed sites.json
var embeddedSiteSpecsJSON []byte

const (
	siteMaxHTMLBytes   = 2 << 20 // 2 MiB
	siteMaxRedirects   = 5
	siteDefaultTimeout = 15 * time.Second
)

// ErrAntiBotChallenge indicates the site returned an anti-bot or CAPTCHA verification
// page; per project policy it is never bypassed and requires manual user entry.
var ErrAntiBotChallenge = errors.New("scrape: site returned an anti-bot or verification challenge")

// SiteHTMLRule declaratively selects text or attribute content from an HTML node.
type SiteHTMLRule struct {
	Field       string `json:"field"`
	Tag         string `json:"tag"`
	Attr        string `json:"attr,omitempty"`
	Contains    string `json:"contains,omitempty"`
	ChildTag    string `json:"childTag,omitempty"`
	ValueAttr   string `json:"valueAttr,omitempty"`
	StripPrefix string `json:"stripPrefix,omitempty"`
	Multi       bool   `json:"multi,omitempty"`
}

// SiteEmbeddedJSONRule declaratively extracts metadata from an embedded JSON script.
type SiteEmbeddedJSONRule struct {
	Format string `json:"format"`
	Marker string `json:"marker"`
}

// SiteSpec defines one data-driven publisher or repository metadata adapter (M-P-03).
type SiteSpec struct {
	ID                string                 `json:"id"`
	DisplayName       string                 `json:"displayName"`
	Hosts             []string               `json:"hosts"`
	MinIntervalMs     int                    `json:"minIntervalMs"`
	DefaultType       string                 `json:"defaultType,omitempty"`
	DefaultVenue      string                 `json:"defaultVenue,omitempty"`
	DefaultVenueShort string                 `json:"defaultVenueShort,omitempty"`
	DefaultPublisher  string                 `json:"defaultPublisher,omitempty"`
	IsOpenAccessVenue bool                   `json:"isOpenAccessVenue"`
	OACriterion       string                 `json:"oaCriterion,omitempty"`
	JSONLD            bool                   `json:"jsonLd,omitempty"`
	EmbeddedJSON      []SiteEmbeddedJSONRule `json:"embeddedJson,omitempty"`
	MetaKeys          map[string][]string    `json:"metaKeys,omitempty"`
	HTMLSelectors     []SiteHTMLRule         `json:"htmlSelectors,omitempty"`
}

// SiteInfo summarizes a configured site adapter for listing and UI display.
type SiteInfo struct {
	ID                string   `json:"id"`
	DisplayName       string   `json:"displayName"`
	Hosts             []string `json:"hosts"`
	IsOpenAccessVenue bool     `json:"isOpenAccessVenue"`
	MinIntervalMs     int      `json:"minIntervalMs"`
}

// ProviderLimiter coordinates shared provider concurrency and 429 cooldowns
// across interactive and background requests (implemented directly by *sched.ProviderPool).
type ProviderLimiter interface {
	Acquire(ctx context.Context, provider string, priority int) (release func(), err error)
	Pause(provider string, retryAfter time.Duration) time.Time
}

// SiteRegistryConfig configures a SiteRegistry's HTTP client, privacy gate, and rate limits.
type SiteRegistryConfig struct {
	Privacy             privacy.Checker
	Pool                ProviderLimiter
	HTTPClient          *http.Client
	Timeout             time.Duration
	AuthorizeHop        func(ctx context.Context, target *url.URL, private bool) error
	MinIntervalOverride func(siteID string) time.Duration
}

// SiteFetchOptions supplies paper privacy context and optional adapter override for FetchSite.
type SiteFetchOptions struct {
	PaperID      string
	Private      bool
	AdapterID    string
	Privacy      privacy.Checker
	Pool         ProviderLimiter
	HTTPClient   *http.Client
	AuthorizeHop func(ctx context.Context, target *url.URL, private bool) error
}

// SiteScrapeResult contains the extracted metadata patch, matched adapter ID, and non-fatal warnings.
type SiteScrapeResult struct {
	URL              string
	Adapter          string
	AdapterName      string
	Patch            Patch
	Warnings         []string
	AllowManualEntry bool
}

type siteLimiter struct {
	mu          sync.Mutex
	nextAllowed time.Time
}

// SiteRegistry matches publisher URLs against data-driven SiteSpecs, enforces
// privacy/outbound gates and per-site rate limits, and parses page metadata.
type SiteRegistry struct {
	specs               []SiteSpec
	generic             SiteSpec
	privacy             privacy.Checker
	pool                ProviderLimiter
	baseClient          *http.Client
	timeout             time.Duration
	authorizeHop        func(ctx context.Context, target *url.URL, private bool) error
	minIntervalOverride func(siteID string) time.Duration

	limiterMu sync.Mutex
	limiters  map[string]*siteLimiter
}

// DefaultSiteRegistry loads the embedded data-driven site adapter table with a
// fail-closed offline privacy manager.
func DefaultSiteRegistry() *SiteRegistry {
	return NewSiteRegistry(nil, SiteRegistryConfig{})
}

// LoadEmbeddedSiteSpecs parses the embedded data-driven sites.json definitions.
func LoadEmbeddedSiteSpecs() ([]SiteSpec, error) {
	var specs []SiteSpec
	if err := json.Unmarshal(embeddedSiteSpecsJSON, &specs); err != nil {
		return nil, fmt.Errorf("scrape: decode embedded sites.json: %w", err)
	}
	return specs, nil
}

// NewSiteRegistry constructs a SiteRegistry from specs (or the embedded defaults when nil).
func NewSiteRegistry(specs []SiteSpec, cfg SiteRegistryConfig) *SiteRegistry {
	if len(specs) == 0 {
		loaded, err := LoadEmbeddedSiteSpecs()
		if err == nil {
			specs = loaded
		}
	}

	var specific []SiteSpec
	generic := SiteSpec{
		ID:          "generic",
		DisplayName: "Generic Scholarly Webpage",
		Hosts:       []string{"*"},
		JSONLD:      true,
	}
	for _, s := range specs {
		cp := s
		if cp.ID == "generic" {
			generic = cp
			continue
		}
		specific = append(specific, cp)
	}

	checker := cfg.Privacy
	if checker == nil {
		checker = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = siteDefaultTimeout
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

	return &SiteRegistry{
		specs:               specific,
		generic:             generic,
		privacy:             checker,
		pool:                cfg.Pool,
		baseClient:          baseClient,
		timeout:             timeout,
		authorizeHop:        cfg.AuthorizeHop,
		minIntervalOverride: cfg.MinIntervalOverride,
		limiters:            make(map[string]*siteLimiter),
	}
}

// ListSites returns all configured site adapters including the generic fallback.
func (r *SiteRegistry) ListSites() []SiteInfo {
	out := make([]SiteInfo, 0, len(r.specs)+1)
	for _, s := range r.specs {
		out = append(out, SiteInfo{
			ID:                s.ID,
			DisplayName:       s.DisplayName,
			Hosts:             append([]string(nil), s.Hosts...),
			IsOpenAccessVenue: s.IsOpenAccessVenue,
			MinIntervalMs:     s.MinIntervalMs,
		})
	}
	out = append(out, SiteInfo{
		ID:                r.generic.ID,
		DisplayName:       r.generic.DisplayName,
		Hosts:             append([]string(nil), r.generic.Hosts...),
		IsOpenAccessVenue: r.generic.IsOpenAccessVenue,
		MinIntervalMs:     r.generic.MinIntervalMs,
	})
	return out
}

// MatchURL selects the SiteSpec matching rawURL's hostname, falling back to generic.
func (r *SiteRegistry) MatchURL(rawURL string) (SiteSpec, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return SiteSpec{}, false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	for _, s := range r.specs {
		for _, pattern := range s.Hosts {
			p := strings.ToLower(strings.TrimSpace(pattern))
			if p == "" {
				continue
			}
			if host == p || strings.HasSuffix(host, "."+p) {
				return s, true
			}
		}
	}
	return r.generic, true
}

// FetchSite fetches rawURL subject to privacy policy, per-hop outbound approval,
// and per-site rate limiting, then extracts metadata using the matched SiteSpec.
func (r *SiteRegistry) FetchSite(ctx context.Context, rawURL string, opts SiteFetchOptions) (SiteScrapeResult, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return SiteScrapeResult{}, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  "site",
			Err:     ErrInvalidInput,
			Message: "url must be a valid http or https URL",
		}
	}

	spec, _ := r.MatchURL(parsed.String())
	if opts.AdapterID != "" {
		for _, candidate := range r.specs {
			if candidate.ID == opts.AdapterID {
				spec = candidate
				break
			}
		}
	}

	checker := opts.Privacy
	if checker == nil {
		checker = r.privacy
	}
	authHop := opts.AuthorizeHop
	if authHop == nil {
		authHop = r.authorizeHop
	}
	baseHTTP := opts.HTTPClient
	if baseHTTP == nil {
		baseHTTP = r.baseClient
	}
	pool := opts.Pool
	if pool == nil {
		pool = r.pool
	}
	poolProvider := "site:" + spec.ID
	if pool != nil {
		release, perr := pool.Acquire(ctx, poolProvider, 0)
		if perr != nil {
			return SiteScrapeResult{}, &ScrapeError{
				Class:  model.ErrTransient,
				Source: poolProvider,
				Err:    perr,
			}
		}
		defer release()
	}

	doRequest := func(reqCtx context.Context, method, targetURL string, headers map[string]string, reqBody string) ([]byte, string, int, error) {
		return r.doSiteHTTP(reqCtx, opts, spec, checker, authHop, pool, baseHTTP, method, targetURL, headers, reqBody)
	}

	body, finalURL, _, err := doRequest(ctx, http.MethodGet, parsed.String(), map[string]string{
		"Accept": "text/html,application/xhtml+xml",
	}, "")
	if err != nil {
		return SiteScrapeResult{}, err
	}

	// If no explicit AdapterID override was provided, re-match against finalURL after redirects.
	finalSpec := spec
	if opts.AdapterID == "" && finalURL != parsed.String() {
		if matched, ok := r.MatchURL(finalURL); ok {
			finalSpec = matched
		}
	}
	parsedState, perr := parseSiteWithSpecDetailed(finalSpec, finalURL, string(body))
	if perr != nil {
		return SiteScrapeResult{}, perr
	}
	res := parsedState.Result

	// Optional secondary citation export (BibTeX/RIS/XML/JSON) routed through the same
	// outbound gate & per-site rate limiter; falls back gracefully to HTML metadata.
	if parsedState.Doc != nil {
		exportDoRequest := func(reqCtx context.Context, method, targetURL string, headers map[string]string, reqBody string) ([]byte, string, int, error) {
			return r.doSiteHTTP(reqCtx, opts, finalSpec, checker, authHop, pool, baseHTTP, method, targetURL, headers, reqBody)
		}
		fctx := &siteFetchCtx{
			Ctx:          ctx,
			Opts:         opts,
			Spec:         finalSpec,
			PageURL:      finalURL,
			ParsedURL:    parsed,
			Doc:          parsedState.Doc,
			RawHTML:      string(body),
			BasePatch:    res.Patch,
			BasePDF:      parsedState.PDFCandidate,
			IsExplicitOA: parsedState.IsExplicitOA,
			OACriterion:  parsedState.OACriterion,
			ExportLinks:  parsedState.ExportLinks,
			DoRequest:    exportDoRequest,
		}
		var (
			expPatch Patch
			expPDF   string
			expOA    bool
			expOACr  string
			expOK    bool
		)
		if tr := getSiteTranslator(finalSpec.ID); tr != nil {
			expPatch, expPDF, expOA, expOACr, expOK, _ = tr.FetchExport(fctx)
		}
		if !expOK && len(parsedState.ExportLinks) > 0 {
			if p, ok := fetchGenericExportLinks(fctx); ok {
				expPatch = mergeSitePatches(res.Patch, p)
				expPDF = parsedState.PDFCandidate
				expOA = parsedState.IsExplicitOA
				expOACr = parsedState.OACriterion
				expOK = true
			}
		}
		if expOK {
			finalizeSitePatch(&expPatch, finalSpec, finalURL, expPDF, expOA, expOACr, parsedState.DocTitle)
			res.Patch = expPatch
			res.Warnings = nil
			res.AllowManualEntry = false
		}
	}
	return res, nil
}

func (r *SiteRegistry) doSiteHTTP(
	ctx context.Context,
	opts SiteFetchOptions,
	spec SiteSpec,
	checker privacy.Checker,
	authHop func(ctx context.Context, target *url.URL, private bool) error,
	pool ProviderLimiter,
	baseHTTP *http.Client,
	method string,
	rawTargetURL string,
	headers map[string]string,
	reqBody string,
) ([]byte, string, int, error) {
	target, err := url.Parse(strings.TrimSpace(rawTargetURL))
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return nil, "", 0, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  "site:" + spec.ID,
			Err:     ErrInvalidInput,
			Message: "target URL must be http or https",
		}
	}

	checkHop := func(hop *url.URL) error {
		if hop == nil || (hop.Scheme != "http" && hop.Scheme != "https") || hop.Hostname() == "" {
			return &ScrapeError{
				Class:   model.ErrPermanent,
				Source:  "site:" + spec.ID,
				Err:     ErrInvalidInput,
				Message: "redirect target must be http or https",
			}
		}
		if authHop != nil {
			if aerr := authHop(ctx, hop, opts.Private); aerr != nil {
				return aerr
			}
		}
		meta := privacy.RequestMeta{
			Kind:    privacy.KindScrapeIdentifier,
			PaperID: opts.PaperID,
			Private: opts.Private,
			Source:  "site:" + spec.ID,
			Purpose: privacy.PurposeSiteScrape,
		}
		if cc, ok := checker.(privacy.ContextChecker); ok {
			return cc.CheckContext(ctx, meta, hop)
		}
		return checker.Check(meta, hop)
	}

	if err := checkHop(target); err != nil {
		return nil, "", 0, err
	}

	poolProvider := "site:" + spec.ID
	if err := r.waitRateLimit(ctx, spec); err != nil {
		return nil, "", 0, &ScrapeError{
			Class:  model.ErrTransient,
			Source: poolProvider,
			Err:    err,
		}
	}

	reqCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: opts.PaperID,
		Private: opts.Private,
		Source:  "site:" + spec.ID,
		Purpose: privacy.PurposeSiteScrape,
	})

	client := privacy.WrapClient(baseHTTP, checker)
	client.Jar = nil
	origRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= siteMaxRedirects {
			return &ScrapeError{
				Class:   model.ErrPermanent,
				Source:  "site:" + spec.ID,
				Message: fmt.Sprintf("stopped after %d redirects", siteMaxRedirects),
			}
		}
		if err := checkHop(req.URL); err != nil {
			return err
		}
		if origRedirect != nil {
			return origRedirect(req, via)
		}
		return nil
	}

	var bodyReader io.Reader
	if reqBody != "" {
		bodyReader = strings.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, target.String(), bodyReader)
	if err != nil {
		return nil, "", 0, &ScrapeError{
			Class:  model.ErrPermanent,
			Source: "site:" + spec.ID,
			Err:    err,
		}
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, privacy.ErrDenied) {
			return nil, "", 0, err
		}
		var se *ScrapeError
		if errors.As(err, &se) {
			return nil, "", 0, se
		}
		return nil, "", 0, &ScrapeError{
			Class:   model.ErrTransient,
			Source:  "site:" + spec.ID,
			Message: "fetch site page",
			Err:     err,
		}
	}
	defer resp.Body.Close()

	finalURL := target.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusForbidden {
		return nil, finalURL, resp.StatusCode, &ScrapeError{
			Class:   model.ErrNeedsUser,
			Source:  "site:" + spec.ID,
			Code:    resp.StatusCode,
			Message: fmt.Sprintf("site denied access (HTTP %d); manual metadata entry required", resp.StatusCode),
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == 425 || resp.StatusCode >= 500 {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		if retryAfter > 0 {
			r.recordRetryAfter(spec.ID, retryAfter)
		}
		if pool != nil && (resp.StatusCode == http.StatusTooManyRequests || retryAfter > 0) {
			pool.Pause(poolProvider, retryAfter)
		}
		return nil, finalURL, resp.StatusCode, &ScrapeError{
			Class:      model.ErrTransient,
			Source:     poolProvider,
			Code:       resp.StatusCode,
			RetryAfter: retryAfter,
			Message:    fmt.Sprintf("site returned HTTP %d", resp.StatusCode),
		}
	}
	if resp.StatusCode >= 400 {
		return nil, finalURL, resp.StatusCode, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  "site:" + spec.ID,
			Code:    resp.StatusCode,
			Message: fmt.Sprintf("site returned HTTP %d", resp.StatusCode),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, siteMaxHTMLBytes))
	if err != nil {
		return nil, finalURL, resp.StatusCode, &ScrapeError{
			Class:   model.ErrTransient,
			Source:  "site:" + spec.ID,
			Message: "read site response",
			Err:     err,
		}
	}
	return body, finalURL, resp.StatusCode, nil
}

func (r *SiteRegistry) getOrCreateLimiter(siteID string) *siteLimiter {
	r.limiterMu.Lock()
	defer r.limiterMu.Unlock()
	lim, ok := r.limiters[siteID]
	if !ok {
		lim = &siteLimiter{}
		r.limiters[siteID] = lim
	}
	return lim
}

func (r *SiteRegistry) recordRetryAfter(siteID string, retryAfter time.Duration) {
	retryAfter = retryafter.Clamp(retryAfter)
	if retryAfter <= 0 {
		return
	}
	lim := r.getOrCreateLimiter(siteID)
	lim.mu.Lock()
	until := time.Now().Add(retryAfter)
	if until.After(lim.nextAllowed) {
		lim.nextAllowed = until
	}
	lim.mu.Unlock()
}

func (r *SiteRegistry) waitRateLimit(ctx context.Context, spec SiteSpec) error {
	interval := time.Duration(spec.MinIntervalMs) * time.Millisecond
	if r.minIntervalOverride != nil {
		interval = r.minIntervalOverride(spec.ID)
	}

	lim := r.getOrCreateLimiter(spec.ID)
	lim.mu.Lock()
	now := time.Now()
	var wait time.Duration
	if !lim.nextAllowed.IsZero() && lim.nextAllowed.After(now) {
		wait = lim.nextAllowed.Sub(now)
	}
	if interval > 0 {
		base := now
		if wait > 0 {
			base = lim.nextAllowed
		}
		lim.nextAllowed = base.Add(interval)
	}
	lim.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	return sleepCtx(ctx, wait)
}

// ParseHTML parses htmlDoc using the SiteSpec matched to pageURL without making network calls.
func (r *SiteRegistry) ParseHTML(pageURL, htmlDoc string) (SiteScrapeResult, error) {
	spec, ok := r.MatchURL(pageURL)
	if !ok {
		spec = r.generic
	}
	return parseSiteWithSpec(spec, pageURL, htmlDoc)
}

type parsedSiteState struct {
	Result           SiteScrapeResult
	Doc              *html.Node
	DocTitle         string
	HasScholarlyMeta bool
	PDFCandidate     string
	IsExplicitOA     bool
	OACriterion      string
	ExportLinks      []exportLink
}

func parseSiteWithSpec(spec SiteSpec, pageURL, htmlDoc string) (SiteScrapeResult, error) {
	st, err := parseSiteWithSpecDetailed(spec, pageURL, htmlDoc)
	if err != nil {
		return SiteScrapeResult{}, err
	}
	return st.Result, nil
}

func parseSiteWithSpecDetailed(spec SiteSpec, pageURL, htmlDoc string) (parsedSiteState, error) {
	doc, err := html.Parse(strings.NewReader(htmlDoc))
	if err != nil {
		return parsedSiteState{}, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  "site:" + spec.ID,
			Message: "parse HTML",
			Err:     err,
		}
	}

	// Layer 1: Structured Zotero Embedded Metadata (RDF/DC/PRISM/eprints, JSON-LD, Highwire citation_*, Parsely).
	// Low-quality fallbacks (og:title, og:description, meta description, W3 author, byline, <title>) are deferred until after Layers 2-4.
	em := extractStructuredEmbeddedMetadata(doc, pageURL, spec)
	patch := em.Patch
	patch.Source = "site"
	patch.URL = pageURL

	pdfCandidate := em.PDFCandidate
	isExplicitOA := em.IsExplicitOA
	explicitOACr := em.ExplicitOACriterion
	hasScholarlyBibMeta := em.HasScholarlyMeta

	// Layer 2: Embedded publisher JSON blocks configured by SiteSpec (e.g. IEEE, ScienceDirect, OpenReview).
	for _, er := range spec.EmbeddedJSON {
		applyEmbeddedJSON(er, em.ScriptTags, &patch)
	}
	if patch.Title != "" || patch.Abstract != "" || patch.DOI != "" || len(patch.Creators) > 0 {
		if len(spec.EmbeddedJSON) > 0 {
			hasScholarlyBibMeta = true
		}
	}

	// Collect raw meta tags for site-specific MetaKeys overrides and URL/type fallbacks.
	metaSingle := make(map[string]string)
	metaMulti := make(map[string][]string)
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || strings.ToLower(n.Data) != "meta" {
			return
		}
		nameVal := attrVal(n, "name")
		if nameVal == "" {
			nameVal = attrVal(n, "property")
		}
		key := strings.ToLower(strings.TrimSpace(nameVal))
		content := strings.TrimSpace(attrVal(n, "content"))
		if key == "" || content == "" {
			return
		}
		metaMulti[key] = append(metaMulti[key], content)
		if _, exists := metaSingle[key]; !exists {
			metaSingle[key] = content
		}
	})

	// Layer 3: SiteSpec-specific MetaKeys (excluding low-quality SEO fallbacks) and HTML selector rules.
	metaKeys := spec.MetaKeys
	if len(metaKeys) > 0 {
		fillField := func(target *string, keys []string) string {
			if strings.TrimSpace(*target) != "" || len(keys) == 0 {
				return ""
			}
			for _, k := range keys {
				lk := strings.ToLower(k)
				if lk == "og:title" || lk == "og:description" || lk == "description" {
					continue
				}
				if v := cleanText(metaSingle[lk]); v != "" {
					*target = v
					return lk
				}
			}
			return ""
		}
		if fillField(&patch.Title, metaKeys["title"]) != "" {
			hasScholarlyBibMeta = true
		}
		if fillField(&patch.Abstract, metaKeys["abstract"]) != "" {
			hasScholarlyBibMeta = true
		}
		if fillField(&patch.Venue, metaKeys["venue"]) != "" {
			hasScholarlyBibMeta = true
		}
		fillField(&patch.VenueShort, metaKeys["venue_short"])
		fillField(&patch.Publisher, metaKeys["publisher"])
		fillField(&patch.Volume, metaKeys["volume"])
		fillField(&patch.Issue, metaKeys["issue"])
		fillField(&patch.Language, metaKeys["language"])
		if fillField(&patch.PMID, metaKeys["pmid"]) != "" {
			hasScholarlyBibMeta = true
		}
		if patch.DOI == "" {
			var rawDOI string
			fillField(&rawDOI, metaKeys["doi"])
			if norm := normalizeSiteDOI(rawDOI); norm != "" {
				patch.DOI = norm
				hasScholarlyBibMeta = true
			}
		}
		if patch.ArXivID == "" {
			var rawArXiv string
			fillField(&rawArXiv, metaKeys["arxiv_id"])
			if aid, _, ok := ident.NormalizeArXiv(rawArXiv); ok {
				patch.ArXivID = aid
				hasScholarlyBibMeta = true
			}
		}
		if patch.Date == "" || patch.Year == nil {
			var rawDate string
			fillField(&rawDate, metaKeys["date"])
			if rawDate != "" {
				applyRawSiteDate(&patch, rawDate)
			}
		}
		if fillField(&pdfCandidate, metaKeys["pdf_url"]) != "" {
			hasScholarlyBibMeta = true
		}
	}

	for _, rule := range spec.HTMLSelectors {
		if applyHTMLRule(doc, rule, &patch, &pdfCandidate) {
			hasScholarlyBibMeta = true
		}
	}

	// Layer 4: Ported site-specific translator HTML enhancements.
	var warnings []string
	parsedURL, _ := url.Parse(pageURL)
	if tr := getSiteTranslator(spec.ID); tr != nil {
		beforeHas := patch.Title != "" || len(patch.Creators) > 0 || patch.Abstract != "" || patch.DOI != "" || patch.PMID != "" || patch.ArXivID != ""
		tr.EnhanceHTML(&siteParseCtx{
			URL:          pageURL,
			ParsedURL:    parsedURL,
			Doc:          doc,
			RawHTML:      htmlDoc,
			Spec:         spec,
			Result:       &patch,
			PDFCandidate: &pdfCandidate,
			IsExplicitOA: &isExplicitOA,
			OACriterion:  &explicitOACr,
			Warnings:     &warnings,
			ExportLinks:  em.ExportLinks,
		})
		afterHas := patch.Title != "" || len(patch.Creators) > 0 || patch.Abstract != "" || patch.DOI != "" || patch.PMID != "" || patch.ArXivID != ""
		if !beforeHas && afterHas {
			hasScholarlyBibMeta = true
		}
	}

	// Only classify as anti-bot/login challenge when structured scholarly metadata is
	// absent, avoiding false positives on security/HCI papers discussing CAPTCHAs.
	if !hasScholarlyBibMeta {
		if reason := detectAntiBotChallenge(em.DocTitle, em.BodyText, em.ScriptTags, htmlDoc, em.HasPasswordInput); reason != "" {
			return parsedSiteState{}, &ScrapeError{
				Class:   model.ErrNeedsUser,
				Source:  "site:" + spec.ID,
				Message: reason + "; please enter metadata manually",
				Err:     ErrAntiBotChallenge,
			}
		}
	}

	// Layer 4.5: Deferred OpenGraph & low-quality DOM fallbacks (do not mark HasScholarlyMeta).
	em.Patch = patch
	em.PDFCandidate = pdfCandidate
	em.IsExplicitOA = isExplicitOA
	em.ExplicitOACriterion = explicitOACr
	applyEmbeddedFallbackMetadata(doc, pageURL, &em)
	patch = em.Patch
	pdfCandidate = em.PDFCandidate

	// Layer 5: URL identifiers, defaults, and strict M-P-04 OA attribution.
	urlIDs := ident.ExtractURLIdentifiers(pageURL)
	if patch.DOI == "" && urlIDs.DOI != "" {
		patch.DOI = urlIDs.DOI
		hasScholarlyBibMeta = true
	}
	if patch.ArXivID == "" && urlIDs.ArXivID != "" {
		patch.ArXivID = urlIDs.ArXivID
		hasScholarlyBibMeta = true
	}
	if patch.Type == "" {
		if metaSingle["citation_conference_title"] != "" {
			patch.Type = "conference"
		} else if metaSingle["citation_journal_title"] != "" {
			patch.Type = "article"
		} else if spec.DefaultType != "" {
			patch.Type = spec.DefaultType
		} else {
			patch.Type = "article"
		}
	}

	finalizeSitePatch(&patch, spec, pageURL, pdfCandidate, isExplicitOA, explicitOACr, em.DocTitle)

	if !hasScholarlyBibMeta || (strings.TrimSpace(patch.Title) == "" && patch.DOI == "" && patch.ArXivID == "") {
		warnings = append(warnings, "no structured bibliographic metadata found on page; manual entry recommended")
	}

	return parsedSiteState{
		Result: SiteScrapeResult{
			URL:              pageURL,
			Adapter:          spec.ID,
			AdapterName:      spec.DisplayName,
			Patch:            patch,
			Warnings:         warnings,
			AllowManualEntry: len(warnings) > 0,
		},
		Doc:              doc,
		DocTitle:         em.DocTitle,
		HasScholarlyMeta: hasScholarlyBibMeta,
		PDFCandidate:     pdfCandidate,
		IsExplicitOA:     isExplicitOA,
		OACriterion:      explicitOACr,
		ExportLinks:      em.ExportLinks,
	}, nil
}

func finalizeSitePatch(patch *Patch, spec SiteSpec, pageURL, pdfCandidate string, isExplicitOA bool, explicitOACr, docTitle string) {
	if patch.URL == "" {
		patch.URL = pageURL
	}
	if patch.Title == "" && docTitle != "" {
		patch.Title = docTitle
	}
	if patch.Venue == "" && spec.DefaultVenue != "" {
		patch.Venue = spec.DefaultVenue
	}
	if patch.Title != "" && patch.Venue != "" {
		patch.Title = stripPubTitleSuffix(patch.Title, patch.Venue)
	}
	if patch.VenueShort == "" && spec.DefaultVenueShort != "" {
		patch.VenueShort = spec.DefaultVenueShort
	}
	if patch.Publisher == "" && spec.DefaultPublisher != "" {
		patch.Publisher = spec.DefaultPublisher
	}
	if patch.Type == "" {
		if spec.DefaultType != "" {
			patch.Type = spec.DefaultType
		} else {
			patch.Type = "article"
		}
	}
	if patch.Type == "preprint" {
		patch.IsPreprint = true
	}

	if pdfCandidate != "" {
		if resolvedPDF := resolveAbsoluteURL(pageURL, pdfCandidate); resolvedPDF != "" {
			pdfCandidate = resolvedPDF
		}
	}
	if pdfCandidate != "" && strings.HasPrefix(strings.ToLower(pdfCandidate), "https://") {
		switch {
		case spec.IsOpenAccessVenue && spec.OACriterion != "":
			setPatchOA(patch, pdfCandidate, spec.ID, spec.OACriterion)
		case isExplicitOA && explicitOACr != "":
			setPatchOA(patch, pdfCandidate, spec.ID, explicitOACr)
		default:
			setPatchExtraString(patch, "pdf_url", pdfCandidate)
		}
	} else if pdfCandidate != "" {
		setPatchExtraString(patch, "pdf_url", pdfCandidate)
	}

	patch.FieldSources = buildSiteFieldSources(spec.ID, *patch)
}

type scriptTag struct {
	id       string
	typ      string
	rawAttrs string
	body     string
}

func (s scriptTag) matchesMarker(marker string) bool {
	if marker == "" {
		return true
	}
	return strings.Contains(s.rawAttrs, marker) ||
		strings.Contains(s.id, marker) ||
		strings.Contains(s.typ, marker) ||
		strings.Contains(s.body, marker)
}

func applyEmbeddedJSON(rule SiteEmbeddedJSONRule, scripts []scriptTag, patch *Patch) {
	switch rule.Format {
	case "ieee_metadata":
		for _, sc := range scripts {
			idx := strings.Index(sc.body, rule.Marker)
			if idx < 0 {
				continue
			}
			rawJSON := extractBalancedJSONObject(sc.body[idx+len(rule.Marker):])
			if rawJSON == "" {
				continue
			}
			var meta struct {
				Title            string `json:"title"`
				Abstract         string `json:"abstract"`
				PublicationTitle string `json:"publicationTitle"`
				PublicationYear  string `json:"publicationYear"`
				PublicationDate  string `json:"publicationDate"`
				StartPage        string `json:"startPage"`
				EndPage          string `json:"endPage"`
				Volume           string `json:"volume"`
				Issue            string `json:"issue"`
				DOI              string `json:"doi"`
				Publisher        string `json:"publisher"`
				IsConference     bool   `json:"isConference"`
				Authors          []struct {
					Name      string `json:"name"`
					FirstName string `json:"firstName"`
					LastName  string `json:"lastName"`
				} `json:"authors"`
			}
			if json.Unmarshal([]byte(rawJSON), &meta) != nil {
				continue
			}
			if patch.Title == "" {
				patch.Title = cleanText(meta.Title)
			}
			if patch.Abstract == "" {
				patch.Abstract = cleanText(meta.Abstract)
			}
			if patch.Venue == "" {
				patch.Venue = cleanText(meta.PublicationTitle)
			}
			if patch.Publisher == "" {
				patch.Publisher = cleanText(meta.Publisher)
			}
			if patch.Volume == "" {
				patch.Volume = cleanText(meta.Volume)
			}
			if patch.Issue == "" {
				patch.Issue = cleanText(meta.Issue)
			}
			if patch.Pages == "" && meta.StartPage != "" {
				if meta.EndPage != "" {
					patch.Pages = cleanText(meta.StartPage) + "-" + cleanText(meta.EndPage)
				} else {
					patch.Pages = cleanText(meta.StartPage)
				}
			}
			if patch.DOI == "" {
				if norm, ok := ident.NormalizeDOI(meta.DOI); ok {
					patch.DOI = norm
				}
			}
			if patch.Year == nil {
				if y, err := strconv.Atoi(strings.TrimSpace(meta.PublicationYear)); err == nil && y > 1800 && y < 2200 {
					patch.Year = &y
				}
			}
			if patch.Date == "" && meta.PublicationDate != "" {
				patch.Date = cleanText(meta.PublicationDate)
			}
			if meta.IsConference {
				patch.Type = "conference"
			}
			if len(patch.Creators) == 0 {
				for _, a := range meta.Authors {
					if a.LastName != "" || a.FirstName != "" {
						patch.Creators = append(patch.Creators, model.Creator{
							Family: cleanText(a.LastName),
							Given:  cleanText(a.FirstName),
							Role:   "author",
						})
					} else if a.Name != "" {
						patch.Creators = append(patch.Creators, splitAuthorName(a.Name, ""))
					}
				}
			}
		}
	case "openreview_next_data":
		for _, sc := range scripts {
			if sc.id != "__NEXT_DATA__" {
				continue
			}
			var nd struct {
				Props struct {
					PageProps struct {
						ForumNote struct {
							Content map[string]json.RawMessage `json:"content"`
						} `json:"forumNote"`
					} `json:"pageProps"`
				} `json:"props"`
			}
			if json.Unmarshal([]byte(sc.body), &nd) != nil {
				continue
			}
			c := nd.Props.PageProps.ForumNote.Content
			if patch.Title == "" {
				patch.Title = extractOpenReviewField(c["title"])
			}
			if patch.Abstract == "" {
				patch.Abstract = extractOpenReviewField(c["abstract"])
			}
			if patch.Venue == "" {
				patch.Venue = extractOpenReviewField(c["venue"])
			}
		}
	case "sciencedirect_json":
		for _, sc := range scripts {
			if sc.typ != "application/json" || !sc.matchesMarker(rule.Marker) {
				continue
			}
			var payload map[string]any
			if json.Unmarshal([]byte(sc.body), &payload) != nil {
				continue
			}
			if abs := findNestedString(payload, "abstract"); abs != "" && patch.Abstract == "" {
				patch.Abstract = cleanText(abs)
			}
		}
	}
}

func extractOpenReviewField(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return cleanText(s)
	}
	var obj struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return cleanText(obj.Value)
	}
	return ""
}

func findNestedString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
		return v
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if sub, ok := m[k].(map[string]any); ok {
			if found := findNestedString(sub, key); found != "" {
				return found
			}
		}
	}
	return ""
}

func isOpenLicenseURL(raw string) bool {
	l := strings.ToLower(strings.TrimSpace(raw))
	return strings.Contains(l, "creativecommons.org/") ||
		strings.Contains(l, "opensource.org/") ||
		strings.Contains(l, "spdx.org/licenses/")
}

func applyHTMLRule(doc *html.Node, rule SiteHTMLRule, patch *Patch, pdfCandidate *string) bool {
	var values []string
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || !strings.EqualFold(n.Data, rule.Tag) {
			return
		}
		if rule.Attr != "" {
			av := strings.ToLower(attrVal(n, rule.Attr))
			if !strings.Contains(av, strings.ToLower(rule.Contains)) {
				return
			}
		}
		if rule.ChildTag != "" {
			walkHTML(n, func(c *html.Node) {
				if c.Type == html.ElementNode && strings.EqualFold(c.Data, rule.ChildTag) {
					val := extractNodeRuleValue(c, rule)
					if val != "" {
						values = append(values, val)
					}
				}
			})
			return
		}
		val := extractNodeRuleValue(n, rule)
		if val != "" {
			values = append(values, val)
		}
	})
	if len(values) == 0 {
		return false
	}

	applied := false
	switch rule.Field {
	case "title":
		if patch.Title == "" {
			patch.Title = values[0]
			applied = true
		}
	case "abstract":
		if patch.Abstract == "" {
			patch.Abstract = values[0]
			applied = true
		}
	case "venue":
		if patch.Venue == "" {
			patch.Venue = values[0]
			applied = true
		}
	case "pages":
		if patch.Pages == "" {
			patch.Pages = values[0]
			applied = true
		}
	case "author":
		if len(patch.Creators) == 0 {
			for _, v := range values {
				cr := splitAuthorName(v, "")
				if cr.Family != "" || cr.Literal != "" {
					patch.Creators = append(patch.Creators, cr)
				}
			}
			applied = len(patch.Creators) > 0
		}
	case "pdf_url":
		if *pdfCandidate == "" {
			*pdfCandidate = values[0]
			applied = true
		}
	}
	return applied
}

func extractNodeRuleValue(n *html.Node, rule SiteHTMLRule) string {
	var val string
	if rule.ValueAttr != "" {
		val = strings.TrimSpace(attrVal(n, rule.ValueAttr))
	} else {
		val = cleanText(nodeText(n))
	}
	if rule.StripPrefix != "" {
		val = strings.TrimSpace(strings.TrimPrefix(val, rule.StripPrefix))
	}
	return val
}

func walkHTML(n *html.Node, fn func(*html.Node)) {
	if n == nil {
		return
	}
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkHTML(c, fn)
	}
}

func attrVal(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var rec func(*html.Node)
	rec = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			rec(c)
		}
	}
	rec(n)
	return b.String()
}

func nodeTextWithoutScripts(n *html.Node) string {
	var b strings.Builder
	var rec func(*html.Node)
	rec = func(cur *html.Node) {
		if cur.Type == html.ElementNode {
			tag := strings.ToLower(cur.Data)
			if tag == "script" || tag == "style" || tag == "noscript" {
				return
			}
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			b.WriteByte(' ')
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			rec(c)
		}
	}
	rec(n)
	return b.String()
}

var yearLeadingRe = regexp.MustCompile(`(\d{4})`)

func applyRawSiteDate(p *Patch, raw string) {
	cleaned := cleanText(raw)
	if cleaned == "" {
		return
	}
	p.Date = cleaned
	if m := yearLeadingRe.FindString(cleaned); m != "" {
		if y, err := strconv.Atoi(m); err == nil && y > 1800 && y < 2200 {
			p.Year = &y
		}
	}
}

func extractBalancedJSONObject(s string) string {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return ""
	}
	depth := 0
	inStr := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inStr {
			escaped = true
			continue
		}
		if c == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		switch c {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return ""
}

func resolveAbsoluteURL(baseRaw, refRaw string) string {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(strings.TrimSpace(refRaw))
	if err != nil {
		return ""
	}
	return base.ResolveReference(ref).String()
}

func buildSiteFieldSources(siteID string, p Patch) map[string]string {
	src := "site:" + siteID
	fs := make(map[string]string)
	set := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			fs[k] = src
		}
	}
	set("type", p.Type)
	set("title", p.Title)
	set("abstract", p.Abstract)
	if p.Year != nil {
		fs["year"] = src
	}
	set("date", p.Date)
	set("venue", p.Venue)
	set("venue_short", p.VenueShort)
	set("volume", p.Volume)
	set("issue", p.Issue)
	set("pages", p.Pages)
	set("publisher", p.Publisher)
	set("doi", p.DOI)
	set("arxiv_id", p.ArXivID)
	set("pmid", p.PMID)
	set("url", p.URL)
	set("language", p.Language)
	if len(p.Creators) > 0 {
		fs["creators"] = src
	}
	if len(fs) == 0 {
		return nil
	}
	return fs
}

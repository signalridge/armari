package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/scrape/sites"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
)

// ScrapeSourceInfo describes a configured metadata scraper.
type ScrapeSourceInfo struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"` // identifier | title
	Enabled bool   `json:"enabled"`
}

// SiteOutboundGate authorizes per-site scraping requests against privacy policy, host approvals, and quota.
type SiteOutboundGate interface {
	AuthorizeSite(ctx context.Context, targetURL string, hasPrivate bool) error
}

// ScrapeDeps holds dependencies for scrape.*, site.*, and scholar.* operations.
type ScrapeDeps struct {
	CommonDeps
	Scrapers     []scrape.Scraper
	ScrapersFn   func(context.Context) []scrape.Scraper
	SiteRegistry *sites.SiteRegistry
	Papers       *library.Store
	OutboundGate SiteOutboundGate
	HTTPClient   *http.Client
	Shell        HostShell
	Jobs         JobBackend
	ShortWait    time.Duration
}

func (d ScrapeDeps) resolveScrapers(ctx context.Context) []scrape.Scraper {
	if d.ScrapersFn != nil {
		return d.ScrapersFn(ctx)
	}
	return d.Scrapers
}

// ScrapeListIn is the input for scrape.list.
type ScrapeListIn struct{}

// ScrapeListOut is the output for scrape.list.
type ScrapeListOut struct {
	Items []ScrapeSourceInfo `json:"items"`
}

// ScrapeSearchIn is the input for scrape.search.
type ScrapeSearchIn struct {
	Paper   *op.Selector `json:"paper,omitzero" jsonschema:"Optional visible paper selector to derive clues from"`
	DOI     string       `json:"doi,omitzero" jsonschema:"DOI clue"`
	ArXivID string       `json:"arxivId,omitzero" jsonschema:"arXiv ID clue"`
	Title   string       `json:"title,omitzero" jsonschema:"Paper title clue"`
	Authors []string     `json:"authors,omitzero" jsonschema:"Optional author clues"`
	Year    int          `json:"year,omitzero" jsonschema:"Optional publication year clue"`
	Sources []string     `json:"sources,omitzero" jsonschema:"Optional subset of scraper source names"`
}

// ScrapeCandidateView represents one scraped metadata candidate.
type ScrapeCandidateView struct {
	Source              string            `json:"source"`
	Similarity          float64           `json:"similarity,omitzero"`
	Type                string            `json:"type,omitzero"`
	Title               string            `json:"title,omitzero"`
	Abstract            string            `json:"abstract,omitzero"`
	Year                *int              `json:"year,omitzero"`
	Date                string            `json:"date,omitzero"`
	Venue               string            `json:"venue,omitzero"`
	VenueShort          string            `json:"venueShort,omitzero"`
	Volume              string            `json:"volume,omitzero"`
	Issue               string            `json:"issue,omitzero"`
	Pages               string            `json:"pages,omitzero"`
	Publisher           string            `json:"publisher,omitzero"`
	DOI                 string            `json:"doi,omitzero"`
	ArXivID             string            `json:"arxivId,omitzero"`
	PMID                string            `json:"pmid,omitzero"`
	URL                 string            `json:"url,omitzero"`
	Language            string            `json:"language,omitzero"`
	Creators            []CreatorView     `json:"creators,omitzero"`
	OpenAccessPDFURL    string            `json:"openAccessPdfUrl,omitzero"`
	OpenAccessCriterion string            `json:"openAccessCriterion,omitzero"`
	CandidateToken      string            `json:"candidateToken,omitzero"`
	FieldSources        map[string]string `json:"fieldSources,omitzero"`
	IsPreprint          bool              `json:"isPreprint,omitzero"`
}

// ScholarFallbackHint indicates that Google Scholar browser search is available
// as a user-triggered fallback when metadata sources return no candidates (M-P-05).
type ScholarFallbackHint struct {
	Available     bool   `json:"available"`
	Title         string `json:"title,omitzero"`
	Disclosure    string `json:"disclosure,omitzero"`
	DisclosureKey string `json:"disclosureKey,omitzero"`
}

// ScrapeSearchOut is the output for scrape.search.
type ScrapeSearchOut struct {
	Items           []ScrapeCandidateView `json:"items"`
	Warnings        []string              `json:"warnings,omitzero"`
	ScholarFallback *ScholarFallbackHint  `json:"scholarFallback,omitzero"`
}

// SiteListIn is the input for site.list.
type SiteListIn struct{}

// SiteListOut is the output for site.list.
type SiteListOut struct {
	Items []sites.SiteInfo `json:"items"`
}

// ScrapeSiteIn is the input for scrape.site.
type ScrapeSiteIn struct {
	URL     string       `json:"url" jsonschema:"Target publisher or article HTML URL to extract metadata from"`
	Adapter string       `json:"adapter,omitzero" jsonschema:"Optional site adapter ID override"`
	Paper   *op.Selector `json:"paper,omitzero" jsonschema:"Optional visible paper context for privacy validation"`
}

// ScrapeSiteOut is the output for scrape.site.
type ScrapeSiteOut struct {
	URL              string              `json:"url"`
	Adapter          string              `json:"adapter,omitzero"`
	AdapterName      string              `json:"adapterName,omitzero"`
	Candidate        ScrapeCandidateView `json:"candidate"`
	Warnings         []string            `json:"warnings,omitzero"`
	AllowManualEntry bool                `json:"allowManualEntry,omitzero"`
}

// ScholarSearchIn is the input for scholar.search (M-P-05, spec.md §6.2, §13.3).
type ScholarSearchIn struct {
	Paper       *op.Selector `json:"paper,omitzero" jsonschema:"Optional visible paper selector to read title and privacy flag from"`
	Title       string       `json:"title,omitzero" jsonschema:"Paper title to search in Google Scholar"`
	Confirm     bool         `json:"confirm,omitzero" jsonschema:"Explicit user confirmation acknowledging the title will be sent to Google"`
	OpenBrowser bool         `json:"openBrowser,omitzero" jsonschema:"Open the Google Scholar search URL in the local host browser once confirmed"`
}

// ScholarSearchOut is the output for scholar.search.
type ScholarSearchOut struct {
	Title                string `json:"title"`
	URL                  string `json:"url,omitzero"`
	Disclosure           string `json:"disclosure"`
	DisclosureKey        string `json:"disclosureKey,omitzero"`
	RequiresConfirmation bool   `json:"requiresConfirmation"`
	Confirmed            bool   `json:"confirmed"`
	Opened               bool   `json:"opened,omitzero"`
	PaperID              string `json:"paperId,omitzero"`
}

// ScrapePatchCreator defines a creator entry to apply via scrape.apply.
type ScrapePatchCreator struct {
	Family  string `json:"family,omitzero"`
	Given   string `json:"given,omitzero"`
	Literal string `json:"literal,omitzero"`
	ORCID   string `json:"orcid,omitzero"`
	Role    string `json:"role,omitzero"`
}

// ScrapeApplyIn is the input for scrape.apply.
type ScrapeApplyIn struct {
	op.WriteMeta
	Paper               op.Selector          `json:"paper" jsonschema:"Target visible paper selector"`
	Source              string               `json:"source" jsonschema:"Metadata source attribution (e.g. crossref, site)"`
	CandidateToken      string               `json:"candidateToken,omitzero" jsonschema:"Optional server-issued token from scrape.site authorizing open-access PDF evidence"`
	OverwriteUser       bool                 `json:"overwriteUser,omitzero" jsonschema:"Allow overwriting user-edited fields (default false preserves field_sources=user)"`
	ResetExternalFields bool                 `json:"resetExternalFields,omitzero" jsonschema:"Clear unlocked external metadata before applying this patch"`
	Status              string               `json:"status,omitzero"`
	Type                string               `json:"type,omitzero"`
	Title               string               `json:"title,omitzero"`
	Abstract            string               `json:"abstract,omitzero"`
	Year                *int                 `json:"year,omitzero"`
	Date                string               `json:"date,omitzero"`
	Venue               string               `json:"venue,omitzero"`
	VenueShort          string               `json:"venueShort,omitzero"`
	Volume              string               `json:"volume,omitzero"`
	Issue               string               `json:"issue,omitzero"`
	Pages               string               `json:"pages,omitzero"`
	Publisher           string               `json:"publisher,omitzero"`
	DOI                 string               `json:"doi,omitzero"`
	ArXivID             string               `json:"arxivId,omitzero"`
	PMID                string               `json:"pmid,omitzero"`
	URL                 string               `json:"url,omitzero"`
	Language            string               `json:"language,omitzero"`
	Creators            []ScrapePatchCreator `json:"creators,omitzero"`
	FieldSources        map[string]string    `json:"fieldSources,omitzero"`
	OpenAccessPDFURL    string               `json:"openAccessPdfUrl,omitzero"`
}

// ScrapeApplyOut is the output for scrape.apply.
type ScrapeApplyOut struct {
	PaperID       string            `json:"paperId"`
	CitationKey   string            `json:"citationKey,omitzero"`
	Source        string            `json:"source"`
	Revision      int64             `json:"revision"`
	AppliedFields []string          `json:"appliedFields"`
	SkippedLocked []string          `json:"skippedLocked,omitzero"`
	QueuedJobs    []model.Job       `json:"queuedJobs,omitzero"`
	DryRun        bool              `json:"dryRun,omitzero"`
	Changes       []op.DryRunChange `json:"changes,omitzero"`
}

// ScrapeRunIn is the input for scrape.run.
type ScrapeRunIn struct {
	op.WriteMeta
	Scope   op.Scope `json:"scope" jsonschema:"Scope of visible papers to scrape"`
	Sources []string `json:"sources,omitzero" jsonschema:"Optional subset of scraper sources"`
}

// ScrapeRunOut is the output for scrape.run.
type ScrapeRunOut struct {
	JobID    string   `json:"jobId,omitzero"`
	JobIDs   []string `json:"jobIds,omitzero"`
	PaperIDs []string `json:"paperIds,omitzero"`
}

// RegisterScrape registers scrape.*, site.*, and scholar.* operations on r.
func RegisterScrape(r *op.Registry, deps ScrapeDeps) error {
	if deps.SiteRegistry == nil {
		deps.SiteRegistry = sites.DefaultSiteRegistry()
	}
	siteCache := newCandidateTokenCache()

	if err := op.Register(r, op.Spec{
		Name:           "scrape.list",
		Description:    "List configured metadata scrapers and query capabilities.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_scrape_sources",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, _ ScrapeListIn) (ScrapeListOut, error) {
		scrapers := deps.resolveScrapers(ctx)
		seen := make(map[string]bool)
		items := make([]ScrapeSourceInfo, 0, len(scrapers))
		for _, sc := range scrapers {
			key := sc.Name() + ":" + string(sc.Sends())
			if seen[key] {
				continue
			}
			seen[key] = true
			items = append(items, ScrapeSourceInfo{
				Name:    sc.Name(),
				Kind:    string(sc.Sends()),
				Enabled: true,
			})
		}
		return ScrapeListOut{Items: items}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "site.list",
		Description:    "List data-driven per-site publisher and repository metadata adapters.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonNotYet), HTTP: op.On()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(_ context.Context, _ op.Caller, _ SiteListIn) (SiteListOut, error) {
		return SiteListOut{Items: deps.SiteRegistry.ListSites()}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "scholar.search",
		Description:    "Prepare or open a user-confirmed Google Scholar browser search for a paper title with explicit privacy disclosure.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.LocalOnly()},
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in ScholarSearchIn) (ScholarSearchOut, error) {
		return handleScholarSearch(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "scrape.search",
		Description:    "Query configured metadata scrapers for candidate matches without mutating the library.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "search_scrape_metadata",
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in ScrapeSearchIn) (ScrapeSearchOut, error) {
		return handleScrapeSearch(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "scrape.site",
		Description:    "Scrape bibliographic meta tags from an article webpage URL subject to outbound approval gates.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "scrape_site",
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in ScrapeSiteIn) (ScrapeSiteOut, error) {
		return handleScrapeSite(ctx, deps, siteCache, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "scrape.apply",
		Description:    "Apply scraped metadata fields to a visible paper while preserving user-edited fields by default.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "apply_metadata_patch",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in ScrapeApplyIn) (ScrapeApplyOut, error) {
		return handleScrapeApply(ctx, deps, siteCache, caller, in)
	}); err != nil {
		return err
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	return op.Register(r, op.Spec{
		Name:           "scrape.run",
		Description:    "Run metadata scraping across a scope of visible papers.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "run_scrape",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
		LongRunning:    true,
		ShortWait:      shortWait,
	}, func(ctx context.Context, caller op.Caller, in ScrapeRunIn) (op.AsyncOutcome[ScrapeRunOut], error) {
		return handleScrapeRun(ctx, deps, caller, in)
	})
}

func handleScrapeSearch(ctx context.Context, deps ScrapeDeps, caller op.Caller, in ScrapeSearchIn) (ScrapeSearchOut, error) {
	scrapers := deps.resolveScrapers(ctx)
	if len(scrapers) == 0 {
		return ScrapeSearchOut{}, errs.New(errs.CodeUnavailable, "no metadata scrapers are configured")
	}
	draft := scrape.Draft{
		DOI:     normDOIString(in.DOI),
		ArXivID: normArXivString(in.ArXivID),
		Title:   strings.TrimSpace(in.Title),
		Authors: in.Authors,
		Year:    in.Year,
	}
	if in.Paper != nil {
		paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, *in.Paper, false)
		if err != nil {
			return ScrapeSearchOut{}, err
		}
		rec, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (paperRecord, error) {
			return loadPaperRecordInTx(ctx, tx, paperID)
		})
		if err != nil {
			return ScrapeSearchOut{}, err
		}
		draft.PaperID = paperID
		draft.Private = rec.paper.Private
		if draft.DOI == "" {
			draft.DOI = rec.paper.DOI
		}
		if draft.ArXivID == "" {
			draft.ArXivID = rec.paper.ArXivID
		}
		if draft.Title == "" {
			draft.Title = rec.paper.Title
		}
		if draft.Year == 0 && rec.paper.Year != nil {
			draft.Year = *rec.paper.Year
		}
	}

	if draft.DOI == "" && draft.ArXivID == "" && draft.Title == "" {
		return ScrapeSearchOut{}, errs.New(errs.CodeInvalidArgument, "doi, arxivId, title, or paper selector is required")
	}

	candidates, warnings := runScrapersForDraft(ctx, scrapers, draft, in.Sources)
	var scholarHint *ScholarFallbackHint
	if len(candidates) == 0 && !draft.Private && strings.TrimSpace(draft.Title) != "" && deps.Privacy != nil {
		if deps.Privacy.Check(privacy.RequestMeta{
			Kind:    privacy.KindScrapeTitle,
			PaperID: draft.PaperID,
			Private: draft.Private,
			Source:  "scholar",
		}, nil) == nil {
			scholarHint = &ScholarFallbackHint{
				Available:     true,
				Title:         draft.Title,
				Disclosure:    scrape.ScholarDisclosure(),
				DisclosureKey: scrape.ScholarDisclosureKey,
			}
		}
	}
	return ScrapeSearchOut{
		Items:           candidates,
		Warnings:        warnings,
		ScholarFallback: scholarHint,
	}, nil
}

func runScrapersForDraft(ctx context.Context, scrapers []scrape.Scraper, draft scrape.Draft, allowSources []string) ([]ScrapeCandidateView, []string) {
	allowMap := make(map[string]bool, len(allowSources))
	for _, s := range allowSources {
		allowMap[strings.ToLower(strings.TrimSpace(s))] = true
	}
	filterSources := len(allowMap) > 0

	items := []ScrapeCandidateView{}
	var warnings []string

	for _, sc := range scrapers {
		if filterSources && !allowMap[strings.ToLower(sc.Name())] {
			continue
		}
		if !sc.Applies(draft) {
			continue
		}
		reqKind := privacy.KindScrapeTitle
		if sc.Sends() == scrape.QueryIdentifier {
			reqKind = privacy.KindScrapeIdentifier
		}
		reqCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
			Kind:    reqKind,
			PaperID: draft.PaperID,
			Private: draft.Private,
			Source:  sc.Name(),
		})

		var patches []scrape.Patch
		if cs, ok := sc.(scrape.CandidateScraper); ok {
			got, err := cs.ScrapeCandidates(reqCtx, draft)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: %v", sc.Name(), err))
				continue
			}
			patches = got
		} else {
			p, err := sc.Scrape(reqCtx, draft)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: %v", sc.Name(), err))
				continue
			}
			patches = []scrape.Patch{p}
		}

		for _, p := range patches {
			src := p.Source
			if src == "" {
				src = sc.Name()
			}
			sim := 0.0
			if draft.Title != "" && p.Title != "" {
				sim = scrape.TitleSimilarity(draft.Title, p.Title)
			}
			items = append(items, patchToCandidateView(src, sim, p))
		}
	}
	return items, warnings
}

func patchToCandidateView(source string, sim float64, p scrape.Patch) ScrapeCandidateView {
	creators := make([]CreatorView, 0, len(p.Creators))
	for _, c := range p.Creators {
		creators = append(creators, CreatorView{
			Family:  c.Family,
			Given:   c.Given,
			Literal: c.Literal,
			ORCID:   c.ORCID,
			Role:    c.Role,
		})
	}
	var oaCriterion string
	if p.OpenAccessEvidence != nil && strings.TrimSpace(p.OpenAccessPDFURL) != "" {
		oaCriterion = p.OpenAccessEvidence.Criterion
	}
	return ScrapeCandidateView{
		Source:              source,
		Similarity:          sim,
		Type:                p.Type,
		Title:               p.Title,
		Abstract:            p.Abstract,
		Year:                p.Year,
		Date:                p.Date,
		Venue:               p.Venue,
		VenueShort:          p.VenueShort,
		Volume:              p.Volume,
		Issue:               p.Issue,
		Pages:               p.Pages,
		Publisher:           p.Publisher,
		DOI:                 p.DOI,
		ArXivID:             p.ArXivID,
		PMID:                p.PMID,
		URL:                 p.URL,
		Language:            p.Language,
		Creators:            creators,
		OpenAccessPDFURL:    p.OpenAccessPDFURL,
		OpenAccessCriterion: oaCriterion,
		FieldSources:        p.FieldSources,
		IsPreprint:          p.IsPreprint,
	}
}

func handleScrapeSite(ctx context.Context, deps ScrapeDeps, cache *candidateTokenCache, caller op.Caller, in ScrapeSiteIn) (ScrapeSiteOut, error) {
	rawURL := strings.TrimSpace(in.URL)
	if rawURL == "" {
		return ScrapeSiteOut{}, errs.New(errs.CodeInvalidArgument, "url is required")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return ScrapeSiteOut{}, errs.New(errs.CodeInvalidArgument, "url must be a valid http or https URL")
	}

	if deps.Privacy == nil {
		return ScrapeSiteOut{}, errs.New(errs.CodePolicyDenied, "privacy policy is required for site scraping")
	}
	if deps.OutboundGate == nil {
		return ScrapeSiteOut{}, errs.New(errs.CodePolicyDenied, "outbound gate is required for site scraping")
	}

	hasPrivate := false
	var paperID string
	if in.Paper != nil {
		id, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, *in.Paper, false)
		if err != nil {
			return ScrapeSiteOut{}, err
		}
		paperID = id
		if deps.DB == nil || deps.DB.Reader() == nil {
			return ScrapeSiteOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
		}
		var priv int
		if err := deps.DB.Reader().QueryRowContext(ctx, `SELECT private FROM papers WHERE id = ?`, id).Scan(&priv); err != nil {
			return ScrapeSiteOut{}, mapDomainError(err)
		}
		hasPrivate = priv != 0
	}

	siteReg := deps.SiteRegistry
	if siteReg == nil {
		siteReg = sites.DefaultSiteRegistry()
	}

	authorizeHop := func(hctx context.Context, target *url.URL, private bool) error {
		if target == nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
			return errs.New(errs.CodeInvalidArgument, "url must be a valid http or https URL")
		}
		if err := deps.OutboundGate.AuthorizeSite(hctx, target.String(), private); err != nil {
			if errorsIsPrivacyDenied(err) {
				return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
			}
			var coded *errs.Error
			if errors.As(err, &coded) {
				return coded
			}
			return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
		return nil
	}

	res, err := siteReg.FetchSite(ctx, parsed.String(), sites.SiteFetchOptions{
		PaperID:      paperID,
		Private:      hasPrivate,
		AdapterID:    strings.TrimSpace(in.Adapter),
		Privacy:      deps.Privacy,
		HTTPClient:   deps.HTTPClient,
		AuthorizeHop: authorizeHop,
	})
	if err != nil {
		var coded *errs.Error
		if errors.As(err, &coded) {
			return ScrapeSiteOut{}, coded
		}
		if errors.Is(err, privacy.ErrDenied) || errorsIsPrivacyDenied(err) {
			return ScrapeSiteOut{}, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
		if errors.Is(err, scrape.ErrInvalidInput) {
			return ScrapeSiteOut{}, errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
		}
		if scrape.ErrorClass(err) == model.ErrNeedsUser {
			return ScrapeSiteOut{}, errs.Wrap(errs.CodeUnavailable, err.Error(), err).
				WithDetail("allowManualEntry", true).
				WithDetail("reason", err.Error())
		}
		return ScrapeSiteOut{}, errs.Wrap(errs.CodeUnavailable, err.Error(), err).
			WithDetail("allowManualEntry", true).
			WithDetail("reason", err.Error())
	}

	cand := patchToCandidateView("site", 0, res.Patch)
	if cache != nil {
		metaCand := metadataCandidateFromSiteView(cand, res.Patch)
		if tok, tokErr := cache.put(paperID, 0, metaCand, res.Patch.OpenAccessEvidence, deps.nowFunc()()); tokErr == nil {
			cand.CandidateToken = tok
		}
	}
	return ScrapeSiteOut{
		URL:              res.URL,
		Adapter:          res.Adapter,
		AdapterName:      res.AdapterName,
		Candidate:        cand,
		Warnings:         res.Warnings,
		AllowManualEntry: res.AllowManualEntry,
	}, nil
}

func metadataCandidateFromSiteView(v ScrapeCandidateView, p scrape.Patch) MetadataCandidateView {
	creators := make([]CreatorInput, 0, len(v.Creators))
	for _, c := range v.Creators {
		creators = append(creators, CreatorInput{
			Family:  c.Family,
			Given:   c.Given,
			Literal: c.Literal,
			ORCID:   c.ORCID,
			Role:    c.Role,
		})
	}
	return MetadataCandidateView{
		Source:           v.Source,
		Type:             v.Type,
		Title:            v.Title,
		Abstract:         v.Abstract,
		Year:             v.Year,
		Date:             v.Date,
		Venue:            v.Venue,
		VenueShort:       v.VenueShort,
		Volume:           v.Volume,
		Issue:            v.Issue,
		Pages:            v.Pages,
		Publisher:        v.Publisher,
		DOI:              v.DOI,
		ArXivID:          v.ArXivID,
		PMID:             v.PMID,
		URL:              v.URL,
		Language:         v.Language,
		Creators:         creators,
		FieldSources:     maps.Clone(p.FieldSources),
		OpenAccessPDFURL: v.OpenAccessPDFURL,
	}
}

func handleScholarSearch(ctx context.Context, deps ScrapeDeps, caller op.Caller, in ScholarSearchIn) (ScholarSearchOut, error) {
	title := strings.TrimSpace(in.Title)
	var paperID string
	var isPrivate bool

	if in.Paper != nil {
		id, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, *in.Paper, false)
		if err != nil {
			return ScholarSearchOut{}, err
		}
		rec, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (paperRecord, error) {
			return loadPaperRecordInTx(ctx, tx, id)
		})
		if err != nil {
			return ScholarSearchOut{}, err
		}
		paperID = id
		isPrivate = rec.paper.Private
		if title == "" {
			title = strings.TrimSpace(rec.paper.Title)
		}
	}

	if title == "" {
		return ScholarSearchOut{}, errs.New(errs.CodeInvalidArgument, "title or paper selector with title is required")
	}

	plan, err := scrape.PrepareScholarSearch(ctx, deps.Privacy, scrape.ScholarSearchRequest{
		PaperID:   paperID,
		Private:   isPrivate,
		Title:     title,
		Confirmed: in.Confirm,
	})
	if err != nil {
		if errors.Is(err, privacy.ErrDenied) || errorsIsPrivacyDenied(err) {
			return ScholarSearchOut{}, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
		if errors.Is(err, scrape.ErrInvalidInput) {
			return ScholarSearchOut{}, errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
		}
		return ScholarSearchOut{}, errs.Wrap(errs.CodeInternal, err.Error(), err)
	}

	var opened bool
	if plan.Confirmed && in.OpenBrowser {
		if caller.IsRemote() || !caller.Host.Dialogs || deps.Shell == nil {
			return ScholarSearchOut{}, errs.New(errs.CodeUnsupported, "opening Google Scholar in browser requires local host GUI support")
		}
		if err := deps.Shell.OpenExternal(ctx, plan.URL); err != nil {
			return ScholarSearchOut{}, errs.Wrap(errs.CodeUnavailable, "open Google Scholar in browser", err)
		}
		opened = true
	}

	return ScholarSearchOut{
		Title:                plan.Title,
		URL:                  plan.URL,
		Disclosure:           plan.Disclosure,
		DisclosureKey:        plan.DisclosureKey,
		RequiresConfirmation: plan.RequiresConfirmation,
		Confirmed:            plan.Confirmed,
		Opened:               opened,
		PaperID:              paperID,
	}, nil
}

func handleScrapeApply(ctx context.Context, deps ScrapeDeps, cache *candidateTokenCache, caller op.Caller, in ScrapeApplyIn) (ScrapeApplyOut, error) {
	if deps.Papers == nil {
		return ScrapeApplyOut{}, errs.New(errs.CodeUnavailable, "library store is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	if deps.Queue == nil {
		return ScrapeApplyOut{}, errs.New(errs.CodeUnavailable, "background job queue is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	if err := requireTxDB(deps.DB); err != nil {
		return ScrapeApplyOut{}, err
	}
	src := strings.TrimSpace(in.Source)
	if src == "" {
		return ScrapeApplyOut{}, errs.New(errs.CodeInvalidArgument, "source is required")
	}
	if strings.EqualFold(src, scrape.SourceUser) {
		return ScrapeApplyOut{}, errs.New(errs.CodeInvalidArgument, "source cannot be \"user\"")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return ScrapeApplyOut{}, err
	}

	resolvedIn, verifiedOAURL, verifiedOAEv, err := resolveScrapeApplyInput(deps.CommonDeps, cache, paperID, in)
	if err != nil {
		return ScrapeApplyOut{}, err
	}

	plan, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (scrapeApplyPlan, error) {
		return buildScrapeApplyPlanInTx(ctx, tx, paperID, src, resolvedIn, verifiedOAURL)
	})
	if err != nil {
		return ScrapeApplyOut{}, err
	}

	if resolvedIn.DryRun {
		changes := make([]op.DryRunChange, 0, len(plan.appliedFields))
		for _, f := range plan.appliedFields {
			changes = append(changes, op.DryRunChange{
				Kind:   "update",
				Target: paperID,
				Detail: fmt.Sprintf("set %s from %s", f, src),
			})
		}
		return ScrapeApplyOut{
			PaperID:       paperID,
			Source:        src,
			Revision:      plan.currentRevision,
			AppliedFields: plan.appliedFields,
			SkippedLocked: plan.skippedLocked,
			DryRun:        true,
			Changes:       changes,
		}, nil
	}

	hashIn := resolvedIn
	hashIn.RequestID = ""
	hashIn.DryRun = false

	var removedAbstractIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "scrape.apply", resolvedIn.RequestID,
		struct {
			PaperID string
			In      ScrapeApplyIn
		}{paperID, hashIn},
		func(tx *sql.Tx) (ScrapeApplyOut, error) {
			txPlan, err := buildScrapeApplyPlanInTx(ctx, tx, paperID, src, resolvedIn, verifiedOAURL)
			if err != nil {
				return ScrapeApplyOut{}, err
			}
			if len(txPlan.appliedFields) == 0 && resolvedIn.Status == "" && !resolvedIn.ResetExternalFields {
				return ScrapeApplyOut{
					PaperID:       paperID,
					CitationKey:   txPlan.rec.paper.CitationKey,
					Source:        src,
					Revision:      txPlan.currentRevision,
					AppliedFields: []string{},
					SkippedLocked: txPlan.skippedLocked,
				}, nil
			}
			updated, nextRev, jobs, removed, err := executeScrapeApplyPlanInTx(ctx, deps, tx, paperID, src, resolvedIn, &txPlan, verifiedOAURL, verifiedOAEv)
			if err != nil {
				return ScrapeApplyOut{}, err
			}
			removedAbstractIDs = removed
			return ScrapeApplyOut{
				PaperID:       updated.ID,
				CitationKey:   updated.CitationKey,
				Source:        src,
				Revision:      nextRev,
				AppliedFields: txPlan.appliedFields,
				SkippedLocked: txPlan.skippedLocked,
				QueuedJobs:    jobs,
			}, nil
		},
		func(_ context.Context, out ScrapeApplyOut, replayed bool) (ScrapeApplyOut, error) {
			if !replayed {
				deps.deleteVectors(removedAbstractIDs)
				if len(out.AppliedFields) > 0 || resolvedIn.Status != "" {
					deps.publishPaper(out.PaperID)
				}
				for _, j := range out.QueuedJobs {
					deps.publishJob(j.ID)
				}
			}
			return out, nil
		},
	)
}

func resolveScrapeApplyInput(common CommonDeps, cache *candidateTokenCache, paperID string, in ScrapeApplyIn) (ScrapeApplyIn, string, *model.OpenAccessEvidence, error) {
	resolved := in
	tok := strings.TrimSpace(in.CandidateToken)
	reqOA := strings.TrimSpace(in.OpenAccessPDFURL)

	var (
		verifiedOAURL string
		verifiedOAEv  *model.OpenAccessEvidence
	)
	if tok != "" {
		if cache == nil {
			return ScrapeApplyIn{}, "", nil, errs.New(errs.CodeInvalidArgument, "candidateToken cache is unavailable").WithCommitState(errs.CommitNotCommitted)
		}
		cached, ok := cache.lookup(tok, common.nowFunc()())
		if !ok {
			return ScrapeApplyIn{}, "", nil, errs.New(errs.CodeInvalidArgument, "valid candidateToken from scrape.site is required").WithCommitState(errs.CommitNotCommitted)
		}
		if cached.paperID != "" && cached.paperID != paperID {
			return ScrapeApplyIn{}, "", nil, errs.New(errs.CodeInvalidArgument, "candidateToken does not belong to target paper").WithCommitState(errs.CommitNotCommitted)
		}
		if reqOA != "" && reqOA != cached.candidate.OpenAccessPDFURL {
			return ScrapeApplyIn{}, "", nil, errs.New(errs.CodePolicyDenied, "openAccessPdfUrl must match verified scrape.site candidate").WithCommitState(errs.CommitNotCommitted)
		}
		fillCandidateIntoScrapeApplyIn(&resolved, cached.candidate)
		if cached.candidate.OpenAccessPDFURL != "" && cached.oaEvidence != nil {
			verifiedOAURL = cached.candidate.OpenAccessPDFURL
			cp := *cached.oaEvidence
			verifiedOAEv = &cp
		}
	} else if reqOA != "" {
		return ScrapeApplyIn{}, "", nil, errs.New(errs.CodePolicyDenied, "openAccessPdfUrl requires verified candidateToken from scrape.site").WithCommitState(errs.CommitNotCommitted)
	}
	return resolved, verifiedOAURL, verifiedOAEv, nil
}

func fillCandidateIntoScrapeApplyIn(dst *ScrapeApplyIn, cand MetadataCandidateView) {
	setStr := func(target *string, val string) {
		if strings.TrimSpace(*target) == "" {
			*target = val
		}
	}
	setStr(&dst.Type, cand.Type)
	setStr(&dst.Title, cand.Title)
	setStr(&dst.Abstract, cand.Abstract)
	if dst.Year == nil && cand.Year != nil {
		y := *cand.Year
		dst.Year = &y
	}
	setStr(&dst.Date, cand.Date)
	setStr(&dst.Venue, cand.Venue)
	setStr(&dst.VenueShort, cand.VenueShort)
	setStr(&dst.Volume, cand.Volume)
	setStr(&dst.Issue, cand.Issue)
	setStr(&dst.Pages, cand.Pages)
	setStr(&dst.Publisher, cand.Publisher)
	setStr(&dst.DOI, cand.DOI)
	setStr(&dst.ArXivID, cand.ArXivID)
	setStr(&dst.PMID, cand.PMID)
	setStr(&dst.URL, cand.URL)
	setStr(&dst.Language, cand.Language)
	if len(dst.Creators) == 0 && len(cand.Creators) > 0 {
		for _, c := range cand.Creators {
			dst.Creators = append(dst.Creators, ScrapePatchCreator{
				Family:  c.Family,
				Given:   c.Given,
				Literal: c.Literal,
				ORCID:   c.ORCID,
				Role:    c.Role,
			})
		}
	}
	if len(cand.FieldSources) > 0 {
		merged := maps.Clone(cand.FieldSources)
		for k, v := range dst.FieldSources {
			if strings.TrimSpace(v) != "" {
				merged[k] = v
			}
		}
		dst.FieldSources = merged
	}
}

type scrapeApplyPlan struct {
	rec             paperRecord
	currentRevision int64
	fieldSources    map[string]string
	appliedFields   []string
	skippedLocked   []string
	overwrittenUser []string
}

func buildScrapeApplyPlanInTx(ctx context.Context, tx *sql.Tx, paperID, src string, in ScrapeApplyIn, verifiedOAURL string) (scrapeApplyPlan, error) {
	rec, err := loadPaperRecordInTx(ctx, tx, paperID)
	if err != nil {
		return scrapeApplyPlan{}, err
	}
	if err := op.CheckRevision(in.ExpectedRevision, rec.revision); err != nil {
		return scrapeApplyPlan{}, err
	}
	var fsRaw string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(field_sources, '{}') FROM papers WHERE id = ?`, paperID).Scan(&fsRaw); err != nil {
		return scrapeApplyPlan{}, fmt.Errorf("load field_sources: %w", err)
	}
	fs := make(map[string]string)
	if strings.TrimSpace(fsRaw) != "" {
		if err := json.Unmarshal([]byte(fsRaw), &fs); err != nil {
			return scrapeApplyPlan{}, fmt.Errorf("decode field_sources: %w", err)
		}
	}
	locked := func(field string) bool {
		return fs[field] == scrape.SourceUser
	}

	plan := scrapeApplyPlan{
		rec:             rec,
		currentRevision: rec.revision,
		fieldSources:    make(map[string]string),
		appliedFields:   []string{},
	}

	considerField := func(field string) {
		fieldSrc := src
		if perField := strings.TrimSpace(in.FieldSources[field]); perField != "" && !strings.EqualFold(perField, scrape.SourceUser) {
			fieldSrc = perField
		}
		if locked(field) {
			if !in.OverwriteUser {
				plan.skippedLocked = append(plan.skippedLocked, field)
				return
			}
			plan.overwrittenUser = append(plan.overwrittenUser, field)
		}
		plan.appliedFields = append(plan.appliedFields, field)
		plan.fieldSources[field] = fieldSrc
	}
	considerStr := func(field, val string) {
		if strings.TrimSpace(val) == "" {
			return
		}
		considerField(field)
	}

	considerStr("type", in.Type)
	considerStr("title", in.Title)
	considerStr("abstract", in.Abstract)
	if in.Year != nil {
		considerField("year")
	}
	considerStr("date", in.Date)
	considerStr("venue", in.Venue)
	considerStr("venue_short", in.VenueShort)
	considerStr("volume", in.Volume)
	considerStr("issue", in.Issue)
	considerStr("pages", in.Pages)
	considerStr("publisher", in.Publisher)
	considerStr("doi", normDOIString(in.DOI))
	considerStr("arxiv_id", normArXivString(in.ArXivID))
	considerStr("pmid", in.PMID)
	considerStr("url", in.URL)
	considerStr("language", in.Language)
	if len(in.Creators) > 0 {
		considerField("creators")
	}
	if verifiedOAURL != "" {
		plan.appliedFields = append(plan.appliedFields, "open_access_pdf_url")
	}
	return plan, nil
}

func executeScrapeApplyPlanInTx(
	ctx context.Context,
	deps ScrapeDeps,
	tx *sql.Tx,
	paperID, src string,
	in ScrapeApplyIn,
	plan *scrapeApplyPlan,
	verifiedOAURL string,
	verifiedOAEv *model.OpenAccessEvidence,
) (model.Paper, int64, []model.Job, []int64, error) {
	if in.OverwriteUser && len(plan.overwrittenUser) > 0 {
		var fsRaw string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(field_sources, '{}') FROM papers WHERE id = ?`, paperID).Scan(&fsRaw); err != nil {
			return model.Paper{}, 0, nil, nil, fmt.Errorf("load field_sources for overwrite: %w", err)
		}
		curFS := make(map[string]string)
		if strings.TrimSpace(fsRaw) != "" {
			_ = json.Unmarshal([]byte(fsRaw), &curFS)
		}
		for _, f := range plan.overwrittenUser {
			delete(curFS, f)
		}
		raw, err := json.Marshal(curFS)
		if err != nil {
			return model.Paper{}, 0, nil, nil, fmt.Errorf("encode cleared field_sources: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET field_sources = ? WHERE id = ?`, string(raw), paperID); err != nil {
			return model.Paper{}, 0, nil, nil, fmt.Errorf("clear overwritten user field_sources: %w", err)
		}
	}

	patch := library.EnrichmentPatch{
		Year:                in.Year,
		FieldSources:        plan.fieldSources,
		ResetExternalFields: in.ResetExternalFields,
	}
	if st := strings.TrimSpace(in.Status); st != "" {
		patch.Status = &st
	}
	if verifiedOAURL != "" && verifiedOAEv != nil {
		patch.Extra = map[string]any{
			model.ExtraKeyOpenAccessPDFURL:   verifiedOAURL,
			model.ExtraKeyOpenAccessEvidence: *verifiedOAEv,
		}
	}
	setStr := func(val string, dst **string) {
		if v := strings.TrimSpace(val); v != "" {
			*dst = &v
		}
	}
	setStr(in.Type, &patch.Type)
	setStr(in.Title, &patch.Title)
	setStr(in.Abstract, &patch.Abstract)
	setStr(in.Date, &patch.Date)
	setStr(in.Venue, &patch.Venue)
	setStr(in.VenueShort, &patch.VenueShort)
	setStr(in.Volume, &patch.Volume)
	setStr(in.Issue, &patch.Issue)
	setStr(in.Pages, &patch.Pages)
	setStr(in.Publisher, &patch.Publisher)
	setStr(normDOIString(in.DOI), &patch.DOI)
	setStr(normArXivString(in.ArXivID), &patch.ArXivID)
	setStr(in.PMID, &patch.PMID)
	setStr(in.URL, &patch.URL)
	setStr(in.Language, &patch.Language)
	if len(in.Creators) > 0 {
		crs := make([]model.Creator, 0, len(in.Creators))
		for _, c := range in.Creators {
			role := strings.TrimSpace(c.Role)
			if role == "" {
				role = "author"
			}
			crs = append(crs, model.Creator{
				Family:  strings.TrimSpace(c.Family),
				Given:   strings.TrimSpace(c.Given),
				Literal: strings.TrimSpace(c.Literal),
				ORCID:   strings.TrimSpace(c.ORCID),
				Role:    role,
			})
		}
		patch.Creators = &crs
	}

	updated, err := deps.Papers.ApplyEnrichmentTx(ctx, tx, paperID, src, patch)
	if err != nil {
		return model.Paper{}, 0, nil, nil, mapDomainError(err)
	}

	var nextRev int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, updated.ID).Scan(&nextRev); err != nil {
		return model.Paper{}, 0, nil, nil, fmt.Errorf("read updated revision: %w", err)
	}

	var removedAbstractIDs []int64
	if strings.TrimSpace(updated.Abstract) != "" || patch.Abstract != nil {
		beforeIDs, _ := collectChunkIDsWhereTx(ctx, tx, `paper_id = ? AND kind = ?`, updated.ID, chunk.KindAbstract)
		if _, err := chunk.ReplacePaperAbstractTx(ctx, tx, updated.ID, updated.Abstract, chunk.Options{}); err != nil {
			return model.Paper{}, 0, nil, nil, errs.Wrap(errs.CodeInternal, "replace abstract chunks", err)
		}
		removedAbstractIDs = beforeIDs
	}

	var jobs []model.Job
	if j, ok, err := deps.enqueueEmbedTx(ctx, tx, updated.ID); err != nil {
		return model.Paper{}, 0, nil, nil, err
	} else if ok {
		jobs = append(jobs, j)
	}
	if err := deps.enqueueRematchRefsTx(ctx, tx); err != nil {
		return model.Paper{}, 0, nil, nil, err
	}
	if updated.ArXivID != "" || verifiedOAURL != "" {
		fetchPayload, _ := json.Marshal(struct {
			PaperID string `json:"paper_id"`
			ArXivID string `json:"arxiv_id,omitempty"`
			OAURL   string `json:"open_access_pdf_url,omitempty"`
		}{
			PaperID: updated.ID,
			ArXivID: updated.ArXivID,
			OAURL:   verifiedOAURL,
		})
		if j, ok, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
			Kind:      model.JobFetchPDF,
			PaperID:   updated.ID,
			Payload:   fetchPayload,
			DedupeKey: fmt.Sprintf("%s:%s:apply:%d", model.JobFetchPDF, updated.ID, deps.nowMilli()),
		}); err != nil {
			return model.Paper{}, 0, nil, nil, err
		} else if ok {
			jobs = append(jobs, j)
		}
	}

	return updated, nextRev, jobs, removedAbstractIDs, nil
}

type scrapeRunReceipt struct {
	Jobs     []model.Job `json:"jobs"`
	PaperIDs []string    `json:"paperIds"`
}

func handleScrapeRun(ctx context.Context, deps ScrapeDeps, caller op.Caller, in ScrapeRunIn) (op.AsyncOutcome[ScrapeRunOut], error) {
	if deps.Jobs == nil || deps.DB == nil || deps.DB.Writer() == nil || deps.DB.Reader() == nil {
		return op.AsyncOutcome[ScrapeRunOut]{}, errs.New(errs.CodeUnavailable, "job backend or database is not configured")
	}
	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" {
		return op.AsyncOutcome[ScrapeRunOut]{}, errs.New(errs.CodeInvalidArgument, "requestId is required")
	}
	paperIDs, empty, err := resolveVisibleScopePaperIDs(ctx, deps.DB, caller, in.Scope, false, true, 0)
	if err != nil {
		return op.AsyncOutcome[ScrapeRunOut]{}, err
	}
	if empty {
		return op.AsyncOutcome[ScrapeRunOut]{Result: ScrapeRunOut{JobIDs: []string{}, PaperIDs: []string{}}}, nil
	}

	inputHash, err := hashOpInput(struct {
		PaperIDs []string
		Sources  []string
	}{paperIDs, in.Sources})
	if err != nil {
		return op.AsyncOutcome[ScrapeRunOut]{}, err
	}

	var replayed bool
	receipt, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "scrape.run", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (scrapeRunReceipt, error) {
			jobs := make([]model.Job, 0, len(paperIDs))
			for _, pid := range paperIDs {
				payload, err := json.Marshal(map[string]any{
					"paperId": pid,
					"sources": in.Sources,
					"runTag":  reqID,
				})
				if err != nil {
					return scrapeRunReceipt{}, errs.Wrap(errs.CodeInternal, "encode scrape job payload", err)
				}
				j, err := deps.Jobs.EnqueueJobTx(ctx, tx, EnqueueJobInput{
					Kind:      pipeline.KindScrape,
					PaperID:   pid,
					Payload:   payload,
					DedupeKey: sched.DedupeKey(pipeline.KindScrape, pid, "req", reqID),
					Priority:  5,
				})
				if err != nil {
					return scrapeRunReceipt{}, mapPipelineErr(err)
				}
				jobs = append(jobs, j)
			}
			return scrapeRunReceipt{Jobs: jobs, PaperIDs: paperIDs}, nil
		},
		func(_ context.Context, r scrapeRunReceipt, rep bool) (scrapeRunReceipt, error) {
			replayed = rep
			return r, nil
		},
	)
	if err != nil {
		return op.AsyncOutcome[ScrapeRunOut]{}, err
	}
	if !replayed {
		for _, j := range receipt.Jobs {
			deps.publishJob(j.ID)
		}
	}

	jobIDs := make([]string, len(receipt.Jobs))
	for i, j := range receipt.Jobs {
		jobIDs[i] = j.ID
	}

	if len(receipt.Jobs) == 1 {
		return awaitJobShort(ctx, deps.Jobs, deps.Events, deps.ShortWait, reqID, receipt.Jobs[0], func(doneJob model.Job) (ScrapeRunOut, error) {
			switch doneJob.Status {
			case model.JobFailed:
				return ScrapeRunOut{}, errs.New(errs.CodeInternal, doneJob.Error)
			case model.JobCanceled:
				return ScrapeRunOut{}, errs.New(errs.CodeCanceled, "scrape job canceled")
			case model.JobSkipped:
				return ScrapeRunOut{}, errs.New(errs.CodeUnavailable, "scrape job skipped: "+doneJob.Error)
			}
			return ScrapeRunOut{
				JobID:    doneJob.ID,
				JobIDs:   []string{doneJob.ID},
				PaperIDs: receipt.PaperIDs,
			}, nil
		})
	}

	return op.AsyncOutcome[ScrapeRunOut]{
		Result: ScrapeRunOut{
			JobIDs:   jobIDs,
			PaperIDs: receipt.PaperIDs,
		},
	}, nil
}

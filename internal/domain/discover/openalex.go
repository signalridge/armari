package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/domain/provider/openalex"
)

// OpenAlexProvider searches the OpenAlex works API and inspects x-ratelimit-*
// headers to report daily budget usage and exhaustion.
type OpenAlexProvider struct {
	client *sourceClient
	apiKey string
}

// NewOpenAlexProvider constructs an OpenAlexProvider.
func NewOpenAlexProvider(cfg SourceConfig) *OpenAlexProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 150 * time.Millisecond
	}
	return &OpenAlexProvider{
		client: newSourceClient(model.DiscoverSourceOpenAlex, openalex.DefaultBaseURL, cfg),
		apiKey: strings.TrimSpace(cfg.OpenAlexAPIKey),
	}
}

// Name returns the canonical source identifier ("openalex").
func (p *OpenAlexProvider) Name() string {
	return model.DiscoverSourceOpenAlex
}

// Enabled reports whether this provider is enabled.
func (p *OpenAlexProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search queries OpenAlex /works and enriches rate-limit metadata from x-ratelimit-* headers.
func (p *OpenAlexProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceOpenAlex,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceOpenAlex,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	kind := classifyQueryRequestKind(nq)

	// Direct DOI lookup when query is solely a DOI.
	if doi, ok := ident.NormalizeDOI(nq.Keywords); ok && nq.Author == "" && nq.YearFrom == nil && nq.YearTo == nil && !strings.ContainsAny(nq.Keywords, " \t") {
		u := fmt.Sprintf("%s/works/%s", p.client.BaseURL(), url.PathEscape("https://doi.org/"+doi))
		if p.apiKey != "" {
			u += "?api_key=" + url.QueryEscape(p.apiKey)
		}
		body, rl, err := p.client.doGet(ctx, u, kind, querySummary(nq), nil)
		p.annotateQuota(ctx, rl)
		if err != nil {
			if pe, ok := err.(*ProviderError); ok && pe.Code == 404 {
				return nil, nil
			}
			return nil, err
		}
		var w openalex.Work
		if err := json.Unmarshal(body, &w); err != nil {
			return nil, &ProviderError{
				Source:  model.DiscoverSourceOpenAlex,
				Status:  model.ProviderStatusError,
				Class:   model.ErrPermanent,
				Message: "decode JSON",
				Err:     err,
			}
		}
		r := openAlexWorkToResult(w)
		if r.Title == "" {
			return nil, nil
		}
		return []Result{r}, nil
	}

	params := url.Values{}
	if nq.Keywords != "" {
		params.Set("search", nq.Keywords)
	}
	var filters []string
	if nq.Author != "" {
		filters = append(filters, "raw_author_name.search:"+openalex.SanitizeFilterValue(nq.Author))
	}
	if yearFilter := buildOpenAlexYearFilter(nq.YearFrom, nq.YearTo); yearFilter != "" {
		filters = append(filters, yearFilter)
	}
	if len(filters) > 0 {
		params.Set("filter", strings.Join(filters, ","))
	}
	params.Set("per-page", strconv.Itoa(nq.Limit))
	if p.apiKey != "" {
		params.Set("api_key", p.apiKey)
	}

	reqURL := fmt.Sprintf("%s/works?%s", p.client.BaseURL(), params.Encode())
	body, rl, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), nil)
	p.annotateQuota(ctx, rl)
	if err != nil {
		return nil, err
	}

	var list openalex.ListResponse
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceOpenAlex,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "decode JSON",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(list.Results))
	for _, w := range list.Results {
		r := openAlexWorkToResult(w)
		if r.Title == "" {
			continue
		}
		if !matchesYearFilter(r.Year, nq) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (p *OpenAlexProvider) annotateQuota(ctx context.Context, rl *RateLimit) {
	if rl == nil {
		return
	}
	if rl.Exhausted {
		if p.apiKey == "" {
			rl.QuotaNotice = "OpenAlex daily anonymous quota exhausted; configure a free API key at openalex.org/settings/api"
		} else {
			rl.QuotaNotice = "OpenAlex API daily quota exhausted"
		}
	} else if p.apiKey == "" && rl.Remaining != nil && *rl.Remaining <= 50 {
		rl.QuotaNotice = fmt.Sprintf("OpenAlex shared daily quota low (%d requests remaining); configure a free API key for $1/day", *rl.Remaining)
	}
	recordRateLimitInContext(ctx, rl)
}

func buildOpenAlexYearFilter(from, to *int) string {
	switch {
	case from != nil && to != nil:
		if *from == *to {
			return fmt.Sprintf("publication_year:%d", *from)
		}
		return fmt.Sprintf("publication_year:%d-%d", *from, *to)
	case from != nil:
		return fmt.Sprintf("publication_year:>%d", *from-1)
	case to != nil:
		return fmt.Sprintf("publication_year:<%d", *to+1)
	default:
		return ""
	}
}

func openAlexWorkToResult(w openalex.Work) Result {
	title := provider.CleanText(firstNonEmpty(w.Title, w.DisplayName))

	var yearPtr *int
	if w.PublicationYear != nil && *w.PublicationYear > 0 {
		y := *w.PublicationYear
		yearPtr = &y
	}

	normDOI, _ := ident.NormalizeDOI(firstNonEmpty(w.DOI, w.IDs.DOI))
	var arxivID string
	if aid, _, ok := ident.NormalizeArXiv(w.IDs.ArXiv); ok {
		arxivID = aid
	} else if strings.HasPrefix(normDOI, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
			arxivID = aid
		}
	}

	venue, publisher := openalex.ExtractVenue(w.PrimaryLocation)
	paperType, isPreprint := openalex.MapType(w.Type, w.PrimaryLocation, venue, normDOI)

	var volume, issue, pages string
	if w.Biblio != nil {
		volume = provider.CleanText(w.Biblio.Volume)
		issue = provider.CleanText(w.Biblio.Issue)
		fp := provider.CleanText(w.Biblio.FirstPage)
		lp := provider.CleanText(w.Biblio.LastPage)
		if fp != "" && lp != "" && fp != lp {
			pages = fp + "-" + lp
		} else {
			pages = fp
		}
	}

	var creators []model.Creator
	for _, au := range w.Authorships {
		name := firstNonEmpty(au.Author.DisplayName, au.RawAuthorName)
		if provider.CleanText(name) == "" {
			continue
		}
		creators = append(creators, provider.SplitAuthorName(name, au.Author.ORCID))
	}

	urlStr := ""
	if w.PrimaryLocation != nil && w.PrimaryLocation.LandingURL != "" {
		urlStr = w.PrimaryLocation.LandingURL
	} else if w.OpenAccess != nil && w.OpenAccess.OAURL != "" {
		urlStr = w.OpenAccess.OAURL
	} else if w.ID != "" {
		urlStr = w.ID
	}

	pmid := strings.TrimPrefix(strings.TrimSpace(w.IDs.PMID), "https://pubmed.ncbi.nlm.nih.gov/")
	pmid = strings.TrimSuffix(pmid, "/")

	var citeCount *int
	if w.CitedByCount != nil && *w.CitedByCount > 0 {
		c := *w.CitedByCount
		citeCount = &c
	}

	extra := make(map[string]any)
	if w.ID != "" {
		extra["openalex_id"] = w.ID
	}
	if w.OpenAccess != nil && w.OpenAccess.OAURL != "" {
		extra["oa_url"] = w.OpenAccess.OAURL
	}
	if len(extra) == 0 {
		extra = nil
	}

	r := Result{
		Type:          paperType,
		IsPreprint:    isPreprint,
		Title:         title,
		Abstract:      provider.CleanText(openalex.ReconstructAbstract(w.AbstractInvertedIndex)),
		Year:          yearPtr,
		Date:          strings.TrimSpace(w.PublicationDate),
		Venue:         venue,
		Volume:        volume,
		Issue:         issue,
		Pages:         pages,
		Publisher:     publisher,
		DOI:           normDOI,
		ArXivID:       arxivID,
		PMID:          pmid,
		URL:           strings.TrimSpace(urlStr),
		Language:      strings.TrimSpace(w.Language),
		Creators:      creators,
		Sources:       []string{model.DiscoverSourceOpenAlex},
		CitationCount: citeCount,
		Extra:         extra,
	}
	// Only accept OA PDFs from locations explicitly marked is_oa=true (never fall
	// back to an unverified primary_location).
	if w.BestOALocation != nil && w.BestOALocation.IsOA {
		if pdfURL := validHTTPSPDF(w.BestOALocation.PDFURL); pdfURL != "" {
			setDiscoverOA(&r, pdfURL, model.DiscoverSourceOpenAlex, model.OAEvidenceOpenAlexBestOALocation)
		}
	}
	if r.OpenAccessPDFURL == "" && w.PrimaryLocation != nil && w.PrimaryLocation.IsOA {
		if pdfURL := validHTTPSPDF(w.PrimaryLocation.PDFURL); pdfURL != "" {
			setDiscoverOA(&r, pdfURL, model.DiscoverSourceOpenAlex, model.OAEvidenceOpenAlexPrimaryLocation)
		}
	}
	if r.OpenAccessPDFURL == "" && arxivID != "" {
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+arxivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	if r.URL != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceOpenAlex: r.URL}
	}
	return r
}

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
	"github.com/signalridge/armari/internal/domain/provider/crossref"
)

// CrossrefProvider searches the Crossref REST API.
type CrossrefProvider struct {
	client *sourceClient
	mailto string
}

// NewCrossrefProvider constructs a CrossrefProvider. Crossref mailto is optional
// and is never sent unless cfg.CrossrefMailto is explicitly configured.
func NewCrossrefProvider(cfg SourceConfig) *CrossrefProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 100 * time.Millisecond
	}
	return &CrossrefProvider{
		client: newSourceClient(model.DiscoverSourceCrossref, crossref.DefaultBaseURL, cfg),
		mailto: strings.TrimSpace(cfg.CrossrefMailto),
	}
}

// Name returns the canonical source identifier ("crossref").
func (p *CrossrefProvider) Name() string {
	return model.DiscoverSourceCrossref
}

// Enabled reports whether this provider is enabled.
func (p *CrossrefProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search queries Crossref /works (or /works/{doi} for pure DOI queries).
func (p *CrossrefProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceCrossref,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceCrossref,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	kind := classifyQueryRequestKind(nq)
	if doi, ok := ident.NormalizeDOI(nq.Keywords); ok && nq.Author == "" && nq.YearFrom == nil && nq.YearTo == nil && !strings.ContainsAny(nq.Keywords, " \t") {
		u := fmt.Sprintf("%s/works/%s", p.client.BaseURL(), url.PathEscape(doi))
		if p.mailto != "" {
			u += "?mailto=" + url.QueryEscape(p.mailto)
		}
		body, _, err := p.client.doGet(ctx, u, kind, querySummary(nq), p.headers())
		if err != nil {
			if pe, ok := err.(*ProviderError); ok && pe.Code == 404 {
				return nil, nil
			}
			return nil, err
		}
		var env crossref.SingleResponse
		if err := json.Unmarshal(body, &env); err != nil {
			return nil, &ProviderError{
				Source:  model.DiscoverSourceCrossref,
				Status:  model.ProviderStatusError,
				Class:   model.ErrPermanent,
				Message: "decode JSON",
				Err:     err,
			}
		}
		r := crossrefWorkToResult(env.Message)
		if r.Title == "" {
			return nil, nil
		}
		return []Result{r}, nil
	}

	params := url.Values{}
	if nq.Keywords != "" {
		params.Set("query.bibliographic", nq.Keywords)
	}
	if nq.Author != "" {
		params.Set("query.author", nq.Author)
	}
	var filters []string
	if nq.YearFrom != nil {
		filters = append(filters, fmt.Sprintf("from-pub-date:%04d-01-01", *nq.YearFrom))
	}
	if nq.YearTo != nil {
		filters = append(filters, fmt.Sprintf("until-pub-date:%04d-12-31", *nq.YearTo))
	}
	if len(filters) > 0 {
		params.Set("filter", strings.Join(filters, ","))
	}
	params.Set("rows", strconv.Itoa(nq.Limit))
	if p.mailto != "" {
		params.Set("mailto", p.mailto)
	}

	reqURL := fmt.Sprintf("%s/works?%s", p.client.BaseURL(), params.Encode())
	body, _, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), p.headers())
	if err != nil {
		return nil, err
	}

	var env crossref.ListResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceCrossref,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "decode JSON",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(env.Message.Items))
	for _, w := range env.Message.Items {
		r := crossrefWorkToResult(w)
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

func (p *CrossrefProvider) headers() map[string]string {
	if p.mailto == "" {
		return nil
	}
	return map[string]string{
		"User-Agent": fmt.Sprintf("%s (mailto:%s)", defaultUserAgent, p.mailto),
	}
}

func crossrefWorkToResult(w crossref.Work) Result {
	paperType, isPreprint := crossref.MapType(w.Type)
	normDOI, _ := ident.NormalizeDOI(w.DOI)

	var arxivID string
	if strings.HasPrefix(normDOI, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
			arxivID = aid
			isPreprint = true
			paperType = "preprint"
		}
	}

	venue := ""
	if len(w.ContainerTitle) > 0 {
		venue = provider.CleanText(w.ContainerTitle[0])
	} else if w.Event != nil {
		venue = provider.CleanText(w.Event.Name)
	}
	venueShort := ""
	if len(w.ShortContainerTitle) > 0 {
		venueShort = provider.CleanText(w.ShortContainerTitle[0])
	} else if w.Event != nil && w.Event.Acronym != "" {
		venueShort = provider.CleanText(w.Event.Acronym)
	}

	dateStr, year := crossref.PickDate(w.PublishedPrint, w.Published, w.Issued, w.PublishedOnline)

	var creators []model.Creator
	for _, a := range w.Author {
		fam := provider.CleanText(a.Family)
		giv := provider.CleanText(a.Given)
		lit := provider.CleanText(a.Name)
		if fam == "" && giv == "" && lit == "" {
			continue
		}
		c := model.Creator{
			Family: fam,
			Given:  giv,
			ORCID:  provider.CleanORCID(a.ORCID),
			Role:   "author",
		}
		if fam == "" && giv == "" {
			c.Literal = lit
		}
		creators = append(creators, c)
	}

	urlStr := strings.TrimSpace(w.URL)
	if urlStr == "" && normDOI != "" {
		urlStr = "https://doi.org/" + normDOI
	}

	var citeCount *int
	if w.IsReferencedByCount > 0 {
		c := w.IsReferencedByCount
		citeCount = &c
	}

	r := Result{
		Type:          paperType,
		IsPreprint:    isPreprint,
		Title:         crossref.ExtractTitle(w),
		Abstract:      provider.StripMarkupAndClean(w.Abstract),
		Year:          year,
		Date:          dateStr,
		Venue:         venue,
		VenueShort:    venueShort,
		Volume:        provider.CleanText(w.Volume),
		Issue:         provider.CleanText(w.Issue),
		Pages:         provider.CleanText(w.Page),
		Publisher:     provider.CleanText(w.Publisher),
		DOI:           normDOI,
		ArXivID:       arxivID,
		URL:           urlStr,
		Language:      strings.TrimSpace(w.Language),
		Creators:      creators,
		Sources:       []string{model.DiscoverSourceCrossref},
		CitationCount: citeCount,
	}
	// Crossref w.Link PDF URLs may point to paywalled publisher TDM endpoints,
	// so only verified arXiv DOIs establish OA availability here.
	if arxivID != "" {
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+arxivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	if urlStr != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceCrossref: urlStr}
	}
	return r
}

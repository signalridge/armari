package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/domain/provider/crossref"
)

// NewCrossrefScrapers returns the identifier and title Scrapers for Crossref,
// sharing a single rate-limited SourceClient. Crossref mailto is optional and
// never sent unless cfg.CrossrefMailto is explicitly configured (spec.md §6.2).
func NewCrossrefScrapers(cfg SourceConfig) (idScraper Scraper, titleScraper Scraper) {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 100 * time.Millisecond
	}
	mailto := strings.TrimSpace(cfg.CrossrefMailto)
	sc := NewSourceClient(SourceCrossref, crossref.DefaultBaseURL, cfg)
	return &crossrefScraper{client: sc, mode: QueryIdentifier, mailto: mailto},
		&crossrefScraper{client: sc, mode: QueryTitle, mailto: mailto}
}

type crossrefScraper struct {
	client *SourceClient
	mode   QueryKind
	mailto string
}

func (c *crossrefScraper) Name() string     { return SourceCrossref }
func (c *crossrefScraper) Sends() QueryKind { return c.mode }

func (c *crossrefScraper) Applies(d Draft) bool {
	if !c.client.Enabled() || d.Private {
		return false
	}
	if c.mode == QueryIdentifier {
		_, ok := ident.NormalizeDOI(d.DOI)
		return ok
	}
	return strings.TrimSpace(d.Title) != ""
}

func (c *crossrefScraper) Scrape(ctx context.Context, d Draft) (Patch, error) {
	cands, err := c.ScrapeCandidates(ctx, d)
	if err != nil {
		return Patch{}, err
	}
	if len(cands) == 0 {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Err: ErrNotFound}
	}
	if len(cands) == 1 {
		return cands[0], nil
	}
	if idx := bestTitlePatch(d, cands); idx >= 0 {
		return cands[idx], nil
	}
	return cands[0], nil
}

func (c *crossrefScraper) ScrapeCandidates(ctx context.Context, d Draft) ([]Patch, error) {
	if !c.client.Enabled() {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Err: ErrSourceDisabled}
	}

	if c.mode == QueryIdentifier {
		doi, ok := ident.NormalizeDOI(d.DOI)
		if !ok {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Err: ErrInvalidInput, Message: "missing or invalid DOI"}
		}
		u := fmt.Sprintf("%s/works/%s", c.client.BaseURL(), url.PathEscape(doi))
		if c.mailto != "" {
			u += "?mailto=" + url.QueryEscape(c.mailto)
		}
		meta := privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: d.PaperID, Private: d.Private}
		body, err := c.client.DoGet(ctx, u, meta, c.headers())
		if err != nil {
			return nil, err
		}
		var env crossref.SingleResponse
		if err := json.Unmarshal(body, &env); err != nil {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Message: "decode JSON", Err: err}
		}
		patch := crossrefWorkToPatch(env.Message)
		if patch.Title == "" {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Err: ErrNotFound}
		}
		return []Patch{patch}, nil
	}

	title := provider.CleanText(d.Title)
	if title == "" {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Err: ErrInvalidInput, Message: "empty title"}
	}
	q := url.Values{}
	q.Set("query.title", title)
	q.Set("rows", "5")
	if c.mailto != "" {
		q.Set("mailto", c.mailto)
	}
	u := fmt.Sprintf("%s/works?%s", c.client.BaseURL(), q.Encode())
	meta := privacy.RequestMeta{Kind: privacy.KindScrapeTitle, PaperID: d.PaperID, Private: d.Private}
	body, err := c.client.DoGet(ctx, u, meta, c.headers())
	if err != nil {
		return nil, err
	}
	var env crossref.ListResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Message: "decode JSON", Err: err}
	}
	if len(env.Message.Items) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Err: ErrNotFound}
	}

	candidates := make([]Patch, len(env.Message.Items))
	for i, item := range env.Message.Items {
		candidates[i] = crossrefWorkToPatch(item)
	}
	selected := selectTitleCandidates(d, candidates)
	if len(selected) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceCrossref, Err: ErrNotFound}
	}
	return selected, nil
}

func (c *crossrefScraper) headers() map[string]string {
	if c.mailto == "" {
		return nil
	}
	return map[string]string{
		"User-Agent": fmt.Sprintf("%s (mailto:%s)", defaultUserAgent, c.mailto),
	}
}

func crossrefWorkToPatch(w crossref.Work) Patch {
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

	p := Patch{
		Source:     SourceCrossref,
		IsPreprint: isPreprint,
		Type:       paperType,
		Title:      crossref.ExtractTitle(w),
		Abstract:   provider.StripMarkupAndClean(w.Abstract),
		Year:       year,
		Date:       dateStr,
		Venue:      venue,
		VenueShort: venueShort,
		Volume:     provider.CleanText(w.Volume),
		Issue:      provider.CleanText(w.Issue),
		Pages:      provider.CleanText(w.Page),
		Publisher:  provider.CleanText(w.Publisher),
		DOI:        normDOI,
		ArXivID:    arxivID,
		URL:        strings.TrimSpace(w.URL),
		Language:   strings.TrimSpace(w.Language),
		Creators:   creators,
	}
	// Crossref w.Link PDF URLs may point to paywalled publisher TDM endpoints,
	// so only verified arXiv DOIs establish OA availability here.
	if arxivID != "" {
		setPatchOA(&p, "https://arxiv.org/pdf/"+arxivID, SourceArXiv, model.OAEvidenceArXiv)
	}
	return p
}

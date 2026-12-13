package scrape

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/domain/provider/arxiv"
)

// NewArXivScrapers returns the identifier and title Scrapers for arXiv API,
// sharing a single rate-limited SourceClient.
func NewArXivScrapers(cfg SourceConfig) (idScraper Scraper, titleScraper Scraper) {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 3 * time.Second
	}
	sc := NewSourceClient(SourceArXiv, arxiv.DefaultBaseURL, cfg)
	return &arxivScraper{client: sc, mode: QueryIdentifier}, &arxivScraper{client: sc, mode: QueryTitle}
}

type arxivScraper struct {
	client *SourceClient
	mode   QueryKind
}

func (a *arxivScraper) Name() string     { return SourceArXiv }
func (a *arxivScraper) Sends() QueryKind { return a.mode }

func (a *arxivScraper) Applies(d Draft) bool {
	if !a.client.Enabled() || d.Private {
		return false
	}
	if a.mode == QueryIdentifier {
		_, _, ok := ident.NormalizeArXiv(d.ArXivID)
		return ok
	}
	return strings.TrimSpace(d.Title) != ""
}

func (a *arxivScraper) Scrape(ctx context.Context, d Draft) (Patch, error) {
	cands, err := a.ScrapeCandidates(ctx, d)
	if err != nil {
		return Patch{}, err
	}
	if len(cands) == 0 {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Err: ErrNotFound}
	}
	if len(cands) == 1 {
		return cands[0], nil
	}
	if idx := bestTitlePatch(d, cands); idx >= 0 {
		return cands[idx], nil
	}
	return cands[0], nil
}

func (a *arxivScraper) ScrapeCandidates(ctx context.Context, d Draft) ([]Patch, error) {
	if !a.client.Enabled() {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Err: ErrSourceDisabled}
	}

	var reqURL string
	var meta privacy.RequestMeta
	if a.mode == QueryIdentifier {
		aid, _, ok := ident.NormalizeArXiv(d.ArXivID)
		if !ok {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Err: ErrInvalidInput, Message: "missing or invalid arXiv ID"}
		}
		reqURL = fmt.Sprintf("%s?id_list=%s", a.client.BaseURL(), url.QueryEscape(aid))
		meta = privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: d.PaperID, Private: d.Private}
	} else {
		title := provider.CleanText(d.Title)
		if title == "" {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Err: ErrInvalidInput, Message: "empty title"}
		}
		searchExpr := buildArXivTitleQuery(title)
		reqURL = fmt.Sprintf("%s?search_query=%s&max_results=5", a.client.BaseURL(), url.QueryEscape(searchExpr))
		meta = privacy.RequestMeta{Kind: privacy.KindScrapeTitle, PaperID: d.PaperID, Private: d.Private}
	}

	body, err := a.client.DoGet(ctx, reqURL, meta, nil)
	if err != nil {
		return nil, err
	}

	entries, err := arxiv.ParseFeed(body)
	if err != nil {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Message: "parse Atom XML", Err: err}
	}
	if len(entries) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Err: ErrNotFound}
	}

	if a.mode == QueryTitle {
		candidates := make([]Patch, len(entries))
		for i, e := range entries {
			candidates[i] = arxivEntryToPatch(e)
		}
		selected := selectTitleCandidates(d, candidates)
		if len(selected) == 0 {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Err: ErrNotFound}
		}
		return selected, nil
	}

	patch := arxivEntryToPatch(entries[0])
	if patch.Title == "" {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceArXiv, Err: ErrNotFound}
	}
	return []Patch{patch}, nil
}

func buildArXivTitleQuery(title string) string {
	// Strip quotes that would break ti:"..." phrase query.
	cleaned := strings.ReplaceAll(title, `"`, " ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	return `ti:"` + cleaned + `"`
}

func arxivEntryToPatch(e arxiv.Entry) Patch {
	p := Patch{
		Source:     SourceArXiv,
		Type:       "preprint",
		IsPreprint: true,
		Title:      provider.CleanText(e.Title),
		Abstract:   provider.CleanText(e.Summary),
		Venue:      "arXiv",
		VenueShort: "arXiv",
		Extra:      make(map[string]any),
	}

	if aid, ver, ok := ident.NormalizeArXiv(e.ID); ok {
		p.ArXivID = aid
		if ver != "" {
			p.Extra["arxiv_version"] = ver
		}
		p.URL = "https://arxiv.org/abs/" + aid
	}

	if dateStr, year, ok := provider.ParseISODatePrefix(e.Published); ok {
		p.Date = dateStr
		p.Year = &year
	}

	for _, a := range e.Authors {
		if strings.TrimSpace(a.Name) == "" {
			continue
		}
		p.Creators = append(p.Creators, provider.SplitAuthorName(a.Name, ""))
	}

	if doi, ok := ident.NormalizeDOI(e.DOI); ok {
		p.DOI = doi
	}
	if jr := provider.CleanText(e.JournalRef); jr != "" {
		p.Extra["arxiv_journal_ref"] = jr
	}
	if cat := strings.TrimSpace(e.PrimaryCategory.Term); cat != "" {
		p.Extra["arxiv_primary_category"] = cat
	}
	if len(e.Categories) > 0 {
		cats := make([]string, 0, len(e.Categories))
		for _, c := range e.Categories {
			if t := strings.TrimSpace(c.Term); t != "" {
				cats = append(cats, t)
			}
		}
		if len(cats) > 0 {
			p.Extra["arxiv_categories"] = cats
		}
	}

	for _, l := range e.Links {
		if l.Title == "pdf" || l.Type == "application/pdf" {
			href := strings.TrimSpace(l.Href)
			if strings.HasPrefix(href, "http://arxiv.org/") {
				href = "https://" + strings.TrimPrefix(href, "http://")
			}
			if strings.HasPrefix(href, "https://") {
				setPatchOA(&p, href, SourceArXiv, model.OAEvidenceArXiv)
				if p.OpenAccessPDFURL != "" {
					break
				}
			}
		}
	}
	if p.OpenAccessPDFURL == "" && p.ArXivID != "" {
		setPatchOA(&p, "https://arxiv.org/pdf/"+p.ArXivID, SourceArXiv, model.OAEvidenceArXiv)
	}

	if len(p.Extra) == 0 {
		p.Extra = nil
	}
	return p
}

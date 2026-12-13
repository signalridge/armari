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
	"github.com/signalridge/armari/internal/domain/provider/openalex"
)

// NewOpenAlexScrapers returns the identifier and title Scrapers for OpenAlex,
// sharing a single rate-limited SourceClient.
func NewOpenAlexScrapers(cfg SourceConfig) (idScraper Scraper, titleScraper Scraper) {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 150 * time.Millisecond
	}
	sc := NewSourceClient(SourceOpenAlex, openalex.DefaultBaseURL, cfg)
	return &openAlexScraper{client: sc, mode: QueryIdentifier},
		&openAlexScraper{client: sc, mode: QueryTitle}
}

type openAlexScraper struct {
	client *SourceClient
	mode   QueryKind
}

func (o *openAlexScraper) Name() string     { return SourceOpenAlex }
func (o *openAlexScraper) Sends() QueryKind { return o.mode }

func (o *openAlexScraper) Applies(d Draft) bool {
	if !o.client.Enabled() || d.Private {
		return false
	}
	if o.mode == QueryIdentifier {
		if _, ok := ident.NormalizeDOI(d.DOI); ok {
			return true
		}
		_, _, ok := ident.NormalizeArXiv(d.ArXivID)
		return ok
	}
	return strings.TrimSpace(d.Title) != ""
}

func (o *openAlexScraper) Scrape(ctx context.Context, d Draft) (Patch, error) {
	cands, err := o.ScrapeCandidates(ctx, d)
	if err != nil {
		return Patch{}, err
	}
	if len(cands) == 0 {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrNotFound}
	}
	if len(cands) == 1 {
		return cands[0], nil
	}
	if idx := bestTitlePatch(d, cands); idx >= 0 {
		return cands[idx], nil
	}
	return cands[0], nil
}

func (o *openAlexScraper) ScrapeCandidates(ctx context.Context, d Draft) ([]Patch, error) {
	if !o.client.Enabled() {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrSourceDisabled}
	}

	if o.mode == QueryIdentifier {
		if doi, ok := ident.NormalizeDOI(d.DOI); ok {
			reqURL := fmt.Sprintf("%s/works/%s", o.client.BaseURL(), url.PathEscape("https://doi.org/"+doi))
			meta := privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: d.PaperID, Private: d.Private}
			body, err := o.client.DoGet(ctx, reqURL, meta, nil)
			if err != nil {
				return nil, err
			}
			var w openalex.Work
			if err := json.Unmarshal(body, &w); err != nil {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Message: "decode JSON", Err: err}
			}
			patch := openAlexWorkToPatch(w)
			if patch.Title == "" {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrNotFound}
			}
			return []Patch{patch}, nil
		}

		if aid, _, ok := ident.NormalizeArXiv(d.ArXivID); ok {
			params := url.Values{}
			params.Set("filter", "ids.arxiv:"+aid)
			params.Set("per-page", "5")
			reqURL := fmt.Sprintf("%s/works?%s", o.client.BaseURL(), params.Encode())
			meta := privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: d.PaperID, Private: d.Private}
			body, err := o.client.DoGet(ctx, reqURL, meta, nil)
			if err != nil {
				return nil, err
			}
			var list openalex.ListResponse
			if err := json.Unmarshal(body, &list); err != nil {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Message: "decode JSON", Err: err}
			}
			if len(list.Results) == 0 {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrNotFound}
			}
			patch := openAlexWorkToPatch(list.Results[0])
			if patch.Title == "" {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrNotFound}
			}
			return []Patch{patch}, nil
		}

		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrInvalidInput, Message: "missing DOI or arXiv ID"}
	}

	title := provider.CleanText(d.Title)
	if title == "" {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrInvalidInput, Message: "empty title"}
	}
	params := url.Values{}
	params.Set("filter", "title.search:"+openalex.SanitizeFilterValue(title))
	params.Set("per-page", "5")
	reqURL := fmt.Sprintf("%s/works?%s", o.client.BaseURL(), params.Encode())
	meta := privacy.RequestMeta{Kind: privacy.KindScrapeTitle, PaperID: d.PaperID, Private: d.Private}
	body, err := o.client.DoGet(ctx, reqURL, meta, nil)
	if err != nil {
		return nil, err
	}
	var list openalex.ListResponse
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Message: "decode JSON", Err: err}
	}
	if len(list.Results) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrNotFound}
	}

	candidates := make([]Patch, len(list.Results))
	for i, w := range list.Results {
		candidates[i] = openAlexWorkToPatch(w)
	}
	selected := selectTitleCandidates(d, candidates)
	if len(selected) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceOpenAlex, Err: ErrNotFound}
	}
	return selected, nil
}

func openAlexWorkToPatch(w openalex.Work) Patch {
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

	extra := make(map[string]any)
	if w.ID != "" {
		extra["openalex_id"] = w.ID
	}
	if w.CitedByCount != nil && *w.CitedByCount > 0 {
		extra["citation_count"] = *w.CitedByCount
	}
	if w.OpenAccess != nil && w.OpenAccess.OAURL != "" {
		extra["oa_url"] = w.OpenAccess.OAURL
	}
	if len(extra) == 0 {
		extra = nil
	}

	p := Patch{
		Source:     SourceOpenAlex,
		IsPreprint: isPreprint,
		Type:       paperType,
		Title:      title,
		Abstract:   provider.CleanText(openalex.ReconstructAbstract(w.AbstractInvertedIndex)),
		Year:       yearPtr,
		Date:       strings.TrimSpace(w.PublicationDate),
		Venue:      venue,
		Volume:     volume,
		Issue:      issue,
		Pages:      pages,
		Publisher:  publisher,
		DOI:        normDOI,
		ArXivID:    arxivID,
		PMID:       pmid,
		URL:        strings.TrimSpace(urlStr),
		Language:   strings.TrimSpace(w.Language),
		Creators:   creators,
		Extra:      extra,
	}
	// Only accept OA PDFs from locations explicitly marked is_oa=true (never fall
	// back to an unverified primary_location).
	if w.BestOALocation != nil && w.BestOALocation.IsOA {
		setPatchOA(&p, w.BestOALocation.PDFURL, SourceOpenAlex, model.OAEvidenceOpenAlexBestOALocation)
	}
	if p.OpenAccessPDFURL == "" && w.PrimaryLocation != nil && w.PrimaryLocation.IsOA {
		setPatchOA(&p, w.PrimaryLocation.PDFURL, SourceOpenAlex, model.OAEvidenceOpenAlexPrimaryLocation)
	}
	if p.OpenAccessPDFURL == "" && arxivID != "" {
		setPatchOA(&p, "https://arxiv.org/pdf/"+arxivID, SourceArXiv, model.OAEvidenceArXiv)
	}
	return p
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

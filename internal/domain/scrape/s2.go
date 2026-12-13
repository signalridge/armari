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
	"github.com/signalridge/armari/internal/domain/provider/semanticscholar"
)

const s2PaperFields = "title,abstract,year,publicationDate,venue,publicationVenue,authors,externalIds,journal,citationCount,isOpenAccess,openAccessPdf,publicationTypes,url"

// NewSemanticScholarScrapers returns the identifier and title Scrapers for
// Semantic Scholar, sharing a single rate-limited SourceClient.
func NewSemanticScholarScrapers(cfg SourceConfig) (idScraper Scraper, titleScraper Scraper) {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 1100 * time.Millisecond
	}
	apiKey := strings.TrimSpace(cfg.SemanticScholarAPIKey)
	sc := NewSourceClient(SourceSemanticScholar, semanticscholar.DefaultBaseURL, cfg)
	return &s2Scraper{client: sc, mode: QueryIdentifier, apiKey: apiKey},
		&s2Scraper{client: sc, mode: QueryTitle, apiKey: apiKey}
}

type s2Scraper struct {
	client *SourceClient
	mode   QueryKind
	apiKey string
}

func (s *s2Scraper) Name() string     { return SourceSemanticScholar }
func (s *s2Scraper) Sends() QueryKind { return s.mode }

func (s *s2Scraper) Applies(d Draft) bool {
	if !s.client.Enabled() || d.Private {
		return false
	}
	if s.mode == QueryIdentifier {
		if _, ok := ident.NormalizeDOI(d.DOI); ok {
			return true
		}
		_, _, ok := ident.NormalizeArXiv(d.ArXivID)
		return ok
	}
	return strings.TrimSpace(d.Title) != ""
}

func (s *s2Scraper) Scrape(ctx context.Context, d Draft) (Patch, error) {
	cands, err := s.ScrapeCandidates(ctx, d)
	if err != nil {
		return Patch{}, err
	}
	if len(cands) == 0 {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Err: ErrNotFound}
	}
	if len(cands) == 1 {
		return cands[0], nil
	}
	if idx := bestTitlePatch(d, cands); idx >= 0 {
		return cands[idx], nil
	}
	return cands[0], nil
}

func (s *s2Scraper) ScrapeCandidates(ctx context.Context, d Draft) ([]Patch, error) {
	if !s.client.Enabled() {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Err: ErrSourceDisabled}
	}

	if s.mode == QueryIdentifier {
		var paperKey string
		if doi, ok := ident.NormalizeDOI(d.DOI); ok {
			paperKey = "DOI:" + doi
		} else if aid, _, ok := ident.NormalizeArXiv(d.ArXivID); ok {
			paperKey = "ARXIV:" + aid
		} else {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Err: ErrInvalidInput, Message: "missing DOI or arXiv ID"}
		}

		reqURL := fmt.Sprintf("%s/paper/%s?fields=%s", s.client.BaseURL(), url.PathEscape(paperKey), url.QueryEscape(s2PaperFields))
		meta := privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: d.PaperID, Private: d.Private}
		body, err := s.client.DoGet(ctx, reqURL, meta, s.headers())
		if err != nil {
			return nil, err
		}
		var paper semanticscholar.Paper
		if err := json.Unmarshal(body, &paper); err != nil {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Message: "decode JSON", Err: err}
		}
		patch := s2PaperToPatch(paper)
		if patch.Title == "" {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Err: ErrNotFound}
		}
		return []Patch{patch}, nil
	}

	title := provider.CleanText(d.Title)
	if title == "" {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Err: ErrInvalidInput, Message: "empty title"}
	}
	params := url.Values{}
	params.Set("query", title)
	params.Set("limit", "5")
	params.Set("fields", s2PaperFields)
	reqURL := fmt.Sprintf("%s/paper/search?%s", s.client.BaseURL(), params.Encode())
	meta := privacy.RequestMeta{Kind: privacy.KindScrapeTitle, PaperID: d.PaperID, Private: d.Private}
	body, err := s.client.DoGet(ctx, reqURL, meta, s.headers())
	if err != nil {
		return nil, err
	}
	var resp semanticscholar.SearchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Message: "decode JSON", Err: err}
	}
	if len(resp.Data) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Err: ErrNotFound}
	}

	candidates := make([]Patch, len(resp.Data))
	for i, p := range resp.Data {
		candidates[i] = s2PaperToPatch(p)
	}
	selected := selectTitleCandidates(d, candidates)
	if len(selected) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceSemanticScholar, Err: ErrNotFound}
	}
	return selected, nil
}

func (s *s2Scraper) headers() map[string]string {
	if s.apiKey == "" {
		return nil
	}
	return map[string]string{
		"x-api-key": s.apiKey,
	}
}

func s2PaperToPatch(p semanticscholar.Paper) Patch {
	venue := provider.CleanText(p.Venue)
	if venue == "" && p.PublicationVenue != nil {
		venue = provider.CleanText(p.PublicationVenue.Name)
	}
	if venue == "" && p.Journal != nil {
		venue = provider.CleanText(p.Journal.Name)
	}

	var doi, arxivID, pmid, dblpKey string
	if p.ExternalIDs != nil {
		doi, _ = ident.NormalizeDOI(p.ExternalIDs.DOI)
		if aid, _, ok := ident.NormalizeArXiv(p.ExternalIDs.ArXiv); ok {
			arxivID = aid
		}
		pmid = strings.TrimSpace(p.ExternalIDs.PubMed)
		dblpKey = strings.TrimSpace(p.ExternalIDs.DBLP)
	}
	if arxivID == "" && strings.HasPrefix(doi, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(doi, "10.48550/arxiv.")); ok {
			arxivID = aid
		}
	}

	journalName := ""
	if p.Journal != nil {
		journalName = provider.CleanText(p.Journal.Name)
	}
	paperType, isPreprint := semanticscholar.MapType(p.PublicationTypes, p.PublicationVenue, venue, journalName, doi)

	var yearPtr *int
	if p.Year != nil && *p.Year > 0 {
		y := *p.Year
		yearPtr = &y
	}

	var volume, pages string
	if p.Journal != nil {
		if !isPreprint {
			volume = provider.CleanText(p.Journal.Volume)
		}
		pages = provider.CleanText(p.Journal.Pages)
	}

	var creators []model.Creator
	for _, a := range p.Authors {
		if provider.CleanText(a.Name) == "" {
			continue
		}
		creators = append(creators, provider.SplitAuthorName(a.Name, ""))
	}

	extra := make(map[string]any)
	if p.PaperID != "" {
		extra["s2_id"] = p.PaperID
	}
	if p.CitationCount != nil && *p.CitationCount > 0 {
		extra["citation_count"] = *p.CitationCount
	}
	if dblpKey != "" {
		extra["dblp_key"] = dblpKey
	}
	if len(extra) == 0 {
		extra = nil
	}

	patch := Patch{
		Source:     SourceSemanticScholar,
		IsPreprint: isPreprint,
		Type:       paperType,
		Title:      provider.CleanText(p.Title),
		Abstract:   provider.CleanText(p.Abstract),
		Year:       yearPtr,
		Date:       strings.TrimSpace(p.PublicationDate),
		Venue:      venue,
		Volume:     volume,
		Pages:      pages,
		DOI:        doi,
		ArXivID:    arxivID,
		PMID:       pmid,
		URL:        strings.TrimSpace(p.URL),
		Creators:   creators,
		Extra:      extra,
	}
	if p.IsOpenAccess && p.OpenAccessPDF != nil && !strings.EqualFold(p.OpenAccessPDF.Status, "CLOSED") {
		setPatchOA(&patch, p.OpenAccessPDF.URL, SourceSemanticScholar, model.OAEvidenceSemanticScholarOA)
	}
	if patch.OpenAccessPDFURL == "" && arxivID != "" {
		setPatchOA(&patch, "https://arxiv.org/pdf/"+arxivID, SourceArXiv, model.OAEvidenceArXiv)
	}
	return patch
}

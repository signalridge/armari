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
	"github.com/signalridge/armari/internal/domain/provider/semanticscholar"
)

const s2PaperFields = "paperId,title,abstract,year,publicationDate,venue,publicationVenue,authors,externalIds,journal,citationCount,isOpenAccess,openAccessPdf,publicationTypes,url"

// SemanticScholarProvider searches the Semantic Scholar Graph API.
type SemanticScholarProvider struct {
	client *sourceClient
	apiKey string
}

// NewSemanticScholarProvider constructs a SemanticScholarProvider. When an API
// key is set, requests are paced at 1 req/s; 429 responses trigger cooldown
// backoff with zero retry storms.
func NewSemanticScholarProvider(cfg SourceConfig) *SemanticScholarProvider {
	apiKey := strings.TrimSpace(cfg.SemanticScholarAPIKey)
	if cfg.MinInterval == 0 {
		if apiKey != "" {
			cfg.MinInterval = 1 * time.Second
		} else {
			cfg.MinInterval = 1100 * time.Millisecond
		}
	}
	return &SemanticScholarProvider{
		client: newSourceClient(model.DiscoverSourceSemanticScholar, semanticscholar.DefaultBaseURL, cfg),
		apiKey: apiKey,
	}
}

// Name returns the canonical source identifier ("semanticscholar").
func (p *SemanticScholarProvider) Name() string {
	return model.DiscoverSourceSemanticScholar
}

// Enabled reports whether this provider is enabled.
func (p *SemanticScholarProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search queries Semantic Scholar /paper/search (or /paper/{id} for pure DOI/arXiv queries).
func (p *SemanticScholarProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceSemanticScholar,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceSemanticScholar,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	kind := classifyQueryRequestKind(nq)
	if nq.Author == "" && nq.YearFrom == nil && nq.YearTo == nil && !strings.ContainsAny(nq.Keywords, " \t") {
		var paperKey string
		if doi, ok := ident.NormalizeDOI(nq.Keywords); ok {
			paperKey = "DOI:" + doi
		} else if aid, _, ok := ident.NormalizeArXiv(nq.Keywords); ok {
			paperKey = "ARXIV:" + aid
		}
		if paperKey != "" {
			reqURL := fmt.Sprintf("%s/paper/%s?fields=%s", p.client.BaseURL(), url.PathEscape(paperKey), url.QueryEscape(s2PaperFields))
			body, _, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), p.headers())
			if err != nil {
				if pe, ok := err.(*ProviderError); ok && pe.Code == 404 {
					return nil, nil
				}
				return nil, err
			}
			var paper semanticscholar.Paper
			if err := json.Unmarshal(body, &paper); err != nil {
				return nil, &ProviderError{
					Source:  model.DiscoverSourceSemanticScholar,
					Status:  model.ProviderStatusError,
					Class:   model.ErrPermanent,
					Message: "decode JSON",
					Err:     err,
				}
			}
			r := s2PaperToResult(paper)
			if r.Title == "" {
				return nil, nil
			}
			return []Result{r}, nil
		}
	}

	queryText := nq.Keywords
	if nq.Author != "" {
		if queryText == "" {
			queryText = nq.Author
		} else {
			queryText = queryText + " " + nq.Author
		}
	}

	fetchLimit := nq.Limit
	if nq.Author != "" && fetchLimit*2 <= MaxLimit {
		fetchLimit *= 2
	}

	params := url.Values{}
	params.Set("query", queryText)
	params.Set("limit", strconv.Itoa(fetchLimit))
	params.Set("fields", s2PaperFields)
	if yearParam := buildS2YearParam(nq.YearFrom, nq.YearTo); yearParam != "" {
		params.Set("year", yearParam)
	}

	reqURL := fmt.Sprintf("%s/paper/search?%s", p.client.BaseURL(), params.Encode())
	body, _, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), p.headers())
	if err != nil {
		return nil, err
	}

	var resp semanticscholar.SearchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceSemanticScholar,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "decode JSON",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(resp.Data))
	for _, item := range resp.Data {
		r := s2PaperToResult(item)
		if r.Title == "" {
			continue
		}
		if !matchesYearFilter(r.Year, nq) {
			continue
		}
		if nq.Author != "" && !matchesAuthorFilter(r.Creators, nq.Author) {
			continue
		}
		if len(out) >= nq.Limit {
			break
		}
		out = append(out, r)
	}
	return out, nil
}

func (p *SemanticScholarProvider) headers() map[string]string {
	if p.apiKey == "" {
		return nil
	}
	return map[string]string{
		"x-api-key": p.apiKey,
	}
}

func buildS2YearParam(from, to *int) string {
	switch {
	case from != nil && to != nil:
		if *from == *to {
			return strconv.Itoa(*from)
		}
		return fmt.Sprintf("%d-%d", *from, *to)
	case from != nil:
		return fmt.Sprintf("%d-", *from)
	case to != nil:
		return fmt.Sprintf("-%d", *to)
	default:
		return ""
	}
}

func s2PaperToResult(p semanticscholar.Paper) Result {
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

	var volume, pages string
	if p.Journal != nil {
		if !isPreprint {
			volume = provider.CleanText(p.Journal.Volume)
		}
		pages = provider.CleanText(p.Journal.Pages)
	}
	var yearPtr *int
	if p.Year != nil && *p.Year > 0 {
		y := *p.Year
		yearPtr = &y
	}

	var creators []model.Creator
	for _, a := range p.Authors {
		if provider.CleanText(a.Name) == "" {
			continue
		}
		creators = append(creators, provider.SplitAuthorName(a.Name, ""))
	}

	var citeCount *int
	if p.CitationCount != nil && *p.CitationCount > 0 {
		c := *p.CitationCount
		citeCount = &c
	}

	extra := make(map[string]any)
	if p.PaperID != "" {
		extra["s2_id"] = p.PaperID
	}
	if dblpKey != "" {
		extra["dblp_key"] = dblpKey
	}
	if len(extra) == 0 {
		extra = nil
	}

	r := Result{
		Type:          paperType,
		IsPreprint:    isPreprint,
		Title:         provider.CleanText(p.Title),
		Abstract:      provider.CleanText(p.Abstract),
		Year:          yearPtr,
		Date:          strings.TrimSpace(p.PublicationDate),
		Venue:         venue,
		Volume:        volume,
		Pages:         pages,
		DOI:           doi,
		ArXivID:       arxivID,
		PMID:          pmid,
		URL:           strings.TrimSpace(p.URL),
		Creators:      creators,
		Sources:       []string{model.DiscoverSourceSemanticScholar},
		CitationCount: citeCount,
		Extra:         extra,
	}
	if p.IsOpenAccess && p.OpenAccessPDF != nil && !strings.EqualFold(p.OpenAccessPDF.Status, "CLOSED") {
		if pdfURL := validHTTPSPDF(p.OpenAccessPDF.URL); pdfURL != "" {
			setDiscoverOA(&r, pdfURL, model.DiscoverSourceSemanticScholar, model.OAEvidenceSemanticScholarOA)
		}
	}
	if r.OpenAccessPDFURL == "" && arxivID != "" {
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+arxivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	if r.URL != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceSemanticScholar: r.URL}
	}
	return r
}

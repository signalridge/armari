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
)

const defaultEuropePMCBaseURL = "https://www.ebi.ac.uk/europepmc/webservices/rest/search"

// EuropePMCProvider searches the Europe PMC RESTful search API.
type EuropePMCProvider struct {
	client *sourceClient
}

// NewEuropePMCProvider constructs a EuropePMCProvider.
func NewEuropePMCProvider(cfg SourceConfig) *EuropePMCProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 200 * time.Millisecond
	}
	return &EuropePMCProvider{
		client: newSourceClient(model.DiscoverSourceEuropePMC, defaultEuropePMCBaseURL, cfg),
	}
}

// Name returns the canonical source identifier ("europepmc").
func (p *EuropePMCProvider) Name() string {
	return model.DiscoverSourceEuropePMC
}

// Enabled reports whether this provider is enabled.
func (p *EuropePMCProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search queries Europe PMC with resultType=core to retrieve abstracts,
// structured authors, identifiers, and open-access PDF links.
func (p *EuropePMCProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceEuropePMC,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceEuropePMC,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	kind := classifyQueryRequestKind(nq)
	queryStr := buildEuropePMCQuery(nq)

	params := url.Values{}
	params.Set("query", queryStr)
	params.Set("format", "json")
	params.Set("pageSize", strconv.Itoa(nq.Limit))
	params.Set("resultType", "core")

	reqURL := fmt.Sprintf("%s?%s", p.client.BaseURL(), params.Encode())
	body, _, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), map[string]string{
		"Accept": "application/json",
	})
	if err != nil {
		return nil, err
	}

	var resp europePMCResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceEuropePMC,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "decode JSON",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(resp.ResultList.Result))
	for _, item := range resp.ResultList.Result {
		r := europePMCResultToResult(item)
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

func buildEuropePMCQuery(q Query) string {
	var clauses []string
	if q.Keywords != "" {
		if doi, ok := ident.NormalizeDOI(q.Keywords); ok && !strings.ContainsAny(q.Keywords, " \t") {
			clauses = append(clauses, fmt.Sprintf(`DOI:"%s"`, doi))
		} else {
			clauses = append(clauses, q.Keywords)
		}
	}
	if q.Author != "" {
		cleanedAuthor := strings.ReplaceAll(q.Author, `"`, " ")
		clauses = append(clauses, fmt.Sprintf(`AUTH:"%s"`, provider.CleanText(cleanedAuthor)))
	}
	if q.YearFrom != nil || q.YearTo != nil {
		fromYear := 1900
		toYear := 2100
		if q.YearFrom != nil {
			fromYear = *q.YearFrom
		}
		if q.YearTo != nil {
			toYear = *q.YearTo
		}
		clauses = append(clauses, fmt.Sprintf("PUB_YEAR:[%04d TO %04d]", fromYear, toYear))
	}
	return strings.Join(clauses, " AND ")
}

type europePMCResponse struct {
	HitCount   int `json:"hitCount"`
	ResultList struct {
		Result []europePMCItem `json:"result"`
	} `json:"resultList"`
}

type europePMCItem struct {
	ID                   string `json:"id"`
	Source               string `json:"source"`
	PMID                 string `json:"pmid"`
	PMCID                string `json:"pmcid"`
	DOI                  string `json:"doi"`
	Title                string `json:"title"`
	AuthorString         string `json:"authorString"`
	PubYear              string `json:"pubYear"`
	FirstPublicationDate string `json:"firstPublicationDate"`
	PageInfo             string `json:"pageInfo"`
	Language             string `json:"language"`
	AbstractText         string `json:"abstractText"`
	IsOpenAccess         string `json:"isOpenAccess"`
	InEPMC               string `json:"inEPMC"`
	InPMC                string `json:"inPMC"`
	CitedByCount         int    `json:"citedByCount"`
	PubTypeList          *struct {
		PubType []string `json:"pubType"`
	} `json:"pubTypeList"`
	AuthorList *struct {
		Author []europePMCAuthor `json:"author"`
	} `json:"authorList"`
	JournalInfo *struct {
		Issue             string `json:"issue"`
		Volume            string `json:"volume"`
		DateOfPublication string `json:"dateOfPublication"`
		YearOfPublication int    `json:"yearOfPublication"`
		Journal           *struct {
			Title           string `json:"title"`
			ISOAbbreviation string `json:"isoAbbreviation"`
		} `json:"journal"`
	} `json:"journalInfo"`
	BookOrReportDetails *struct {
		Publisher string `json:"publisher"`
	} `json:"bookOrReportDetails"`
	FullTextURLList *struct {
		FullTextURL []europePMCFullTextURL `json:"fullTextUrl"`
	} `json:"fullTextUrlList"`
}

type europePMCAuthor struct {
	FullName  string `json:"fullName"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	AuthorID  *struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"authorId"`
}

type europePMCFullTextURL struct {
	Availability     string `json:"availability"`
	AvailabilityCode string `json:"availabilityCode"`
	DocumentStyle    string `json:"documentStyle"`
	Site             string `json:"site"`
	URL              string `json:"url"`
}

func europePMCResultToResult(it europePMCItem) Result {
	title := provider.StripMarkupAndClean(it.Title)
	title = strings.TrimSuffix(title, ".")
	title = strings.TrimSpace(title)

	var yearPtr *int
	var dateStr string
	if d, y, ok := provider.ParseISODatePrefix(it.FirstPublicationDate); ok {
		dateStr = d
		yearPtr = &y
	} else if y, err := strconv.Atoi(strings.TrimSpace(it.PubYear)); err == nil && y > 0 {
		yearPtr = &y
		dateStr = strconv.Itoa(y)
	} else if it.JournalInfo != nil && it.JournalInfo.YearOfPublication > 0 {
		y := it.JournalInfo.YearOfPublication
		yearPtr = &y
		dateStr = strconv.Itoa(y)
	}

	var venue, venueShort, volume, issue string
	if it.JournalInfo != nil {
		volume = provider.CleanText(it.JournalInfo.Volume)
		issue = provider.CleanText(it.JournalInfo.Issue)
		if it.JournalInfo.Journal != nil {
			venue = provider.CleanText(it.JournalInfo.Journal.Title)
			venueShort = provider.CleanText(it.JournalInfo.Journal.ISOAbbreviation)
		}
	}
	var publisher string
	if it.BookOrReportDetails != nil {
		publisher = provider.CleanText(it.BookOrReportDetails.Publisher)
	}

	normDOI, _ := ident.NormalizeDOI(it.DOI)
	var arxivID string
	if strings.HasPrefix(normDOI, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
			arxivID = aid
		}
	}

	var creators []model.Creator
	if it.AuthorList != nil {
		for _, a := range it.AuthorList.Author {
			orcid := ""
			if a.AuthorID != nil && strings.EqualFold(a.AuthorID.Type, "ORCID") {
				orcid = provider.CleanORCID(a.AuthorID.Value)
			}
			last := provider.CleanText(a.LastName)
			first := provider.CleanText(a.FirstName)
			if last != "" || first != "" {
				creators = append(creators, model.Creator{
					Family: last,
					Given:  first,
					ORCID:  orcid,
					Role:   "author",
				})
				continue
			}
			if full := provider.CleanText(a.FullName); full != "" {
				creators = append(creators, provider.SplitAuthorName(full, orcid))
			}
		}
	} else if strings.TrimSpace(it.AuthorString) != "" {
		for _, part := range strings.Split(it.AuthorString, ",") {
			if name := provider.CleanText(part); name != "" {
				creators = append(creators, provider.SplitAuthorName(name, ""))
			}
		}
	}

	oaPDF, oaCriterion := pickEuropePMCOAPDF(it)

	paperType, isPreprint := mapEuropePMCType(it)
	urlStr := buildEuropePMCURL(it, normDOI)

	var citeCount *int
	if it.CitedByCount > 0 {
		c := it.CitedByCount
		citeCount = &c
	}

	r := Result{
		Type:          paperType,
		IsPreprint:    isPreprint,
		Title:         title,
		Abstract:      provider.StripMarkupAndClean(it.AbstractText),
		Year:          yearPtr,
		Date:          dateStr,
		Venue:         venue,
		VenueShort:    venueShort,
		Volume:        volume,
		Issue:         issue,
		Pages:         provider.CleanText(it.PageInfo),
		Publisher:     publisher,
		DOI:           normDOI,
		ArXivID:       arxivID,
		PMID:          strings.TrimSpace(it.PMID),
		PMCID:         strings.TrimSpace(it.PMCID),
		URL:           urlStr,
		Language:      strings.TrimSpace(it.Language),
		Creators:      creators,
		Sources:       []string{model.DiscoverSourceEuropePMC},
		CitationCount: citeCount,
	}
	if oaPDF != "" {
		setDiscoverOA(&r, oaPDF, model.DiscoverSourceEuropePMC, oaCriterion)
	} else if arxivID != "" {
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+arxivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	if urlStr != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceEuropePMC: urlStr}
	}
	return r
}

func pickEuropePMCOAPDF(it europePMCItem) (string, string) {
	if it.FullTextURLList == nil {
		return "", ""
	}
	var fallback string
	for _, u := range it.FullTextURLList.FullTextURL {
		if !strings.EqualFold(u.DocumentStyle, "pdf") {
			continue
		}
		pdfURL := validHTTPSPDF(u.URL)
		if pdfURL == "" {
			continue
		}
		if strings.EqualFold(u.AvailabilityCode, "OA") || strings.Contains(strings.ToLower(u.Availability), "open access") {
			if strings.EqualFold(it.IsOpenAccess, "Y") {
				return pdfURL, model.OAEvidenceEuropePMCOpenAccess
			}
			return pdfURL, model.OAEvidenceEuropePMCAvailabilityOA
		}
		if strings.EqualFold(it.IsOpenAccess, "Y") && fallback == "" {
			fallback = pdfURL
		}
	}
	if fallback != "" {
		return fallback, model.OAEvidenceEuropePMCOpenAccess
	}
	return "", ""
}

func mapEuropePMCType(it europePMCItem) (string, bool) {
	if strings.EqualFold(it.Source, "PPR") {
		return "preprint", true
	}
	if it.PubTypeList != nil {
		for _, pt := range it.PubTypeList.PubType {
			l := strings.ToLower(strings.TrimSpace(pt))
			switch {
			case strings.Contains(l, "preprint"):
				return "preprint", true
			case strings.Contains(l, "conference"):
				return "conference", false
			case strings.Contains(l, "book"):
				return "book", false
			}
		}
	}
	return "article", false
}

func buildEuropePMCURL(it europePMCItem, normDOI string) string {
	src := strings.TrimSpace(it.Source)
	id := strings.TrimSpace(it.ID)
	if src != "" && id != "" {
		return fmt.Sprintf("https://europepmc.org/article/%s/%s", url.PathEscape(src), url.PathEscape(id))
	}
	if pmid := strings.TrimSpace(it.PMID); pmid != "" {
		return "https://europepmc.org/article/MED/" + url.PathEscape(pmid)
	}
	if normDOI != "" {
		return "https://doi.org/" + normDOI
	}
	return ""
}

package discover

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/domain/provider/arxiv"
)

// ArXivProvider searches the arXiv Atom API.
type ArXivProvider struct {
	client *sourceClient
}

// NewArXivProvider constructs an ArXivProvider.
func NewArXivProvider(cfg SourceConfig) *ArXivProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 3 * time.Second
	}
	return &ArXivProvider{
		client: newSourceClient(model.DiscoverSourceArXiv, arxiv.DefaultBaseURL, cfg),
	}
}

// Name returns the canonical source identifier ("arxiv").
func (p *ArXivProvider) Name() string {
	return model.DiscoverSourceArXiv
}

// Enabled reports whether this provider is enabled.
func (p *ArXivProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search queries arXiv API using keywords, optional author, and optional year range.
func (p *ArXivProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceArXiv,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceArXiv,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	kind := classifyQueryRequestKind(nq)
	reqURL := p.buildURL(nq)
	body, _, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), nil)
	if err != nil {
		return nil, err
	}

	entries, err := arxiv.ParseFeed(body)
	if err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceArXiv,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "parse Atom XML",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(entries))
	for _, e := range entries {
		r := arxivEntryToResult(e)
		if r.Title == "" {
			continue
		}
		if !matchesYearFilter(r.Year, nq) {
			continue
		}
		if len(out) >= nq.Limit {
			break
		}
		out = append(out, r)
	}
	return out, nil
}

func (p *ArXivProvider) buildURL(q Query) string {
	params := url.Values{}
	if aid, _, ok := ident.NormalizeArXiv(q.Keywords); ok && q.Author == "" && q.YearFrom == nil && q.YearTo == nil && !strings.ContainsAny(q.Keywords, " \t") {
		params.Set("id_list", aid)
		return fmt.Sprintf("%s?%s", p.client.BaseURL(), params.Encode())
	}

	var clauses []string
	if q.Keywords != "" {
		clauses = append(clauses, buildArXivKeywordClause(q.Keywords))
	}
	if q.Author != "" {
		cleanedAuthor := strings.ReplaceAll(q.Author, `"`, " ")
		clauses = append(clauses, fmt.Sprintf(`au:"%s"`, provider.CleanText(cleanedAuthor)))
	}
	if q.YearFrom != nil || q.YearTo != nil {
		fromYear := 1991
		toYear := 2100
		if q.YearFrom != nil {
			fromYear = *q.YearFrom
		}
		if q.YearTo != nil {
			toYear = *q.YearTo
		}
		clauses = append(clauses, fmt.Sprintf("submittedDate:[%04d01010000 TO %04d12312359]", fromYear, toYear))
	}

	params.Set("search_query", strings.Join(clauses, " AND "))
	params.Set("start", "0")
	params.Set("max_results", strconv.Itoa(q.Limit))
	return fmt.Sprintf("%s?%s", p.client.BaseURL(), params.Encode())
}

var arxivStopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "has": true, "he": true,
	"in": true, "is": true, "it": true, "its": true, "of": true, "on": true,
	"or": true, "not": true, "that": true, "the": true, "this": true, "to": true,
	"was": true, "were": true, "will": true, "with": true, "all": true, "you": true,
	"your": true,
}

func buildArXivKeywordClause(keywords string) string {
	cleaned := provider.CleanText(strings.ReplaceAll(keywords, `"`, " "))
	terms := strings.Fields(cleaned)
	if len(terms) == 0 {
		return ""
	}
	if len(terms) == 1 {
		return "all:" + terms[0]
	}

	var filtered []string
	for _, t := range terms {
		if !arxivStopWords[strings.ToLower(t)] {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 {
		return fmt.Sprintf(`all:"%s"`, cleaned)
	}

	andParts := make([]string, len(filtered))
	for i, term := range filtered {
		andParts[i] = "all:" + term
	}
	andExpr := "(" + strings.Join(andParts, " AND ") + ")"
	return fmt.Sprintf(`(all:"%s" OR %s)`, cleaned, andExpr)
}

func arxivEntryToResult(e arxiv.Entry) Result {
	r := Result{
		Type:       "preprint",
		IsPreprint: true,
		Title:      provider.CleanText(e.Title),
		Abstract:   provider.CleanText(e.Summary),
		Venue:      "arXiv",
		VenueShort: "arXiv",
		Sources:    []string{model.DiscoverSourceArXiv},
		Extra:      make(map[string]any),
	}

	if aid, ver, ok := ident.NormalizeArXiv(e.ID); ok {
		r.ArXivID = aid
		if ver != "" {
			r.Extra["arxiv_version"] = ver
		}
		r.URL = "https://arxiv.org/abs/" + aid
	}

	if dateStr, year, ok := provider.ParseISODatePrefix(e.Published); ok {
		r.Date = dateStr
		r.Year = &year
	}

	for _, a := range e.Authors {
		if strings.TrimSpace(a.Name) == "" {
			continue
		}
		r.Creators = append(r.Creators, provider.SplitAuthorName(a.Name, ""))
	}

	if doi, ok := ident.NormalizeDOI(e.DOI); ok {
		r.DOI = doi
	}
	if jr := provider.CleanText(e.JournalRef); jr != "" {
		r.Extra["arxiv_journal_ref"] = jr
	}
	if cat := strings.TrimSpace(e.PrimaryCategory.Term); cat != "" {
		r.Extra["arxiv_primary_category"] = cat
	}
	if len(e.Categories) > 0 {
		cats := make([]string, 0, len(e.Categories))
		for _, c := range e.Categories {
			if t := strings.TrimSpace(c.Term); t != "" {
				cats = append(cats, t)
			}
		}
		if len(cats) > 0 {
			r.Extra["arxiv_categories"] = cats
		}
	}

	var oaPDF string
	for _, l := range e.Links {
		if l.Title == "pdf" || l.Type == "application/pdf" {
			href := strings.TrimSpace(l.Href)
			if strings.HasPrefix(href, "http://arxiv.org/") {
				href = "https://" + strings.TrimPrefix(href, "http://")
			}
			if pdfURL := validHTTPSPDF(href); pdfURL != "" {
				oaPDF = pdfURL
				break
			}
		}
	}
	if oaPDF == "" && r.ArXivID != "" {
		oaPDF = "https://arxiv.org/pdf/" + r.ArXivID
	}
	if oaPDF != "" {
		setDiscoverOA(&r, oaPDF, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	if r.URL != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceArXiv: r.URL}
	}
	if len(r.Extra) == 0 {
		r.Extra = nil
	}
	return r
}

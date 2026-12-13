package discover

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

const (
	defaultLacunaBaseURL = "https://lacuna.tiptreesystems.com/api/mcp"
	// lacunaTool is the only Lacuna MCP tool this source may call.
	lacunaTool = "search_lacuna"
	// lacunaTimeout covers MCP session setup plus one search call.
	lacunaTimeout = 15 * time.Second
)

// LacunaProvider searches Lacuna Research (an ML/AI paper index) through its
// anonymous, read-only remote MCP server. Search results carry no authors or
// abstracts; cross-source deduplication fills them in when other sources are
// selected, and "add to library" imports by identifier when one exists.
type LacunaProvider struct {
	client  *sourceClient
	timeout time.Duration
}

// NewLacunaProvider constructs a LacunaProvider.
func NewLacunaProvider(cfg SourceConfig) *LacunaProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = time.Second
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = lacunaTimeout
	}
	cfg.Timeout = timeout
	return &LacunaProvider{
		client:  newSourceClient(model.DiscoverSourceLacuna, defaultLacunaBaseURL, cfg),
		timeout: timeout,
	}
}

// Name returns the canonical source identifier ("lacuna").
func (p *LacunaProvider) Name() string { return model.DiscoverSourceLacuna }

// Enabled reports whether this provider is enabled.
func (p *LacunaProvider) Enabled() bool { return p != nil && p.client.Enabled() }

// Timeout is the per-search deadline for this provider (MCP needs more than the HTTP default).
func (p *LacunaProvider) Timeout() time.Duration { return p.timeout }

// Search runs one search_lacuna call.
func (p *LacunaProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceLacuna,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceLacuna,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	// Lacuna accepts author IDs only, so an author name is appended to the query text.
	text := strings.TrimSpace(nq.Keywords + " " + nq.Author)
	args := map[string]any{
		"query":       text,
		"search_type": "paper",
		"sort":        "relevance",
		"limit":       nq.Limit,
	}
	if nq.YearFrom != nil {
		args["date_from"] = strconv.Itoa(*nq.YearFrom)
	}
	if nq.YearTo != nil {
		args["date_to"] = strconv.Itoa(*nq.YearTo)
	}

	payload, err := p.client.callMCPTool(ctx, lacunaTool, classifyQueryRequestKind(nq), querySummary(nq), args)
	if err != nil {
		return nil, err
	}
	var resp lacunaSearchResponse
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceLacuna,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "decode JSON",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(resp.Results))
	for _, item := range resp.Results {
		if item.Type != "" && item.Type != "paper" {
			continue
		}
		r := lacunaPaperToResult(item)
		if r.Title == "" || !matchesYearFilter(r.Year, nq) {
			continue
		}
		if len(out) >= nq.Limit {
			break
		}
		out = append(out, r)
	}
	return out, nil
}

type lacunaSearchResponse struct {
	Results []lacunaPaper `json:"results"`
}

type lacunaPaper struct {
	Type          string            `json:"type"`
	ID            string            `json:"id"`
	Title         string            `json:"title"`
	Year          *int              `json:"year"`
	PublishedDate string            `json:"published_date"`
	DatePrecision string            `json:"date_precision"`
	Venue         string            `json:"venue"`
	Citations     *int              `json:"citations"`
	URL           string            `json:"url"`
	Identifiers   lacunaIdentifiers `json:"identifiers"`
}

type lacunaIdentifiers struct {
	ArXivID       string `json:"arxiv_id"`
	DOI           string `json:"doi"`
	OpenReviewURL string `json:"openreview_url"`
	PDFURL        string `json:"pdf_url"`
	Accepted      *bool  `json:"accepted"`
}

// lacunaVenueNames restores the conventional capitalisation of venue keys that
// are not simply upper-case acronyms.
var lacunaVenueNames = map[string]string{
	"neurips": "NeurIPS",
	"naacl":   "NAACL",
	"aistats": "AISTATS",
	"colm":    "COLM",
	"tmlr":    "TMLR",
}

func lacunaPaperToResult(p lacunaPaper) Result {
	r := Result{
		Title:   provider.CleanText(p.Title),
		Sources: []string{model.DiscoverSourceLacuna},
	}
	if p.Year != nil && *p.Year >= 1900 && *p.Year <= 2100 {
		y := *p.Year
		r.Year = &y
	}
	// published_date is padded to YYYY-01-01 when only the year is known.
	if p.DatePrecision != "year" && len(strings.TrimSpace(p.PublishedDate)) >= 7 {
		r.Date = strings.TrimSpace(p.PublishedDate)
	}
	if p.Citations != nil && *p.Citations >= 0 {
		c := *p.Citations
		r.CitationCount = &c
	}

	if aid, _, ok := ident.NormalizeArXiv(p.Identifiers.ArXivID); ok {
		r.ArXivID = aid
	}
	if doi, ok := ident.NormalizeDOI(p.Identifiers.DOI); ok {
		if ident.IsArXivDOI(doi) {
			// arXiv DOIs only identify the preprint; keep the arXiv ID, not a DOI.
			if r.ArXivID == "" {
				if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(doi, "10.48550/arxiv.")); ok {
					r.ArXivID = aid
				}
			}
		} else {
			r.DOI = doi
		}
	}

	venue := strings.ToLower(provider.CleanText(p.Venue))
	switch {
	case venue == "arxiv" || (p.Identifiers.Accepted != nil && !*p.Identifiers.Accepted):
		r.Type = "preprint"
		r.IsPreprint = true
	default:
		r.Type = "conference"
	}
	if venue != "" && venue != "arxiv" {
		if name, ok := lacunaVenueNames[venue]; ok {
			r.VenueShort = name
		} else {
			r.VenueShort = strings.ToUpper(venue)
		}
	}

	r.URL = httpURLOrEmpty(p.Identifiers.OpenReviewURL)
	if r.URL == "" {
		r.URL = httpURLOrEmpty(p.URL)
	}
	if lu := httpURLOrEmpty(p.URL); lu != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceLacuna: lu}
	}
	if p.ID != "" {
		r.Extra = map[string]any{"lacuna_id": p.ID}
	}

	// Only two open-access grounds are accepted: an arXiv ID, or an OpenReview
	// PDF. DOI resolver and publisher PDF links are not evidence of open access.
	switch {
	case r.ArXivID != "":
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+r.ArXivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	case isOpenReviewPDF(p.Identifiers.PDFURL):
		setDiscoverOA(&r, strings.TrimSpace(p.Identifiers.PDFURL), model.DiscoverSourceOpenReview, model.OAEvidenceOpenReviewPDF)
	}
	return r
}

func isOpenReviewPDF(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Hostname(), "openreview.net") && strings.HasPrefix(u.Path, "/pdf")
}

// httpURLOrEmpty returns raw trimmed when it is an http(s) URL, else "".
func httpURLOrEmpty(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return raw
}

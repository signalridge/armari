package discover

import (
	"bytes"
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
	"github.com/signalridge/armari/internal/domain/provider/dblp"
)

// DBLPProvider searches the DBLP publication search API.
type DBLPProvider struct {
	client *sourceClient
}

// NewDBLPProvider constructs a DBLPProvider.
func NewDBLPProvider(cfg SourceConfig) *DBLPProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 1 * time.Second
	}
	return &DBLPProvider{
		client: newSourceClient(model.DiscoverSourceDBLP, dblp.DefaultBaseURL, cfg),
	}
}

// Name returns the canonical source identifier ("dblp").
func (p *DBLPProvider) Name() string {
	return model.DiscoverSourceDBLP
}

// Enabled reports whether this provider is enabled.
func (p *DBLPProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search queries DBLP. If DBLP returns an anti-bot HTML challenge page, it
// classifies the failure as needs_user without attempting to bypass it.
func (p *DBLPProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceDBLP,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceDBLP,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	var queryParts []string
	if nq.Keywords != "" {
		queryParts = append(queryParts, nq.Keywords)
	}
	if nq.Author != "" {
		queryParts = append(queryParts, nq.Author)
	}
	if nq.YearFrom != nil && nq.YearTo != nil && *nq.YearFrom == *nq.YearTo {
		queryParts = append(queryParts, fmt.Sprintf("year:%04d:", *nq.YearFrom))
	}

	fetchLimit := nq.Limit
	if nq.YearFrom != nil || nq.YearTo != nil {
		if fetchLimit*3 <= MaxLimit {
			fetchLimit *= 3
		} else {
			fetchLimit = MaxLimit
		}
	}

	params := url.Values{}
	params.Set("q", strings.Join(queryParts, " "))
	params.Set("format", "json")
	params.Set("h", strconv.Itoa(fetchLimit))
	reqURL := fmt.Sprintf("%s?%s", p.client.BaseURL(), params.Encode())

	kind := classifyQueryRequestKind(nq)
	body, _, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), map[string]string{
		"Accept": "application/json",
	})
	if err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] == '<' {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceDBLP,
			Status:  model.ProviderStatusError,
			Class:   model.ErrNeedsUser,
			Message: "DBLP returned non-JSON/HTML challenge response",
		}
	}

	var resp dblp.Response
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceDBLP,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "decode JSON",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(resp.Result.Hits.Hit))
	for _, h := range resp.Result.Hits.Hit {
		r := dblpInfoToResult(h.Info)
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

func dblpInfoToResult(info dblp.Info) Result {
	venue := provider.CleanText(dblp.ParseStringOrSlice(info.Venue))
	paperType, isPreprint := dblp.MapType(info.Type, venue, info.Key)

	var yearPtr *int
	var dateStr string
	if y, err := strconv.Atoi(strings.TrimSpace(info.Year)); err == nil && y > 0 {
		yearPtr = &y
		dateStr = strconv.Itoa(y)
	}

	normDOI, _ := ident.NormalizeDOI(info.DOI)
	var arxivID string
	if isPreprint && strings.HasPrefix(info.Volume, "abs/") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(info.Volume, "abs/")); ok {
			arxivID = aid
		}
	}
	if arxivID == "" && strings.HasPrefix(normDOI, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
			arxivID = aid
		}
	}

	ee := provider.CleanText(dblp.ParseStringOrSlice(info.EE))
	urlStr := strings.TrimSpace(info.URL)
	if urlStr == "" {
		urlStr = ee
	}

	r := Result{
		Type:       paperType,
		IsPreprint: isPreprint,
		Title:      dblp.CleanTitle(info.Title),
		Year:       yearPtr,
		Date:       dateStr,
		Venue:      venue,
		VenueShort: venue,
		Volume:     provider.CleanText(info.Volume),
		Issue:      provider.CleanText(info.Number),
		Pages:      provider.CleanText(info.Pages),
		DOI:        normDOI,
		ArXivID:    arxivID,
		URL:        urlStr,
		Creators:   dblp.ParseAuthors(info.Authors.Author),
		Sources:    []string{model.DiscoverSourceDBLP},
	}
	if arxivID != "" {
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+arxivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	if urlStr != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceDBLP: urlStr}
	}
	if info.Key != "" {
		r.Extra = map[string]any{"dblp_key": info.Key}
	}
	return r
}

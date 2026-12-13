package scrape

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
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/domain/provider/dblp"
)

// NewDBLPScrapers returns the identifier and title Scrapers for DBLP, sharing
// a single rate-limited SourceClient.
func NewDBLPScrapers(cfg SourceConfig) (idScraper Scraper, titleScraper Scraper) {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 1 * time.Second
	}
	sc := NewSourceClient(SourceDBLP, dblp.DefaultBaseURL, cfg)
	return &dblpScraper{client: sc, mode: QueryIdentifier},
		&dblpScraper{client: sc, mode: QueryTitle}
}

type dblpScraper struct {
	client *SourceClient
	mode   QueryKind
}

func (d *dblpScraper) Name() string     { return SourceDBLP }
func (d *dblpScraper) Sends() QueryKind { return d.mode }

func (d *dblpScraper) Applies(draft Draft) bool {
	if !d.client.Enabled() || draft.Private {
		return false
	}
	if d.mode == QueryIdentifier {
		_, ok := ident.NormalizeDOI(draft.DOI)
		return ok
	}
	return strings.TrimSpace(draft.Title) != ""
}

func (d *dblpScraper) Scrape(ctx context.Context, draft Draft) (Patch, error) {
	cands, err := d.ScrapeCandidates(ctx, draft)
	if err != nil {
		return Patch{}, err
	}
	if len(cands) == 0 {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrNotFound}
	}
	if len(cands) == 1 {
		return cands[0], nil
	}
	if idx := bestTitlePatch(draft, cands); idx >= 0 {
		return cands[idx], nil
	}
	return cands[0], nil
}

func (d *dblpScraper) ScrapeCandidates(ctx context.Context, draft Draft) ([]Patch, error) {
	if !d.client.Enabled() {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrSourceDisabled}
	}

	var qStr string
	var meta privacy.RequestMeta
	if d.mode == QueryIdentifier {
		doi, ok := ident.NormalizeDOI(draft.DOI)
		if !ok {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrInvalidInput, Message: "missing or invalid DOI"}
		}
		qStr = doi
		meta = privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: draft.PaperID, Private: draft.Private}
	} else {
		title := provider.CleanText(draft.Title)
		if title == "" {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrInvalidInput, Message: "empty title"}
		}
		qStr = title
		meta = privacy.RequestMeta{Kind: privacy.KindScrapeTitle, PaperID: draft.PaperID, Private: draft.Private}
	}

	params := url.Values{}
	params.Set("q", qStr)
	params.Set("format", "json")
	params.Set("h", "5")
	reqURL := fmt.Sprintf("%s?%s", d.client.BaseURL(), params.Encode())

	body, err := d.client.DoGet(ctx, reqURL, meta, map[string]string{
		"Accept": "application/json",
	})
	if err != nil {
		return nil, err
	}

	// DBLP endpoints behind an anti-bot proof-of-work gate (such as Anubis)
	// return an HTML challenge page (sometimes with HTTP 202/200) instead of JSON.
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] == '<' {
		return nil, &ScrapeError{
			Class:   model.ErrNeedsUser,
			Source:  SourceDBLP,
			Message: "DBLP returned non-JSON/HTML challenge response",
		}
	}

	var resp dblp.Response
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Message: "decode JSON", Err: err}
	}
	if len(resp.Result.Hits.Hit) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrNotFound}
	}

	hits := resp.Result.Hits.Hit
	chosen := hits[0].Info
	if d.mode == QueryIdentifier {
		targetDOI, _ := ident.NormalizeDOI(draft.DOI)
		matched := false
		for _, h := range hits {
			if norm, ok := ident.NormalizeDOI(h.Info.DOI); ok && norm == targetDOI {
				chosen = h.Info
				matched = true
				break
			}
		}
		if !matched {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrNotFound}
		}
	} else {
		candidates := make([]Patch, len(hits))
		for i, h := range hits {
			candidates[i] = dblpInfoToPatch(h.Info)
		}
		selected := selectTitleCandidates(draft, candidates)
		if len(selected) == 0 {
			return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrNotFound}
		}
		return selected, nil
	}

	patch := dblpInfoToPatch(chosen)
	if patch.Title == "" {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourceDBLP, Err: ErrNotFound}
	}
	return []Patch{patch}, nil
}

func dblpInfoToPatch(info dblp.Info) Patch {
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

	p := Patch{
		Source:     SourceDBLP,
		IsPreprint: isPreprint,
		Type:       paperType,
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
	}
	if info.Key != "" {
		p.Extra = map[string]any{"dblp_key": info.Key}
	}
	if arxivID != "" {
		setPatchOA(&p, "https://arxiv.org/pdf/"+arxivID, SourceArXiv, model.OAEvidenceArXiv)
	}
	return p
}

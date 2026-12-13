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

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

const (
	defaultOpenReviewBaseURL = "https://api2.openreview.net"
	openReviewWebBaseURL     = "https://openreview.net"
)

// OpenReviewProvider searches the OpenReview api2 /notes/search endpoint.
type OpenReviewProvider struct {
	client *sourceClient
}

// NewOpenReviewProvider constructs an OpenReviewProvider.
func NewOpenReviewProvider(cfg SourceConfig) *OpenReviewProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 400 * time.Millisecond
	}
	return &OpenReviewProvider{
		client: newSourceClient(model.DiscoverSourceOpenReview, defaultOpenReviewBaseURL, cfg),
	}
}

// Name returns the canonical source identifier ("openreview").
func (p *OpenReviewProvider) Name() string {
	return model.DiscoverSourceOpenReview
}

// Enabled reports whether this provider is enabled.
func (p *OpenReviewProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search queries OpenReview api2 /notes/search anonymously.
func (p *OpenReviewProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceOpenReview,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceOpenReview,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	term := nq.Keywords
	if nq.Author != "" {
		if term == "" {
			term = nq.Author
		} else {
			term = term + " " + nq.Author
		}
	}

	fetchLimit := nq.Limit
	if (nq.Author != "" || nq.YearFrom != nil || nq.YearTo != nil) && fetchLimit*3 <= MaxLimit {
		fetchLimit *= 3
	}

	params := url.Values{}
	params.Set("term", term)
	params.Set("limit", strconv.Itoa(fetchLimit))

	reqURL := fmt.Sprintf("%s/notes/search?%s", p.client.BaseURL(), params.Encode())
	kind := classifyQueryRequestKind(nq)
	body, _, err := p.client.doGet(ctx, reqURL, kind, querySummary(nq), map[string]string{
		"Accept": "application/json",
	})
	if err != nil {
		return nil, err
	}

	var resp openReviewSearchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, &ProviderError{
			Source:  model.DiscoverSourceOpenReview,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "decode JSON",
			Err:     err,
		}
	}

	out := make([]Result, 0, len(resp.Notes))
	for _, note := range resp.Notes {
		r := openReviewNoteToResult(note)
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

type openReviewSearchResponse struct {
	Notes []openReviewNote `json:"notes"`
	Count int              `json:"count"`
}

type openReviewNote struct {
	ID      string                     `json:"id"`
	Forum   string                     `json:"forum"`
	CDate   int64                      `json:"cdate"`
	PDate   int64                      `json:"pdate"`
	Content map[string]json.RawMessage `json:"content"`
}

func openReviewNoteToResult(n openReviewNote) Result {
	title := provider.CleanText(orContentString(n.Content["title"]))
	abstract := provider.CleanText(orContentString(n.Content["abstract"]))
	venue := provider.CleanText(orContentString(n.Content["venue"]))
	venueID := provider.CleanText(orContentString(n.Content["venueid"]))
	pdfField := strings.TrimSpace(orContentString(n.Content["pdf"]))
	authors := orContentStringSlice(n.Content["authors"])

	forumID := strings.TrimSpace(n.Forum)
	if forumID == "" {
		forumID = strings.TrimSpace(n.ID)
	}
	var urlStr string
	if forumID != "" {
		urlStr = openReviewWebBaseURL + "/forum?id=" + url.QueryEscape(forumID)
	}

	var oaPDF string
	if pdfField != "" {
		if strings.HasPrefix(pdfField, "/") {
			oaPDF = openReviewWebBaseURL + pdfField
		} else {
			oaPDF = validHTTPSPDF(pdfField)
		}
	}

	var yearPtr *int
	var dateStr string
	ts := n.PDate
	if ts <= 0 {
		ts = n.CDate
	}
	if ts > 0 {
		t := time.UnixMilli(ts).UTC()
		y := t.Year()
		if y >= 1900 && y <= 2100 {
			yearPtr = &y
			dateStr = t.Format("2006-01-02")
		}
	}

	creators := make([]model.Creator, 0, len(authors))
	for _, a := range authors {
		if provider.CleanText(a) == "" {
			continue
		}
		creators = append(creators, provider.SplitAuthorName(a, ""))
	}

	paperType, isPreprint := mapOpenReviewType(venue, venueID)

	extra := make(map[string]any)
	if forumID != "" {
		extra["openreview_id"] = forumID
	}
	if venueID != "" {
		extra["openreview_venueid"] = venueID
	}
	if len(extra) == 0 {
		extra = nil
	}

	r := Result{
		Type:       paperType,
		IsPreprint: isPreprint,
		Title:      title,
		Abstract:   abstract,
		Year:       yearPtr,
		Date:       dateStr,
		Venue:      venue,
		URL:        urlStr,
		Creators:   creators,
		Sources:    []string{model.DiscoverSourceOpenReview},
		Extra:      extra,
	}
	if oaPDF != "" {
		setDiscoverOA(&r, oaPDF, model.DiscoverSourceOpenReview, model.OAEvidenceOpenReviewPDF)
	}
	if urlStr != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourceOpenReview: urlStr}
	}
	return r
}

func mapOpenReviewType(venue, venueID string) (string, bool) {
	combined := strings.ToLower(venue + " " + venueID)
	switch {
	case strings.Contains(combined, "submitted") || strings.Contains(combined, "rejected") || strings.Contains(combined, "withdrawn") || strings.TrimSpace(venue) == "":
		return "preprint", true
	case strings.Contains(combined, "journal") || strings.Contains(combined, "tmlr"):
		return "article", false
	default:
		return "conference", false
	}
}

func orContentString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
		return ""
	}
	if trimmed[0] == '{' {
		var wrap struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(trimmed, &wrap); err == nil && len(wrap.Value) > 0 {
			var s string
			if err := json.Unmarshal(wrap.Value, &s); err == nil {
				return s
			}
		}
	}
	return ""
}

func orContentStringSlice(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var arr []string
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			return arr
		}
		return nil
	}
	if trimmed[0] == '{' {
		var wrap struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(trimmed, &wrap); err == nil && len(wrap.Value) > 0 {
			var arr []string
			if err := json.Unmarshal(wrap.Value, &arr); err == nil {
				return arr
			}
		}
	}
	return nil
}

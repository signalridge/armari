package discover

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/domain/provider/pubmed"
)

type pubmedQuerySummaryKey struct{}

func withPubMedQuerySummary(ctx context.Context, summary string) context.Context {
	return context.WithValue(ctx, pubmedQuerySummaryKey{}, summary)
}

func pubmedQuerySummaryFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(pubmedQuerySummaryKey{}).(string)
	return s
}

// PubMedProvider searches NCBI PubMed via E-utilities (esearch + efetch),
// sharing a single rate limiter capped at <= 3 requests/second without an API key.
type PubMedProvider struct {
	client *sourceClient
	pm     *pubmed.Client
	apiKey string
}

// NewPubMedProvider constructs a PubMedProvider.
func NewPubMedProvider(cfg SourceConfig) *PubMedProvider {
	apiKey := strings.TrimSpace(cfg.PubMedAPIKey)
	if cfg.MinInterval == 0 {
		cfg.MinInterval = pubmed.MinIntervalForAPIKey(apiKey)
	}
	sc := newSourceClient(model.DiscoverSourcePubMed, pubmed.DefaultBaseURL, cfg)
	pm := pubmed.NewClient(pubmed.ClientConfig{
		BaseURL:          sc.BaseURL(),
		APIKey:           apiKey,
		DisableRateLimit: true, // rate limiting & 429 cooldown handled by sc
		Privacy:          cfg.Privacy,
		DoGet: func(ctx context.Context, rawURL string, meta privacy.RequestMeta, headers map[string]string) ([]byte, error) {
			body, _, err := sc.doGet(ctx, rawURL, meta.Kind, pubmedQuerySummaryFromContext(ctx), headers)
			return body, err
		},
	})
	return &PubMedProvider{
		client: sc,
		pm:     pm,
		apiKey: apiKey,
	}
}

// Name returns the canonical source identifier ("pubmed").
func (p *PubMedProvider) Name() string {
	return model.DiscoverSourcePubMed
}

// Enabled reports whether this provider is enabled.
func (p *PubMedProvider) Enabled() bool {
	return p != nil && p.client.Enabled()
}

// Search executes esearch followed by efetch on PubMed E-utilities.
func (p *PubMedProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() || p.pm == nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourcePubMed,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourcePubMed,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	kind := classifyQueryRequestKind(nq)
	reqCtx := withPubMedQuerySummary(ctx, querySummary(nq))

	ids, err := p.pm.SearchIDs(reqCtx, kind, "", false, buildPubMedTerm(nq), "", nq.Limit)
	if err != nil {
		return nil, wrapPubMedError(err, "decode esearch JSON")
	}
	if len(ids) == 0 {
		return nil, nil
	}

	articles, err := p.pm.FetchByPMIDs(reqCtx, kind, "", false, ids)
	if err != nil {
		return nil, wrapPubMedError(err, "decode efetch XML")
	}

	out := make([]Result, 0, len(articles))
	for _, art := range articles {
		r := pubmedArticleToResult(art)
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

func wrapPubMedError(err error, decodeMsg string) error {
	if err == nil {
		return nil
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe
	}
	return &ProviderError{
		Source:  model.DiscoverSourcePubMed,
		Status:  model.ProviderStatusError,
		Class:   model.ErrPermanent,
		Message: decodeMsg,
		Err:     err,
	}
}

func buildPubMedTerm(q Query) string {
	var parts []string
	if q.Keywords != "" {
		if doi, ok := ident.NormalizeDOI(q.Keywords); ok && !strings.ContainsAny(q.Keywords, " \t") {
			parts = append(parts, fmt.Sprintf("%s[DOI]", doi))
		} else {
			parts = append(parts, q.Keywords)
		}
	}
	if q.Author != "" {
		cleanedAuthor := strings.ReplaceAll(q.Author, `"`, " ")
		parts = append(parts, fmt.Sprintf(`"%s"[Author]`, provider.CleanText(cleanedAuthor)))
	}
	if q.YearFrom != nil || q.YearTo != nil {
		fromYear := 1800
		toYear := 2100
		if q.YearFrom != nil {
			fromYear = *q.YearFrom
		}
		if q.YearTo != nil {
			toYear = *q.YearTo
		}
		parts = append(parts, fmt.Sprintf(`("%04d/01/01"[Date - Publication] : "%04d/12/31"[Date - Publication])`, fromYear, toYear))
	}
	return strings.Join(parts, " AND ")
}

func pubmedArticleToResult(art pubmed.Article) Result {
	pmid := art.PMID()
	doi := art.DOI()
	pmcid := art.PMCID()
	dateStr, yearPtr := art.Date()
	paperType, isPreprint := art.PaperType()

	var arxivID string
	if strings.HasPrefix(doi, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(doi, "10.48550/arxiv.")); ok {
			arxivID = aid
		}
	}

	urlStr := ""
	if pmid != "" {
		urlStr = "https://pubmed.ncbi.nlm.nih.gov/" + pmid + "/"
	} else if doi != "" {
		urlStr = "https://doi.org/" + doi
	}

	r := Result{
		Type:       paperType,
		IsPreprint: isPreprint,
		Title:      art.Title(),
		Abstract:   art.Abstract(),
		Year:       yearPtr,
		Date:       dateStr,
		Venue:      art.JournalTitle(),
		VenueShort: art.JournalAbbrev(),
		Volume:     art.Volume(),
		Issue:      art.Issue(),
		Pages:      art.Pages(),
		DOI:        doi,
		ArXivID:    arxivID,
		PMID:       pmid,
		PMCID:      pmcid,
		URL:        urlStr,
		Language:   art.Language(),
		Creators:   art.Creators(),
		Sources:    []string{model.DiscoverSourcePubMed},
	}
	if arxivID != "" {
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+arxivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	if urlStr != "" {
		r.SourceURLs = map[string]string{model.DiscoverSourcePubMed: urlStr}
	}
	return r
}

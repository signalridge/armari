package scrape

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

// SourcePubMed is the canonical metadata source identifier for PubMed.
const SourcePubMed = model.DiscoverSourcePubMed

type pubmedOptions struct {
	apiKey string
}

// PubMedOption configures optional PubMed scraper behavior.
type PubMedOption func(*pubmedOptions)

// WithPubMedAPIKey configures an optional NCBI E-utilities API key (raising the
// polite rate limit from 3 req/s to 10 req/s). Empty by default.
func WithPubMedAPIKey(apiKey string) PubMedOption {
	return func(o *pubmedOptions) {
		o.apiKey = strings.TrimSpace(apiKey)
	}
}

// PubMedClient bundles the PubMed identifier scraper, title scraper, and direct
// PMID lookup helper behind a single rate-limited SourceClient and shared
// provider/pubmed.Client.
type PubMedClient struct {
	client *SourceClient
	pm     *pubmed.Client
	apiKey string
}

// NewPubMedClient constructs a PubMedClient sharing a single rate-limited SourceClient.
func NewPubMedClient(cfg SourceConfig, opts ...PubMedOption) *PubMedClient {
	var o pubmedOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if cfg.MinInterval == 0 {
		cfg.MinInterval = pubmed.MinIntervalForAPIKey(o.apiKey)
	}
	sc := NewSourceClient(SourcePubMed, pubmed.DefaultBaseURL, cfg)
	pm := pubmed.NewClient(pubmed.ClientConfig{
		BaseURL:          sc.BaseURL(),
		APIKey:           o.apiKey,
		DisableRateLimit: true, // rate limiting & retry handled by sc
		Privacy:          cfg.Privacy,
		DoGet: func(ctx context.Context, rawURL string, meta privacy.RequestMeta, headers map[string]string) ([]byte, error) {
			body, err := sc.DoGet(ctx, rawURL, meta, headers)
			if err != nil {
				return nil, redactPubMedScrapeError(err, o.apiKey)
			}
			return body, nil
		},
	})
	return &PubMedClient{
		client: sc,
		pm:     pm,
		apiKey: o.apiKey,
	}
}

// IdentifierScraper returns the Scraper handling DOI and explicit PMID lookups.
func (c *PubMedClient) IdentifierScraper() Scraper {
	if c == nil {
		return &pubmedScraper{mode: QueryIdentifier}
	}
	return &pubmedScraper{client: c.client, pm: c.pm, apiKey: c.apiKey, mode: QueryIdentifier}
}

// TitleScraper returns the Scraper handling biomedical title queries.
func (c *PubMedClient) TitleScraper() Scraper {
	if c == nil {
		return &pubmedScraper{mode: QueryTitle}
	}
	return &pubmedScraper{client: c.client, pm: c.pm, apiKey: c.apiKey, mode: QueryTitle}
}

// ScrapePMID fetches metadata for an explicit PMID, enforcing privacy rules and
// strict PMID matching.
func (c *PubMedClient) ScrapePMID(ctx context.Context, pmid string, d Draft) (Patch, error) {
	if c == nil || c.client == nil || c.pm == nil {
		return Patch{}, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  SourcePubMed,
			Err:     ErrSourceDisabled,
			Message: "pubmed client is not configured",
		}
	}
	if !c.client.Enabled() {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrSourceDisabled}
	}
	norm, ok := pubmed.NormalizePMID(pmid)
	if !ok {
		return Patch{}, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  SourcePubMed,
			Err:     ErrInvalidInput,
			Message: "invalid PMID",
		}
	}
	s := &pubmedScraper{client: c.client, pm: c.pm, apiKey: c.apiKey, mode: QueryIdentifier}
	patches, err := s.fetchByPMIDs(ctx, []string{norm}, privacy.KindScrapeIdentifier, d)
	if err != nil {
		return Patch{}, err
	}
	matched := filterPatchesByPMID(patches, norm)
	if len(matched) == 0 {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
	}
	return matched[0], nil
}

// NewPubMedScrapers returns the identifier and title Scrapers for NCBI PubMed,
// sharing a single rate-limited SourceClient (3 req/s default, 10 req/s with API key).
func NewPubMedScrapers(cfg SourceConfig, opts ...PubMedOption) (idScraper Scraper, titleScraper Scraper) {
	c := NewPubMedClient(cfg, opts...)
	return c.IdentifierScraper(), c.TitleScraper()
}

type pubmedScraper struct {
	client *SourceClient
	pm     *pubmed.Client
	apiKey string
	mode   QueryKind
}

func (p *pubmedScraper) Name() string     { return SourcePubMed }
func (p *pubmedScraper) Sends() QueryKind { return p.mode }

// FallbackOnly makes the orchestrator query PubMed only when no other source
// matched, or when the paper already has a PMID.
func (p *pubmedScraper) FallbackOnly() bool { return true }

func (p *pubmedScraper) Applies(d Draft) bool {
	if p == nil || !p.client.Enabled() || p.pm == nil || d.Private {
		return false
	}
	if p.mode == QueryIdentifier {
		if _, ok := pubmed.NormalizePMID(d.PMID); ok {
			return true
		}
		if _, ok := ident.NormalizeDOI(d.DOI); ok {
			return true
		}
		_, ok := pubmed.ExtractExplicitPMID(d.Title)
		return ok
	}
	return sanitizePubMedTitleTerm(d.Title) != ""
}

func (p *pubmedScraper) Scrape(ctx context.Context, d Draft) (Patch, error) {
	cands, err := p.ScrapeCandidates(ctx, d)
	if err != nil {
		return Patch{}, err
	}
	if len(cands) == 0 {
		return Patch{}, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
	}
	if len(cands) == 1 {
		return cands[0], nil
	}
	if idx := bestTitlePatch(d, cands); idx >= 0 {
		return cands[idx], nil
	}
	return cands[0], nil
}

func (p *pubmedScraper) ScrapeCandidates(ctx context.Context, d Draft) ([]Patch, error) {
	if p == nil || !p.client.Enabled() || p.pm == nil {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrSourceDisabled}
	}

	if p.mode == QueryIdentifier {
		if pmid, ok := pubmed.NormalizePMID(d.PMID); ok {
			patches, err := p.fetchByPMIDs(ctx, []string{pmid}, privacy.KindScrapeIdentifier, d)
			if err != nil {
				return nil, err
			}
			matched := filterPatchesByPMID(patches, pmid)
			if len(matched) == 0 {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
			}
			return matched, nil
		}
		if doi, ok := ident.NormalizeDOI(d.DOI); ok {
			// Quote DOI so Entrez does not treat parentheses in SICI DOIs as boolean operators.
			ids, err := p.searchIDs(ctx, fmt.Sprintf("%q[DOI]", doi), "", 5, privacy.KindScrapeIdentifier, d)
			if err != nil {
				return nil, err
			}
			validIDs := normalizePMIDList(ids)
			if len(validIDs) == 0 {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
			}
			patches, err := p.fetchByPMIDs(ctx, validIDs, privacy.KindScrapeIdentifier, d)
			if err != nil {
				return nil, err
			}
			matched := filterPatchesByDOI(patches, doi)
			if len(matched) == 0 {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
			}
			return matched, nil
		}
		if pmid, ok := pubmed.ExtractExplicitPMID(d.Title); ok {
			patches, err := p.fetchByPMIDs(ctx, []string{pmid}, privacy.KindScrapeIdentifier, d)
			if err != nil {
				return nil, err
			}
			matched := filterPatchesByPMID(patches, pmid)
			if len(matched) == 0 {
				return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
			}
			return matched, nil
		}
		return nil, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  SourcePubMed,
			Err:     ErrInvalidInput,
			Message: "missing DOI or explicit PMID",
		}
	}

	term := sanitizePubMedTitleTerm(d.Title)
	if term == "" {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrInvalidInput, Message: "empty title"}
	}
	ids, err := p.searchIDs(ctx, term, "title", 5, privacy.KindScrapeTitle, d)
	if err != nil {
		return nil, err
	}
	validIDs := normalizePMIDList(ids)
	if len(validIDs) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
	}
	candidates, err := p.fetchByPMIDs(ctx, validIDs, privacy.KindScrapeTitle, d)
	if err != nil {
		return nil, err
	}
	selected := selectTitleCandidates(d, candidates)
	if len(selected) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
	}
	return selected, nil
}

func (p *pubmedScraper) searchIDs(ctx context.Context, term, field string, limit int, kind privacy.RequestKind, d Draft) ([]string, error) {
	ids, err := p.pm.SearchIDs(ctx, kind, d.PaperID, d.Private, term, field, limit)
	if err != nil {
		return nil, wrapPubMedDecodeError(err, p.apiKey, "decode esearch JSON")
	}
	return ids, nil
}

func (p *pubmedScraper) fetchByPMIDs(ctx context.Context, pmids []string, kind privacy.RequestKind, d Draft) ([]Patch, error) {
	validIDs := normalizePMIDList(pmids)
	if len(validIDs) == 0 {
		return nil, &ScrapeError{Class: model.ErrPermanent, Source: SourcePubMed, Err: ErrNotFound}
	}
	articles, err := p.pm.FetchByPMIDs(ctx, kind, d.PaperID, d.Private, validIDs)
	if err != nil {
		return nil, wrapPubMedDecodeError(err, p.apiKey, "decode efetch XML")
	}
	patches := make([]Patch, 0, len(articles))
	for _, art := range articles {
		patch := pubmedArticleToPatch(art)
		if patch.Title == "" {
			continue
		}
		patches = append(patches, patch)
	}
	return patches, nil
}

func wrapPubMedDecodeError(err error, apiKey, fallbackMsg string) error {
	if err == nil {
		return nil
	}
	var se *ScrapeError
	if errors.As(err, &se) {
		return redactPubMedScrapeError(err, apiKey)
	}
	if errors.Is(err, privacy.ErrDenied) {
		return pubmed.RedactError(err, apiKey)
	}
	return &ScrapeError{
		Class:   model.ErrPermanent,
		Source:  SourcePubMed,
		Message: fallbackMsg,
		Err:     errors.New(pubmed.RedactSecret(err.Error(), apiKey)),
	}
}

func redactPubMedScrapeError(err error, apiKey string) error {
	if err == nil || apiKey == "" {
		return err
	}
	if errors.Is(err, privacy.ErrDenied) {
		return pubmed.RedactError(err, apiKey)
	}
	var se *ScrapeError
	if errors.As(err, &se) {
		cp := *se
		changed := false
		if cp.Message != "" {
			red := pubmed.RedactSecret(cp.Message, apiKey)
			if red != cp.Message {
				cp.Message = red
				changed = true
			}
		}
		if cp.Err != nil {
			errMsg := cp.Err.Error()
			red := pubmed.RedactSecret(errMsg, apiKey)
			if red != errMsg {
				changed = true
				switch {
				case errors.Is(cp.Err, context.Canceled):
					cp.Err = fmt.Errorf("%s: %w", red, context.Canceled)
				case errors.Is(cp.Err, context.DeadlineExceeded):
					cp.Err = fmt.Errorf("%s: %w", red, context.DeadlineExceeded)
				default:
					cp.Err = errors.New(red)
				}
			}
		}
		if changed {
			return &cp
		}
		return err
	}
	msg := err.Error()
	red := pubmed.RedactSecret(msg, apiKey)
	if red == msg {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", red, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", red, context.DeadlineExceeded)
	}
	return errors.New(red)
}

func normalizePMIDList(ids []string) []string {
	var out []string
	seen := make(map[string]bool, len(ids))
	for _, raw := range ids {
		if norm, ok := pubmed.NormalizePMID(raw); ok && !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

func filterPatchesByPMID(patches []Patch, targetPMID string) []Patch {
	var exact []Patch
	for _, p := range patches {
		if p.PMID == targetPMID {
			exact = append(exact, p)
		}
	}
	return exact
}

func filterPatchesByDOI(patches []Patch, targetDOI string) []Patch {
	var exact []Patch
	for _, p := range patches {
		if p.DOI == targetDOI {
			exact = append(exact, p)
		}
	}
	return exact
}

func sanitizePubMedTitleTerm(title string) string {
	r := strings.NewReplacer(`"`, " ", "[", " ", "]", " ")
	return provider.CleanText(r.Replace(title))
}

func pubmedArticleToPatch(art pubmed.Article) Patch {
	pmid := art.PMID()
	doi := art.DOI()
	pmcid := art.PMCID()
	pmcURL := art.PMCURL()
	dateStr, yearPtr := art.Date()
	paperType, isPreprint := art.PaperType()

	var arxivID string
	if strings.HasPrefix(doi, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(doi, "10.48550/arxiv.")); ok {
			arxivID = aid
			isPreprint = true
			paperType = "preprint"
		}
	}

	urlStr := ""
	if pmid != "" {
		urlStr = "https://pubmed.ncbi.nlm.nih.gov/" + pmid + "/"
	} else if doi != "" {
		urlStr = "https://doi.org/" + doi
	}

	extra := make(map[string]any)
	if pmcid != "" {
		extra["pmcid"] = pmcid
	}
	if pmcURL != "" {
		extra["pmc_url"] = pmcURL
	}
	if mesh := art.MeSHTerms(); len(mesh) > 0 {
		extra["mesh_terms"] = mesh
	}
	if kw := art.Keywords(); len(kw) > 0 {
		extra["keywords"] = kw
	}
	if pts := art.PublicationTypes(); len(pts) > 0 {
		extra["publication_types"] = pts
	}
	if others := art.OtherAbstracts(); len(others) > 0 {
		extra["other_abstracts"] = others
	}
	if len(extra) == 0 {
		extra = nil
	}

	p := Patch{
		Source:     SourcePubMed,
		IsPreprint: isPreprint,
		Type:       paperType,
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
		URL:        urlStr,
		Language:   art.Language(),
		Creators:   art.Creators(),
		Extra:      extra,
	}
	if arxivID != "" {
		setPatchOA(&p, "https://arxiv.org/pdf/"+arxivID, SourceArXiv, model.OAEvidenceArXiv)
	}
	return p
}

package discover

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
)

// Service orchestrates concurrent academic searches across providers,
// cross-source deduplication, and local library membership matching.
type Service struct {
	providers       []Provider
	providerTimeout time.Duration
	matcher         LibraryMatcher
	defaultEnabled  map[string]bool
}

// ServiceOption customizes a Service instance.
type ServiceOption func(*Service)

// WithProviderTimeout overrides the per-provider search timeout (default 8s).
func WithProviderTimeout(d time.Duration) ServiceOption {
	return func(s *Service) {
		if d > 0 {
			s.providerTimeout = d
		}
	}
}

// WithLibraryMatcher injects the local library matcher used to populate
// Result.InLibrary, LibraryPaperID, and MatchReason.
func WithLibraryMatcher(m LibraryMatcher) ServiceOption {
	return func(s *Service) {
		s.matcher = m
	}
}

// WithProviders replaces the default provider list (primarily for tests).
func WithProviders(providers ...Provider) ServiceOption {
	return func(s *Service) {
		s.providers = append([]Provider(nil), providers...)
		s.defaultEnabled = make(map[string]bool, len(providers))
		for _, p := range providers {
			if p == nil {
				continue
			}
			if enabler, ok := p.(providerEnabler); ok {
				s.defaultEnabled[p.Name()] = enabler.Enabled()
			} else {
				s.defaultEnabled[p.Name()] = true
			}
		}
	}
}

// NewService constructs a Service wired with all built-in academic
// search providers using cfg. Internal source clients remain persistent so
// rate limits and 429 cooldowns are preserved across Search and SearchSources.
func NewService(cfg AllSourcesConfig, opts ...ServiceOption) *Service {
	withCommon := func(sc SourceConfig) SourceConfig {
		if sc.Privacy == nil {
			sc.Privacy = cfg.Privacy
		}
		if sc.Recorder == nil {
			sc.Recorder = cfg.Recorder
		}
		sc.Enabled = true
		return sc
	}

	timeout := cfg.ProviderTimeout
	if timeout <= 0 {
		timeout = DefaultProviderTimeout
	}

	s := &Service{
		providerTimeout: timeout,
		providers: []Provider{
			NewArXivProvider(withCommon(cfg.ArXiv)),
			NewCrossrefProvider(withCommon(cfg.Crossref)),
			NewDBLPProvider(withCommon(cfg.DBLP)),
			NewOpenAlexProvider(withCommon(cfg.OpenAlex)),
			NewSemanticScholarProvider(withCommon(cfg.SemanticScholar)),
			NewEuropePMCProvider(withCommon(cfg.EuropePMC)),
			NewPubMedProvider(withCommon(cfg.PubMed)),
			NewOpenReviewProvider(withCommon(cfg.OpenReview)),
			NewLacunaProvider(withCommon(cfg.Lacuna)),
			NewAlphaXivProvider(withCommon(cfg.AlphaXiv)),
		},
		defaultEnabled: EnabledMap(cfg),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

type providerEnabler interface {
	Enabled() bool
}

// providerTimeouter lets a provider override the service-wide per-provider
// timeout (slow MCP-backed sources need more than the HTTP default).
type providerTimeouter interface {
	Timeout() time.Duration
}

// Search fans out q concurrently across all configured providers, respecting
// per-provider timeouts, merges duplicates across sources, and marks results
// already present in the local library.
func (s *Service) Search(ctx context.Context, q Query) (Response, error) {
	return s.SearchSources(ctx, q, nil)
}

// SearchSources behaves like Search, optionally overriding per-source enabled
// state via enabledBySource while reusing persistent provider rate limiters.
func (s *Service) SearchSources(ctx context.Context, q Query, enabledBySource map[string]bool) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return Response{}, err
	}

	type providerOutput struct {
		status  ProviderStatus
		results []Result
	}

	outputs := make([]providerOutput, len(s.providers))
	var wg sync.WaitGroup

	enabledMap := s.defaultEnabled
	if enabledBySource != nil {
		enabledMap = enabledBySource
	}

	for i, p := range s.providers {
		if p == nil {
			continue
		}
		if !enabledMap[p.Name()] {
			outputs[i] = providerOutput{
				status: ProviderStatus{
					Source: p.Name(),
					Status: model.ProviderStatusDisabled,
				},
			}
			continue
		}

		wg.Add(1)
		go func(idx int, prov Provider) {
			defer wg.Done()

			start := time.Now()
			timeout := s.providerTimeout
			if pt, ok := prov.(providerTimeouter); ok && pt.Timeout() > 0 {
				timeout = pt.Timeout()
			}
			pCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			pCtx, rlSlot := withRateLimitSlot(pCtx)
			res, err := prov.Search(pCtx, nq)
			durMs := time.Since(start).Milliseconds()

			st := ProviderStatus{
				Source:     prov.Name(),
				Status:     model.ProviderStatusOK,
				Count:      len(res),
				DurationMs: durMs,
				RateLimit:  rlSlot.get(),
			}

			if err != nil {
				st.Count = 0
				var pe *ProviderError
				if errors.As(err, &pe) {
					if pe.Status != "" {
						st.Status = pe.Status
					} else {
						st.Status = model.ProviderStatusError
					}
					st.ErrorClass = pe.Class
					st.Error = pe.Error()
					if pe.RateLimit != nil {
						st.RateLimit = pe.RateLimit
					}
				} else if errors.Is(err, ErrSourceDisabled) {
					st.Status = model.ProviderStatusDisabled
					st.ErrorClass = model.ErrPermanent
					st.Error = err.Error()
				} else if errors.Is(err, ErrRateLimited) {
					st.Status = model.ProviderStatusRateLimited
					st.ErrorClass = model.ErrTransient
					st.Error = err.Error()
				} else {
					st.Status = model.ProviderStatusError
					st.ErrorClass = model.ErrTransient
					st.Error = sanitizeTransportError(err, nil, nil, querySummary(nq)).Error()
				}
				outputs[idx] = providerOutput{status: st}
				return
			}

			outputs[idx] = providerOutput{
				status:  st,
				results: res,
			}
		}(i, p)
	}
	wg.Wait()

	statuses := make([]ProviderStatus, 0, len(outputs))
	var allResults []Result
	for i, out := range outputs {
		if s.providers[i] == nil {
			continue
		}
		statuses = append(statuses, out.status)
		allResults = append(allResults, out.results...)
	}

	merged := DeduplicateAndMerge(allResults)
	ranked := RankResults(merged, nq)

	if s.matcher != nil {
		for i := range ranked {
			m, ok, matchErr := s.matcher.MatchPaper(ctx, LibraryMatchQuery{
				DOI:     ranked[i].DOI,
				ArXivID: ranked[i].ArXivID,
				Title:   ranked[i].Title,
				Year:    ranked[i].Year,
			})
			if matchErr == nil && ok {
				status := m.Status
				if status == "" {
					switch m.Reason {
					case "doi", "arxiv":
						status = LibraryMatchConfirmed
					case "title":
						status = LibraryMatchSuspected
					default:
						status = LibraryMatchConfirmed
					}
				}
				SetDiscoverLibraryMatch(&ranked[i], DiscoverLibraryMatch{
					Status:  status,
					PaperID: m.PaperID,
					Reason:  m.Reason,
				})
			}
		}
	}

	return Response{
		Query:     nq,
		Results:   ranked,
		Providers: statuses,
	}, nil
}

// ToPaper converts a DiscoverResult into a model.Paper suitable for passing to
// the caller's library creation and fetch_pdf pipeline.
func ToPaper(r Result) model.Paper {
	paperType := strings.TrimSpace(r.Type)
	switch paperType {
	case "article", "conference", "preprint", "book", "chapter", "thesis", "report", "other":
	default:
		if r.IsPreprint {
			paperType = "preprint"
		} else {
			paperType = "article"
		}
	}

	status := model.StatusOK
	if strings.TrimSpace(r.Title) == "" {
		status = model.StatusDraft
	}

	var yearPtr *int
	if r.Year != nil && *r.Year > 0 {
		y := *r.Year
		yearPtr = &y
	}

	var creators []model.Creator
	if len(r.Creators) > 0 {
		creators = make([]model.Creator, len(r.Creators))
		copy(creators, r.Creators)
		for i := range creators {
			if creators[i].Role == "" {
				creators[i].Role = "author"
			}
		}
	}

	var extra map[string]any
	if len(r.Extra) > 0 {
		extra = maps.Clone(r.Extra)
	} else {
		extra = make(map[string]any)
	}
	if pdfURL := validHTTPSPDF(r.OpenAccessPDFURL); pdfURL != "" {
		if ev, ok := model.ParseOpenAccessEvidence(r.Extra); ok && ev.URL == pdfURL {
			extra[model.ExtraKeyOpenAccessPDFURL] = pdfURL
			extra[model.ExtraKeyOpenAccessEvidence] = ev
		} else if normArXiv, _, ok := ident.NormalizeArXiv(r.ArXivID); ok && normArXiv != "" {
			arxivPDF := pdfURL
			if !ident.IsArXivHTTPSURL(arxivPDF) {
				arxivPDF = "https://arxiv.org/pdf/" + normArXiv
			}
			extra[model.ExtraKeyOpenAccessPDFURL] = arxivPDF
			extra[model.ExtraKeyOpenAccessEvidence] = model.OpenAccessEvidence{
				URL:       arxivPDF,
				Source:    model.DiscoverSourceArXiv,
				Criterion: model.OAEvidenceArXiv,
			}
		}
	} else if normArXiv, _, ok := ident.NormalizeArXiv(r.ArXivID); ok && normArXiv != "" {
		arxivPDF := "https://arxiv.org/pdf/" + normArXiv
		extra[model.ExtraKeyOpenAccessPDFURL] = arxivPDF
		extra[model.ExtraKeyOpenAccessEvidence] = model.OpenAccessEvidence{
			URL:       arxivPDF,
			Source:    model.DiscoverSourceArXiv,
			Criterion: model.OAEvidenceArXiv,
		}
	}
	if r.PMCID != "" {
		extra["pmcid"] = r.PMCID
	}
	if r.CitationCount != nil && *r.CitationCount > 0 {
		extra["citation_count"] = *r.CitationCount
	}
	if len(r.Sources) > 0 {
		sourcesCopy := make([]string, len(r.Sources))
		copy(sourcesCopy, r.Sources)
		extra["discover_sources"] = sourcesCopy
	}
	if len(extra) == 0 {
		extra = nil
	}

	var fieldSources map[string]string
	if len(r.FieldSources) > 0 {
		fieldSources = maps.Clone(r.FieldSources)
	}

	normDOI, _ := ident.NormalizeDOI(r.DOI)
	normArXiv, _, _ := ident.NormalizeArXiv(r.ArXivID)

	return model.Paper{
		Status:       status,
		Type:         paperType,
		Title:        strings.TrimSpace(r.Title),
		Abstract:     strings.TrimSpace(r.Abstract),
		Year:         yearPtr,
		Date:         strings.TrimSpace(r.Date),
		Venue:        strings.TrimSpace(r.Venue),
		VenueShort:   strings.TrimSpace(r.VenueShort),
		Volume:       strings.TrimSpace(r.Volume),
		Issue:        strings.TrimSpace(r.Issue),
		Pages:        strings.TrimSpace(r.Pages),
		Publisher:    strings.TrimSpace(r.Publisher),
		DOI:          normDOI,
		ArXivID:      normArXiv,
		PMID:         strings.TrimSpace(r.PMID),
		URL:          strings.TrimSpace(r.URL),
		Language:     strings.TrimSpace(r.Language),
		ReadStatus:   model.ReadUnread,
		Extra:        extra,
		FieldSources: fieldSources,
		Creators:     creators,
	}
}

// SliceLibraryMatcher implements two-tier LibraryMatcher over an in-memory slice
// of local papers:
//   - "confirmed": normalized DOI or normalized arXiv ID matches.
//   - "suspected": normalized title + year (±1 year) matches when at least one
//     side lacks a DOI (DOI conflicts never match).
type SliceLibraryMatcher struct {
	byDOI   map[string]string
	byArXiv map[string]string
	byTitle map[string][]titlePaperRef
}

type titlePaperRef struct {
	id    string
	year  *int
	doi   string
	arxiv string
}

// NewSliceLibraryMatcher indexes papers for fast in-memory matching.
func NewSliceLibraryMatcher(papers []model.Paper) *SliceLibraryMatcher {
	m := &SliceLibraryMatcher{
		byDOI:   make(map[string]string, len(papers)),
		byArXiv: make(map[string]string, len(papers)),
		byTitle: make(map[string][]titlePaperRef, len(papers)),
	}
	for _, p := range papers {
		if p.DeletedAt != nil || p.ID == "" {
			continue
		}
		normDOI, hasDOI := ident.NormalizeDOI(p.DOI)
		if hasDOI {
			if _, exists := m.byDOI[normDOI]; !exists {
				m.byDOI[normDOI] = p.ID
			}
		}
		normArXiv, _, hasArXiv := ident.NormalizeArXiv(p.ArXivID)
		if !hasArXiv && hasDOI && strings.HasPrefix(normDOI, "10.48550/arxiv.") {
			if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
				normArXiv = aid
				hasArXiv = true
			}
		}
		if hasArXiv {
			if _, exists := m.byArXiv[normArXiv]; !exists {
				m.byArXiv[normArXiv] = p.ID
			}
		}
		if nt := scrape.NormalizeTitle(p.Title); nt != "" {
			var yPtr *int
			if p.Year != nil && *p.Year > 0 {
				y := *p.Year
				yPtr = &y
			}
			m.byTitle[nt] = append(m.byTitle[nt], titlePaperRef{
				id:    p.ID,
				year:  yPtr,
				doi:   normDOI,
				arxiv: normArXiv,
			})
		}
	}
	return m
}

// MatchPaper checks whether q matches an indexed paper using two-tier rules:
// confirmed on DOI/arXiv ID match, suspected on title+year when at least one
// side lacks a DOI (never matching across conflicting DOIs or conflicting arXiv IDs).
func (m *SliceLibraryMatcher) MatchPaper(_ context.Context, q LibraryMatchQuery) (LibraryMatch, bool, error) {
	if m == nil {
		return LibraryMatch{}, false, nil
	}
	qDOI, hasQDOI := ident.NormalizeDOI(q.DOI)
	if hasQDOI {
		if id, exists := m.byDOI[qDOI]; exists {
			return LibraryMatch{PaperID: id, Reason: "doi", Status: LibraryMatchConfirmed}, true, nil
		}
	}
	qArXiv, _, hasQArXiv := ident.NormalizeArXiv(q.ArXivID)
	if !hasQArXiv && hasQDOI && strings.HasPrefix(qDOI, "10.48550/arxiv.") {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(qDOI, "10.48550/arxiv.")); ok {
			qArXiv = aid
			hasQArXiv = true
		}
	}
	if hasQArXiv {
		if id, exists := m.byArXiv[qArXiv]; exists {
			return LibraryMatch{PaperID: id, Reason: "arxiv", Status: LibraryMatchConfirmed}, true, nil
		}
	}
	if nt := scrape.NormalizeTitle(q.Title); nt != "" {
		for _, cand := range m.byTitle[nt] {
			if hasQDOI && cand.doi != "" && qDOI != cand.doi {
				continue
			}
			if hasQArXiv && cand.arxiv != "" && qArXiv != cand.arxiv {
				continue
			}
			if yearsMatchForLibrary(q.Year, cand.year, len(nt)) {
				return LibraryMatch{PaperID: cand.id, Reason: "title", Status: LibraryMatchSuspected}, true, nil
			}
		}
	}
	return LibraryMatch{}, false, nil
}

func yearsMatchForLibrary(a, b *int, normTitleLen int) bool {
	if a != nil && *a > 0 && b != nil && *b > 0 {
		diff := *a - *b
		if diff < 0 {
			diff = -diff
		}
		return diff <= 1
	}
	return normTitleLen >= 12
}

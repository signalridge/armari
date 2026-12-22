package scrape

import (
	"maps"
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

// Canonical field names stored in papers.field_sources.
const (
	FieldType       = "type"
	FieldTitle      = "title"
	FieldAbstract   = "abstract"
	FieldYear       = "year"
	FieldDate       = "date"
	FieldVenue      = "venue"
	FieldVenueShort = "venue_short"
	FieldVolume     = "volume"
	FieldIssue      = "issue"
	FieldPages      = "pages"
	FieldPublisher  = "publisher"
	FieldDOI        = "doi"
	FieldArXivID    = "arxiv_id"
	FieldPMID       = "pmid"
	FieldURL        = "url"
	FieldLanguage   = "language"
	FieldCreators   = "creators"
)

// MergeConfig configures source precedence when merging metadata patches.
type MergeConfig struct {
	// DefaultPriority lists source names from highest to lowest priority.
	DefaultPriority []string
	// FieldPriority optionally overrides DefaultPriority for specific fields.
	FieldPriority map[string][]string
}

// DefaultMergeConfig returns the spec.md §6.2 default priority:
// formal publication sources (Crossref, DBLP) outrank fallback aggregators
// (OpenAlex, Semantic Scholar) and preprints (arXiv).
func DefaultMergeConfig() MergeConfig {
	return MergeConfig{
		DefaultPriority: []string{
			SourceCrossref,
			SourceDBLP,
			SourceOpenAlex,
			SourceSemanticScholar,
			SourceArXiv,
			SourcePubMed,
		},
		FieldPriority: map[string][]string{
			FieldVenueShort: {
				SourceDBLP,
				SourceCrossref,
				SourceOpenAlex,
				SourceSemanticScholar,
				SourceArXiv,
			},
			FieldAbstract: {
				SourceArXiv,
				SourceSemanticScholar,
				SourceOpenAlex,
				SourceCrossref,
				SourceDBLP,
			},
			FieldArXivID: {
				SourceArXiv,
				SourceSemanticScholar,
				SourceOpenAlex,
				SourceDBLP,
				SourceCrossref,
			},
		},
	}
}

func (c MergeConfig) rank(field, source string, isPreprint bool) int {
	if source == SourceUser {
		return 1_000_000
	}
	if source == "" || source == SourceIdentify {
		return 0
	}
	order := c.DefaultPriority
	if fp, ok := c.FieldPriority[field]; ok && len(fp) > 0 {
		order = fp
	}
	if len(order) == 0 {
		order = DefaultMergeConfig().DefaultPriority
	}
	base := 0
	for i, name := range order {
		if name == source {
			base = len(order) - i + 1
			break
		}
	}
	if base == 0 {
		base = 1
	}
	// Formal publications always outrank preprint records (e.g., DBLP CoRR or
	// OpenAlex repository entries) for publication venue/year/type fields.
	if !isPreprint && provider.IsPublicationField(field) {
		base += 1000
	}
	return base
}

// MergePatches combines patches on top of existing (which may be nil for a new
// entry), respecting user-locked fields (field_sources[field] == "user"),
// source priority, formal-over-preprint updates, and preserving ArXivID.
func MergePatches(existing *model.Paper, patches []Patch, cfg MergeConfig) Patch {
	if len(cfg.DefaultPriority) == 0 {
		cfg = DefaultMergeConfig()
	}

	out := Patch{
		FieldSources: make(map[string]string),
		Extra:        make(map[string]any),
	}

	var locked map[string]bool
	var anchorFormalDOI, anchorArXiv, anchorPMID string
	if existing != nil {
		locked = make(map[string]bool, len(existing.FieldSources))
		for k, src := range existing.FieldSources {
			out.FieldSources[k] = src
			if src == SourceUser {
				locked[k] = true
			}
		}
		anchorFormalDOI, anchorArXiv, anchorPMID = paperIdentifiers(existing)
		if existing.Extra != nil {
			maps.Copy(out.Extra, existing.Extra)
		}
		// Seed baseline values from existing so ranks compare properly against
		// previously fetched sources.
		out.Type = existing.Type
		out.Title = existing.Title
		out.Abstract = existing.Abstract
		out.Year = copyIntPtr(existing.Year)
		out.Date = existing.Date
		out.Venue = existing.Venue
		out.VenueShort = existing.VenueShort
		out.Volume = existing.Volume
		out.Issue = existing.Issue
		out.Pages = existing.Pages
		out.Publisher = existing.Publisher
		out.DOI = existing.DOI
		out.ArXivID = existing.ArXivID
		out.PMID = existing.PMID
		out.URL = existing.URL
		out.Language = existing.Language
		out.Creators = copyCreators(existing.Creators)
	}

	// Preprint status of each current value. Values seeded from existing count as
	// preprint when the stored record still describes a preprint, whichever source
	// supplied them (arXiv, DBLP CoRR, an OpenAlex or Semantic Scholar repository
	// entry); values set by a patch take that patch's status.
	existingIsPreprint := existing != nil && (existing.Type == "preprint" ||
		ident.IsPreprintVenue(existing.Venue) ||
		(existing.Venue == "" && ident.IsPreprintVenue(existing.VenueShort)))
	fieldIsPreprint := make(map[string]bool)

	// Helper deciding if incoming value from p should replace current field.
	shouldReplace := func(field, curSource, newSource string, curEmpty, newEmpty, newPreprint bool) bool {
		if newEmpty || locked[field] {
			return false
		}
		if curEmpty {
			return true
		}
		curPreprint, patched := fieldIsPreprint[field]
		if !patched {
			curPreprint = existingIsPreprint
		}
		if curSource == SourceArXiv {
			curPreprint = true
		}
		newRank := cfg.rank(field, newSource, newPreprint)
		curRank := cfg.rank(field, curSource, curPreprint)
		return newRank > curRank
	}
	setSource := func(field, src string, isPreprint bool) {
		out.FieldSources[field] = src
		fieldIsPreprint[field] = isPreprint
	}

	for _, p := range patches {
		src := p.Source
		if src == "" {
			continue
		}
		pFormalDOI, pArXiv, pPMID := patchIdentifiers(p)
		if (anchorFormalDOI != "" && pFormalDOI != "" && pFormalDOI != anchorFormalDOI) ||
			(anchorArXiv != "" && pArXiv != "" && pArXiv != anchorArXiv) ||
			(anchorPMID != "" && pPMID != "" && pPMID != anchorPMID) {
			continue
		}
		if anchorFormalDOI == "" && pFormalDOI != "" {
			anchorFormalDOI = pFormalDOI
		}
		if anchorArXiv == "" && pArXiv != "" {
			anchorArXiv = pArXiv
		}
		if anchorPMID == "" && pPMID != "" {
			anchorPMID = pPMID
		}
		isPre := p.IsPreprint || p.Type == "preprint" || src == SourceArXiv

		if shouldReplace(FieldType, out.FieldSources[FieldType], src, out.Type == "", p.Type == "", isPre) {
			out.Type = p.Type
			setSource(FieldType, src, isPre)
		}
		if shouldReplace(FieldTitle, out.FieldSources[FieldTitle], src, out.Title == "", p.Title == "", isPre) {
			out.Title = strings.TrimSpace(p.Title)
			setSource(FieldTitle, src, isPre)
		}
		if shouldReplace(FieldAbstract, out.FieldSources[FieldAbstract], src, out.Abstract == "", p.Abstract == "", isPre) {
			out.Abstract = strings.TrimSpace(p.Abstract)
			setSource(FieldAbstract, src, isPre)
		}
		if shouldReplace(FieldYear, out.FieldSources[FieldYear], src, out.Year == nil, p.Year == nil || *p.Year <= 0, isPre) {
			out.Year = copyIntPtr(p.Year)
			setSource(FieldYear, src, isPre)
		}
		if shouldReplace(FieldDate, out.FieldSources[FieldDate], src, out.Date == "", p.Date == "", isPre) {
			out.Date = strings.TrimSpace(p.Date)
			setSource(FieldDate, src, isPre)
		}
		if shouldReplace(FieldVenue, out.FieldSources[FieldVenue], src, out.Venue == "", p.Venue == "", isPre) {
			prevVenueSource := out.FieldSources[FieldVenue]
			out.Venue = strings.TrimSpace(p.Venue)
			setSource(FieldVenue, src, isPre)
			// Clear stale preprint venue_short ("arXiv") when upgrading to a formal publication
			// that doesn't carry a short venue name.
			if !isPre && (prevVenueSource == SourceArXiv || ident.IsPreprintVenue(out.VenueShort)) && p.VenueShort == "" && !locked[FieldVenueShort] {
				out.VenueShort = ""
				delete(out.FieldSources, FieldVenueShort)
			}
		}
		if shouldReplace(FieldVenueShort, out.FieldSources[FieldVenueShort], src, out.VenueShort == "", p.VenueShort == "", isPre) {
			out.VenueShort = strings.TrimSpace(p.VenueShort)
			setSource(FieldVenueShort, src, isPre)
		}
		if shouldReplace(FieldVolume, out.FieldSources[FieldVolume], src, out.Volume == "", p.Volume == "", isPre) {
			out.Volume = strings.TrimSpace(p.Volume)
			setSource(FieldVolume, src, isPre)
		}
		if shouldReplace(FieldIssue, out.FieldSources[FieldIssue], src, out.Issue == "", p.Issue == "", isPre) {
			out.Issue = strings.TrimSpace(p.Issue)
			setSource(FieldIssue, src, isPre)
		}
		if shouldReplace(FieldPages, out.FieldSources[FieldPages], src, out.Pages == "", p.Pages == "", isPre) {
			out.Pages = strings.TrimSpace(p.Pages)
			setSource(FieldPages, src, isPre)
		}
		if shouldReplace(FieldPublisher, out.FieldSources[FieldPublisher], src, out.Publisher == "", p.Publisher == "", isPre) {
			out.Publisher = strings.TrimSpace(p.Publisher)
			setSource(FieldPublisher, src, isPre)
		}
		if pDOI, ok := ident.NormalizeDOI(p.DOI); ok {
			if shouldReplace(FieldDOI, out.FieldSources[FieldDOI], src, out.DOI == "", false, isPre) {
				out.DOI = pDOI
				setSource(FieldDOI, src, isPre)
			}
		}
		// ArXivID is always preserved when discovered (never cleared by formal updates).
		if pArXiv, _, ok := ident.NormalizeArXiv(p.ArXivID); ok {
			if shouldReplace(FieldArXivID, out.FieldSources[FieldArXivID], src, out.ArXivID == "", false, isPre) {
				out.ArXivID = pArXiv
				setSource(FieldArXivID, src, isPre)
			}
		}
		if shouldReplace(FieldPMID, out.FieldSources[FieldPMID], src, out.PMID == "", p.PMID == "", isPre) {
			out.PMID = strings.TrimSpace(p.PMID)
			setSource(FieldPMID, src, isPre)
		}
		if shouldReplace(FieldURL, out.FieldSources[FieldURL], src, out.URL == "", p.URL == "", isPre) {
			out.URL = strings.TrimSpace(p.URL)
			setSource(FieldURL, src, isPre)
		}
		if shouldReplace(FieldLanguage, out.FieldSources[FieldLanguage], src, out.Language == "", p.Language == "", isPre) {
			out.Language = strings.TrimSpace(p.Language)
			setSource(FieldLanguage, src, isPre)
		}
		if shouldReplace(FieldCreators, out.FieldSources[FieldCreators], src, len(out.Creators) == 0, len(p.Creators) == 0, isPre) {
			// Aggregators such as OpenAlex truncate very large author lists (e.g. 100 authors).
			// Never replace a larger complete creator list with a truncated aggregator list.
			if !((src == SourceOpenAlex || src == SourceSemanticScholar) && len(out.Creators) > len(p.Creators)) {
				out.Creators = copyCreators(p.Creators)
				setSource(FieldCreators, src, isPre)
			}
		}

		if out.OpenAccessPDFURL == "" && p.OpenAccessPDFURL != "" {
			if p.OpenAccessEvidence != nil && p.OpenAccessEvidence.URL == p.OpenAccessPDFURL {
				out.OpenAccessPDFURL = p.OpenAccessPDFURL
				evCopy := *p.OpenAccessEvidence
				out.OpenAccessEvidence = &evCopy
			} else if ev, ok := model.ParseOpenAccessEvidence(p.Extra); ok && ev.URL == p.OpenAccessPDFURL {
				out.OpenAccessPDFURL = p.OpenAccessPDFURL
				out.OpenAccessEvidence = &ev
			} else if p.ArXivID != "" && ident.IsArXivHTTPSURL(p.OpenAccessPDFURL) {
				setPatchOA(&out, p.OpenAccessPDFURL, SourceArXiv, model.OAEvidenceArXiv)
			}
		}
		for k, v := range p.Extra {
			if k == model.ExtraKeyOpenAccessPDFURL || k == model.ExtraKeyOpenAccessEvidence {
				continue
			}
			if _, exists := out.Extra[k]; !exists {
				out.Extra[k] = v
			}
		}
	}

	if out.OpenAccessPDFURL != "" && out.OpenAccessEvidence != nil {
		out.Extra[model.ExtraKeyOpenAccessPDFURL] = out.OpenAccessPDFURL
		out.Extra[model.ExtraKeyOpenAccessEvidence] = *out.OpenAccessEvidence
	} else if out.OpenAccessPDFURL == "" && out.ArXivID != "" && out.FieldSources[FieldArXivID] != SourceIdentify {
		setPatchOA(&out, "https://arxiv.org/pdf/"+out.ArXivID, SourceArXiv, model.OAEvidenceArXiv)
	}

	if len(out.Extra) == 0 {
		out.Extra = nil
	}
	return out
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyCreators(in []model.Creator) []model.Creator {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.Creator, len(in))
	copy(out, in)
	return out
}

func normalizeFormalDOI(raw string) (string, bool) {
	norm, ok := ident.NormalizeDOI(raw)
	if !ok || ident.IsArXivDOI(norm) {
		return "", false
	}
	return norm, true
}

func patchIdentifiers(p Patch) (formalDOI, arxivID, pmid string) {
	return normalizeIdentifiers(p.DOI, p.ArXivID, p.PMID)
}

func paperIdentifiers(p *model.Paper) (formalDOI, arxivID, pmid string) {
	if p == nil {
		return "", "", ""
	}
	return normalizeIdentifiers(p.DOI, p.ArXivID, p.PMID)
}

func normalizeIdentifiers(rawDOI, rawArXiv, rawPMID string) (formalDOI, arxivID, pmid string) {
	if normDOI, ok := ident.NormalizeDOI(rawDOI); ok {
		if ident.IsArXivDOI(normDOI) {
			if aid, _, ok2 := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok2 {
				arxivID = aid
			}
		} else {
			formalDOI = normDOI
		}
	}
	if aid, _, ok := ident.NormalizeArXiv(rawArXiv); ok {
		arxivID = aid
	}
	pmid = strings.TrimSpace(rawPMID)
	return formalDOI, arxivID, pmid
}

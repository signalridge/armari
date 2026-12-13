package discover

import (
	"maps"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/domain/scrape"
)

const (
	fieldType       = "type"
	fieldTitle      = "title"
	fieldAbstract   = "abstract"
	fieldYear       = "year"
	fieldDate       = "date"
	fieldVenue      = "venue"
	fieldVenueShort = "venue_short"
	fieldVolume     = "volume"
	fieldIssue      = "issue"
	fieldPages      = "pages"
	fieldPublisher  = "publisher"
	fieldDOI        = "doi"
	fieldArXivID    = "arxiv_id"
	fieldPMID       = "pmid"
	fieldPMCID      = "pmcid"
	fieldURL        = "url"
	fieldLanguage   = "language"
	fieldCreators   = "creators"
	fieldOAPDF      = model.ExtraKeyOpenAccessPDFURL
)

var (
	defaultPriority = []string{
		model.DiscoverSourceCrossref,
		model.DiscoverSourceDBLP,
		model.DiscoverSourcePubMed,
		model.DiscoverSourceEuropePMC,
		model.DiscoverSourceOpenReview,
		model.DiscoverSourceOpenAlex,
		model.DiscoverSourceSemanticScholar,
		model.DiscoverSourceArXiv,
		model.DiscoverSourceLacuna,
		model.DiscoverSourceAlphaXiv,
	}
	venueShortPriority = []string{
		model.DiscoverSourceDBLP,
		model.DiscoverSourcePubMed,
		model.DiscoverSourceEuropePMC,
		model.DiscoverSourceCrossref,
		model.DiscoverSourceOpenReview,
		model.DiscoverSourceOpenAlex,
		model.DiscoverSourceSemanticScholar,
		model.DiscoverSourceArXiv,
		model.DiscoverSourceLacuna,
		model.DiscoverSourceAlphaXiv,
	}
	abstractPriority = []string{
		model.DiscoverSourceArXiv,
		model.DiscoverSourceSemanticScholar,
		model.DiscoverSourceOpenAlex,
		model.DiscoverSourceEuropePMC,
		model.DiscoverSourcePubMed,
		model.DiscoverSourceOpenReview,
		model.DiscoverSourceCrossref,
		model.DiscoverSourceDBLP,
		model.DiscoverSourceLacuna,
	}
	arxivIDPriority = []string{
		model.DiscoverSourceArXiv,
		model.DiscoverSourceSemanticScholar,
		model.DiscoverSourceOpenAlex,
		model.DiscoverSourceDBLP,
		model.DiscoverSourceCrossref,
		model.DiscoverSourceEuropePMC,
		model.DiscoverSourcePubMed,
		model.DiscoverSourceOpenReview,
		model.DiscoverSourceLacuna,
		model.DiscoverSourceAlphaXiv,
	}
	oaPDFPriority = []string{
		model.DiscoverSourceArXiv,
		model.DiscoverSourceOpenReview,
		model.DiscoverSourceEuropePMC,
		model.DiscoverSourceOpenAlex,
		model.DiscoverSourceSemanticScholar,
		model.DiscoverSourceCrossref,
		model.DiscoverSourceDBLP,
		model.DiscoverSourcePubMed,
		model.DiscoverSourceLacuna,
		model.DiscoverSourceAlphaXiv,
	}
)

type dedupeCluster struct {
	items []Result
	dois  map[string]struct{}
	arxiv map[string]struct{}
	title string
	years []*int
}

// DeduplicateAndMerge groups results representing the same paper (by DOI,
// arXiv ID, or normalized title + year) and merges their fields according to
// source priority while preserving provenance.
func DeduplicateAndMerge(results []Result) []Result {
	if len(results) == 0 {
		return nil
	}

	var clusters []*dedupeCluster
	doiIndex := make(map[string]int)
	arxivIndex := make(map[string]int)
	titleIndex := make(map[string][]int)

	for _, r := range results {
		normDOI, hasDOI := ident.NormalizeDOI(r.DOI)
		normArXiv, _, hasArXiv := ident.NormalizeArXiv(r.ArXivID)
		if !hasArXiv && hasDOI && strings.HasPrefix(normDOI, "10.48550/arxiv.") {
			if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
				normArXiv = aid
				hasArXiv = true
			}
		}
		normTitle := scrape.NormalizeTitle(r.Title)

		targetIdx := -1
		if hasDOI {
			if idx, ok := doiIndex[normDOI]; ok {
				targetIdx = idx
			}
		}
		if targetIdx < 0 && hasArXiv {
			if idx, ok := arxivIndex[normArXiv]; ok {
				targetIdx = idx
			}
		}
		if targetIdx < 0 && normTitle != "" {
			for _, idx := range titleIndex[normTitle] {
				if clusterMatchesTitleYear(clusters[idx], r.Year, normDOI, hasDOI) {
					targetIdx = idx
					break
				}
			}
		}

		if targetIdx < 0 {
			c := &dedupeCluster{
				items: []Result{r},
				dois:  make(map[string]struct{}),
				arxiv: make(map[string]struct{}),
				title: normTitle,
			}
			if r.Year != nil && *r.Year > 0 {
				y := *r.Year
				c.years = append(c.years, &y)
			}
			if hasDOI {
				c.dois[normDOI] = struct{}{}
			}
			if hasArXiv {
				c.arxiv[normArXiv] = struct{}{}
			}
			targetIdx = len(clusters)
			clusters = append(clusters, c)
		} else {
			c := clusters[targetIdx]
			c.items = append(c.items, r)
			if r.Year != nil && *r.Year > 0 {
				y := *r.Year
				c.years = append(c.years, &y)
			}
			if hasDOI {
				c.dois[normDOI] = struct{}{}
			}
			if hasArXiv {
				c.arxiv[normArXiv] = struct{}{}
			}
		}

		if hasDOI {
			doiIndex[normDOI] = targetIdx
		}
		if hasArXiv {
			arxivIndex[normArXiv] = targetIdx
		}
		if normTitle != "" {
			titleIndex[normTitle] = appendUniqueInt(titleIndex[normTitle], targetIdx)
		}
	}

	merged := make([]Result, 0, len(clusters))
	for _, c := range clusters {
		merged = append(merged, mergeCluster(c.items))
	}
	return merged
}

func clusterMatchesTitleYear(c *dedupeCluster, year *int, normDOI string, hasDOI bool) bool {
	// Never merge two records by title+year if they carry distinct non-arXiv DOIs.
	if hasDOI && !ident.IsArXivDOI(normDOI) && len(c.dois) > 0 {
		if _, same := c.dois[normDOI]; !same {
			hasNonArXivDOI := false
			for existingDOI := range c.dois {
				if !ident.IsArXivDOI(existingDOI) {
					hasNonArXivDOI = true
					break
				}
			}
			if hasNonArXivDOI {
				return false
			}
		}
	}

	if year != nil && *year > 0 && len(c.years) > 0 {
		for _, cy := range c.years {
			diff := *year - *cy
			if diff < 0 {
				diff = -diff
			}
			if diff <= 1 {
				return true
			}
		}
		return false
	}

	// If one side has no year, require a non-trivial normalized title (>= 12 chars)
	// so generic short titles do not collide falsely.
	return len(c.title) >= 12
}

func appendUniqueInt(slice []int, v int) []int {
	for _, existing := range slice {
		if existing == v {
			return slice
		}
	}
	return append(slice, v)
}

func mergeCluster(items []Result) Result {
	out := Result{
		FieldSources: make(map[string]string),
		SourceURLs:   make(map[string]string),
		Extra:        make(map[string]any),
	}

	seenSources := make(map[string]struct{})
	var oaPDFSource string
	var oaEvidence *model.OpenAccessEvidence
	var isCurrentPreprint bool

	shouldReplace := func(field, curSource, newSource string, curEmpty, newEmpty, newPreprint bool) bool {
		if newEmpty {
			return false
		}
		if curEmpty {
			return true
		}
		newRank := sourceFieldRank(field, newSource, newPreprint)
		curRank := sourceFieldRank(field, curSource, isCurrentPreprint && curSource == out.FieldSources[field])
		if field != fieldType {
			curPre := curSource == model.DiscoverSourceArXiv || (isCurrentPreprint && provider.IsPublicationField(field))
			curRank = sourceFieldRank(field, curSource, curPre)
		}
		return newRank > curRank
	}

	for _, it := range items {
		src := firstSource(it.Sources)
		for _, s := range it.Sources {
			if s == "" {
				continue
			}
			if _, ok := seenSources[s]; !ok {
				seenSources[s] = struct{}{}
				out.Sources = append(out.Sources, s)
			}
		}
		for s, u := range it.SourceURLs {
			if s != "" && u != "" {
				if _, exists := out.SourceURLs[s]; !exists {
					out.SourceURLs[s] = u
				}
			}
		}
		if it.CitationCount != nil {
			if out.CitationCount == nil || *it.CitationCount > *out.CitationCount {
				c := *it.CitationCount
				out.CitationCount = &c
			}
		}

		isPre := it.IsPreprint || it.Type == "preprint" || src == model.DiscoverSourceArXiv

		if shouldReplace(fieldType, out.FieldSources[fieldType], src, out.Type == "", it.Type == "", isPre) {
			out.Type = it.Type
			out.FieldSources[fieldType] = src
			isCurrentPreprint = isPre
		}
		if shouldReplace(fieldTitle, out.FieldSources[fieldTitle], src, out.Title == "", it.Title == "", isPre) {
			out.Title = strings.TrimSpace(it.Title)
			out.FieldSources[fieldTitle] = src
		}
		if shouldReplace(fieldAbstract, out.FieldSources[fieldAbstract], src, out.Abstract == "", it.Abstract == "", isPre) {
			out.Abstract = strings.TrimSpace(it.Abstract)
			out.FieldSources[fieldAbstract] = src
		}
		if shouldReplace(fieldYear, out.FieldSources[fieldYear], src, out.Year == nil, it.Year == nil || *it.Year <= 0, isPre) {
			y := *it.Year
			out.Year = &y
			out.FieldSources[fieldYear] = src
		}
		if shouldReplace(fieldDate, out.FieldSources[fieldDate], src, out.Date == "", it.Date == "", isPre) {
			out.Date = strings.TrimSpace(it.Date)
			out.FieldSources[fieldDate] = src
		}
		if shouldReplace(fieldVenue, out.FieldSources[fieldVenue], src, out.Venue == "", it.Venue == "", isPre) {
			prevVenueSrc := out.FieldSources[fieldVenue]
			out.Venue = strings.TrimSpace(it.Venue)
			out.FieldSources[fieldVenue] = src
			if !isPre && (prevVenueSrc == model.DiscoverSourceArXiv || strings.EqualFold(out.VenueShort, "arXiv")) && it.VenueShort == "" {
				out.VenueShort = ""
				delete(out.FieldSources, fieldVenueShort)
			}
		}
		if shouldReplace(fieldVenueShort, out.FieldSources[fieldVenueShort], src, out.VenueShort == "", it.VenueShort == "", isPre) {
			out.VenueShort = strings.TrimSpace(it.VenueShort)
			out.FieldSources[fieldVenueShort] = src
		}
		if shouldReplace(fieldVolume, out.FieldSources[fieldVolume], src, out.Volume == "", it.Volume == "", isPre) {
			out.Volume = strings.TrimSpace(it.Volume)
			out.FieldSources[fieldVolume] = src
		}
		if shouldReplace(fieldIssue, out.FieldSources[fieldIssue], src, out.Issue == "", it.Issue == "", isPre) {
			out.Issue = strings.TrimSpace(it.Issue)
			out.FieldSources[fieldIssue] = src
		}
		if shouldReplace(fieldPages, out.FieldSources[fieldPages], src, out.Pages == "", it.Pages == "", isPre) {
			out.Pages = strings.TrimSpace(it.Pages)
			out.FieldSources[fieldPages] = src
		}
		if shouldReplace(fieldPublisher, out.FieldSources[fieldPublisher], src, out.Publisher == "", it.Publisher == "", isPre) {
			out.Publisher = strings.TrimSpace(it.Publisher)
			out.FieldSources[fieldPublisher] = src
		}
		if pDOI, ok := ident.NormalizeDOI(it.DOI); ok {
			if shouldReplace(fieldDOI, out.FieldSources[fieldDOI], src, out.DOI == "", false, isPre) {
				out.DOI = pDOI
				out.FieldSources[fieldDOI] = src
			}
		}
		if pArXiv, _, ok := ident.NormalizeArXiv(it.ArXivID); ok {
			if shouldReplace(fieldArXivID, out.FieldSources[fieldArXivID], src, out.ArXivID == "", false, isPre) {
				out.ArXivID = pArXiv
				out.FieldSources[fieldArXivID] = src
			}
		}
		if shouldReplace(fieldPMID, out.FieldSources[fieldPMID], src, out.PMID == "", it.PMID == "", isPre) {
			out.PMID = strings.TrimSpace(it.PMID)
			out.FieldSources[fieldPMID] = src
		}
		if shouldReplace(fieldPMCID, out.FieldSources[fieldPMCID], src, out.PMCID == "", it.PMCID == "", isPre) {
			out.PMCID = strings.TrimSpace(it.PMCID)
			out.FieldSources[fieldPMCID] = src
		}
		if shouldReplace(fieldURL, out.FieldSources[fieldURL], src, out.URL == "", it.URL == "", isPre) {
			out.URL = strings.TrimSpace(it.URL)
			out.FieldSources[fieldURL] = src
		}
		if shouldReplace(fieldLanguage, out.FieldSources[fieldLanguage], src, out.Language == "", it.Language == "", isPre) {
			out.Language = strings.TrimSpace(it.Language)
			out.FieldSources[fieldLanguage] = src
		}
		if shouldReplace(fieldCreators, out.FieldSources[fieldCreators], src, len(out.Creators) == 0, len(it.Creators) == 0, isPre) {
			if !((src == model.DiscoverSourceOpenAlex || src == model.DiscoverSourceSemanticScholar) && len(out.Creators) > len(it.Creators)) {
				out.Creators = make([]model.Creator, len(it.Creators))
				copy(out.Creators, it.Creators)
				out.FieldSources[fieldCreators] = src
			}
		}

		if pdfURL := validHTTPSPDF(it.OpenAccessPDFURL); pdfURL != "" {
			ev, hasEv := model.ParseOpenAccessEvidence(it.Extra)
			if !hasEv && it.ArXivID != "" {
				if aid, _, ok := ident.NormalizeArXiv(it.ArXivID); ok && aid != "" {
					ev = model.OpenAccessEvidence{
						URL:       pdfURL,
						Source:    model.DiscoverSourceArXiv,
						Criterion: model.OAEvidenceArXiv,
					}
					hasEv = true
				}
			}
			if hasEv && (out.OpenAccessPDFURL == "" || sourceFieldRank(fieldOAPDF, src, false) > sourceFieldRank(fieldOAPDF, oaPDFSource, false)) {
				out.OpenAccessPDFURL = pdfURL
				oaPDFSource = src
				evCopy := ev
				oaEvidence = &evCopy
			}
		}
		if it.Extra != nil {
			for k, v := range it.Extra {
				if k == model.ExtraKeyOpenAccessEvidence {
					continue
				}
				if _, exists := out.Extra[k]; !exists {
					out.Extra[k] = v
				}
			}
		}
	}

	if out.OpenAccessPDFURL == "" && out.ArXivID != "" {
		setDiscoverOA(&out, "https://arxiv.org/pdf/"+out.ArXivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	} else if out.OpenAccessPDFURL != "" && oaEvidence != nil {
		out.Extra[model.ExtraKeyOpenAccessEvidence] = *oaEvidence
	}
	out.CanDownloadPDF = out.OpenAccessPDFURL != ""
	out.IsPreprint = out.Type == "preprint"

	if len(out.SourceURLs) == 0 {
		out.SourceURLs = nil
	}
	if len(out.FieldSources) == 0 {
		out.FieldSources = nil
	}
	if len(out.Extra) == 0 {
		out.Extra = nil
	} else {
		out.Extra = maps.Clone(out.Extra)
	}
	return out
}

func setDiscoverOA(r *Result, rawURL, source, criterion string) {
	if r == nil || strings.TrimSpace(criterion) == "" {
		return
	}
	pdfURL := validHTTPSPDF(rawURL)
	if pdfURL == "" {
		return
	}
	r.OpenAccessPDFURL = pdfURL
	r.CanDownloadPDF = true
	if r.Extra == nil {
		r.Extra = make(map[string]any)
	}
	r.Extra[model.ExtraKeyOpenAccessEvidence] = model.OpenAccessEvidence{
		URL:       pdfURL,
		Source:    source,
		Criterion: criterion,
	}
}

func firstSource(sources []string) string {
	if len(sources) == 0 {
		return ""
	}
	return sources[0]
}

func sourceFieldRank(field, source string, isPreprint bool) int {
	if source == "" {
		return -1
	}
	order := defaultPriority
	switch field {
	case fieldVenueShort:
		order = venueShortPriority
	case fieldAbstract:
		order = abstractPriority
	case fieldArXivID:
		order = arxivIDPriority
	case fieldOAPDF:
		order = oaPDFPriority
	}
	base := 1
	for i, name := range order {
		if name == source {
			base = len(order) - i + 1
			break
		}
	}
	if !isPreprint && provider.IsPublicationField(field) {
		base += 1000
	}
	return base
}

// RankResults orders deduplicated results by relevance to q (title/keyword
// match, identifier exact match, author match, and multi-source consensus).
func RankResults(results []Result, q Query) []Result {
	if len(results) <= 1 {
		return results
	}

	normDOI, isDOIQuery := ident.NormalizeDOI(q.Keywords)
	normArXiv, _, isArXivQuery := ident.NormalizeArXiv(q.Keywords)
	kwTokens := strings.Fields(scrape.NormalizeTitle(q.Keywords))

	type scored struct {
		idx   int
		score float64
		item  Result
	}
	items := make([]scored, len(results))
	for i, r := range results {
		var s float64
		if isDOIQuery && r.DOI == normDOI {
			s += 10.0
		}
		if isArXivQuery && r.ArXivID == normArXiv {
			s += 10.0
		}
		if q.Keywords != "" {
			s += 3.0 * scrape.TitleSimilarity(q.Keywords, r.Title)
			if len(kwTokens) > 0 {
				normTitle := " " + scrape.NormalizeTitle(r.Title) + " "
				normAbs := " " + scrape.NormalizeTitle(r.Abstract) + " "
				hits := 0
				for _, tok := range kwTokens {
					if strings.Contains(normTitle, " "+tok+" ") {
						hits += 2
					} else if strings.Contains(normAbs, " "+tok+" ") {
						hits++
					}
				}
				s += float64(hits) / float64(2*len(kwTokens))
			}
		}
		if q.Author != "" && matchesAuthorFilter(r.Creators, q.Author) {
			s += 1.5
		}
		// Small consensus & completeness tie-breaker.
		s += 0.15 * float64(len(r.Sources))
		if r.CanDownloadPDF {
			s += 0.05
		}
		items[i] = scored{idx: i, score: s, item: r}
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].idx < items[j].idx
	})

	out := make([]Result, len(items))
	for i, it := range items {
		out[i] = it.item
	}
	return out
}

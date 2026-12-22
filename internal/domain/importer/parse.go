package importer

import (
	"bufio"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider/pubmed"
)

var (
	bibTeXHeaderRe  = regexp.MustCompile(`(?m)^\s*@[a-zA-Z]+\s*[{(]`)
	risHeaderRe     = regexp.MustCompile(`(?m)^\s*TY\s{1,2}-\s+\S+`)
	endNoteHeaderRe = regexp.MustCompile(`(?m)^\s*%0[ \t]+\S+`)
	httpURLTokenRe  = regexp.MustCompile(`https?://[^\s<>"'\)\]]+`)
)

// ParsedIdentifier holds normalized DOI, arXiv and PubMed components extracted from a user
// identifier or URL input.
type ParsedIdentifier struct {
	Raw          string
	DOI          string
	ArXivID      string
	ArXivVersion string
	PMID         string
}

// DedupeKeyPart returns a stable canonical suffix for queue dedupe_key generation.
func (p ParsedIdentifier) DedupeKeyPart() string {
	if p.DOI != "" && p.ArXivID != "" {
		return "doi:" + p.DOI + "|arxiv:" + p.ArXivID
	}
	if p.DOI != "" {
		return "doi:" + p.DOI
	}
	if p.ArXivID == "" && p.PMID != "" {
		return "pmid:" + p.PMID
	}
	return "arxiv:" + p.ArXivID
}

// ParseIdentifier parses a DOI, arXiv ID, PMID ("PMID: 123" or a PubMed URL), or landing URL into normalized identifiers.
func ParseIdentifier(raw string) (ParsedIdentifier, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ParsedIdentifier{}, ErrInvalidIdentifier
	}
	if pmid, ok := pubmed.ExtractExplicitPMID(s); ok {
		return ParsedIdentifier{Raw: s, PMID: pmid}, nil
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		if urlIDs := ident.ExtractURLIdentifiers(s); urlIDs.DOI != "" || urlIDs.ArXivID != "" {
			return ParsedIdentifier{
				Raw:          s,
				DOI:          urlIDs.DOI,
				ArXivID:      urlIDs.ArXivID,
				ArXivVersion: urlIDs.ArXivVersion,
			}, nil
		}
	}
	if doi, ok := ident.NormalizeDOI(s); ok {
		out := ParsedIdentifier{Raw: s, DOI: doi}
		if strings.HasPrefix(doi, "10.48550/arxiv.") {
			if arxivID, ver, aok := ident.NormalizeArXiv(strings.TrimPrefix(doi, "10.48550/arxiv.")); aok {
				out.ArXivID = arxivID
				out.ArXivVersion = ver
			}
		}
		return out, nil
	}
	if arxivID, ver, ok := ident.NormalizeArXiv(s); ok {
		return ParsedIdentifier{
			Raw:          s,
			ArXivID:      arxivID,
			ArXivVersion: ver,
		}, nil
	}
	return ParsedIdentifier{}, fmt.Errorf("%w: %q", ErrInvalidIdentifier, s)
}

// ParsedBibItem describes one parsed bibliography entry ready for persistence.
type ParsedBibItem struct {
	Source       string
	Paper        model.Paper
	Complete     bool
	PreferredKey string
	// Files lists PDF paths named by the entry, relative to the bibliography file
	// or absolute, exactly as the exporting tool wrote them.
	Files []string
}

// ParsedBibBatch contains the detected format, valid entries, and parse errors.
type ParsedBibBatch struct {
	Format  BibFormat
	Entries []ParsedBibItem
	Errors  []cite.ImportError
}

// IsBibliographyPath reports whether path has a recognized bibliography file extension
// (.bib, .bibtex, .ris, .enw, .csl.json, .json, .csl).
func IsBibliographyPath(path string) bool {
	if detectBibFormatFromExt(path) != BibFormatAuto {
		return true
	}
	return strings.EqualFold(filepath.Ext(path), ".enw")
}

// ParseBibliography parses BibTeX, RIS, EndNote tagged, or CSL-JSON content using format or
// automatic detection from filename and content.
func ParseBibliography(format BibFormat, filename, content string, opts ImportOptions) (ParsedBibBatch, error) {
	resolvedFormat := format
	if resolvedFormat == BibFormatAuto && filename != "" {
		resolvedFormat = detectBibFormatFromExt(filename)
	}
	if resolvedFormat == BibFormatAuto {
		resolvedFormat = detectBibFormatFromContent(content)
	}
	if resolvedFormat == BibFormatAuto {
		if filename != "" {
			return ParsedBibBatch{}, fmt.Errorf("%w: could not detect bibliography format for %s", ErrUnsupportedFormat, filepath.Base(filename))
		}
		return ParsedBibBatch{}, ErrUnsupportedFormat
	}

	var parsed cite.ImportResult
	switch resolvedFormat {
	case BibFormatBibTeX:
		parsed = cite.ParseBibTeXString(content)
	case BibFormatRIS:
		parsed = cite.ParseRISString(content)
	case BibFormatEndNote:
		parsed = cite.ParseReferString(content)
	case BibFormatCSLJSON:
		parsed = cite.ParseCSLJSONString(content)
		if len(parsed.Errors) == 0 && len(parsed.Entries) > 0 && !hasMeaningfulCSLEntry(parsed.Entries) {
			return ParsedBibBatch{}, fmt.Errorf("%w: JSON contains no recognizable CSL-JSON bibliography fields", ErrUnsupportedFormat)
		}
	default:
		return ParsedBibBatch{}, fmt.Errorf("%w: %q", ErrUnsupportedFormat, resolvedFormat)
	}

	items := make([]ParsedBibItem, 0, len(parsed.Entries))
	for idx, entry := range parsed.Entries {
		paper, normEntry := bibEntryToPaper(resolvedFormat, entry, opts)
		items = append(items, ParsedBibItem{
			Source:       bibEntryLabel(entry, idx),
			Paper:        paper,
			Complete:     isBibEntryComplete(paper),
			PreferredKey: strings.TrimSpace(normEntry.CitationKey),
			Files:        entry.Files,
		})
	}
	return ParsedBibBatch{
		Format:  resolvedFormat,
		Entries: items,
		Errors:  parsed.Errors,
	}, nil
}

// ClassifyPastedText inspects free-form pasted text and returns either a
// detected bibliography format (with original trimmed text) or extracted identifiers.
func ClassifyPastedText(text string) (bibFormat BibFormat, trimmed string, idents []ParsedIdentifier, err error) {
	trimmed = strings.TrimSpace(strings.TrimPrefix(text, "\xEF\xBB\xBF"))
	if trimmed == "" {
		return "", "", nil, ErrNoRecognizedInput
	}
	if bibTeXHeaderRe.MatchString(trimmed) {
		parsed := cite.ParseBibTeXString(trimmed)
		if len(parsed.Entries) > 0 || len(parsed.Errors) > 0 {
			return BibFormatBibTeX, trimmed, nil, nil
		}
	}
	if risHeaderRe.MatchString(trimmed) {
		return BibFormatRIS, trimmed, nil, nil
	}
	if endNoteHeaderRe.MatchString(trimmed) {
		return BibFormatEndNote, trimmed, nil, nil
	}
	if trimmed[0] == '[' || trimmed[0] == '{' {
		parsed := cite.ParseCSLJSONString(trimmed)
		if hasMeaningfulCSLEntry(parsed.Entries) {
			return BibFormatCSLJSON, trimmed, nil, nil
		}
	}
	if single, err := ParseIdentifier(trimmed); err == nil {
		return "", trimmed, []ParsedIdentifier{single}, nil
	}
	extracted := extractIdentifiersFromText(trimmed)
	if len(extracted) == 0 {
		return "", "", nil, ErrNoRecognizedInput
	}
	return "", trimmed, extracted, nil
}

type identSpan struct {
	start  int
	parsed ParsedIdentifier
}

func extractIdentifiersFromText(text string) []ParsedIdentifier {
	var spans []identSpan
	var urlRanges [][2]int

	for _, loc := range httpURLTokenRe.FindAllStringIndex(text, -1) {
		rawTok := strings.TrimRight(text[loc[0]:loc[1]], ".,;:!")
		if rawTok == "" {
			continue
		}
		if urlIDs := ident.ExtractURLIdentifiers(rawTok); urlIDs.DOI != "" || urlIDs.ArXivID != "" {
			end := loc[0] + len(rawTok)
			urlRanges = append(urlRanges, [2]int{loc[0], end})
			spans = append(spans, identSpan{
				start: loc[0],
				parsed: ParsedIdentifier{
					Raw:          rawTok,
					DOI:          urlIDs.DOI,
					ArXivID:      urlIDs.ArXivID,
					ArXivVersion: urlIDs.ArXivVersion,
				},
			})
		}
	}
	// PMIDs are only recognized on a line of their own; a citation usually repeats
	// the PMID next to the DOI of the same paper.
	offset := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		if pmid, ok := pubmed.ExtractExplicitPMID(line); ok {
			spans = append(spans, identSpan{start: offset, parsed: ParsedIdentifier{Raw: strings.TrimSpace(line), PMID: pmid}})
		}
		offset += len(line)
	}

	inURLRange := func(start, end int) bool {
		for _, r := range urlRanges {
			if start < r[1] && end > r[0] {
				return true
			}
		}
		return false
	}

	doiMatches := ident.FindDOIMatches(text)
	arxivMatches := ident.FindArXivIDs(text)

	for _, dm := range doiMatches {
		if inURLRange(dm.Start, dm.End) {
			continue
		}
		p := ParsedIdentifier{Raw: dm.Raw, DOI: dm.DOI}
		if strings.HasPrefix(dm.DOI, "10.48550/arxiv.") {
			if aid, ver, ok := ident.NormalizeArXiv(strings.TrimPrefix(dm.DOI, "10.48550/arxiv.")); ok {
				p.ArXivID = aid
				p.ArXivVersion = ver
			}
		}
		spans = append(spans, identSpan{start: dm.Start, parsed: p})
	}

	for _, am := range arxivMatches {
		if inURLRange(am.Start, am.End) {
			continue
		}
		insideDOI := false
		for _, dm := range doiMatches {
			if am.Start >= dm.Start && am.End <= dm.End {
				insideDOI = true
				break
			}
		}
		if insideDOI {
			continue
		}
		spans = append(spans, identSpan{
			start: am.Start,
			parsed: ParsedIdentifier{
				Raw:          am.Raw,
				ArXivID:      am.ID,
				ArXivVersion: am.Version,
			},
		})
	}

	sort.SliceStable(spans, func(i, j int) bool {
		return spans[i].start < spans[j].start
	})

	seen := make(map[string]struct{}, len(spans))
	out := make([]ParsedIdentifier, 0, len(spans))
	for _, sp := range spans {
		key := sp.parsed.DedupeKeyPart()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, sp.parsed)
	}
	return out
}

func detectBibFormatFromExt(path string) BibFormat {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".bib") || strings.HasSuffix(lower, ".bibtex"):
		return BibFormatBibTeX
	case strings.HasSuffix(lower, ".ris"):
		return BibFormatRIS
	case strings.HasSuffix(lower, ".csl.json") || strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".csl"):
		return BibFormatCSLJSON
	default:
		return BibFormatAuto
	}
}

func detectBibFormatFromContent(s string) BibFormat {
	trimmed := strings.TrimSpace(strings.TrimPrefix(s, "\xEF\xBB\xBF"))
	if trimmed == "" {
		return BibFormatAuto
	}
	if trimmed[0] == '[' || trimmed[0] == '{' {
		return BibFormatCSLJSON
	}
	if bibTeXHeaderRe.MatchString(trimmed) {
		return BibFormatBibTeX
	}
	scanner := bufio.NewScanner(strings.NewReader(trimmed))
	for i := 0; i < 20 && scanner.Scan(); i++ {
		if endNoteHeaderRe.MatchString(scanner.Text()) {
			return BibFormatEndNote
		}
		if risHeaderRe.MatchString(scanner.Text()) {
			return BibFormatRIS
		}
	}
	return BibFormatAuto
}

func bibEntryToPaper(format BibFormat, entry cite.Entry, opts ImportOptions) (model.Paper, cite.Entry) {
	srcName := string(format)
	if srcName == "" {
		srcName = "import"
	}

	doi := ""
	arxivID := strings.TrimSpace(entry.ArXivID)
	arxivVer := ""
	if rawDOI := strings.TrimSpace(entry.DOI); rawDOI != "" {
		if normDOI, ok := ident.NormalizeDOI(rawDOI); ok {
			doi = normDOI
			if arxivID == "" && strings.HasPrefix(normDOI, "10.48550/arxiv.") {
				if aid, ver, aok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); aok {
					arxivID = aid
					arxivVer = ver
				}
			}
		} else {
			doi = strings.ToLower(rawDOI)
		}
	}
	if arxivID != "" {
		if aid, ver, ok := ident.NormalizeArXiv(arxivID); ok {
			arxivID = aid
			if ver != "" {
				arxivVer = ver
			}
		}
	}

	var extra map[string]any
	if len(entry.Extra) > 0 {
		extra = make(map[string]any, len(entry.Extra)+2)
		for k, v := range entry.Extra {
			extra[k] = v
		}
	}
	if arxivVer != "" {
		if extra == nil {
			extra = make(map[string]any)
		}
		extra["arxiv_version"] = arxivVer
	}
	if len(entry.Keywords) > 0 {
		if extra == nil {
			extra = make(map[string]any)
		}
		extra["keywords"] = append([]string(nil), entry.Keywords...)
	}

	var yearPtr *int
	if y := entry.EffectiveYear(); y > 0 {
		yv := y
		yearPtr = &yv
	}

	creators := make([]model.Creator, 0, len(entry.Creators))
	for _, c := range entry.Creators {
		creators = append(creators, model.Creator{
			Family:  strings.TrimSpace(c.Family),
			Given:   strings.TrimSpace(c.Given),
			Literal: strings.TrimSpace(c.Literal),
			ORCID:   strings.TrimSpace(c.ORCID),
			Role:    string(c.EffectiveRole()),
		})
	}

	paperType := mapCiteType(entry.EffectiveType())
	if subtype := entry.EffectiveType().Subtype(); subtype != "" {
		if extra == nil {
			extra = make(map[string]any)
		}
		extra[cite.ExtraSubtypeKey] = subtype
	}

	sources := make(map[string]string)
	markSource := func(field, val string) {
		if strings.TrimSpace(val) != "" {
			sources[field] = srcName
		}
	}
	markSource("title", entry.Title)
	markSource("abstract", entry.Abstract)
	markSource("venue", entry.Venue)
	markSource("venue_short", entry.VenueShort)
	markSource("volume", entry.Volume)
	markSource("issue", entry.Issue)
	markSource("pages", entry.Pages)
	markSource("publisher", entry.Publisher)
	markSource("doi", doi)
	markSource("arxiv_id", arxivID)
	markSource("pmid", entry.PMID)
	markSource("url", entry.URL)
	markSource("language", entry.Language)
	markSource("date", entry.Date)
	if yearPtr != nil {
		sources["year"] = srcName
	}
	if len(creators) > 0 {
		sources["creators"] = srcName
	}

	paper := model.Paper{
		Type:         paperType,
		Title:        strings.TrimSpace(entry.Title),
		Abstract:     strings.TrimSpace(entry.Abstract),
		Year:         yearPtr,
		Date:         strings.TrimSpace(entry.Date),
		Venue:        strings.TrimSpace(entry.Venue),
		VenueShort:   strings.TrimSpace(entry.VenueShort),
		Volume:       strings.TrimSpace(entry.Volume),
		Issue:        strings.TrimSpace(entry.Issue),
		Pages:        strings.TrimSpace(entry.Pages),
		Publisher:    strings.TrimSpace(entry.Publisher),
		DOI:          doi,
		ArXivID:      arxivID,
		PMID:         strings.TrimSpace(entry.PMID),
		URL:          strings.TrimSpace(entry.URL),
		Language:     strings.TrimSpace(entry.Language),
		Private:      opts.Private,
		Extra:        extra,
		FieldSources: sources,
		Creators:     creators,
		Collections:  cloneCollections(opts.CollectionID),
		Tags:         buildTagPlaceholders(opts.TagIDs),
	}

	normEntry := entry
	normEntry.DOI = doi
	normEntry.ArXivID = arxivID
	if yearPtr != nil {
		normEntry.Year = *yearPtr
	}
	return paper, normEntry
}

func isBibEntryComplete(p model.Paper) bool {
	return strings.TrimSpace(p.Title) != "" &&
		len(p.Creators) > 0 &&
		p.Year != nil &&
		*p.Year > 0
}

func mapCiteType(t cite.EntryType) string {
	switch t {
	case cite.TypeArticle,
		cite.TypeConference,
		cite.TypePreprint,
		cite.TypeBook,
		cite.TypeChapter,
		cite.TypeThesis,
		cite.TypeReport,
		cite.TypeOther:
		return string(t)
	default:
		return "other"
	}
}

func bibEntryLabel(e cite.Entry, idx int) string {
	if k := strings.TrimSpace(e.CitationKey); k != "" {
		return k
	}
	if t := strings.TrimSpace(e.Title); t != "" {
		return t
	}
	if e.DOI != "" {
		return e.DOI
	}
	if e.ArXivID != "" {
		return e.ArXivID
	}
	return fmt.Sprintf("entry#%d", idx+1)
}

func hasMeaningfulCSLEntry(entries []cite.Entry) bool {
	for _, e := range entries {
		if strings.TrimSpace(e.Title) != "" ||
			strings.TrimSpace(e.DOI) != "" ||
			strings.TrimSpace(e.ArXivID) != "" ||
			strings.TrimSpace(e.URL) != "" ||
			len(e.Creators) > 0 {
			return true
		}
	}
	return false
}

func cloneCollections(collectionID string) []string {
	if strings.TrimSpace(collectionID) == "" {
		return nil
	}
	return []string{strings.TrimSpace(collectionID)}
}

func buildTagPlaceholders(tagIDs []string) []model.Tag {
	if len(tagIDs) == 0 {
		return nil
	}
	tags := make([]model.Tag, 0, len(tagIDs))
	for _, id := range tagIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			tags = append(tags, model.Tag{ID: trimmed})
		}
	}
	return tags
}

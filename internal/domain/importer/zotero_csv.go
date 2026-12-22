package importer

import (
	"encoding/csv"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
)

// ParseZoteroCSV parses a Zotero CSV or Paperlib CSV export string into a
// normalized ZoteroImportResult.
func ParseZoteroCSV(content string, opts ZoteroImportOptions) (ZoteroImportResult, error) {
	trimmed := strings.TrimPrefix(content, "\xEF\xBB\xBF")
	return ParseZoteroCSVReader(strings.NewReader(trimmed), opts)
}

// ParseZoteroCSVReader parses a Zotero CSV or Paperlib CSV export from r.
func ParseZoteroCSVReader(r io.Reader, opts ZoteroImportOptions) (ZoteroImportResult, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true

	headerRow, err := cr.Read()
	if err != nil {
		if err == io.EOF {
			return ZoteroImportResult{}, fmt.Errorf("%w: empty CSV input", ErrUnsupportedFormat)
		}
		return ZoteroImportResult{}, fmt.Errorf("%w: read CSV header: %v", ErrUnsupportedFormat, err)
	}
	if len(headerRow) > 0 {
		headerRow[0] = strings.TrimPrefix(headerRow[0], "\xEF\xBB\xBF")
	}

	colIdx := make(map[string]int, len(headerRow))
	for i, h := range headerRow {
		norm := normalizeCSVHeader(h)
		if norm != "" {
			colIdx[norm] = i
		}
	}

	dialect := detectCSVDialect(colIdx)
	if dialect == "" {
		return ZoteroImportResult{}, fmt.Errorf("%w: unrecognized Zotero/Paperlib CSV columns", ErrUnsupportedFormat)
	}

	res := ZoteroImportResult{Source: dialect}
	colMap := make(map[string]ZoteroCollection)
	tagMap := make(map[string]ZoteroTag)

	rowNum := 1
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		rowNum++
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("csv row %d: %v", rowNum, err))
			continue
		}

		get := func(names ...string) string {
			for _, name := range names {
				if idx, ok := colIdx[normalizeCSVHeader(name)]; ok && idx < len(rec) {
					if v := strings.TrimSpace(rec[idx]); v != "" {
						return v
					}
				}
			}
			return ""
		}

		var item ZoteroItem
		if dialect == "paperlib-csv" {
			item = parsePaperlibCSVRow(get, rowNum, opts, colMap, tagMap)
		} else {
			item = parseZoteroCSVRow(get, rowNum, opts, colMap, tagMap)
		}
		if strings.TrimSpace(item.Paper.Title) == "" && item.Paper.DOI == "" && item.Paper.ArXivID == "" {
			continue
		}
		res.Items = append(res.Items, item)
	}

	res.Collections = sortCSVCategories(colMap)
	res.Tags = make([]ZoteroTag, 0, len(tagMap))
	for _, t := range tagMap {
		res.Tags = append(res.Tags, t)
	}
	sort.Slice(res.Tags, func(i, j int) bool {
		return strings.ToLower(res.Tags[i].Name) < strings.ToLower(res.Tags[j].Name)
	})
	return res, nil
}

func normalizeCSVHeader(h string) string {
	s := strings.ToLower(strings.TrimSpace(h))
	s = strings.ReplaceAll(s, "_", " ")
	return strings.Join(strings.Fields(s), " ")
}

func detectCSVDialect(colIdx map[string]int) string {
	_, hasItemType := colIdx["item type"]
	_, hasPubTitle := colIdx["publication title"]
	_, hasManualTags := colIdx["manual tags"]
	_, hasFileAtt := colIdx["file attachments"]
	_, hasTitle := colIdx["title"]
	_, hasAuthor := colIdx["author"]
	_, hasAuthors := colIdx["authors"]
	_, hasPubTime := colIdx["pubtime"]
	_, hasPubType := colIdx["pubtype"]
	_, hasMainURL := colIdx["mainurl"]
	_, hasFolders := colIdx["folders"]

	if hasTitle && (hasPubTime || hasPubType || hasMainURL || (hasAuthors && hasFolders && !hasItemType)) {
		return "paperlib-csv"
	}
	if hasItemType || hasPubTitle || hasManualTags || hasFileAtt || (hasTitle && hasAuthor) {
		return "zotero-csv"
	}
	return ""
}

func parseZoteroCSVRow(
	get func(...string) string,
	rowNum int,
	opts ZoteroImportOptions,
	colMap map[string]ZoteroCollection,
	tagMap map[string]ZoteroTag,
) ZoteroItem {
	const srcName = "zotero-csv"

	key := get("Key")
	if key == "" {
		key = fmt.Sprintf("csv-row-%d", rowNum)
	}
	zType := get("Item Type")
	title := get("Title")
	abstract := get("Abstract Note")
	venue := get("Publication Title", "Proceedings Title", "Conference Name", "Book Title")
	venueShort := get("Journal Abbreviation")
	volume := get("Volume")
	issue := get("Issue")
	pages := get("Pages")
	publisher := get("Publisher")
	rawURL := get("Url", "URL")
	language := get("Language")

	rawDate := get("Date")
	isoDate, yearPtr := parseZoteroDate(rawDate)
	if yearPtr == nil {
		if py := get("Publication Year"); py != "" {
			if y, err := strconv.Atoi(py); err == nil && y > 0 {
				yearPtr = &y
				if isoDate == "" {
					isoDate = py
				}
			}
		}
	}

	extraKey, extraDOI, extraArXiv, extraArXivVer, extraPMID, extraRem := parseZoteroExtra(get("Extra"))
	doi, arxivID, arxivVer := normalizeImportedIdentifiers(firstNonEmpty(get("DOI"), extraDOI), extraArXiv, extraArXivVer, rawURL)

	var creators []model.Creator
	creators = append(creators, parseCSVCreators(get("Author"), "author", "zotero-csv")...)
	creators = append(creators, parseCSVCreators(get("Editor"), "editor", "zotero-csv")...)
	creators = append(creators, parseCSVCreators(get("Translator"), "translator", "zotero-csv")...)

	var tags []ZoteroTag
	for _, name := range splitCSVSemicolon(get("Manual Tags")) {
		t := ZoteroTag{Name: name, Source: "user"}
		tags = append(tags, t)
		tagMap[strings.ToLower(name)] = t
	}
	for _, name := range splitCSVSemicolon(get("Automatic Tags")) {
		t := ZoteroTag{Name: name, Source: "auto"}
		tags = append(tags, t)
		if _, exists := tagMap[strings.ToLower(name)]; !exists {
			tagMap[strings.ToLower(name)] = t
		}
	}

	colKeys := registerCSVCollections(splitCSVSemicolon(get("Collections", "Folders")), colMap)

	var notes []ZoteroNote
	if rawNote := get("Notes"); rawNote != "" {
		if md := HTMLToMarkdown(rawNote); md != "" {
			notes = append(notes, ZoteroNote{
				ZoteroKey: key + "-note-1",
				BodyMD:    md,
				RawHTML:   rawNote,
			})
		}
	}

	var atts []ZoteroAttachment
	for idx, rawAtt := range splitCSVSemicolon(get("File Attachments")) {
		att := buildCSVAttachment(fmt.Sprintf("%s-att-%d", key, idx+1), rawAtt, opts)
		atts = append(atts, att)
	}

	extra := map[string]any{"zotero_key": key}
	if zType != "" {
		extra["zotero_type"] = zType
	}
	if arxivVer != "" {
		extra["arxiv_version"] = arxivVer
	}
	if extraRem != "" {
		extra["zotero_extra"] = extraRem
	}
	for _, col := range []string{"ISBN", "ISSN", "Short Title", "Series", "Place"} {
		if v := get(col); v != "" {
			extra[strings.ToLower(strings.ReplaceAll(col, " ", "_"))] = v
		}
	}

	if subtype := zoteroItemSubtype(zType); subtype != "" {
		extra[cite.ExtraSubtypeKey] = subtype
	}
	paper := buildCSVPaper(
		srcName, mapZoteroItemType(zType), title, abstract, isoDate, yearPtr,
		venue, venueShort, volume, issue, pages, publisher,
		doi, arxivID, extraPMID, rawURL, language, extraKey,
		0, false, opts.Private,
		parseZoteroTimestamp(get("Date Added")),
		parseZoteroTimestamp(get("Date Modified")),
		extra, creators, tags, colKeys,
	)

	return ZoteroItem{
		ZoteroKey:      key,
		ZoteroType:     zType,
		Paper:          paper,
		PreferredKey:   extraKey,
		Complete:       isBibEntryComplete(paper),
		CollectionKeys: colKeys,
		Tags:           tags,
		Notes:          notes,
		Attachments:    atts,
	}
}

func parsePaperlibCSVRow(
	get func(...string) string,
	rowNum int,
	opts ZoteroImportOptions,
	colMap map[string]ZoteroCollection,
	tagMap map[string]ZoteroTag,
) ZoteroItem {
	const srcName = "paperlib-csv"

	key := get("id", "key")
	if key == "" {
		key = fmt.Sprintf("paperlib-row-%d", rowNum)
	}
	title := get("title")
	venue := get("publication")
	pubTime := get("pubTime")
	isoDate, yearPtr := parseZoteroDate(pubTime)
	pubType := mapPaperlibPubType(get("pubType"))
	pages := get("pages")
	volume := get("volume")
	issue := get("number", "issue")
	publisher := get("publisher")

	doi, arxivID, arxivVer := normalizeImportedIdentifiers(get("doi"), get("arxiv"), "", "")

	creators := parseCSVCreators(get("authors", "author"), "author", "paperlib-csv")

	var tags []ZoteroTag
	for _, name := range splitCSVSemicolonOrComma(get("tags")) {
		t := ZoteroTag{Name: name, Source: "user"}
		tags = append(tags, t)
		tagMap[strings.ToLower(name)] = t
	}
	colKeys := registerCSVCollections(splitCSVSemicolonOrComma(get("folders")), colMap)

	var notes []ZoteroNote
	if rawNote := get("note"); rawNote != "" {
		if md := HTMLToMarkdown(rawNote); md != "" {
			notes = append(notes, ZoteroNote{
				ZoteroKey: key + "-note-1",
				BodyMD:    md,
				RawHTML:   rawNote,
			})
		}
	}

	var atts []ZoteroAttachment
	if mainURL := get("mainURL"); mainURL != "" {
		atts = append(atts, buildCSVAttachment(key+"-main", mainURL, opts))
	}
	for idx, sup := range splitCSVSemicolon(get("supURLs")) {
		atts = append(atts, buildCSVAttachment(fmt.Sprintf("%s-sup-%d", key, idx+1), sup, opts))
	}

	rating := 0
	if rStr := get("rating"); rStr != "" {
		if rv, err := strconv.Atoi(rStr); err == nil && rv >= 0 && rv <= 5 {
			rating = rv
		}
	}
	flagged := strings.EqualFold(get("flag"), "true") || get("flag") == "1"

	extra := map[string]any{"paperlib_id": key}
	if arxivVer != "" {
		extra["arxiv_version"] = arxivVer
	}
	if codes := get("codes"); codes != "" {
		extra["codes"] = codes
	}

	addTime := parseZoteroTimestamp(get("addTime"))
	paper := buildCSVPaper(
		srcName, pubType, title, "", isoDate, yearPtr,
		venue, "", volume, issue, pages, publisher,
		doi, arxivID, "", "", "", "",
		rating, flagged, opts.Private,
		addTime, addTime,
		extra, creators, tags, colKeys,
	)

	return ZoteroItem{
		ZoteroKey:      key,
		ZoteroType:     pubType,
		Paper:          paper,
		Complete:       isBibEntryComplete(paper),
		CollectionKeys: colKeys,
		Tags:           tags,
		Notes:          notes,
		Attachments:    atts,
	}
}

func buildCSVPaper(
	srcName, paperType, title, abstract, isoDate string,
	yearPtr *int,
	venue, venueShort, volume, issue, pages, publisher string,
	doi, arxivID, pmid, rawURL, language, citationKey string,
	rating int,
	flagged, private bool,
	addedAt, updatedAt int64,
	extra map[string]any,
	creators []model.Creator,
	tags []ZoteroTag,
	colKeys []string,
) model.Paper {
	sources := make(map[string]string)
	mark := func(field, val string) {
		if strings.TrimSpace(val) != "" {
			sources[field] = srcName
		}
	}
	mark("title", title)
	mark("abstract", abstract)
	mark("venue", venue)
	mark("venue_short", venueShort)
	mark("volume", volume)
	mark("issue", issue)
	mark("pages", pages)
	mark("publisher", publisher)
	mark("doi", doi)
	mark("arxiv_id", arxivID)
	mark("pmid", pmid)
	mark("url", rawURL)
	mark("language", language)
	mark("date", isoDate)
	if yearPtr != nil {
		sources["year"] = srcName
	}
	if len(creators) > 0 {
		sources["creators"] = srcName
	}

	modelTags := make([]model.Tag, 0, len(tags))
	for _, t := range tags {
		modelTags = append(modelTags, model.Tag{Name: t.Name, Color: t.Color, Source: t.Source})
	}

	p := model.Paper{
		Type:         paperType,
		Title:        title,
		Abstract:     abstract,
		Year:         yearPtr,
		Date:         isoDate,
		Venue:        venue,
		VenueShort:   venueShort,
		Volume:       volume,
		Issue:        issue,
		Pages:        pages,
		Publisher:    publisher,
		DOI:          doi,
		ArXivID:      arxivID,
		PMID:         pmid,
		URL:          rawURL,
		Language:     language,
		CitationKey:  citationKey,
		Rating:       rating,
		Flagged:      flagged,
		Private:      private,
		Extra:        extra,
		FieldSources: sources,
		AddedAt:      addedAt,
		UpdatedAt:    updatedAt,
		Creators:     creators,
		Tags:         modelTags,
		Collections:  append([]string(nil), colKeys...),
	}
	if isBibEntryComplete(p) {
		p.Status = model.StatusOK
	} else {
		p.Status = model.StatusDraft
	}
	return p
}

func normalizeImportedIdentifiers(rawDOI, rawArXiv, rawArXivVer, rawURL string) (doi, arxivID, arxivVer string) {
	arxivID = strings.TrimSpace(rawArXiv)
	arxivVer = strings.TrimSpace(rawArXivVer)
	if rawDOI = strings.TrimSpace(rawDOI); rawDOI != "" {
		if norm, ok := ident.NormalizeDOI(rawDOI); ok {
			doi = norm
			if arxivID == "" && strings.HasPrefix(norm, "10.48550/arxiv.") {
				if aid, ver, aok := ident.NormalizeArXiv(strings.TrimPrefix(norm, "10.48550/arxiv.")); aok {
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
	if rawURL != "" {
		uids := ident.ExtractURLIdentifiers(rawURL)
		if doi == "" && uids.DOI != "" {
			doi = uids.DOI
		}
		if arxivID == "" && uids.ArXivID != "" {
			arxivID = uids.ArXivID
			arxivVer = uids.ArXivVersion
		}
	}
	return doi, arxivID, arxivVer
}

func mapPaperlibPubType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "article", "journal":
		return "article"
	case "1", "conference", "inproceedings":
		return "conference"
	case "2", "others", "preprint":
		return "preprint"
	case "3", "book":
		return "book"
	default:
		return mapZoteroItemType(raw)
	}
}

func parseCSVCreators(raw, role, dialect string) []model.Creator {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var tokens []string
	if dialect == "zotero-csv" {
		// Zotero CSV separates creators with ';'.
		tokens = splitCSVSemicolon(raw)
	} else if strings.Contains(raw, ";") {
		tokens = splitCSVSemicolon(raw)
	} else {
		// Paperlib CSV separates authors with commas ("First Last, First2 Last2" or "林知远, 张明").
		// Only keep as a single "Last, First" token when there are exactly 2 non-CJK parts and the
		// first part has no space.
		parts := strings.Split(raw, ",")
		if len(parts) == 2 &&
			!strings.Contains(strings.TrimSpace(parts[0]), " ") &&
			!containsCJK(parts[0]) && !containsCJK(parts[1]) {
			tokens = []string{raw}
		} else {
			for _, p := range parts {
				if s := strings.TrimSpace(p); s != "" {
					tokens = append(tokens, s)
				}
			}
		}
	}

	out := make([]model.Creator, 0, len(tokens))
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if idx := strings.IndexByte(tok, ','); idx >= 0 {
			family := strings.TrimSpace(tok[:idx])
			given := strings.TrimSpace(tok[idx+1:])
			out = append(out, model.Creator{Family: family, Given: given, Role: role})
			continue
		}
		if dialect == "zotero-csv" {
			// In Zotero CSV, personal names carry "Family, Given"; comma-less tokens are
			// single-field institutional/literal creators (e.g. "World Health Organization").
			out = append(out, model.Creator{Literal: tok, Role: role})
			continue
		}
		fields := strings.Fields(tok)
		if len(fields) == 1 {
			out = append(out, model.Creator{Literal: fields[0], Role: role})
			continue
		}
		family := fields[len(fields)-1]
		given := strings.Join(fields[:len(fields)-1], " ")
		out = append(out, model.Creator{Family: family, Given: given, Role: role})
	}
	return out
}

func containsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

func registerCSVCollections(paths []string, colMap map[string]ZoteroCollection) []string {
	if len(paths) == 0 {
		return nil
	}
	var keys []string
	seen := make(map[string]bool)
	for _, rawPath := range paths {
		rawPath = strings.ReplaceAll(rawPath, " > ", "/")
		segs := strings.Split(rawPath, "/")
		var curPath, parentKey string
		for _, seg := range segs {
			name := strings.TrimSpace(seg)
			if name == "" {
				continue
			}
			if curPath == "" {
				curPath = name
			} else {
				curPath = curPath + "/" + name
			}
			key := "csv-col:" + strings.ToLower(curPath)
			if _, exists := colMap[key]; !exists {
				colMap[key] = ZoteroCollection{
					Key:       key,
					ParentKey: parentKey,
					Name:      name,
					Path:      curPath,
				}
			}
			parentKey = key
		}
		if parentKey != "" && !seen[parentKey] {
			seen[parentKey] = true
			keys = append(keys, parentKey)
		}
	}
	return keys
}

func sortCSVCategories(colMap map[string]ZoteroCollection) []ZoteroCollection {
	out := make([]ZoteroCollection, 0, len(colMap))
	for _, c := range colMap {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		di := strings.Count(out[i].Path, "/")
		dj := strings.Count(out[j].Path, "/")
		if di != dj {
			return di < dj
		}
		return strings.ToLower(out[i].Path) < strings.ToLower(out[j].Path)
	})
	return out
}

func buildCSVAttachment(key, raw string, opts ZoteroImportOptions) ZoteroAttachment {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		isPDF := strings.HasSuffix(lower, ".pdf")
		att := ZoteroAttachment{
			ZoteroKey: key,
			RawPath:   raw,
			LinkMode:  "url",
			IsPDF:     isPDF,
		}
		if isPDF {
			att.ContentType = "application/pdf"
		}
		return att
	}

	localPath := s
	if strings.HasPrefix(lower, "file://") {
		parsed, ok := parseFileURI(s)
		if !ok {
			return ZoteroAttachment{
				ZoteroKey: key,
				RawPath:   raw,
				LinkMode:  model.LinkLinked,
				IsPDF:     strings.HasSuffix(lower, ".pdf"),
			}
		}
		localPath = parsed
	}

	isPDF := strings.HasSuffix(strings.ToLower(localPath), ".pdf")
	att := ZoteroAttachment{
		ZoteroKey: key,
		RawPath:   raw,
		LinkMode:  model.LinkLinked,
		IsPDF:     isPDF,
	}
	if isPDF {
		att.ContentType = "application/pdf"
	}

	if localPath == "" || strings.ContainsRune(localPath, '\x00') {
		return att
	}

	// Reject explicit traversal segments even in absolute paths.
	if hasTraversalSegment(localPath) {
		return att
	}

	if filepath.IsAbs(localPath) {
		cleaned := filepath.Clean(localPath)
		if opts.AllowAttachmentPath != nil {
			if resolved, ok := opts.AllowAttachmentPath(cleaned); ok {
				att.ResolvedPath = resolved
				if info, err := os.Stat(resolved); err == nil && info.Mode().IsRegular() {
					att.Exists = true
				}
			}
			return att
		}
		att.ResolvedPath = cleaned
		if info, err := os.Stat(cleaned); err == nil && info.Mode().IsRegular() {
			att.Exists = true
		}
		return att
	}

	// Relative CSV paths are only permitted when explicitly confined inside LinkedAttachmentBaseDir.
	if base := strings.TrimSpace(opts.LinkedAttachmentBaseDir); base != "" {
		if normRel, ok := normalizeRelativeSubpath(localPath); ok {
			candidate := filepath.Join(base, filepath.FromSlash(normRel))
			if resolved, exists, ok := confinePath(base, candidate); ok {
				if opts.AllowAttachmentPath != nil {
					if allowed, ok := opts.AllowAttachmentPath(resolved); ok {
						att.ResolvedPath = allowed
						att.Exists = exists
					}
				} else {
					att.ResolvedPath = resolved
					att.Exists = exists
				}
			}
		}
	}
	return att
}

func parseFileURI(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}
	// Reject non-local remote hosts (allow empty or "localhost").
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", false
	}
	p := u.Path
	if unescaped, err := url.PathUnescape(u.EscapedPath()); err == nil && unescaped != "" {
		p = unescaped
	}
	if p == "" {
		return "", false
	}
	// Strip leading slash on Windows drive paths like file:///C:/Users/...
	if len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p), true
}

func hasTraversalSegment(p string) bool {
	norm := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func splitCSVSemicolon(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ";") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func splitCSVSemicolonOrComma(raw string) []string {
	if strings.Contains(raw, ";") {
		return splitCSVSemicolon(raw)
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

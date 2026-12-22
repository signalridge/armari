package cite

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

var bibtexMonths = []string{
	"", "jan", "feb", "mar", "apr", "may", "jun",
	"jul", "aug", "sep", "oct", "nov", "dec",
}

var defaultBibTeXStrings = map[string]string{
	"jan":       "January",
	"feb":       "February",
	"mar":       "March",
	"apr":       "April",
	"may":       "May",
	"jun":       "June",
	"june":      "June",
	"jul":       "July",
	"july":      "July",
	"aug":       "August",
	"sep":       "September",
	"sept":      "September",
	"september": "September",
	"oct":       "October",
	"nov":       "November",
	"dec":       "December",
}

var bibtexMonthNumbers = map[string]int{
	"jan": 1, "january": 1, "1": 1, "01": 1,
	"feb": 2, "february": 2, "2": 2, "02": 2,
	"mar": 3, "march": 3, "3": 3, "03": 3,
	"apr": 4, "april": 4, "4": 4, "04": 4,
	"may": 5, "5": 5, "05": 5,
	"jun": 6, "june": 6, "6": 6, "06": 6,
	"jul": 7, "july": 7, "7": 7, "07": 7,
	"aug": 8, "august": 8, "8": 8, "08": 8,
	"sep": 9, "sept": 9, "september": 9, "9": 9, "09": 9,
	"oct": 10, "october": 10, "10": 10,
	"nov": 11, "november": 11, "11": 11,
	"dec": 12, "december": 12, "12": 12,
}

// ExportBibTeX serializes entries in BibTeX format.
func ExportBibTeX(entries []Entry) ([]byte, error) {
	return exportBib(entries, false)
}

// ExportBibLaTeX serializes entries in BibLaTeX format.
func ExportBibLaTeX(entries []Entry) ([]byte, error) {
	return exportBib(entries, true)
}

func exportBib(entries []Entry, biblatex bool) ([]byte, error) {
	keys := resolveExportKeys(entries)
	var b bytes.Buffer
	for i, e := range entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		writeBibEntry(&b, e, keys[i], biblatex)
	}
	return b.Bytes(), nil
}

func bibEntryType(e Entry, biblatex bool) (entryType string, thesisSubtype string) {
	t := e.EffectiveType()
	thesisType := strings.ToLower(e.extraString("thesis_type"))
	isMaster := strings.Contains(thesisType, "master")

	if biblatex {
		switch t {
		case TypeArticle:
			return "article", ""
		case TypeConference:
			return "inproceedings", ""
		case TypePreprint:
			return "online", ""
		case TypeBook:
			return "book", ""
		case TypeChapter:
			return "incollection", ""
		case TypeThesis:
			if isMaster {
				return "thesis", "mathesis"
			}
			return "thesis", "phdthesis"
		case TypeReport:
			return "report", ""
		case TypeWebpage:
			return "online", ""
		case TypeDataset, TypeSoftware:
			return string(t), ""
		default:
			return "misc", ""
		}
	}

	switch t {
	case TypeArticle:
		return "article", ""
	case TypeConference:
		return "inproceedings", ""
	case TypePreprint:
		return "misc", ""
	case TypeBook:
		return "book", ""
	case TypeChapter:
		return "incollection", ""
	case TypeThesis:
		if isMaster {
			return "mastersthesis", ""
		}
		return "phdthesis", ""
	case TypeReport:
		return "techreport", ""
	default:
		return "misc", ""
	}
}

type bibField struct {
	name    string
	value   string
	rawExpr bool // true when value should be emitted without outer braces (e.g. month = jan)
}

func writeBibEntry(b *bytes.Buffer, e Entry, key string, biblatex bool) {
	typ, thesisSubtype := bibEntryType(e, biblatex)
	fmt.Fprintf(b, "@%s{%s,\n", typ, key)

	var fields []bibField
	add := func(name, val string) {
		if strings.TrimSpace(val) != "" {
			fields = append(fields, bibField{name: name, value: val})
		}
	}
	addRaw := func(name, val string) {
		if strings.TrimSpace(val) != "" {
			fields = append(fields, bibField{name: name, value: val, rawExpr: true})
		}
	}

	if authors := formatBibCreators(e.CreatorsByRole(RoleAuthor)); authors != "" {
		add("author", authors)
	}
	if editors := formatBibCreators(e.CreatorsByRole(RoleEditor)); editors != "" {
		add("editor", editors)
	}
	if translators := formatBibCreators(e.CreatorsByRole(RoleTranslator)); translators != "" {
		add("translator", translators)
	}

	if e.Title != "" {
		add("title", protectTitleCase(e.Title))
	}

	// Venue mapping by entry type.
	venue := escapeLaTeX(e.Venue)
	switch e.EffectiveType() {
	case TypeArticle:
		if biblatex {
			add("journaltitle", venue)
			add("shortjournal", escapeLaTeX(e.VenueShort))
		} else {
			add("journal", venue)
		}
	case TypeConference, TypeChapter:
		add("booktitle", venue)
	case TypeThesis:
		if biblatex {
			add("institution", venue)
			if thesisSubtype != "" {
				add("type", thesisSubtype)
			}
		} else {
			add("school", venue)
		}
	case TypeReport:
		add("institution", venue)
		if rptType := e.extraString("report_type", "thesis_type"); rptType != "" {
			add("type", escapeLaTeX(rptType))
		}
	case TypeBook:
		if venue != "" {
			if e.extraString("series") == "" {
				add("series", venue)
			} else {
				add("booktitle", venue)
			}
		}
	case TypeWebpage, TypeDataset, TypeSoftware, TypeOther:
		if venue != "" {
			if biblatex {
				add("organization", venue)
			} else {
				add("howpublished", venue)
			}
		}
	case TypePreprint:
		if venue != "" && !strings.EqualFold(strings.TrimSpace(e.Venue), "arXiv") {
			if biblatex {
				add("journaltitle", venue)
			} else {
				add("journal", venue)
			}
		}
	}

	// Date / Year.
	year, month, day := parseISODate(e.Date)
	if e.Year > 0 {
		year = e.Year
	}
	if biblatex {
		if e.Date != "" {
			add("date", e.Date)
		} else if year > 0 {
			add("year", strconv.Itoa(year))
		}
	} else {
		if year > 0 {
			add("year", strconv.Itoa(year))
		}
		if month >= 1 && month <= 12 {
			addRaw("month", bibtexMonths[month])
		}
		_ = day
	}

	add("volume", escapeLaTeX(e.Volume))
	add("number", escapeLaTeX(e.Issue))
	add("pages", formatBibTeXPages(e.Pages))
	add("chapter", escapeLaTeX(e.extraString("chapter")))
	add("series", escapeLaTeX(e.extraString("series")))
	add("edition", escapeLaTeX(e.extraString("edition")))
	add("publisher", escapeLaTeX(e.Publisher))
	if biblatex {
		add("location", escapeLaTeX(e.extraString("address", "location")))
	} else {
		add("address", escapeLaTeX(e.extraString("address", "location")))
	}

	if e.DOI != "" {
		add("doi", e.DOI)
	}
	if e.ArXivID != "" {
		if biblatex {
			add("eprinttype", "arXiv")
			add("eprint", e.ArXivID)
			if pc := e.extraString("primary_class", "primaryClass", "arxiv_primary_class"); pc != "" {
				add("eprintclass", pc)
			}
		} else {
			add("eprint", e.ArXivID)
			add("archivePrefix", "arXiv")
			if pc := e.extraString("primary_class", "primaryClass", "arxiv_primary_class"); pc != "" {
				add("primaryClass", pc)
			}
		}
	}
	if e.PMID != "" {
		add("pmid", e.PMID)
	}
	add("isbn", e.extraString("isbn"))
	add("issn", e.extraString("issn"))
	if e.URL != "" {
		add("url", e.URL)
	}
	if e.Language != "" {
		if biblatex {
			add("langid", e.Language)
		} else {
			add("language", e.Language)
		}
	}
	if kws := e.effectiveKeywords(); len(kws) > 0 {
		escaped := make([]string, len(kws))
		for i, k := range kws {
			escaped[i] = escapeLaTeX(k)
		}
		add("keywords", strings.Join(escaped, ", "))
	}
	add("note", escapeLaTeX(e.extraString("note")))
	add("abstract", escapeLaTeX(e.Abstract))

	for i, f := range fields {
		comma := ","
		if i == len(fields)-1 {
			comma = ""
		}
		if f.rawExpr {
			fmt.Fprintf(b, "  %s = %s%s\n", f.name, f.value, comma)
		} else {
			fmt.Fprintf(b, "  %s = {%s}%s\n", f.name, f.value, comma)
		}
	}
	b.WriteString("}\n")
}

func formatBibCreators(creators []Creator) string {
	if len(creators) == 0 {
		return ""
	}
	parts := make([]string, 0, len(creators))
	for _, c := range creators {
		if c.Literal != "" && c.Family == "" && c.Given == "" {
			parts = append(parts, "{"+escapeLaTeX(c.Literal)+"}")
			continue
		}
		fam := escapeLaTeX(c.Family)
		giv := escapeLaTeX(c.Given)
		switch {
		case fam != "" && giv != "":
			parts = append(parts, fam+", "+giv)
		case fam != "":
			parts = append(parts, fam)
		case giv != "":
			parts = append(parts, giv)
		case c.Literal != "":
			parts = append(parts, "{"+escapeLaTeX(c.Literal)+"}")
		}
	}
	return strings.Join(parts, " and ")
}

// ParseBibTeX parses BibTeX or BibLaTeX records from r.
// Individual entry syntax errors are recorded in ImportResult.Errors without
// aborting subsequent entries.
func ParseBibTeX(r io.Reader) (ImportResult, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read bibtex: %w", err)
	}
	return ParseBibTeXString(string(data)), nil
}

// ParseBibTeXString parses BibTeX or BibLaTeX records from s.
func ParseBibTeXString(s string) ImportResult {
	s = strings.TrimPrefix(s, "\xEF\xBB\xBF")
	p := &bibParser{
		src:     s,
		strings: make(map[string]string, len(defaultBibTeXStrings)),
	}
	for k, v := range defaultBibTeXStrings {
		p.strings[k] = v
	}
	return p.parseAll()
}

type bibParser struct {
	src     string
	pos     int
	line    int
	strings map[string]string
}

func (p *bibParser) parseAll() ImportResult {
	var res ImportResult
	p.line = 1
	entryIndex := 0

	for p.pos < len(p.src) {
		p.skipOutsideEntry()
		if p.pos >= len(p.src) {
			break
		}
		// Expect '@'
		startLine := p.line
		p.advance(1) // consume '@'
		p.skipWSAndComments()
		rawType := p.readIdent()
		if rawType == "" {
			res.Errors = append(res.Errors, ImportError{
				Index:   entryIndex,
				Line:    startLine,
				Message: "expected entry type after '@'",
			})
			entryIndex++
			continue
		}
		p.skipWSAndComments()
		if p.pos >= len(p.src) || (p.src[p.pos] != '{' && p.src[p.pos] != '(') {
			res.Errors = append(res.Errors, ImportError{
				Index:   entryIndex,
				Line:    startLine,
				Message: fmt.Sprintf("expected '{' or '(' after @%s", rawType),
			})
			entryIndex++
			continue
		}
		openDelim := p.src[p.pos]
		closeDelim := byte('}')
		if openDelim == '(' {
			closeDelim = ')'
		}
		p.advance(1) // consume '{' or '('

		typLower := strings.ToLower(rawType)
		switch typLower {
		case "comment", "preamble":
			if !p.skipBalanced(openDelim, closeDelim) {
				res.Errors = append(res.Errors, ImportError{
					Index:   -1,
					Line:    startLine,
					Message: fmt.Sprintf("unclosed @%s block", typLower),
				})
			}
			continue
		case "string":
			if err := p.parseStringDef(closeDelim); err != nil {
				res.Errors = append(res.Errors, ImportError{
					Index:   -1,
					Line:    startLine,
					Message: err.Error(),
				})
			}
			continue
		}

		entry, key, errs := p.parseEntry(typLower, closeDelim, startLine, entryIndex)
		if len(errs) > 0 {
			res.Errors = append(res.Errors, errs...)
		} else {
			res.Entries = append(res.Entries, entry)
		}
		_ = key
		entryIndex++
	}

	return res
}

func (p *bibParser) advance(n int) {
	for i := 0; i < n && p.pos < len(p.src); i++ {
		if p.src[p.pos] == '\n' {
			p.line++
		}
		p.pos++
	}
}

// skipOutsideEntry skips everything outside '@...' entries, including '%' comments.
func (p *bibParser) skipOutsideEntry() {
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if ch == '@' {
			return
		}
		if ch == '%' {
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.advance(1)
			}
			continue
		}
		p.advance(1)
	}
}

func (p *bibParser) skipWSAndComments() {
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			p.advance(1)
			continue
		}
		if ch == '%' {
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.advance(1)
			}
			continue
		}
		break
	}
}

func (p *bibParser) readIdent() string {
	start := p.pos
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if isIdentChar(ch) {
			p.advance(1)
		} else {
			break
		}
	}
	return p.src[start:p.pos]
}

func isIdentChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') ||
		(ch >= 'A' && ch <= 'Z') ||
		(ch >= '0' && ch <= '9') ||
		ch == '_' || ch == '-' || ch == ':' || ch == '.' || ch == '/' || ch == '+'
}

func (p *bibParser) skipBalanced(openDelim, closeDelim byte) bool {
	depth := 1
	for p.pos < len(p.src) && depth > 0 {
		ch := p.src[p.pos]
		if ch == '\\' && p.pos+1 < len(p.src) {
			p.advance(2)
			continue
		}
		if ch == openDelim {
			depth++
		} else if ch == closeDelim {
			depth--
		}
		p.advance(1)
	}
	return depth == 0
}

func (p *bibParser) parseStringDef(closeDelim byte) error {
	p.skipWSAndComments()
	name := p.readIdent()
	if name == "" {
		p.recoverToEntryEnd(closeDelim)
		return fmt.Errorf("missing macro name in @string")
	}
	p.skipWSAndComments()
	if p.pos >= len(p.src) || p.src[p.pos] != '=' {
		p.recoverToEntryEnd(closeDelim)
		return fmt.Errorf("expected '=' in @string{%s}", name)
	}
	p.advance(1)
	val, _, err := p.parseFieldValue(closeDelim)
	if err != nil {
		p.recoverToEntryEnd(closeDelim)
		return fmt.Errorf("@string{%s}: %w", name, err)
	}
	p.skipWSAndComments()
	if p.pos < len(p.src) && p.src[p.pos] == closeDelim {
		p.advance(1)
	} else {
		p.recoverToEntryEnd(closeDelim)
		return fmt.Errorf("expected closing '%c' in @string{%s}", closeDelim, name)
	}
	p.strings[strings.ToLower(name)] = val
	return nil
}

func (p *bibParser) parseEntry(bibType string, closeDelim byte, startLine, idx int) (Entry, string, []ImportError) {
	p.skipWSAndComments()
	// Read citation key up to ',' or closeDelim.
	keyStart := p.pos
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if ch == ',' || ch == closeDelim || ch == '=' {
			break
		}
		if ch == '\n' || ch == '\r' || ch == ' ' || ch == '\t' {
			break
		}
		p.advance(1)
	}
	key := strings.TrimSpace(p.src[keyStart:p.pos])
	p.skipWSAndComments()

	// Detect missing key when entry starts directly with `field = ...` or `,`.
	if key == "" || (p.pos < len(p.src) && p.src[p.pos] == '=') {
		p.recoverToEntryEnd(closeDelim)
		return Entry{}, key, []ImportError{{
			Index:   idx,
			Line:    startLine,
			Key:     key,
			Message: "missing citation key",
		}}
	}
	if p.pos >= len(p.src) {
		return Entry{}, key, []ImportError{{
			Index:   idx,
			Line:    startLine,
			Key:     key,
			Message: "unexpected EOF while reading entry header",
		}}
	}
	if p.src[p.pos] == closeDelim {
		// Entry with only a key and no fields.
		p.advance(1)
		return buildEntryFromBibFields(bibType, key, nil), key, nil
	}
	if p.src[p.pos] != ',' {
		p.recoverToEntryEnd(closeDelim)
		return Entry{}, key, []ImportError{{
			Index:   idx,
			Line:    startLine,
			Key:     key,
			Message: fmt.Sprintf("expected ',' after citation key %q", key),
		}}
	}
	p.advance(1) // consume ','

	fields := make(map[string]bibRawField)
	for {
		p.skipWSAndComments()
		if p.pos >= len(p.src) {
			return Entry{}, key, []ImportError{{
				Index:   idx,
				Line:    startLine,
				Key:     key,
				Message: "unexpected EOF before closing entry delimiter",
			}}
		}
		if p.src[p.pos] == closeDelim {
			p.advance(1)
			break
		}
		fieldLine := p.line
		name := p.readIdent()
		if name == "" {
			p.recoverToEntryEnd(closeDelim)
			return Entry{}, key, []ImportError{{
				Index:   idx,
				Line:    fieldLine,
				Key:     key,
				Message: "expected field name",
			}}
		}
		p.skipWSAndComments()
		if p.pos >= len(p.src) || p.src[p.pos] != '=' {
			p.recoverToEntryEnd(closeDelim)
			return Entry{}, key, []ImportError{{
				Index:   idx,
				Line:    fieldLine,
				Key:     key,
				Message: fmt.Sprintf("expected '=' after field %q", name),
			}}
		}
		p.advance(1) // consume '='

		val, rawVal, err := p.parseFieldValue(closeDelim)
		if err != nil {
			p.recoverToEntryEnd(closeDelim)
			return Entry{}, key, []ImportError{{
				Index:   idx,
				Line:    fieldLine,
				Key:     key,
				Message: fmt.Sprintf("field %q: %v", name, err),
			}}
		}
		fields[strings.ToLower(name)] = bibRawField{resolved: val, raw: rawVal}

		p.skipWSAndComments()
		if p.pos >= len(p.src) {
			return Entry{}, key, []ImportError{{
				Index:   idx,
				Line:    startLine,
				Key:     key,
				Message: "unexpected EOF before closing entry delimiter",
			}}
		}
		if p.src[p.pos] == ',' {
			p.advance(1)
			continue
		}
		if p.src[p.pos] == closeDelim {
			p.advance(1)
			break
		}
		p.recoverToEntryEnd(closeDelim)
		return Entry{}, key, []ImportError{{
			Index:   idx,
			Line:    p.line,
			Key:     key,
			Message: fmt.Sprintf("expected ',' or '%c' after field %q", closeDelim, name),
		}}
	}

	return buildEntryFromBibFields(bibType, key, fields), key, nil
}

type bibRawField struct {
	resolved string // after @string expansion and '#' concatenation
	raw      string // raw resolved content preserving inner braces (for name parsing)
}

func (p *bibParser) parseFieldValue(entryClose byte) (resolved string, raw string, err error) {
	var partsResolved []string
	var partsRaw []string
	for {
		p.skipWSAndComments()
		if p.pos >= len(p.src) {
			return "", "", fmt.Errorf("unexpected EOF in field value")
		}
		ch := p.src[p.pos]
		var part string
		var partRaw string
		switch ch {
		case '{':
			partRaw, err = p.readBracedValue()
			if err != nil {
				return "", "", err
			}
			part = partRaw
		case '"':
			partRaw, err = p.readQuotedValue()
			if err != nil {
				return "", "", err
			}
			part = partRaw
		default:
			ident := p.readIdent()
			if ident == "" {
				return "", "", fmt.Errorf("unexpected character %q in field value", ch)
			}
			if expanded, ok := p.strings[strings.ToLower(ident)]; ok {
				part = expanded
				partRaw = expanded
			} else {
				part = ident
				partRaw = ident
			}
		}
		partsResolved = append(partsResolved, part)
		partsRaw = append(partsRaw, partRaw)

		p.skipWSAndComments()
		if p.pos < len(p.src) && p.src[p.pos] == '#' {
			p.advance(1)
			continue
		}
		break
	}
	_ = entryClose
	return strings.Join(partsResolved, ""), strings.Join(partsRaw, ""), nil
}

func (p *bibParser) readBracedValue() (string, error) {
	p.advance(1) // consume '{'
	start := p.pos
	depth := 1
	for p.pos < len(p.src) && depth > 0 {
		ch := p.src[p.pos]
		if ch == '\\' && p.pos+1 < len(p.src) {
			p.advance(2)
			continue
		}
		if ch == '{' {
			depth++
		} else if ch == '}' {
			depth--
			if depth == 0 {
				val := p.src[start:p.pos]
				p.advance(1)
				return val, nil
			}
		}
		p.advance(1)
	}
	return "", fmt.Errorf("unclosed '{' in field value")
}

func (p *bibParser) readQuotedValue() (string, error) {
	p.advance(1) // consume '"'
	start := p.pos
	depth := 0
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if ch == '\\' && p.pos+1 < len(p.src) {
			p.advance(2)
			continue
		}
		if ch == '{' {
			depth++
		} else if ch == '}' && depth > 0 {
			depth--
		} else if ch == '"' && depth == 0 {
			val := p.src[start:p.pos]
			p.advance(1)
			return val, nil
		}
		p.advance(1)
	}
	return "", fmt.Errorf("unclosed '\"' in field value")
}

func (p *bibParser) recoverToEntryEnd(closeDelim byte) {
	openDelim := byte('{')
	if closeDelim == ')' {
		openDelim = '('
	}
	depth := 1
	for p.pos < len(p.src) && depth > 0 {
		ch := p.src[p.pos]
		// Stop recovery right before a new top-level entry at line start so a single
		// missing brace does not swallow the rest of the file.
		if ch == '@' && (p.pos == 0 || p.src[p.pos-1] == '\n') {
			return
		}
		if ch == '\\' && p.pos+1 < len(p.src) {
			p.advance(2)
			continue
		}
		if ch == openDelim {
			depth++
		} else if ch == closeDelim {
			depth--
		}
		p.advance(1)
	}
}

func buildEntryFromBibFields(bibType, key string, fields map[string]bibRawField) Entry {
	e := Entry{
		CitationKey: key,
		Type:        mapBibTypeToEntryType(bibType, fields),
	}

	get := func(names ...string) string {
		for _, n := range names {
			if f, ok := fields[n]; ok && strings.TrimSpace(f.resolved) != "" {
				return unescapeLaTeX(f.resolved)
			}
		}
		return ""
	}
	getRaw := func(names ...string) string {
		for _, n := range names {
			if f, ok := fields[n]; ok && strings.TrimSpace(f.resolved) != "" {
				return cleanRawBibField(f.resolved)
			}
		}
		return ""
	}

	e.Title = get("title")
	e.Abstract = get("abstract")

	if f, ok := fields["author"]; ok {
		e.Creators = append(e.Creators, parseBibTeXNames(f.raw, RoleAuthor)...)
	}
	if f, ok := fields["editor"]; ok {
		e.Creators = append(e.Creators, parseBibTeXNames(f.raw, RoleEditor)...)
	}
	if f, ok := fields["translator"]; ok {
		e.Creators = append(e.Creators, parseBibTeXNames(f.raw, RoleTranslator)...)
	}

	// Year and Date.
	if dateStr := getRaw("date"); dateStr != "" {
		e.Date = dateStr
		if y, _, _ := parseISODate(dateStr); y > 0 {
			e.Year = y
		}
	}
	if yStr := get("year"); yStr != "" {
		if y, err := strconv.Atoi(strings.TrimSpace(yStr)); err == nil && y > 0 {
			e.Year = y
		}
	}
	if e.Date == "" && e.Year > 0 {
		if mStr := strings.ToLower(strings.TrimSpace(get("month"))); mStr != "" {
			if m, ok := bibtexMonthNumbers[mStr]; ok {
				e.Date = formatISODate(e.Year, m, 0)
			}
		}
	}

	// Venue and short venue.
	switch e.Type {
	case TypeArticle:
		e.Venue = get("journal", "journaltitle")
		e.VenueShort = get("shortjournal")
	case TypeConference, TypeChapter:
		e.Venue = get("booktitle", "journal", "journaltitle")
	case TypeThesis:
		e.Venue = get("school", "institution")
	case TypeReport:
		e.Venue = get("institution", "school")
	case TypeBook:
		e.Venue = get("booktitle")
		if series := get("series", "journal"); series != "" {
			if e.Venue == "" {
				e.Venue = series
			} else {
				e.setExtra("series", series)
			}
		}
	case TypeWebpage, TypeDataset, TypeSoftware, TypeOther:
		e.Venue = get("organization", "howpublished", "journal", "booktitle")
	case TypePreprint:
		v := get("journal", "journaltitle", "howpublished")
		if !strings.EqualFold(v, "CoRR") {
			e.Venue = v
		}
	}
	if e.Venue == "" {
		e.Venue = get("journal", "journaltitle", "booktitle", "school", "institution", "organization", "howpublished")
	}

	e.Volume = get("volume")
	e.Issue = get("number", "issue")
	e.Pages = normalizePages(get("pages"))
	e.Publisher = get("publisher")
	e.DOI = normalizeDOI(getRaw("doi"))
	e.PMID = getRaw("pmid")
	e.URL = getRaw("url")
	e.Language = getRaw("langid", "language")

	// arXiv ID & primary class.
	eprint := getRaw("eprint")
	epType := strings.ToLower(getRaw("archiveprefix", "eprinttype"))
	if eprint != "" && (epType == "arxiv" || epType == "" && strings.Contains(strings.ToLower(e.URL), "arxiv.org")) {
		id, ver := normalizeArXivID(eprint)
		e.ArXivID = id
		if ver != "" {
			e.setExtra("arxiv_version", ver)
		}
	}
	if pc := getRaw("primaryclass", "eprintclass"); pc != "" {
		e.setExtra("primary_class", pc)
	}

	if kw := get("keywords"); kw != "" {
		e.Keywords = splitKeywords(kw)
	}

	// Extra fields.
	if bibType == "mastersthesis" {
		e.setExtra("thesis_type", "Master's thesis")
	} else if t := get("type"); t != "" {
		if e.Type == TypeThesis {
			e.setExtra("thesis_type", t)
		} else if e.Type == TypeReport {
			e.setExtra("report_type", t)
		}
	}
	for _, k := range []string{"isbn", "issn", "edition", "chapter"} {
		e.setExtra(k, getRaw(k))
	}
	if s := get("series"); s != "" && s != e.Venue {
		e.setExtra("series", s)
	}
	if addr := get("address", "location"); addr != "" {
		e.setExtra("address", addr)
	}
	if note := get("note"); note != "" {
		e.setExtra("note", note)
	}
	if f, ok := fields["file"]; ok {
		e.Files = parseBibFileField(strings.Trim(strings.TrimSpace(f.resolved), "{}"))
	}

	return e
}

func mapBibTypeToEntryType(bibType string, fields map[string]bibRawField) EntryType {
	isArXiv := false
	if fields != nil {
		if ap, ok := fields["archiveprefix"]; ok && strings.EqualFold(cleanRawBibField(ap.resolved), "arxiv") {
			isArXiv = true
		}
		if et, ok := fields["eprinttype"]; ok && strings.EqualFold(cleanRawBibField(et.resolved), "arxiv") {
			isArXiv = true
		}
		if j, ok := fields["journal"]; ok && strings.EqualFold(cleanRawBibField(j.resolved), "CoRR") {
			if _, hasEp := fields["eprint"]; hasEp {
				isArXiv = true
			}
		}
	}
	if isArXiv && (bibType == "misc" || bibType == "online" || bibType == "unpublished" || bibType == "article") {
		return TypePreprint
	}

	switch bibType {
	case "article":
		return TypeArticle
	case "inproceedings", "conference", "proceedings":
		return TypeConference
	case "unpublished":
		return TypePreprint
	case "book", "mvbook":
		return TypeBook
	case "incollection", "inbook":
		return TypeChapter
	case "phdthesis", "mastersthesis", "thesis":
		return TypeThesis
	case "techreport", "report":
		return TypeReport
	case "online", "electronic", "webpage":
		return TypeWebpage
	case "dataset":
		return TypeDataset
	case "software", "softwareversion":
		return TypeSoftware
	case "misc":
		if fields != nil {
			if u, ok := fields["url"]; ok && strings.TrimSpace(u.resolved) != "" {
				return TypeWebpage
			}
			if _, hasHow := fields["howpublished"]; hasHow {
				return TypeWebpage
			}
			if _, hasOrg := fields["organization"]; hasOrg {
				return TypeWebpage
			}
		}
		return TypeOther
	default:
		return TypeOther
	}
}

func cleanRawBibField(s string) string {
	s = strings.TrimSpace(s)
	// Strip balanced outer braces only when they wrap the whole field or segments,
	// without converting '~' to space or '--' to en-dash.
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '{' || s[i+1] == '}') {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		if s[i] == '{' || s[i] == '}' {
			continue
		}
		b.WriteByte(s[i])
	}
	return collapseSpaces(b.String())
}

func normalizePages(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "--", "-")
	s = strings.ReplaceAll(s, "–", "-")
	s = strings.ReplaceAll(s, "—", "-")
	return s
}

var nameParticles = map[string]bool{
	"da": true, "de": true, "del": true, "della": true, "der": true,
	"di": true, "du": true, "la": true, "le": true, "van": true,
	"von": true, "zu": true, "zur": true, "ten": true, "ter": true,
}

func parseBibTeXNames(raw string, role Role) []Creator {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := splitBibAuthors(raw)
	creators := make([]Creator, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		// Check if entire name is wrapped in braces (institutional author like "{OpenAI}").
		if isOuterBraced(part) {
			inner := unescapeLaTeX(part[1 : len(part)-1])
			if inner != "" {
				creators = append(creators, Creator{Literal: inner, Role: role})
			}
			continue
		}
		// Check for top-level comma ("Family, Given" or "Family, Jr, Given").
		commaIdx := indexTopLevelByte(part, ',')
		if commaIdx >= 0 {
			family := unescapeLaTeX(part[:commaIdx])
			rest := strings.TrimSpace(part[commaIdx+1:])
			if secondComma := indexTopLevelByte(rest, ','); secondComma >= 0 {
				suffix := unescapeLaTeX(rest[:secondComma])
				given := unescapeLaTeX(rest[secondComma+1:])
				if suffix != "" {
					family = family + ", " + suffix
				}
				creators = append(creators, Creator{Family: family, Given: given, Role: role})
			} else {
				given := unescapeLaTeX(rest)
				creators = append(creators, Creator{Family: family, Given: given, Role: role})
			}
			continue
		}

		// "Given [von] Family"
		tokens := splitTopLevelSpaces(part)
		if len(tokens) == 1 {
			creators = append(creators, Creator{Family: unescapeLaTeX(tokens[0]), Role: role})
			continue
		}
		// Find first lowercase particle before the final token.
		splitAt := len(tokens) - 1
		for i := 1; i < len(tokens)-1; i++ {
			plain := strings.ToLower(unescapeLaTeX(tokens[i]))
			if nameParticles[plain] {
				splitAt = i
				break
			}
		}
		given := unescapeLaTeX(strings.Join(tokens[:splitAt], " "))
		family := unescapeLaTeX(strings.Join(tokens[splitAt:], " "))
		creators = append(creators, Creator{Family: family, Given: given, Role: role})
	}
	return creators
}

func splitBibAuthors(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '{' {
			depth++
			continue
		}
		if s[i] == '}' && depth > 0 {
			depth--
			continue
		}
		if depth == 0 && i+5 <= len(s) {
			// Match whitespace + "and" + whitespace (case-insensitive).
			if isBibSpace(s[i]) && strings.EqualFold(s[i+1:i+4], "and") && isBibSpace(s[i+4]) {
				out = append(out, s[start:i])
				i += 4
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func isBibSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isOuterBraced(s string) bool {
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return false
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '{' {
			depth++
		} else if s[i] == '}' {
			depth--
			if depth == 0 && i < len(s)-1 {
				return false
			}
		}
	}
	return depth == 0
}

func indexTopLevelByte(s string, target byte) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '{' {
			depth++
		} else if s[i] == '}' && depth > 0 {
			depth--
		} else if s[i] == target && depth == 0 {
			return i
		}
	}
	return -1
}

func splitTopLevelSpaces(s string) []string {
	var out []string
	depth := 0
	start := -1
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if start == -1 {
				start = i
			}
			i++
			continue
		}
		if s[i] == '{' {
			if start == -1 {
				start = i
			}
			depth++
			continue
		}
		if s[i] == '}' && depth > 0 {
			depth--
			continue
		}
		if depth == 0 && isBibSpace(s[i]) {
			if start != -1 {
				out = append(out, s[start:i])
				start = -1
			}
			continue
		}
		if start == -1 {
			start = i
		}
	}
	if start != -1 {
		out = append(out, s[start:])
	}
	return out
}

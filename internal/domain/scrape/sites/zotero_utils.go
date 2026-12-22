package sites

import (
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
)

var (
	zoteroAuthorTrimEdgesRe = regexp.MustCompile(`^[\s\x{00A0}.,/\[\]:]+|[\s\x{00A0}.,/\[\]:]+$`)
	zoteroPeriodNoSpaceRe   = regexp.MustCompile(`\.([^ \t\r\n])`)
	zoteroCommaSplitRe      = regexp.MustCompile(`[,،]\s*`)
	zoteroAllCapsASCIIRe    = regexp.MustCompile(`^[A-Z\p{Lu}]+$`)
	zoteroSingleInitialRe   = regexp.MustCompile(`^-?[A-Z\p{Lu}]$`)
	zoteroDashCharsRe       = regexp.MustCompile(`[\x{002D}\x{00AD}\x{2010}-\x{2015}\x{2212}\x{2E3A}\x{2E3B}]`)
	zoteroMultiSpaceRe      = regexp.MustCompile(`[\s\x{00A0}]+`)
	zoteroNoPunctContentRe  = regexp.MustCompile(`[^\s,.;\-]`)

	zoteroSpanishNameRe = regexp.MustCompile(`[\x{00C0}-\x{00FA}]|\b[Dd]e\b`)

	zoteroHTMLBrRe   = regexp.MustCompile(`(?i)<br[^>]*>`)
	zoteroHTMLPEndRe = regexp.MustCompile(`(?i)</p>`)

	zoteroDOIExtractRe = regexp.MustCompile(`10(?:\.[0-9]{4,})?/[^\s]*[^\s.,]`)
	zoteroISBNDashRe   = regexp.MustCompile(`[\x{002D}\x{00AD}\x{2010}-\x{2015}\x{2043}\x{2212}]+`)
	zoteroISBNTokenRe  = regexp.MustCompile(`\b(?:97[89]\s*(?:\d\s*){9}\d|(?:\d\s*){9}[\dX])\b`)
	zoteroISSNTokenRe  = regexp.MustCompile(`\b(?:\d\s*){7}[\dX]\b`)

	zoteroISO8601Re   = regexp.MustCompile(`^([0-9]{4})(?:-([0-9]{2})(?:-([0-9]{2})(?:[T ]([0-9]{2}):([0-9]{2})(?::([0-9]{2})(?:\.([0-9]+))?)?(?:Z|([-+][0-9]{2}:?[0-9]{2}))?)?)?)?$`)
	zoteroSlashDateRe = regexp.MustCompile(`^(.*?)([0-9]{1,4})(?:([\-\/.\x{5e74}])([0-9]{1,2}))?(?:([\-\/.\x{6708}])([0-9]{1,4}))?((?:\b|[^0-9]).*?)$`)
	zoteroYearRe      = regexp.MustCompile(`\b((?:1[0-9]{3}|20[0-9]{2}|21[0-9]{2}))\b`)
	zoteroDayTokenRe  = regexp.MustCompile(`(?i)\b([0-9]{1,2})(?:st|nd|rd|th|\.)?\b`)
	zoteroHTTPDateRe  = regexp.MustCompile(`(?i)^(?:(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun),?\s+)?(\d{1,2})\s+(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\s+(\d{4})\b`)
)

var zoteroMonthLookup = map[string]int{
	"jan": 1, "jan.": 1, "january": 1, "januar": 1, "janvier": 1, "enero": 1,
	"feb": 2, "feb.": 2, "february": 2, "februar": 2, "février": 2, "fevrier": 2, "febrero": 2,
	"mar": 3, "mar.": 3, "march": 3, "märz": 3, "maerz": 3, "mars": 3, "marzo": 3,
	"apr": 4, "apr.": 4, "april": 4, "avril": 4, "abril": 4,
	"may": 5, "mai": 5, "mayo": 5,
	"jun": 6, "jun.": 6, "june": 6, "juni": 6, "juin": 6, "junio": 6,
	"jul": 7, "jul.": 7, "july": 7, "juli": 7, "juillet": 7, "julio": 7,
	"aug": 8, "aug.": 8, "august": 8, "août": 8, "aout": 8, "agosto": 8,
	"sep": 9, "sep.": 9, "sept": 9, "sept.": 9, "september": 9, "septembre": 9, "septiembre": 9,
	"oct": 10, "oct.": 10, "october": 10, "oktober": 10, "octobre": 10, "octubre": 10,
	"nov": 11, "nov.": 11, "november": 11, "novembre": 11, "noviembre": 11,
	"dec": 12, "dec.": 12, "december": 12, "dezember": 12, "décembre": 12, "decembre": 12, "diciembre": 12,
}

func containsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) ||
			unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) ||
			unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

// cleanZoteroAuthor ports Zotero.Utilities.cleanAuthor with CJK awareness.
// For comma-separated names it splits "Family, Given"; for space-separated CJK
// names ("山田 太郎") it splits "Family Given"; for unspaced CJK names ("余敏")
// or single-token names it stores Literal (Zotero fieldMode: 1).
func cleanZoteroAuthor(raw, role string, useComma bool) model.Creator {
	if role == "" {
		role = "author"
	}
	author := html.UnescapeString(strings.TrimSpace(raw))
	author = zoteroAuthorTrimEdgesRe.ReplaceAllString(author, "")
	author = strings.TrimSpace(zoteroMultiSpaceRe.ReplaceAllString(author, " "))
	c := model.Creator{Role: role}
	if author == "" {
		return c
	}

	if useComma && (strings.Contains(author, ",") || strings.Contains(author, "،")) {
		author = zoteroPeriodNoSpaceRe.ReplaceAllString(author, ". $1")
		parts := zoteroCommaSplitRe.Split(author, 2)
		if len(parts) > 1 {
			c.Family = strings.TrimSpace(parts[0])
			c.Given = strings.TrimSpace(parts[1])
		} else {
			c.Family = strings.TrimSpace(author)
		}
		normalizeGivenInitials(&c)
		return c
	}

	if containsCJK(author) {
		fields := strings.Fields(author)
		if len(fields) == 1 {
			c.Literal = fields[0]
			return c
		}
		// In CJK space-separated names (e.g. "山田 太郎", "김 철수"), surname comes first.
		// If a 2-char Chinese name was padded with a single space ("余 敏"), Family="余", Given="敏"
		// still renders identically as "余敏" in CJK CSL styles and indexes surname "余".
		c.Family = fields[0]
		c.Given = strings.Join(fields[1:], " ")
		return c
	}

	// Non-CJK without comma: find the last space where the trailing token starts with a letter
	// (so "Firstname Lastname [Country]" doesn't treat "[Country]" as lastName).
	spaceIdx := len(author)
	var firstName, lastName string
	for spaceIdx > 0 {
		nextSpace := strings.LastIndexByte(author[:spaceIdx], ' ')
		if nextSpace < 0 {
			lastName = author
			firstName = ""
			break
		}
		candLast := author[nextSpace+1:]
		firstRune, _ := utf8.DecodeRuneInString(candLast)
		if unicode.IsLetter(firstRune) {
			lastName = candLast
			firstName = author[:nextSpace]
			break
		}
		spaceIdx = nextSpace
	}
	if firstName == "" && lastName == "" {
		lastName = author
	}

	if firstName == "" {
		c.Literal = lastName
		return c
	}
	c.Family = strings.TrimSpace(lastName)
	c.Given = strings.TrimSpace(firstName)
	normalizeGivenInitials(&c)
	return c
}

func normalizeGivenInitials(c *model.Creator) {
	firstName := strings.TrimSpace(c.Given)
	if firstName == "" {
		return
	}
	// Expand compact uppercase initials like "AB" -> "A. B." when Family isn't also all caps.
	if zoteroAllCapsASCIIRe.MatchString(firstName) && utf8.RuneCountInString(firstName) < 4 &&
		(utf8.RuneCountInString(firstName) == 1 || strings.ToUpper(c.Family) != c.Family) {
		var expanded []string
		for _, r := range firstName {
			expanded = append(expanded, string(r)+".")
		}
		firstName = strings.Join(expanded, " ")
	}

	names := strings.Trim(firstName, " .,")
	if names == "" {
		c.Given = ""
		return
	}
	if loc := zoteroDashCharsRe.FindStringIndex(names); loc != nil {
		names = strings.TrimRight(names[:loc[0]], " \t") + "-" + strings.TrimLeft(names[loc[1]:], " \t")
	}

	var parts []string
	for _, tok := range strings.FieldsFunc(names, func(r rune) bool {
		return unicode.IsSpace(r) || r == '.'
	}) {
		if tok == "" {
			continue
		}
		if idx := strings.IndexByte(tok, '-'); idx > 0 && idx < len(tok)-1 {
			left := tok[:idx]
			right := tok[idx+1:]
			if zoteroSingleInitialRe.MatchString(left) {
				left += "."
			}
			if zoteroSingleInitialRe.MatchString(right) {
				right += "."
			}
			parts = append(parts, left+"-"+right)
			continue
		}
		if zoteroSingleInitialRe.MatchString(tok) {
			tok += "."
		}
		parts = append(parts, tok)
	}
	c.Given = strings.TrimSpace(strings.ReplaceAll(strings.Join(parts, " "), " -", "-"))
}

// fixHighwireAuthorCase replicates Embedded Metadata.js fixCase() for all-upper or all-lower names.
func fixHighwireAuthorCase(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || containsCJK(s) {
		return s
	}
	hasLetter := false
	for _, r := range s {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return s
	}
	if strings.ToUpper(s) == s || strings.ToLower(s) == s {
		return capitalizeWordsSimple(strings.ToLower(s))
	}
	return s
}

func capitalizeWordsSimple(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		if idx := strings.IndexByte(w, '-'); idx > 0 && idx < len(w)-1 {
			words[i] = capitalizeWord(w[:idx]) + "-" + capitalizeWord(w[idx+1:])
		} else {
			words[i] = capitalizeWord(w)
		}
	}
	return strings.Join(words, " ")
}

func capitalizeWord(w string) string {
	if w == "" {
		return ""
	}
	runes := []rune(w)
	for i, r := range runes {
		if unicode.IsLetter(r) {
			runes[i] = unicode.ToUpper(r)
			return string(runes)
		}
	}
	return w
}

// processHighwireCreators ports Embedded Metadata.js processHighwireCreators().
func processHighwireCreators(values []string, role, lang string) []model.Creator {
	if len(values) == 0 {
		return nil
	}
	if role == "" {
		role = "author"
	}
	isSpanish := lang == "es" || lang == "spa" || strings.EqualFold(lang, "Spanish") || strings.EqualFold(lang, "español")

	var out []model.Creator
	lastRaw := ""
	for _, rawVal := range values {
		creators := splitSemicolonTrim(rawVal)
		if len(creators) == 1 && len(values) == 1 {
			byComma := splitCommaTrim(creators[0])
			if len(byComma) > 1 && strings.Contains(byComma[0], " ") && strings.Contains(byComma[1], " ") {
				spanishName := false
				if len(byComma) == 2 && isSpanish {
					w0 := len(strings.Fields(byComma[0]))
					if w0 == 2 || (w0 > 2 && zoteroSpanishNameRe.MatchString(byComma[0])) {
						spanishName = true
					}
				}
				if !spanishName {
					creators = byComma
				}
			} else if len(byComma) > 1 && containsCJK(byComma[0]) && containsCJK(byComma[1]) &&
				!strings.Contains(byComma[0], " ") && !strings.Contains(byComma[1], " ") &&
				(len(byComma) > 2 || (utf8.RuneCountInString(byComma[0]) >= 2 && utf8.RuneCountInString(byComma[1]) >= 2)) {
				creators = byComma
			}
		}

		for _, crRaw := range creators {
			crRaw = strings.TrimSpace(crRaw)
			if crRaw == "" || !zoteroNoPunctContentRe.MatchString(crRaw) {
				continue
			}
			if lastRaw != "" && crRaw == lastRaw {
				continue
			}
			lastRaw = crRaw

			hasComma := strings.Contains(crRaw, ",") || strings.Contains(crRaw, "،")
			c := cleanZoteroAuthor(crRaw, role, hasComma)
			if c.Given != "" {
				c.Given = fixHighwireAuthorCase(c.Given)
				c.Family = fixHighwireAuthorCase(c.Family)
			}
			if c.Family != "" || c.Literal != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

func splitSemicolonTrim(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == ';' || r == '；' || r == '、'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return []string{strings.TrimSpace(s)}
	}
	return out
}

func splitCommaTrim(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

// normalizeZoteroDate ports Zotero.Date.strToISO for meta/JSON-LD/site date strings,
// returning an ISO 8601 prefix (YYYY, YYYY-MM, or YYYY-MM-DD) and optional *int year.
func normalizeZoteroDate(raw string) (iso string, yearPtr *int) {
	s := cleanText(raw)
	if s == "" {
		return "", nil
	}

	// 1. Direct ISO 8601 (with optional time/tz)
	if m := zoteroISO8601Re.FindStringSubmatch(s); m != nil {
		y, _ := strconv.Atoi(m[1])
		if y > 0 {
			yp := y
			out := fmt.Sprintf("%04d", y)
			if m[2] != "" {
				mo, _ := strconv.Atoi(m[2])
				if mo >= 1 && mo <= 12 {
					out += fmt.Sprintf("-%02d", mo)
					if m[3] != "" {
						d, _ := strconv.Atoi(m[3])
						if d >= 1 && d <= 31 {
							out += fmt.Sprintf("-%02d", d)
						}
					}
				}
			}
			return out, &yp
		}
	}

	// 2. HTTP Date (e.g. "Wed, 15 Aug 2008 20:00:00 GMT")
	if m := zoteroHTTPDateRe.FindStringSubmatch(s); m != nil {
		d, _ := strconv.Atoi(m[1])
		mo := zoteroMonthLookup[strings.ToLower(m[2])]
		y, _ := strconv.Atoi(m[3])
		if y > 0 && mo >= 1 && mo <= 12 && d >= 1 && d <= 31 {
			yp := y
			return fmt.Sprintf("%04d-%02d-%02d", y, mo, d), &yp
		}
	}

	// 3. Slash/dash/dot/CJK delimited numeric dates (e.g. "2011/10/17", "2024年5月12日", "10/17/2011", "2013/9")
	if len(s) <= 128 {
		if m := zoteroSlashDateRe.FindStringSubmatch(s); m != nil {
			p1, p2, p3 := m[2], m[4], m[6]
			sep1, sep2 := m[3], m[5]
			prefix, suffix := strings.TrimSpace(m[1]), strings.TrimSpace(m[7])
			saneSeps := sep2 == "" || sep1 == "" || sep1 == sep2 || (sep1 == "年" && sep2 == "月")
			allOrWhole := (p1 != "" && p2 != "" && p3 != "") || (prefix == "" && (suffix == "" || suffix == "日" || suffix == "月" || suffix == "年"))
			if saneSeps && allOrWhole {
				var y, mo, d int
				if len(p1) == 4 || sep1 == "年" {
					y, _ = strconv.Atoi(p1)
					mo, _ = strconv.Atoi(p2)
					d, _ = strconv.Atoi(p3)
				} else if p1 != "" && p2 == "" && p3 != "" && len(p3) == 4 {
					mo, _ = strconv.Atoi(p1)
					y, _ = strconv.Atoi(p3)
				} else if len(p3) == 4 {
					// Default US middle-endian MM/DD/YYYY, swap if first > 12.
					mo, _ = strconv.Atoi(p1)
					d, _ = strconv.Atoi(p2)
					if mo > 12 {
						mo, d = d, mo
					}
					y, _ = strconv.Atoi(p3)
				}
				if y >= 1000 && y <= 2999 && mo <= 12 && d <= 31 {
					yp := y
					out := fmt.Sprintf("%04d", y)
					if mo >= 1 {
						out += fmt.Sprintf("-%02d", mo)
						if d >= 1 {
							out += fmt.Sprintf("-%02d", d)
						}
					}
					return out, &yp
				}
			}
		}
	}

	// 4. Textual month + year + optional day (e.g. "Jun 21, 2011", "7 Dec 2020, 4:40 p.m.", "May 2020")
	var y, mo, d int
	if ym := zoteroYearRe.FindStringSubmatch(s); ym != nil {
		y, _ = strconv.Atoi(ym[1])
		withoutYear := strings.Replace(s, ym[1], " ", 1)
		tokens := strings.FieldsFunc(withoutYear, func(r rune) bool {
			return unicode.IsSpace(r) || r == ',' || r == ';' || r == '-' || r == '/'
		})
		for _, tok := range tokens {
			low := strings.ToLower(strings.Trim(tok, "."))
			if mNum, ok := zoteroMonthLookup[low]; ok && mo == 0 {
				mo = mNum
				continue
			}
			if strings.Contains(tok, ":") {
				continue
			}
			if dm := zoteroDayTokenRe.FindStringSubmatch(tok); dm != nil && d == 0 {
				dv, _ := strconv.Atoi(dm[1])
				if dv >= 1 && dv <= 31 {
					d = dv
				}
			}
		}
	}

	if y > 0 {
		yp := y
		out := fmt.Sprintf("%04d", y)
		if mo >= 1 && mo <= 12 {
			out += fmt.Sprintf("-%02d", mo)
			if d >= 1 && d <= 31 {
				out += fmt.Sprintf("-%02d", d)
			}
		}
		return out, &yp
	}

	// Fallback: 4-digit year anywhere in string
	if ym := yearLeadingRe.FindString(s); ym != "" {
		if yv, err := strconv.Atoi(ym); err == nil && yv > 1800 && yv < 2200 {
			return strconv.Itoa(yv), &yv
		}
	}
	return s, nil
}

// cleanZoteroDOI ports Zotero.Utilities.cleanDOI followed by Armari's NormalizeDOI.
func cleanZoteroDOI(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(strings.ToLower(s), "http:") || strings.HasPrefix(strings.ToLower(s), "https:") {
		if decoded, err := url.PathUnescape(s); err == nil && decoded != "" {
			s = decoded
		}
	}
	if openPos := strings.Index(s, "%3C"); openPos >= 0 && openPos < strings.Index(s, "%3E") {
		s = strings.NewReplacer("%3C", "<", "%3E", ">").Replace(s)
	}
	loc := zoteroDOIExtractRe.FindStringIndex(s)
	if loc == nil {
		return ident.NormalizeDOI(s)
	}
	cand := s[loc[0]:loc[1]]
	if n := len(cand); n > 0 {
		last := cand[n-1]
		var openByte byte
		switch last {
		case ']':
			openByte = '['
		case ')':
			openByte = '('
		case '}':
			openByte = '{'
		}
		if openByte != 0 {
			before := s[:loc[0]]
			if strings.LastIndexByte(before, openByte) > strings.LastIndexByte(before, last) {
				cand = cand[:n-1]
			}
		}
	}
	if norm, ok := ident.NormalizeDOI(cand); ok {
		return norm, true
	}
	return ident.NormalizeDOI(s)
}

// cleanISBN validates and normalizes an ISBN-10 or ISBN-13 per Zotero.Utilities.cleanISBN.
func cleanISBN(raw string) string {
	s := zoteroISBNDashRe.ReplaceAllString(strings.ToUpper(strings.TrimSpace(raw)), "")
	if s == "" {
		return ""
	}
	for _, m := range zoteroISBNTokenRe.FindAllString(s, -1) {
		isbn := zoteroMultiSpaceRe.ReplaceAllString(m, "")
		if len(isbn) == 10 && isValidISBN10(isbn) {
			return isbn
		}
		if len(isbn) == 13 && isValidISBN13(isbn) {
			return isbn
		}
	}
	return ""
}

func isValidISBN10(isbn string) bool {
	if len(isbn) != 10 {
		return false
	}
	sum := 0
	for i := 0; i < 9; i++ {
		if isbn[i] < '0' || isbn[i] > '9' {
			return false
		}
		sum += int(isbn[i]-'0') * (10 - i)
	}
	if isbn[9] == 'X' {
		sum += 10
	} else if isbn[9] >= '0' && isbn[9] <= '9' {
		sum += int(isbn[9] - '0')
	} else {
		return false
	}
	return sum%11 == 0
}

func isValidISBN13(isbn string) bool {
	if len(isbn) != 13 {
		return false
	}
	sum := 0
	for i := 0; i < 12; i++ {
		if isbn[i] < '0' || isbn[i] > '9' {
			return false
		}
		d := int(isbn[i] - '0')
		if i%2 == 0 {
			sum += d
		} else {
			sum += 3 * d
		}
	}
	if isbn[12] < '0' || isbn[12] > '9' {
		return false
	}
	sum += int(isbn[12] - '0')
	return sum%10 == 0
}

// cleanISSN validates and formats an ISSN (XXXX-XXXX) per Zotero.Utilities.cleanISSN.
func cleanISSN(raw string) string {
	s := zoteroISBNDashRe.ReplaceAllString(strings.ToUpper(strings.TrimSpace(raw)), "")
	if s == "" {
		return ""
	}
	for _, m := range zoteroISSNTokenRe.FindAllString(s, -1) {
		issn := zoteroMultiSpaceRe.ReplaceAllString(m, "")
		if len(issn) != 8 {
			continue
		}
		sum := 0
		valid := true
		for i := 0; i < 7; i++ {
			if issn[i] < '0' || issn[i] > '9' {
				valid = false
				break
			}
			sum += int(issn[i]-'0') * (8 - i)
		}
		if !valid {
			continue
		}
		if issn[7] == 'X' {
			sum += 10
		} else if issn[7] >= '0' && issn[7] <= '9' {
			sum += int(issn[7] - '0')
		} else {
			continue
		}
		if sum%11 == 0 {
			return issn[:4] + "-" + issn[4:]
		}
	}
	return ""
}

// cleanHTMLTags ports Zotero.Utilities.cleanTags (preserving paragraph breaks then stripping HTML).
func cleanHTMLTags(s string) string {
	if s == "" {
		return ""
	}
	s = zoteroHTMLBrRe.ReplaceAllString(s, "\n")
	s = zoteroHTMLPEndRe.ReplaceAllString(s, "\n\n")
	s = xmlTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.TrimSpace(s)
}

func mapCiteEntryType(t cite.EntryType) (paperType string, bibTypeExtra string) {
	switch t {
	case cite.TypeArticle,
		cite.TypeConference,
		cite.TypePreprint,
		cite.TypeBook,
		cite.TypeChapter,
		cite.TypeThesis,
		cite.TypeReport,
		cite.TypeOther:
		return string(t), ""
	case cite.TypeWebpage, cite.TypeDataset, cite.TypeSoftware:
		return string(cite.TypeOther), t.Subtype()
	default:
		return "article", ""
	}
}

// citeEntryToPatch converts a parsed cite.Entry (from Armari's BibTeX or RIS parser)
// into a scrape.Patch (Zotero's loadTranslator("import") pattern).
func citeEntryToPatch(source string, e cite.Entry) Patch {
	paperType, bibTypeExtra := mapCiteEntryType(e.EffectiveType())
	p := Patch{
		Source:     source,
		Type:       paperType,
		IsPreprint: paperType == "preprint",
		Title:      cleanText(e.Title),
		Abstract:   cleanText(e.Abstract),
		Venue:      cleanText(e.Venue),
		VenueShort: cleanText(e.VenueShort),
		Volume:     cleanText(e.Volume),
		Issue:      cleanText(e.Issue),
		Pages:      cleanText(e.Pages),
		Publisher:  cleanText(e.Publisher),
		PMID:       strings.TrimSpace(e.PMID),
		URL:        strings.TrimSpace(e.URL),
		Language:   strings.TrimSpace(e.Language),
		Extra:      make(map[string]any),
	}
	if bibTypeExtra != "" {
		p.Extra[cite.ExtraSubtypeKey] = bibTypeExtra
	}
	if e.DOI != "" {
		if norm, ok := cleanZoteroDOI(e.DOI); ok {
			p.DOI = norm
		}
	}
	if e.ArXivID != "" {
		if aid, ver, ok := ident.NormalizeArXiv(e.ArXivID); ok {
			p.ArXivID = aid
			if ver != "" {
				p.Extra["arxiv_version"] = ver
			}
		}
	}
	if strings.TrimSpace(e.Date) != "" {
		iso, yPtr := normalizeZoteroDate(e.Date)
		p.Date = iso
		p.Year = yPtr
	}
	if p.Year == nil && e.Year > 0 {
		yv := e.Year
		p.Year = &yv
		if p.Date == "" {
			p.Date = strconv.Itoa(yv)
		}
	}
	for _, c := range e.Creators {
		role := string(c.EffectiveRole())
		p.Creators = append(p.Creators, model.Creator{
			Family:  strings.TrimSpace(c.Family),
			Given:   strings.TrimSpace(c.Given),
			Literal: strings.TrimSpace(c.Literal),
			ORCID:   strings.TrimSpace(c.ORCID),
			Role:    role,
		})
	}
	if len(e.Keywords) > 0 {
		p.Extra["keywords"] = append([]string(nil), e.Keywords...)
	}
	for k, v := range e.Extra {
		if _, exists := p.Extra[k]; !exists {
			p.Extra[k] = v
		}
	}
	if len(p.Extra) == 0 {
		p.Extra = nil
	}
	return p
}

func stripPubTitleSuffix(title, pubTitle string) string {
	t := strings.TrimSpace(strings.ToValidUTF8(title, "\uFFFD"))
	pub := strings.TrimSpace(strings.ToValidUTF8(pubTitle, "\uFFFD"))
	if t == "" || pub == "" {
		return t
	}
	tRunes := []rune(t)
	pRunes := []rune(pub)
	if len(tRunes) <= len(pRunes) {
		return t
	}
	if !strings.EqualFold(string(tRunes[len(tRunes)-len(pRunes):]), pub) {
		return t
	}
	prefix := tRunes[:len(tRunes)-len(pRunes)]
	for len(prefix) > 0 && unicode.IsSpace(prefix[len(prefix)-1]) {
		prefix = prefix[:len(prefix)-1]
	}
	if len(prefix) == 0 {
		return t
	}
	switch prefix[len(prefix)-1] {
	case '-', '–', '—', '=', '_', ':', '|', '~', '#':
		prefix = prefix[:len(prefix)-1]
	default:
		return t
	}
	for len(prefix) > 0 && unicode.IsSpace(prefix[len(prefix)-1]) {
		prefix = prefix[:len(prefix)-1]
	}
	return strings.TrimSpace(string(prefix))
}

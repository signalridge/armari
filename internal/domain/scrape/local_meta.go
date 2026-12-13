package scrape

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/provider"
)

const maxLocalAuthors = 60

var (
	authorJoinSepRe       = regexp.MustCompile(`(?i)(?:,\s*(?:and|&)\s+|\s+(?:and|&)\s+|[;\n\r、]+)`)
	authorInlineEmailRe   = regexp.MustCompile(`(?i)(?:\{[^}]+\}\s*@\S+|\S+@\S+\.\S+)`)
	authorURLRe           = regexp.MustCompile(`(?i)\bhttps?://\S+`)
	authorSuperSymbolsRe  = regexp.MustCompile(`[*∗⋆†‡§¶⋄♢◊✉¹²³⁴⁵⁶⁷⁸⁹⁰]+`)
	authorGreekSuperRe    = regexp.MustCompile(`(\p{L})[αβγδ]+(?:\s*,\s*[αβγδ]+)*`)
	authorTrailingDigitRe = regexp.MustCompile(`([\p{L}.])\d+(?:\s*,\s*\d+)*`)
	authorLeadingDigitRe  = regexp.MustCompile(`(?:^|,\s*)\d+\s*(\p{L})`)
	authorDanglingAcuteRe = regexp.MustCompile(`\s*´+`)
	authorNonNamePunctRe  = regexp.MustCompile(`[@/:=()\[\]{}<>\\|]`)
	nonWordTokenRe        = regexp.MustCompile(`[^\p{L}\p{N}]+`)

	authorStopBoundaryRe = regexp.MustCompile(`(?i)^(?:abstract\b|keywords\b|index\s+terms\b|(?:\d+\.?\s+)?introduction\b|acknowledg?ments?\b|references\b|bibliography\b|doi\s*:)`)
	authorFootnoteLegend = regexp.MustCompile(`(?i)^[*∗⋆†‡§¶⋄♢◊✉¹²³⁴⁵⁶⁷⁸⁹⁰αβγδ,\s]*(?:equal\s+(?:technical\s+)?contribution|equal\s+advising|project\s+lead|corresponding\s+author|work\s+done|intern(?:ship)?|the\s+authors)`)
	authorAffilWordRe    = regexp.MustCompile(`(?i)\b(?:university|universit[äa]t|universit[eé]|institute|institution|department|dept\.?|faculty|college|school|laboratory|labs?\b|center|centre|academy|hospital|corporation|corp\.?|inc\.?|llc|ltd\.?|gmbh|research|google|microsoft|facebook|meta\s+ai|deepmind|openai|anthropic|nvidia|amazon|ibm|alibaba|tencent|bytedance|baidu|huawei|apple\s+(?:inc\.?|ai|ml|research|silicon)|qualcomm|samsung|adobe|salesforce|mistral|cohere|allenai|facebook\s+ai\s+research|\(fair\)|adapt|inria|cnrs|eth\s+zurich|epfl|csail|mila\s*[-–—]\s*quebec|quebec\s+ai\s+institute|corresponding\s+author|equal\s+contribution|equal\s+advising|project\s+lead|preprint|proceedings|conference|workshop|journal|transactions|copyright|license|creativecommons|springer\s+(?:nature|verlag|science|link|gmbh)|elsevier|(?:john\s+)?wiley\s*(?:&\s*sons|online|blackwell|vch)|ieee|acm|abstract|keywords|introduction|computing|engineering|linguistics|philology|brain\s+team|editor|submitted|revised|published|accepted)\b`)
	footerYearCueRe      = regexp.MustCompile(`(?i)(?:©|\bcopyright\b|\bproceedings\s+of\s+the\b|\bpublished\s+in\b|\bappeared\s+in\b|\bieee\b.*\bconference\b)`)
	authorJunkExactRe    = regexp.MustCompile(`(?i)^(?:unknown|none|n/?a|anonymous|admin|administrator|user|author|authors|et\s+al\.?|default|owner|root|test|draft|untitled|microsoft\s+word|adobe\s+acrobat|latex|tex|libreoffice|calibre|pandoc|arxiv)$`)
	authorSuffixTokenRe  = regexp.MustCompile(`(?i)^(?:jr\.?|sr\.?|ii|iii|iv|phd|ph\.d\.?|md|m\.d\.?)$`)
	authorInitialTokenRe = regexp.MustCompile(`^[A-Z]\.?$`)

	reliableYearCueRe = regexp.MustCompile(`(?i)\b(?:arxiv|proceedings|conference|workshop|transactions|journal|published|accepted|appeared|preprint|copyright|jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|jun(?:e)?|jul(?:y)?|aug(?:ust)?|sep(?:tember)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?|iclr|icml|neurips|nips|cvpr|iccv|eccv|aaai|ijcai|acl|emnlp|naacl|sigir|kdd|www|icde|vldb|sigmod|osdi|sosp|nsdi)\b|©`)
	fourDigitYearRe   = regexp.MustCompile(`\b((?:19[5-9]\d)|(?:20[0-3]\d))\b`)
	doiOrURLStripRe   = regexp.MustCompile(`(?i)(?:https?://\S+|10\.\d{4,9}/\S+)`)
)

var surnameParticles = map[string]bool{
	"van": true, "von": true, "de": true, "del": true, "della": true,
	"der": true, "den": true, "di": true, "da": true, "das": true,
	"do": true, "dos": true, "du": true, "la": true, "las": true,
	"le": true, "el": true, "bin": true, "al": true, "ter": true,
}

func extractLocalAuthors(page1 pdftext.Page, guessedTitle string, meta pdftext.DocumentMetadata) []model.Creator {
	pageAuthors := extractPage1Authors(page1, guessedTitle)
	metaAuthors := extractEmbeddedAuthors(meta)
	if len(metaAuthors) > 0 {
		if len(pageAuthors) == 0 {
			return metaAuthors
		}
		if embeddedAuthorsCorroborated(metaAuthors, page1.Text) && len(metaAuthors) >= len(pageAuthors) {
			return metaAuthors
		}
	}
	return pageAuthors
}

func extractEmbeddedAuthors(meta pdftext.DocumentMetadata) []model.Creator {
	if meta.XMP != nil && len(meta.XMP.Authors) > 0 {
		var out []model.Creator
		seen := make(map[string]struct{})
		for _, entry := range meta.XMP.Authors {
			// Discrete XMP <rdf:li> entries already represent individual creators unless
			// delimited by punctuation, so skip space-splitting (keeps multi-part Spanish names intact).
			for _, cr := range parseLocalAuthorListOpts(entry, false) {
				key := strings.ToLower(strings.TrimSpace(cr.Given + " " + cr.Family + " " + cr.Literal))
				if key == "" {
					continue
				}
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, cr)
				if len(out) >= maxLocalAuthors {
					return out
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return parseLocalAuthorList(meta.Author)
}

func embeddedAuthorsCorroborated(authors []model.Creator, page1Text string) bool {
	if len(authors) == 0 || strings.TrimSpace(page1Text) == "" {
		return false
	}
	lowerPage := strings.ToLower(page1Text)
	hits := 0
	for _, cr := range authors {
		tok := strings.ToLower(strings.TrimSpace(cr.Family))
		if tok == "" {
			tok = strings.ToLower(strings.TrimSpace(cr.Literal))
		}
		if tok != "" && strings.Contains(lowerPage, tok) {
			hits++
		}
	}
	return hits*2 >= len(authors)
}

func extractPage1Authors(page1 pdftext.Page, guessedTitle string) []model.Creator {
	if strings.TrimSpace(guessedTitle) == "" {
		return nil
	}

	lines := orderedPage1Lines(page1)
	if len(lines) == 0 {
		return nil
	}

	afterTitle := findIndexAfterTitle(lines, guessedTitle)
	if afterTitle < 0 || afterTitle >= len(lines) {
		return nil
	}

	var collected []model.Creator
	seen := make(map[string]struct{})
	skippedInZone := 0

	maxScan := afterTitle + 36
	if maxScan > len(lines) {
		maxScan = len(lines)
	}
	for i := afterTitle; i < maxScan; i++ {
		line := lines[i]
		text := strings.TrimSpace(line.Text)
		if text == "" {
			continue
		}
		if isVerticalLine(line) || isArXivStampLine(line, page1) || arxivPrefixRe.MatchString(text) {
			continue
		}
		if authorStopBoundaryRe.MatchString(text) {
			break
		}
		if looksLikeProseSentence(text) {
			break
		}
		if authorFootnoteLegend.MatchString(text) {
			continue
		}
		if isEmailOrURLOnlyLine(text) {
			continue
		}
		if looksLikeAffiliationLine(text) {
			if len(collected) > 0 {
				skippedInZone++
				if skippedInZone > 8 {
					break
				}
			}
			continue
		}
		cleaned := cleanAuthorLineDecorations(text)
		if cleaned == "" {
			continue
		}
		parsed := parseLocalAuthorList(cleaned)
		if len(parsed) == 0 {
			if len(collected) > 0 {
				skippedInZone++
				if skippedInZone > 4 {
					break
				}
			}
			continue
		}
		for _, cr := range parsed {
			key := strings.ToLower(strings.TrimSpace(cr.Given + " " + cr.Family + " " + cr.Literal))
			if key == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			collected = append(collected, cr)
			if len(collected) >= maxLocalAuthors {
				return collected
			}
		}
	}
	return collected
}

func isVerticalLine(l pdftext.Line) bool {
	if len([]rune(strings.TrimSpace(l.Text))) < 4 {
		return false
	}
	w := l.Rect.Right - l.Rect.Left
	h := l.Rect.Top - l.Rect.Bottom
	if w <= 0 || h <= 0 {
		return false
	}
	if l.FontSize > 0 && h <= l.FontSize*1.8 {
		return false
	}
	return h > w*1.5
}

func isEmailOrURLOnlyLine(text string) bool {
	stripped := authorInlineEmailRe.ReplaceAllString(text, " ")
	stripped = authorURLRe.ReplaceAllString(stripped, " ")
	stripped = strings.Trim(strings.TrimSpace(stripped), ",;{}()[]<>")
	return stripped == ""
}

func orderedPage1Lines(page pdftext.Page) []pdftext.Line {
	if len(page.Lines) == 0 {
		if strings.TrimSpace(page.Text) == "" {
			return nil
		}
		raw := strings.Split(page.Text, "\n")
		out := make([]pdftext.Line, 0, len(raw))
		for _, s := range raw {
			s = strings.TrimSpace(s)
			if s != "" {
				out = append(out, pdftext.Line{Text: s})
			}
		}
		return out
	}

	out := make([]pdftext.Line, 0, len(page.Lines))
	hasCoords := false
	for _, l := range page.Lines {
		if strings.TrimSpace(l.Text) == "" {
			continue
		}
		if l.Rect.Top != 0 || l.Rect.Bottom != 0 {
			hasCoords = true
		}
		out = append(out, l)
	}
	if !hasCoords {
		return out
	}

	// Strict weak ordering first (Top descending, Left ascending), then group
	// lines sharing a horizontal row so superscripts/ascenders never swap author order.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Rect.Top != out[j].Rect.Top {
			return out[i].Rect.Top > out[j].Rect.Top
		}
		return out[i].Rect.Left < out[j].Rect.Left
	})

	type row struct {
		bottom float64
		top    float64
		items  []pdftext.Line
	}
	var rows []row
	for _, l := range out {
		if isVerticalLine(l) {
			rows = append(rows, row{bottom: l.Rect.Bottom, top: l.Rect.Top, items: []pdftext.Line{l}})
			continue
		}
		placed := false
		for ri := len(rows) - 1; ri >= 0; ri-- {
			r := &rows[ri]
			if len(r.items) > 0 && isVerticalLine(r.items[0]) {
				continue
			}
			if r.bottom-l.Rect.Top > 8.0 {
				break
			}
			midR := (r.top + r.bottom) / 2
			midL := (l.Rect.Top + l.Rect.Bottom) / 2
			diff := midR - midL
			if diff < 0 {
				diff = -diff
			}
			if diff <= 3.0 || (l.Rect.Top >= r.bottom && l.Rect.Bottom <= r.top && (r.top-r.bottom) < 25) {
				r.items = append(r.items, l)
				if l.Rect.Bottom < r.bottom {
					r.bottom = l.Rect.Bottom
				}
				if l.Rect.Top > r.top {
					r.top = l.Rect.Top
				}
				placed = true
				break
			}
		}
		if !placed {
			rows = append(rows, row{bottom: l.Rect.Bottom, top: l.Rect.Top, items: []pdftext.Line{l}})
		}
	}

	ordered := make([]pdftext.Line, 0, len(out))
	for _, r := range rows {
		sort.SliceStable(r.items, func(i, j int) bool {
			return r.items[i].Rect.Left < r.items[j].Rect.Left
		})
		ordered = append(ordered, r.items...)
	}
	return ordered
}

func findIndexAfterTitle(lines []pdftext.Line, guessedTitle string) int {
	titleWords := normalizeTitleWords(guessedTitle)
	if len(titleWords) == 0 {
		return -1
	}

	for start := 0; start < len(lines); start++ {
		pos := 0
		end := start
		for end < len(lines) && pos < len(titleWords) {
			lw := normalizeTitleWords(lines[end].Text)
			if len(lw) == 0 {
				end++
				continue
			}
			if pos+len(lw) > len(titleWords) {
				break
			}
			matched := true
			for k, w := range lw {
				if titleWords[pos+k] != w {
					matched = false
					break
				}
			}
			if !matched {
				break
			}
			pos += len(lw)
			end++
		}
		if pos == len(titleWords) {
			return end
		}
	}

	// Fallback if GuessTitle joined hyphenated/letter-spaced words (e.g. "foo-" + "bar" -> "foobar").
	joinedTitle := strings.Join(titleWords, "")
	for start := 0; start < len(lines); start++ {
		var buf strings.Builder
		for end := start; end < len(lines) && end < start+8; end++ {
			for _, w := range normalizeTitleWords(lines[end].Text) {
				buf.WriteString(w)
			}
			cur := buf.String()
			if cur == joinedTitle {
				return end + 1
			}
			if !strings.HasPrefix(joinedTitle, cur) {
				break
			}
		}
	}
	return -1
}

func normalizeTitleWords(s string) []string {
	s = strings.TrimSpace(strings.TrimRight(s, "*∗⋆†‡§¶⋄"))
	if s == "" {
		return nil
	}
	parts := nonWordTokenRe.Split(strings.ToLower(s), -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func looksLikeProseSentence(text string) bool {
	words := strings.Fields(text)
	if len(words) >= 12 && !strings.Contains(text, ",") {
		return true
	}
	if len(words) >= 20 {
		return true
	}
	return len(words) >= 6 && strings.HasSuffix(strings.TrimSpace(text), ".") && !strings.Contains(text, ",")
}

func looksLikeAffiliationLine(text string) bool {
	if strings.Contains(text, "©") {
		return true
	}
	if strings.Contains(text, "@") && isEmailOrURLOnlyLine(text) {
		return true
	}
	return authorAffilWordRe.MatchString(text)
}

func cleanAuthorLineDecorations(text string) string {
	s := authorInlineEmailRe.ReplaceAllString(text, " ")
	s = authorURLRe.ReplaceAllString(s, " ")
	s = authorDanglingAcuteRe.ReplaceAllString(s, "")
	// Turn footnote markers into comma separators so "Ze Liu†* Yutong Lin†*" splits cleanly.
	s = authorSuperSymbolsRe.ReplaceAllString(s, ", ")
	s = authorGreekSuperRe.ReplaceAllString(s, "$1, ")
	s = authorTrailingDigitRe.ReplaceAllString(s, "$1, ")
	s = authorLeadingDigitRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := authorLeadingDigitRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		if strings.HasPrefix(match, ",") {
			return ", " + sub[1]
		}
		return sub[1]
	})
	// Collapse redundant commas left by replacement (e.g. "Foo, , Bar" -> "Foo, Bar").
	s = provider.CleanText(s)
	for strings.Contains(s, ", ,") {
		s = strings.ReplaceAll(s, ", ,", ",")
	}
	for strings.Contains(s, ",,") {
		s = strings.ReplaceAll(s, ",,", ",")
	}
	s = strings.ReplaceAll(s, " ,", ",")
	return strings.Trim(strings.TrimSpace(s), ",;")
}

func parseLocalAuthorList(raw string) []model.Creator {
	return parseLocalAuthorListOpts(raw, true)
}

func parseLocalAuthorListOpts(raw string, allowSpaceSplit bool) []model.Creator {
	s := provider.CleanText(raw)
	if s == "" {
		return nil
	}
	if authorJunkExactRe.MatchString(s) {
		return nil
	}

	major := authorJoinSepRe.Split(s, -1)
	var out []model.Creator
	seen := make(map[string]struct{})
	for _, chunk := range major {
		chunk = strings.Trim(strings.TrimSpace(chunk), ",;")
		if chunk == "" {
			continue
		}
		for _, commaCand := range splitCommaAuthorChunk(chunk) {
			cands := []string{commaCand}
			if allowSpaceSplit {
				cands = splitSpaceSeparatedAuthors(commaCand)
			}
			for _, candidate := range cands {
				if !isValidLocalAuthorName(candidate) {
					continue
				}
				cr := provider.SplitAuthorName(candidate, "")
				key := strings.ToLower(strings.TrimSpace(cr.Given + " " + cr.Family + " " + cr.Literal))
				if key == "" {
					continue
				}
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, cr)
				if len(out) >= maxLocalAuthors {
					return out
				}
			}
		}
	}
	return out
}

// splitSpaceSeparatedAuthors splits multi-author chunks that have no commas
// (e.g. "Kaiming He Xiangyu Zhang Shaoqing Ren Jian Sun") into individual names,
// while keeping single names with middle initials ("Quoc V. Le") or surname
// particles ("Laurens van der Maaten") intact.
func splitSpaceSeparatedAuthors(chunk string) []string {
	if strings.Contains(chunk, ",") {
		return []string{chunk}
	}
	words := strings.Fields(chunk)
	if len(words) < 4 {
		return []string{chunk}
	}
	if authorAffilWordRe.MatchString(chunk) || authorNonNamePunctRe.MatchString(chunk) {
		return []string{chunk}
	}

	hasParticle := false
	hasInitial := false
	for _, w := range words {
		if !isNameTokenWord(w) {
			return []string{chunk}
		}
		lw := strings.ToLower(strings.TrimRight(w, "."))
		if surnameParticles[lw] && w == strings.ToLower(w) {
			hasParticle = true
			continue
		}
		if authorInitialTokenRe.MatchString(w) {
			hasInitial = true
		}
		// Reject lowercase non-particle words (likely prose).
		firstRune := []rune(w)[0]
		if !unicode.IsUpper(firstRune) && !surnameParticles[lw] {
			return []string{chunk}
		}
	}

	if !hasParticle && !hasInitial {
		if len(words)%2 != 0 {
			return []string{chunk}
		}
		out := make([]string, 0, len(words)/2)
		for i := 0; i < len(words); i += 2 {
			out = append(out, words[i]+" "+words[i+1])
		}
		return out
	}

	// Greedily consume: Given [Initial.] [particles...] Family.
	var out []string
	i := 0
	for i < len(words) {
		if i+1 >= len(words) {
			return []string{chunk}
		}
		start := i
		i++ // Given
		for i < len(words) && authorInitialTokenRe.MatchString(words[i]) {
			i++
		}
		for i < len(words) && surnameParticles[strings.ToLower(words[i])] && words[i] == strings.ToLower(words[i]) {
			i++
		}
		if i >= len(words) {
			return []string{chunk}
		}
		i++ // Family
		out = append(out, strings.Join(words[start:i], " "))
	}
	if len(out) < 2 {
		return []string{chunk}
	}
	return out
}

func isNameTokenWord(w string) bool {
	if w == "" {
		return false
	}
	letters := 0
	for _, r := range w {
		if unicode.IsDigit(r) {
			return false
		}
		if unicode.IsLetter(r) {
			letters++
			continue
		}
		if r == '-' || r == '\'' || r == '’' || r == '.' {
			continue
		}
		return false
	}
	return letters > 0
}

func isCJKSingleTokenName(s string) bool {
	if strings.ContainsAny(s, " \t") {
		return false
	}
	hanCount := 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			hanCount++
			continue
		}
		if r == '·' || r == '-' {
			continue
		}
		return false
	}
	return hanCount >= 2 && hanCount <= 6
}

// splitCommaAuthorChunk distinguishes a list like "Alice Smith, Bob Jones"
// from a single "Family, Given" author like "Smith, Alice".
func splitCommaAuthorChunk(chunk string) []string {
	if !strings.Contains(chunk, ",") {
		return []string{chunk}
	}
	parts := strings.Split(chunk, ",")
	cleaned := make([]string, 0, len(parts))
	allMultiWordOrCJK := true
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		cleaned = append(cleaned, p)
		words := strings.Fields(p)
		if (len(words) < 2 && !isCJKSingleTokenName(p)) || authorSuffixTokenRe.MatchString(p) {
			allMultiWordOrCJK = false
		}
	}
	if len(cleaned) >= 2 && allMultiWordOrCJK {
		return cleaned
	}
	return []string{chunk}
}

func isValidLocalAuthorName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if authorJunkExactRe.MatchString(name) {
		return false
	}
	if authorNonNamePunctRe.MatchString(name) {
		return false
	}
	if authorAffilWordRe.MatchString(name) {
		return false
	}

	letters := 0
	for _, r := range name {
		if unicode.IsDigit(r) {
			return false
		}
		if unicode.IsLetter(r) {
			letters++
		}
	}
	if letters < 2 {
		return false
	}

	words := strings.Fields(name)
	if len(words) == 0 || len(words) > 6 {
		return false
	}
	return true
}

func extractLocalYear(page1 pdftext.Page, meta pdftext.DocumentMetadata, primaryArXiv string) int {
	maxYear := time.Now().Year() + 1
	if y := parseArXivYear(primaryArXiv, maxYear); y > 0 {
		return y
	}

	var candidates []string
	var footerCandidates []string
	if strings.TrimSpace(meta.Subject) != "" {
		candidates = append(candidates, meta.Subject)
	}
	inHeader := true
	headerCount := 0
	for _, line := range orderedPage1Lines(page1) {
		text := strings.TrimSpace(line.Text)
		if text == "" {
			continue
		}
		if inHeader {
			low := strings.ToLower(text)
			if strings.HasPrefix(low, "references") ||
				strings.HasPrefix(low, "abstract") ||
				strings.HasPrefix(low, "1.") ||
				strings.HasPrefix(low, "introduction") {
				inHeader = false
			} else {
				candidates = append(candidates, text)
				headerCount++
				if headerCount >= 20 {
					inHeader = false
				}
				continue
			}
		}
		if footerYearCueRe.MatchString(text) {
			footerCandidates = append(footerCandidates, text)
		}
	}
	candidates = append(candidates, footerCandidates...)
	if meta.XMP != nil && strings.TrimSpace(meta.XMP.Date) != "" {
		candidates = append(candidates, "published "+meta.XMP.Date)
	}

	for _, line := range candidates {
		cleaned := doiOrURLStripRe.ReplaceAllString(line, " ")
		if !reliableYearCueRe.MatchString(cleaned) {
			continue
		}
		matches := fourDigitYearRe.FindAllStringSubmatch(cleaned, -1)
		if len(matches) == 1 {
			if y, err := strconv.Atoi(matches[0][1]); err == nil && y >= 1950 && y <= maxYear {
				return y
			}
		}
	}
	return 0
}

func parseArXivYear(arxivID string, maxYear int) int {
	id := strings.TrimSpace(arxivID)
	if id == "" {
		return 0
	}
	// Strip category prefix from old-style arXiv IDs (e.g. "hep-th/9901001" -> "9901001").
	if idx := strings.LastIndex(id, "/"); idx >= 0 {
		id = id[idx+1:]
	}
	if len(id) < 4 {
		return 0
	}
	for i := 0; i < 4; i++ {
		if id[i] < '0' || id[i] > '9' {
			return 0
		}
	}
	yy, err := strconv.Atoi(id[:2])
	if err != nil {
		return 0
	}
	var year int
	if yy >= 91 {
		year = 1900 + yy
	} else {
		year = 2000 + yy
	}
	if year < 1991 || year > maxYear {
		return 0
	}
	return year
}

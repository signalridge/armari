package parse

import (
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file holds the pure text clean-up passes of the builtin parser. PDFium
// output has three recurring defects that hurt search quality:
//
//   - a line-end hyphen is emitted as U+FFFE (or U+00AD) in the middle of the
//     word, with the line break already removed ("transduc\ufffetion");
//   - running headers, footers and page numbers repeat on most pages;
//   - the reference list is indexed as body text.
//
// The passes operate on per-page line slices ([]string, one entry per visual
// line, "" for a blank paragraph break).

const (
	// edgeLineWindow is how many non-blank lines at the top and at the bottom
	// of a page are candidates for a running header or footer.
	edgeLineWindow = 3
	// edgeMinPages is the minimum number of pages a normalised edge line must
	// repeat on, and edgeMinShare the minimum share of all pages.
	edgeMinPages = 3
	edgeMinShare = 0.3
	// edgeMaxLineLen caps the length of a line considered a running header.
	edgeMaxLineLen = 120
)

const (
	hyphenFFFE = '\ufffe'
	softHyphen = '\u00ad'
	hyphenSTX  = '\x02'
)

func isBreakMarker(r rune) bool {
	return r == hyphenFFFE || r == softHyphen || r == hyphenSTX
}

// stripControlChars removes stray C0 control characters (other than \t, \n, and
// PDFium's U+0002 soft-hyphen marker) and U+FFFF (P1-5).
func stripControlChars(s string) string {
	hasCtrl := false
	for _, r := range s {
		if r == '\uffff' || (r < 32 && r != '\t' && r != '\n' && r != hyphenSTX) {
			hasCtrl = true
			break
		}
	}
	if !hasCtrl {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r == '\uffff' || (r < 32 && r != '\t' && r != '\n' && r != hyphenSTX) {
			return -1
		}
		return r
	}, s)
}

var (
	digitRunRe   = regexp.MustCompile(`[0-9]+`)
	spaceRunRe   = regexp.MustCompile(`\s+`)
	wordRunRe    = regexp.MustCompile(`[\p{L}\p{N}]+`)
	hyphenWordRe = regexp.MustCompile(`[\p{L}\p{N}]+(?:-[\p{L}\p{N}]+)+`)
	// refHeadingRe matches a whole-line reference heading, optionally numbered
	// ("7 References", "VII. REFERENCES"). Trailing punctuation is not allowed,
	// so "a reference." and "Reference:" table labels do not match.
	refHeadingRe = regexp.MustCompile(`^(?:(?:[0-9]+|[A-Z]|[IVXL]+)[.)]?\s+)?(?:References?|REFERENCES?|Bibliography|BIBLIOGRAPHY|Works Cited|Literature Cited|参考文献)$`)
	// explicitPluralRefHeadingRe matches unambiguous section-level reference titles
	// (excluding singular "Reference", which can appear as a table header).
	explicitPluralRefHeadingRe = regexp.MustCompile(`^(?:(?:[0-9]+|[A-Z]|[IVXL]+)[.)]?\s+)?(?:References|REFERENCES|Bibliography|BIBLIOGRAPHY|Works Cited|Literature Cited|参考文献)$`)
	// appendixRe matches an appendix heading in any common form, including a
	// letter or number prefix ("A. Appendix", "10 APPENDIX").
	appendixRe = regexp.MustCompile(`(?i)^(?:(?:[0-9]+|[A-Z]|[IVXL]+)[.)]?\s+)?(?:appendix|appendices|supplementary\s+(?:material|information)|supplemental\s+material)\b`)
	// annexHeadingRe matches a short letter-enumerated heading ("A Extended
	// derivations", "B.1 Datasets") that follows the reference list.
	annexHeadingRe = regexp.MustCompile(`^[A-H](?:\.[0-9]+)*\.?\s+\p{Lu}`)
	yearRe         = regexp.MustCompile(`\b(?:19|20)[0-9]{2}\b`)
	refEntryRe     = regexp.MustCompile(`^\[[0-9]+\]|^[0-9]{1,3}[.)]\s|(?i:arxiv|doi:|proceedings|et al\.|\bpp\.|journal|conference)`)
)

// normalizeEdgeLine reduces a header/footer candidate to a key that is stable
// across pages: lowercase, digit runs collapsed to "#", whitespace collapsed.
func normalizeEdgeLine(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = digitRunRe.ReplaceAllString(s, "#")
	s = spaceRunRe.ReplaceAllString(s, " ")
	return s
}

// stripRunningEdges removes lines that repeat at the top or bottom of at least
// max(edgeMinPages, edgeMinShare of all pages) pages after page-number
// normalisation. Pages are modified in place and returned.
func stripRunningEdges(pages [][]string) [][]string {
	n := len(pages)
	if n < edgeMinPages {
		return pages
	}
	threshold := int(math.Ceil(edgeMinShare * float64(n)))
	if threshold < edgeMinPages {
		threshold = edgeMinPages
	}

	edgeIdx := func(lines []string) []int {
		var nonBlank []int
		for i, l := range lines {
			if strings.TrimSpace(l) != "" {
				nonBlank = append(nonBlank, i)
			}
		}
		var out []int
		for k, idx := range nonBlank {
			if k < edgeLineWindow || k >= len(nonBlank)-edgeLineWindow {
				out = append(out, idx)
			}
		}
		return out
	}

	counts := map[string]int{}
	for _, lines := range pages {
		seen := map[string]struct{}{}
		for _, i := range edgeIdx(lines) {
			if utf8.RuneCountInString(lines[i]) > edgeMaxLineLen {
				continue
			}
			key := normalizeEdgeLine(lines[i])
			if key == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			counts[key]++
		}
	}

	for p, lines := range pages {
		drop := map[int]struct{}{}
		for _, i := range edgeIdx(lines) {
			if utf8.RuneCountInString(lines[i]) > edgeMaxLineLen {
				continue
			}
			if counts[normalizeEdgeLine(lines[i])] >= threshold {
				drop[i] = struct{}{}
			}
		}
		if len(drop) == 0 {
			continue
		}
		kept := lines[:0:0]
		for i, l := range lines {
			if _, ok := drop[i]; !ok {
				kept = append(kept, l)
			}
		}
		pages[p] = kept
	}
	return pages
}

// hyphenVocab records the words of one document so a line-end hyphen can be
// resolved by evidence: if the joined word occurs elsewhere the break was
// inside a word; if the hyphenated compound occurs elsewhere it is a compound.
type hyphenVocab struct {
	words     map[string]struct{}
	compounds map[string]struct{}
}

func buildHyphenVocab(pages [][]string) hyphenVocab {
	v := hyphenVocab{words: map[string]struct{}{}, compounds: map[string]struct{}{}}
	for _, lines := range pages {
		for _, l := range lines {
			// The marker is replaced by NUL so the two halves of a split word
			// are separate runs; lookups use joined forms, so fragments are inert.
			l = strings.Map(func(r rune) rune {
				if isBreakMarker(r) {
					return '\x00'
				}
				return r
			}, l)
			for _, w := range wordRunRe.FindAllString(l, -1) {
				v.words[strings.ToLower(w)] = struct{}{}
			}
			for _, w := range hyphenWordRe.FindAllString(l, -1) {
				v.compounds[strings.ToLower(w)] = struct{}{}
			}
		}
	}
	return v
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

// resolveBreak decides how to rejoin the two halves of a word split by a
// line-end hyphen marker: the joined word, or left-right with a real hyphen.
func (v hyphenVocab) resolveBreak(left, right string) string {
	joined := left + right
	hyph := left + "-" + right
	if _, ok := v.words[strings.ToLower(joined)]; ok {
		return joined
	}
	if _, ok := v.compounds[strings.ToLower(hyph)]; ok {
		return hyph
	}
	first, _ := utf8.DecodeRuneInString(right)
	if unicode.IsUpper(first) || unicode.IsDigit(first) {
		return hyph
	}
	// No evidence: follow pdf.js and treat a break before a lowercase fragment
	// as a hyphenation point, so the indexed text keeps whole words.
	return joined
}

// repairBreakMarkers rewrites every U+FFFE / U+00AD / U+0002 in line. A marker
// between two word characters is resolved with the vocabulary; any other marker
// is dropped.
func (v hyphenVocab) repairBreakMarkers(line string) string {
	line = stripControlChars(line)
	if !strings.ContainsRune(line, hyphenFFFE) && !strings.ContainsRune(line, softHyphen) && !strings.ContainsRune(line, hyphenSTX) {
		return line
	}
	rs := []rune(line)
	var out []rune
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if !isBreakMarker(r) {
			out = append(out, r)
			continue
		}
		// Collect the run of word characters on both sides.
		ls := len(out)
		for ls > 0 && isWordRune(out[ls-1]) {
			ls--
		}
		left := string(out[ls:])
		re := i + 1
		for re < len(rs) && isWordRune(rs[re]) {
			re++
		}
		right := string(rs[i+1 : re])
		if left == "" || right == "" {
			continue // dangling marker: drop it
		}
		// Break markers inside the right half are resolved on their own turn;
		// only the first half-word is consumed here.
		out = append(out[:ls], []rune(v.resolveBreak(left, right))...)
		i = re - 1
	}
	return string(out)
}

// repairLineBreakHyphens resolves U+FFFE / U+00AD / U+0002 in all pages. A
// marker at the very end of a line is joined with the next non-blank line of
// the page first.
func repairLineBreakHyphens(pages [][]string) [][]string {
	for p, lines := range pages {
		merged := lines[:0:0]
		for i := 0; i < len(lines); i++ {
			l := stripControlChars(lines[i])
			for {
				t := strings.TrimRight(l, " \t")
				lastR, _ := utf8.DecodeLastRuneInString(t)
				if isBreakMarker(lastR) && i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
					l = t + strings.TrimLeft(stripControlChars(lines[i+1]), " \t")
					i++
					continue
				}
				break
			}
			merged = append(merged, l)
		}
		pages[p] = merged
	}
	v := buildHyphenVocab(pages)
	for p, lines := range pages {
		for i, l := range lines {
			pages[p][i] = v.repairBreakMarkers(l)
		}
	}
	return pages
}

// referenceMarks returns, per page and line, whether the line belongs to the
// trailing reference list. The list starts at the first standalone reference
// heading (followed by entry-like lines) after the first tenth of the
// document. It ends at an
// appendix or short letter-enumerated heading, or at the first page on which
// too few lines look like reference entries.
func referenceMarks(pages [][]string) [][]bool {
	marks := make([][]bool, len(pages))
	for p := range pages {
		marks[p] = make([]bool, len(pages[p]))
	}
	minPage := len(pages) / 10
	inRefs := false
	for p, lines := range pages {
		if !inRefs && p < minPage {
			continue
		}
		if inRefs && !pageLooksLikeReferences(lines) {
			inRefs = false
		}
		for i, l := range lines {
			t := strings.TrimSpace(l)
			if !inRefs {
				if refHeadingRe.MatchString(t) && (explicitPluralRefHeadingRe.MatchString(t) || entryFollows(pages, p, i+1)) {
					inRefs = true
					marks[p][i] = true
				}
				continue
			}
			if isAnnexHeading(t) {
				inRefs = false
				continue
			}
			marks[p][i] = true
		}
	}
	return marks
}

func isAnnexHeading(t string) bool {
	if appendixRe.MatchString(t) {
		return true
	}
	n := utf8.RuneCountInString(t)
	return n <= 80 && annexHeadingRe.MatchString(t) &&
		!strings.HasSuffix(t, ".") && !strings.HasSuffix(t, ",") &&
		!strings.Contains(t, ",") && !yearRe.MatchString(t)
}

func isRefLikeLine(t string) bool {
	return yearRe.MatchString(t) || refEntryRe.MatchString(t)
}

// entryFollows reports whether a reference-like line appears within the next
// 1500 runes (spanning into the next page when a heading sits near the bottom),
// so long multi-author first citations (e.g. 31 co-authors) are not missed (P2-22).
func entryFollows(pages [][]string, pageIdx, from int) bool {
	const lookaheadRunes = 1500
	chars := 0
	for p := pageIdx; p < len(pages) && p <= pageIdx+1 && chars < lookaheadRunes; p++ {
		start := 0
		if p == pageIdx {
			start = from
		}
		for i := start; i < len(pages[p]) && chars < lookaheadRunes; i++ {
			t := strings.TrimSpace(pages[p][i])
			if t == "" {
				continue
			}
			if isRefLikeLine(t) {
				return true
			}
			chars += utf8.RuneCountInString(t) + 1
		}
	}
	return false
}

// pageLooksLikeReferences is the backstop that bounds the reference region: a
// page continues it when at least one in eight non-blank lines (and at least
// one line) looks like a reference entry, accommodating long multi-author entries.
func pageLooksLikeReferences(lines []string) bool {
	total, refLike := 0, 0
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		total++
		if isRefLikeLine(t) {
			refLike++
		}
	}
	if total == 0 {
		return true
	}
	return refLike >= 1 && refLike*8 >= total
}

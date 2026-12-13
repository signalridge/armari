package scrape

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/signalridge/armari/internal/domain/ident"
)

const (
	// DefaultIdentifierCrossCheckThreshold is the minimum similarity required
	// between a returned title and page-1 clues to accept an identifier match.
	DefaultIdentifierCrossCheckThreshold = 0.72

	// DefaultTitleSearchThreshold is the minimum similarity required to
	// auto-accept a title-search match (below this, mark needs_review).
	DefaultTitleSearchThreshold = 0.82
)

var ligatureReplacer = strings.NewReplacer(
	"\u00ad", "", // soft hyphen
	"ﬀ", "ff",
	"ﬁ", "fi",
	"ﬂ", "fl",
	"ﬃ", "ffi",
	"ﬄ", "ffl",
	"ﬅ", "ft",
	"ﬆ", "st",
	"–", "-",
	"—", "-",
	"‐", "-",
	"−", "-",
	"’", "'",
	"‘", "'",
	"“", "\"",
	"”", "\"",
)

// NormalizeTitle normalizes a title for comparison by resolving compatibility
// glyphs and ligatures, stripping combining diacritics, lowercasing, removing
// punctuation, and collapsing whitespace.
func NormalizeTitle(s string) string {
	if s == "" {
		return ""
	}
	s = ligatureReplacer.Replace(s)
	// Join hyphenated line breaks before replacing punctuation.
	s = dehyphenateLineBreaks(s)
	s = norm.NFKD.String(s)

	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		r = unicode.ToLower(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func dehyphenateLineBreaks(s string) string {
	if !strings.ContainsRune(s, '\n') {
		return s
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var b strings.Builder
	for i, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if i > 0 && b.Len() > 0 {
			prev := b.String()
			if strings.HasSuffix(prev, "-") && !strings.HasSuffix(prev, " -") && !strings.HasSuffix(prev, "--") {
				// Drop trailing '-' and join directly with next line's leading non-space.
				cur := strings.TrimSuffix(prev, "-")
				b.Reset()
				b.WriteString(cur)
				b.WriteString(strings.TrimLeft(trimmed, " \t"))
				continue
			}
			b.WriteByte(' ')
		}
		b.WriteString(strings.TrimLeft(trimmed, " \t"))
	}
	return b.String()
}

// TitleSimilarity computes a [0, 1] similarity score between two titles.
func TitleSimilarity(a, b string) float64 {
	na := NormalizeTitle(a)
	nb := NormalizeTitle(b)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1.0
	}

	// Check normalized compact form (ignoring spaces/hyphens differences like "pre training" vs "pretraining").
	ca := strings.ReplaceAll(na, " ", "")
	cb := strings.ReplaceAll(nb, " ", "")
	if ca == cb {
		return 0.98
	}

	charSim := normalizedLevenshtein(na, nb)
	compactSim := normalizedLevenshtein(ca, cb)
	if compactSim > charSim {
		charSim = compactSim
	}

	tokA := strings.Fields(na)
	tokB := strings.Fields(nb)
	tokSim := tokenF1(tokA, tokB)

	score := 0.5*charSim + 0.5*tokSim

	// Subtitle truncation handling: if one title is a substantial prefix of the
	// other (at least 4 tokens and >= 24 chars), avoid heavily penalizing an
	// omitted subtitle while keeping exact matches strictly higher.
	shorter, longer := na, nb
	shorterToks := tokA
	if len(nb) < len(na) {
		shorter, longer = nb, na
		shorterToks = tokB
	}
	if len(shorterToks) >= 4 && len(shorter) >= 24 && strings.HasPrefix(longer, shorter+" ") {
		if score < 0.88 {
			score = 0.88
		}
	}

	return score
}

// TitleMatchesFirstPage cross-checks returnedTitle against a PDF's guessed title
// and first-page text (spec.md §6.2).
func TitleMatchesFirstPage(returnedTitle, guessedTitle, firstPageText string, threshold float64) (float64, bool) {
	if threshold <= 0 {
		threshold = DefaultIdentifierCrossCheckThreshold
	}
	normRet := NormalizeTitle(returnedTitle)
	if normRet == "" {
		return 0, false
	}

	best := 0.0
	if strings.TrimSpace(guessedTitle) != "" {
		sim := TitleSimilarity(returnedTitle, guessedTitle)
		if sim > best {
			best = sim
		}
		if sim >= threshold {
			return sim, true
		}
	}

	// Also check the top portion of firstPageText (before any References heading)
	// in case GuessTitle missed or truncated a multi-line title.
	if strings.TrimSpace(firstPageText) != "" {
		topText := topFirstPagePortion(firstPageText)
		pageScore := titleInTextScore(normRet, topText)
		// If GuessTitle produced a substantial different title (>= 3 tokens) and
		// disagreed strongly (< 0.35), require a very strong top-of-page match
		// so a cited paper title near the top cannot falsely validate a wrong DOI.
		guessedToks := strings.Fields(NormalizeTitle(guessedTitle))
		if len(guessedToks) >= 3 && best < 0.35 {
			// Only override a disagreeing GuessTitle if exact title appears in the
			// very top header region (first 600 chars) before body prose.
			veryTop := firstChars(topText, 600)
			if s := titleInTextScore(normRet, veryTop); s >= 0.95 {
				return s, true
			}
			return best, false
		}
		if pageScore > best {
			best = pageScore
		}
	}

	return best, best >= threshold
}

func topFirstPagePortion(firstPageText string) string {
	s := firstPageText
	if refOff := ident.ReferencesOffset(s); refOff >= 0 {
		s = s[:refOff]
	}
	// Limit to the upper ~45% of page 1 text (minimum 1200 bytes) to avoid
	// matching cited titles discussed in later paragraphs or footnotes.
	limit := len(s) * 45 / 100
	if limit < 1200 {
		limit = 1200
	}
	if limit > len(s) {
		limit = len(s)
	}
	return s[:limit]
}

func firstChars(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}

func titleInTextScore(normTitle, rawText string) float64 {
	if normTitle == "" || rawText == "" {
		return 0
	}
	normText := NormalizeTitle(rawText)
	if normText == "" {
		return 0
	}

	titleToks := strings.Fields(normTitle)
	if len(titleToks) == 0 {
		return 0
	}

	// Guard against very short generic titles matching random body phrases.
	if len(titleToks) <= 2 && len(normTitle) < 14 {
		if strings.Contains(" "+normText+" ", " "+normTitle+" ") {
			return 0.78
		}
		return 0
	}

	if strings.Contains(normText, normTitle) {
		return 1.0
	}

	// Compact substring check (handles spaces lost in PDF glyph extraction).
	compactTitle := strings.ReplaceAll(normTitle, " ", "")
	compactText := strings.ReplaceAll(normText, " ", "")
	if len(compactTitle) >= 16 && strings.Contains(compactText, compactTitle) {
		return 0.95
	}

	// Sliding window token recall + order check across page tokens.
	pageToks := strings.Fields(normText)
	if len(pageToks) == 0 {
		return 0
	}
	titleSet := make(map[string]int, len(titleToks))
	for _, t := range titleToks {
		titleSet[t]++
	}

	winSize := len(titleToks) + 4
	if winSize > len(pageToks) {
		winSize = len(pageToks)
	}

	best := 0.0
	for start := 0; start+winSize <= len(pageToks); start++ {
		window := pageToks[start : start+winSize]
		matched := orderedTokenMatches(titleToks, window)
		recall := float64(matched) / float64(len(titleToks))
		if recall > best {
			best = recall
			if best >= 0.999 {
				return 1.0
			}
		}
	}
	if len(pageToks) < winSize {
		matched := orderedTokenMatches(titleToks, pageToks)
		best = float64(matched) / float64(len(titleToks))
	}
	return best
}

func orderedTokenMatches(pattern, window []string) int {
	pIdx := 0
	for _, tok := range window {
		if pIdx < len(pattern) && tok == pattern[pIdx] {
			pIdx++
		}
	}
	// Also allow minor out-of-order / merged tokens if strict order fell short.
	if pIdx == len(pattern) {
		return pIdx
	}
	counts := make(map[string]int, len(pattern))
	for _, t := range pattern {
		counts[t]++
	}
	bag := 0
	for _, tok := range window {
		if counts[tok] > 0 {
			counts[tok]--
			bag++
		}
	}
	// Slight penalty when tokens are not in exact order.
	weightedBag := int(float64(bag) * 0.9)
	if pIdx > weightedBag {
		return pIdx
	}
	return weightedBag
}

func tokenF1(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	countsA := make(map[string]int, len(a))
	for _, t := range a {
		countsA[t]++
	}
	overlap := 0
	for _, t := range b {
		if countsA[t] > 0 {
			countsA[t]--
			overlap++
		}
	}
	if overlap == 0 {
		return 0
	}
	prec := float64(overlap) / float64(len(a))
	rec := float64(overlap) / float64(len(b))
	return 2 * prec * rec / (prec + rec)
}

func normalizedLevenshtein(a, b string) float64 {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 && lb == 0 {
		return 1.0
	}
	if la == 0 || lb == 0 {
		return 0.0
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			ins := curr[j-1] + 1
			del := prev[j] + 1
			sub := prev[j-1] + cost
			m := ins
			if del < m {
				m = del
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	maxLen := la
	if lb > maxLen {
		maxLen = lb
	}
	return 1.0 - float64(prev[lb])/float64(maxLen)
}

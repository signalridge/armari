package search

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

func buildChunkLocator(
	chunkID int64,
	attachmentID sql.NullString,
	sha256 string,
	pageStart sql.NullInt64,
	rawRects sql.NullString,
	quote string,
) (*model.Locator, error) {
	if !attachmentID.Valid || attachmentID.String == "" {
		return nil, nil
	}
	var entries []docjson.PageRect
	if rawRects.Valid {
		var err error
		entries, err = docjson.ParseChunkRects(rawRects.String)
		if err != nil {
			return nil, fmt.Errorf("search: chunk %d: %w", chunkID, err)
		}
	}
	var ps *int
	if pageStart.Valid {
		v := int(pageStart.Int64)
		ps = &v
	}
	return docjson.BuildChunkLocator(docjson.ChunkLocatorOptions{
		AttachmentID:     attachmentID.String,
		SHA256:           sha256,
		PageStart:        ps,
		Rects:            entries,
		Quote:            quote,
		MaxQuoteRunes:    200,
		FallbackAllRects: false,
	}), nil
}

type foldedText struct {
	runes   []rune
	origIdx []int
}

func foldRunes(runes []rune) foldedText {
	out := foldedText{
		runes:   make([]rune, 0, len(runes)),
		origIdx: make([]int, 0, len(runes)),
	}
	for i, r := range runes {
		// Apply NFKC then NFD so compatibility characters (ligatures, fullwidth)
		// and precomposed accents normalize identically to FTS5 unicode61 remove_diacritics 2.
		decomposed := norm.NFD.String(norm.NFKC.String(string(r)))
		for _, dr := range decomposed {
			if unicode.Is(unicode.Mn, dr) {
				continue
			}
			out.runes = append(out.runes, unicode.ToLower(dr))
			out.origIdx = append(out.origIdx, i)
		}
	}
	if keep := cjkGapKeep(out.runes); keep != nil {
		runes, idx := out.runes[:0], out.origIdx[:0]
		for i, k := range keep {
			if k {
				runes = append(runes, out.runes[i])
				idx = append(idx, out.origIdx[i])
			}
		}
		out.runes, out.origIdx = runes, idx
	}
	return out
}

func foldQueryString(s string) []rune {
	decomposed := norm.NFD.String(norm.NFKC.String(s))
	out := make([]rune, 0, len(decomposed))
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		out = append(out, unicode.ToLower(r))
	}
	keep := cjkGapKeep(out)
	if keep == nil {
		return out
	}
	kept := out[:0]
	for i, r := range out {
		if keep[i] {
			kept = append(kept, r)
		}
	}
	return kept
}

// cjkGapKeep marks which runes survive removal of whitespace that sits between
// two CJK runes (the same rule as ftsindex.IndexText, so a PDF line wrap inside
// a word does not stop the hit from being highlighted). It returns nil when
// nothing is removed.
func cjkGapKeep(runes []rune) []bool {
	var keep []bool
	lastCJK := false
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if unicode.IsSpace(r) && lastCJK {
			j := i
			for j < len(runes) && unicode.IsSpace(runes[j]) {
				j++
			}
			if j < len(runes) && ftsindex.IsCJK(runes[j]) {
				if keep == nil {
					keep = make([]bool, len(runes))
					for k := 0; k < i; k++ {
						keep[k] = true
					}
				}
				i = j - 1
				continue
			}
		}
		if keep != nil {
			keep[i] = true
		}
		lastCJK = ftsindex.IsCJK(r)
	}
	return keep
}

func isTokenChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

type subTerm struct {
	folded []rune
	isCJK  bool
	phrase bool
	termID int
}

// expandHighlightTerms splits mixed CJK/non-CJK terms and multi-word non-phrase
// terms into searchable sub-terms while retaining termID for diversity scoring.
func expandHighlightTerms(terms []HighlightTerm) []subTerm {
	var out []subTerm
	for termID, t := range terms {
		s := strings.TrimSpace(t.Text)
		if s == "" {
			continue
		}
		if t.Phrase {
			f := foldQueryString(s)
			if len(f) > 0 {
				out = append(out, subTerm{
					folded: f,
					isCJK:  containsCJK(f),
					phrase: true,
					termID: termID,
				})
			}
			continue
		}

		// Split on CJK / non-CJK boundaries, and whitespace for non-CJK parts.
		var cjkBuf []rune
		var nonCJKBuf strings.Builder
		flushCJK := func() {
			if len(cjkBuf) == 0 {
				return
			}
			f := foldQueryString(string(cjkBuf))
			if len(f) > 0 {
				out = append(out, subTerm{
					folded: f,
					isCJK:  true,
					termID: termID,
				})
			}
			cjkBuf = cjkBuf[:0]
		}
		flushNonCJK := func() {
			if nonCJKBuf.Len() == 0 {
				return
			}
			for _, field := range strings.Fields(nonCJKBuf.String()) {
				f := foldQueryString(field)
				if len(f) > 0 {
					out = append(out, subTerm{
						folded: f,
						isCJK:  false,
						termID: termID,
					})
				}
			}
			nonCJKBuf.Reset()
		}

		for _, r := range s {
			if ftsindex.IsCJK(r) {
				flushNonCJK()
				cjkBuf = append(cjkBuf, r)
			} else {
				flushCJK()
				nonCJKBuf.WriteRune(r)
			}
		}
		flushCJK()
		flushNonCJK()
	}
	return out
}

func containsCJK(runes []rune) bool {
	for _, r := range runes {
		if ftsindex.IsCJK(r) {
			return true
		}
	}
	return false
}

type termMatch struct {
	start  int // original rune start (inclusive)
	end    int // original rune end (exclusive)
	termID int
}

func findMatches(origRunes []rune, ft foldedText, sub subTerm) []termMatch {
	n := len(sub.folded)
	if n == 0 || len(ft.runes) < n {
		return nil
	}

	var matches []termMatch
	for i := 0; i <= len(ft.runes)-n; i++ {
		if i > 0 && ft.origIdx[i] == ft.origIdx[i-1] {
			continue
		}
		matched := true
		for j := 0; j < n; j++ {
			if ft.runes[i+j] != sub.folded[j] {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		endFolded := i + n
		if endFolded < len(ft.runes) && ft.origIdx[endFolded] == ft.origIdx[endFolded-1] {
			continue
		}

		origStart := ft.origIdx[i]
		origEnd := ft.origIdx[endFolded-1] + 1

		// Require token boundaries for non-CJK non-phrase single words so "art" does not match "start".
		if !sub.isCJK && !sub.phrase {
			if origStart > 0 && isTokenChar(origRunes[origStart-1]) && !ftsindex.IsCJK(origRunes[origStart-1]) {
				continue
			}
			if origEnd < len(origRunes) && isTokenChar(origRunes[origEnd]) && !ftsindex.IsCJK(origRunes[origEnd]) {
				continue
			}
		}

		matches = append(matches, termMatch{
			start:  origStart,
			end:    origEnd,
			termID: sub.termID,
		})
	}
	return matches
}

// BuildSnippet builds an excerpt of at most maxRunes (plus ellipsis markers if
// clipped) from text, centered on the densest cluster of matched terms, and
// returns rune-offset Highlights into the resulting Snippet.Text.
func BuildSnippet(text string, terms []HighlightTerm, maxRunes int) Snippet {
	if maxRunes <= 0 {
		maxRunes = defaultSnippetMaxRunes
	}

	origRunes := []rune(text)
	if len(origRunes) == 0 {
		return Snippet{}
	}

	subTerms := expandHighlightTerms(terms)
	var rawMatches []termMatch
	if len(subTerms) > 0 {
		ft := foldRunes(origRunes)
		for _, sub := range subTerms {
			rawMatches = append(rawMatches, findMatches(origRunes, ft, sub)...)
		}
	}

	sort.Slice(rawMatches, func(i, j int) bool {
		if rawMatches[i].start != rawMatches[j].start {
			return rawMatches[i].start < rawMatches[j].start
		}
		return rawMatches[i].end > rawMatches[j].end
	})

	// Choose window [winStart, winEnd) in origRunes.
	winStart, winEnd := chooseSnippetWindow(origRunes, rawMatches, maxRunes)

	var b strings.Builder
	prefixOffset := 0
	if winStart > 0 {
		b.WriteRune('…')
		prefixOffset = 1
	}
	b.WriteString(string(origRunes[winStart:winEnd]))
	if winEnd < len(origRunes) {
		b.WriteRune('…')
	}

	var intervals [][2]int
	for _, m := range rawMatches {
		if m.end <= winStart || m.start >= winEnd {
			continue
		}
		s := max(m.start, winStart) - winStart + prefixOffset
		e := min(m.end, winEnd) - winStart + prefixOffset
		if s < e {
			intervals = append(intervals, [2]int{s, e})
		}
	}
	merged := mergeHighlightIntervals(intervals)

	return Snippet{
		Text:       b.String(),
		Highlights: merged,
	}
}

// ComputeTextHighlights returns merged rune-offset [start, end) intervals in
// text matching terms without truncating text.
func ComputeTextHighlights(text string, terms []HighlightTerm) [][2]int {
	origRunes := []rune(text)
	if len(origRunes) == 0 || len(terms) == 0 {
		return nil
	}
	subTerms := expandHighlightTerms(terms)
	if len(subTerms) == 0 {
		return nil
	}
	ft := foldRunes(origRunes)
	var intervals [][2]int
	for _, sub := range subTerms {
		for _, m := range findMatches(origRunes, ft, sub) {
			if m.start < m.end {
				intervals = append(intervals, [2]int{m.start, m.end})
			}
		}
	}
	return mergeHighlightIntervals(intervals)
}

func chooseSnippetWindow(origRunes []rune, matches []termMatch, maxRunes int) (int, int) {
	n := len(origRunes)
	if n <= maxRunes {
		return 0, n
	}

	if len(matches) == 0 {
		end := snapWindowEnd(origRunes, 0, maxRunes)
		return 0, end
	}

	// Score candidate windows anchored shortly before each match.
	bestDistinct := -1
	bestCount := -1
	bestStart := 0
	bestEnd := maxRunes

	leadContext := maxRunes / 5
	if leadContext > 48 {
		leadContext = 48
	}

	for _, anchor := range matches {
		ws := anchor.start - leadContext
		if ws < 0 {
			ws = 0
		}
		we := ws + maxRunes
		if we > n {
			we = n
			ws = max(0, we-maxRunes)
		}

		seen := make(map[int]struct{})
		count := 0
		for _, m := range matches {
			if m.start >= ws && m.end <= we {
				seen[m.termID] = struct{}{}
				count++
			}
		}
		if len(seen) > bestDistinct || (len(seen) == bestDistinct && count > bestCount) {
			bestDistinct = len(seen)
			bestCount = count
			bestStart = ws
			bestEnd = we
		}
	}

	if bestStart > 0 {
		bestStart = snapWindowStart(origRunes, bestStart, matches)
		bestEnd = min(n, bestStart+maxRunes)
	}
	if bestEnd < n {
		bestEnd = snapWindowEnd(origRunes, bestStart, bestEnd)
	}
	if bestEnd <= bestStart {
		return 0, min(n, maxRunes)
	}
	return bestStart, bestEnd
}

func snapWindowStart(runes []rune, start int, matches []termMatch) int {
	if start <= 0 {
		return 0
	}
	// Do not advance past the earliest match inside the window.
	limit := len(runes)
	for _, m := range matches {
		if m.start >= start && m.start < limit {
			limit = m.start
			break
		}
	}
	maxAdvance := min(start+16, limit)
	for i := start; i < maxAdvance; i++ {
		if unicode.IsSpace(runes[i]) {
			if i+1 <= limit {
				return i + 1
			}
			break
		}
	}
	return start
}

func snapWindowEnd(runes []rune, start, end int) int {
	if end >= len(runes) {
		return len(runes)
	}
	minEnd := max(start+1, end-24)
	for i := end; i > minEnd; i-- {
		if unicode.IsSpace(runes[i-1]) {
			trimmed := strings.TrimRightFunc(string(runes[start:i]), unicode.IsSpace)
			if trimmed != "" {
				return start + utf8.RuneCountInString(trimmed)
			}
		}
	}
	return end
}

func mergeHighlightIntervals(intervals [][2]int) [][2]int {
	if len(intervals) == 0 {
		return nil
	}
	sort.Slice(intervals, func(i, j int) bool {
		if intervals[i][0] != intervals[j][0] {
			return intervals[i][0] < intervals[j][0]
		}
		return intervals[i][1] < intervals[j][1]
	})

	out := make([][2]int, 0, len(intervals))
	cur := intervals[0]
	for _, iv := range intervals[1:] {
		if iv[0] <= cur[1] {
			if iv[1] > cur[1] {
				cur[1] = iv[1]
			}
		} else {
			out = append(out, cur)
			cur = iv
		}
	}
	out = append(out, cur)
	return out
}

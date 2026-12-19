package search

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/paperdoc"
)

const (
	bm25K1          = 1.2
	bm25B           = 0.75
	headingDiscount = 0.5
	phraseBonus     = 1.25
	titleL2Boost    = 1.5
)

type rawPaperDoc struct {
	seq          int64
	attachmentID string
	paperID      string
	sha256       string
	outlineJSON  string
	textZ        []byte
}

type scoredBlock struct {
	lineIdx   int
	byteOff   int
	byteLen   int
	isHeading bool
	hasPhrase bool
	dl        int
	tfs       []uint16
	score     float64
}

type scoredDoc struct {
	seq          int64
	attachmentID string
	paperID      string
	sha256       string
	outline      docjson.Outline
	text         string
	blocks       []scoredBlock
	maxScore     float64
}

type l2Result struct {
	docsByPaper map[string][]*scoredDoc
	paperScores map[string]float64
	rankedIDs   []string
	matcher     *l2QueryMatcher
	idf         []float64
	avgDL       float64
}

type l2Term struct {
	asciiWord   string // non-empty when pure ASCII single non-phrase word (lowercase)
	asciiAnchor string // lowercase ASCII substring anchor for fast prefilter before NFKC
	sub         subTerm
	isPhrase    bool
}

type l2QueryMatcher struct {
	terms         []l2Term
	allASCIIWords bool
	allHaveAnchor bool
	allCJK        bool
}

func newL2QueryMatcher(terms []HighlightTerm) *l2QueryMatcher {
	subs := expandHighlightTerms(terms)
	if len(subs) == 0 {
		return nil
	}
	m := &l2QueryMatcher{
		terms:         make([]l2Term, 0, len(subs)),
		allASCIIWords: true,
		allHaveAnchor: true,
		allCJK:        true,
	}
	seen := make(map[string]struct{}, len(subs))
	for _, sub := range subs {
		key := fmt.Sprintf("%t:%s", sub.phrase, string(sub.folded))
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		t := l2Term{
			sub:      sub,
			isPhrase: sub.phrase,
		}
		if !sub.isCJK {
			m.allCJK = false
		}
		if !sub.phrase && !sub.isCJK && isPureASCIIWordRunes(sub.folded) {
			t.asciiWord = string(sub.folded)
			t.asciiAnchor = t.asciiWord
		} else {
			m.allASCIIWords = false
			if !sub.isCJK {
				t.asciiAnchor = longestASCIIWordInRunes(sub.folded)
			}
			if t.asciiAnchor == "" {
				m.allHaveAnchor = false
			}
		}
		m.terms = append(m.terms, t)
	}
	if len(m.terms) == 0 {
		return nil
	}
	return m
}

func longestASCIIWordInRunes(rs []rune) string {
	bestStart, bestLen := -1, 0
	curStart, curLen := -1, 0
	for i, r := range rs {
		if r < 128 && isASCIIWordByte(byte(r)) {
			if curStart < 0 {
				curStart = i
				curLen = 1
			} else {
				curLen++
			}
			if curLen > bestLen {
				bestStart, bestLen = curStart, curLen
			}
		} else {
			curStart, curLen = -1, 0
		}
	}
	if bestStart < 0 || bestLen < 2 {
		return ""
	}
	return string(rs[bestStart : bestStart+bestLen])
}

func asciiContainsFold(s, lowerNeedle string) bool {
	nLen := len(lowerNeedle)
	if nLen == 0 || len(s) < nLen {
		return false
	}
	limit := len(s) - nLen
	first := lowerNeedle[0]
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		ok := true
		for j := 1; j < nLen; j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerNeedle[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func countASCIIWords(line string) int {
	dl := 0
	n := len(line)
	for i := 0; i < n; {
		for i < n && !isASCIIWordByte(line[i]) {
			i++
		}
		if i >= n {
			break
		}
		dl++
		for i < n && isASCIIWordByte(line[i]) {
			i++
		}
	}
	return dl
}

func isPureASCIIWordRunes(rs []rune) bool {
	if len(rs) == 0 {
		return false
	}
	for _, r := range rs {
		if r > 127 || !isASCIIWordByte(byte(r)) {
			return false
		}
	}
	return true
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isPureASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			return false
		}
	}
	return true
}

// hasNonASCIIOutsideSafePunct reports whether s contains any non-ASCII byte
// outside Unicode blocks that are provably non-token and never NFKC-fold to
// ASCII alphanumerics: General Punctuation (U+2000..U+206F: dashes, curly
// quotes, bullets, thin spaces) and Arrows/Math Operators (U+2190..U+22FF).
// Lines returning false have identical token boundaries and matches under the
// zero-allocation ASCII scanner as under full NFKC+NFD foldRunes.
func hasNonASCIIOutsideSafePunct(s string) bool {
	n := len(s)
	for i := 0; i < n; i++ {
		b := s[i]
		if b < 128 {
			continue
		}
		// 3-byte UTF-8 under U+2000..U+22FF starts with 0xE2 and has continuation bytes 0x80..0xBF.
		if b == 0xE2 && i+2 < n {
			b1, b2 := s[i+1], s[i+2]
			if b2 >= 0x80 && b2 <= 0xBF {
				// U+2000..U+203F (0xE2 0x80 0x80..0xBF) or U+2040..U+206F (0xE2 0x81 0x80..0xAF)
				if b1 == 0x80 || (b1 == 0x81 && b2 <= 0xAF) {
					i += 2
					continue
				}
				// U+2190..U+22FF (0xE2 0x86 0x90..0xE2 0x8B 0xBF)
				if (b1 == 0x86 && b2 >= 0x90) || (b1 >= 0x87 && b1 <= 0x8B) {
					i += 2
					continue
				}
			}
		}
		return true
	}
	return false
}

// hasPotentialCJK reports whether s contains any UTF-8 sequence at or above
// U+1100 (Hangul Jamo / CJK Radicals / Kana / Han / Fullwidth / Ext-B+) while
// skipping U+2000..U+2DFF (punctuation, dashes, quotes, arrows, math operators).
func hasPotentialCJK(s string) bool {
	n := len(s)
	for i := 0; i < n; i++ {
		b := s[i]
		if b < 0xE1 {
			continue
		}
		if b == 0xE2 && i+2 < n && s[i+1] >= 0x80 && s[i+1] < 0xB8 && s[i+2] >= 0x80 && s[i+2] <= 0xBF {
			i += 2
			continue
		}
		return true
	}
	return false
}

// countUTF8Tokens counts unicode61-compatible tokens directly from UTF-8 bytes
// without allocating a []rune slice.
func countUTF8Tokens(s string) int {
	tokens := 0
	inWord := false
	for i := 0; i < len(s); {
		b := s[i]
		if b < 128 {
			if isASCIIWordByte(b) {
				if !inWord {
					tokens++
					inWord = true
				}
			} else {
				inWord = false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if ftsindex.IsCJK(r) {
			tokens++
			inWord = false
			continue
		}
		if isTokenChar(r) {
			if !inWord {
				tokens++
				inWord = true
			}
		} else {
			inWord = false
		}
	}
	return tokens
}

func asciiEqualLower(s, lower string) bool {
	if len(s) != len(lower) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

// matchBlock computes token length dl and per-term frequencies for one block line.
// Returns (dl, tfs, matchedAny, hasPhrase). When matchedAny is false, tfs is nil.
func (m *l2QueryMatcher) matchBlock(line string) (int, []uint16, bool, bool) {
	if m == nil || len(m.terms) == 0 || len(line) == 0 {
		return 0, nil, false, false
	}

	// Fast zero-allocation path for pure ASCII word queries on pure-ASCII lines
	// or lines whose only non-ASCII runes are safe punctuation/math separators
	// (en/em dashes, curly quotes, arrows, math operators).
	if m.allASCIIWords && !hasNonASCIIOutsideSafePunct(line) {
		var tfs []uint16
		matched := false
		dl := 0
		n := len(line)
		for i := 0; i < n; {
			for i < n && !isASCIIWordByte(line[i]) {
				i++
			}
			if i >= n {
				break
			}
			start := i
			for i < n && isASCIIWordByte(line[i]) {
				i++
			}
			word := line[start:i]
			dl++
			for ti, term := range m.terms {
				if asciiEqualLower(word, term.asciiWord) {
					if tfs == nil {
						tfs = make([]uint16, len(m.terms))
					}
					if tfs[ti] < math.MaxUint16 {
						tfs[ti]++
					}
					matched = true
				}
			}
		}
		return dl, tfs, matched, false
	}

	// Fast skip for pure-CJK queries on lines containing no potential CJK codepoints
	// (e.g. English/Latin/math paragraphs in mixed or predominantly English corpora).
	if m.allCJK && !hasPotentialCJK(line) {
		if isPureASCIIString(line) {
			return countASCIIWords(line), nil, false, false
		}
		return countUTF8Tokens(line), nil, false, false
	}

	// ASCII fast prefilter for phrase / hyphen queries on ASCII + safe-punct lines (P2-13):
	// skip NFKC folding on the ~99% of lines that contain none of the query's
	// ASCII word anchors.
	if m.allHaveAnchor && !hasNonASCIIOutsideSafePunct(line) {
		anyHit := false
		for _, term := range m.terms {
			if asciiContainsFold(line, term.asciiAnchor) {
				anyHit = true
				break
			}
		}
		if !anyHit {
			return countASCIIWords(line), nil, false, false
		}
	}

	// Full Unicode / CJK / phrase path aligned with snippet.go & ftsindex.
	origRunes := []rune(line)
	dl := countUnicodeTokens(origRunes)
	ft := foldRunes(origRunes)
	var tfs []uint16
	matched := false
	hasPhrase := false
	for ti, term := range m.terms {
		matches := findMatches(origRunes, ft, term.sub)
		if len(matches) == 0 {
			continue
		}
		if tfs == nil {
			tfs = make([]uint16, len(m.terms))
		}
		cnt := len(matches)
		if cnt > math.MaxUint16 {
			cnt = math.MaxUint16
		}
		tfs[ti] = uint16(cnt)
		matched = true
		if term.isPhrase {
			hasPhrase = true
		}
	}
	return dl, tfs, matched, hasPhrase
}

func countUnicodeTokens(runes []rune) int {
	tokens := 0
	inWord := false
	for _, r := range runes {
		if ftsindex.IsCJK(r) {
			tokens++
			inWord = false
			continue
		}
		if isTokenChar(r) {
			if !inWord {
				tokens++
				inWord = true
			}
		} else {
			inWord = false
		}
	}
	return tokens
}

// scoreSingleText scores an arbitrary text (e.g. a note or annotation) using
// the candidate pool's BM25 IDF/avgDL (or fallback IDF if no body pool existed).
func (r *l2Result) scoreSingleText(text string) float64 {
	if r == nil || r.matcher == nil {
		return 0
	}
	dl, tfs, matched, hasPhrase := r.matcher.matchBlock(text)
	if !matched || dl <= 0 {
		return 0
	}
	avgDL := r.avgDL
	if avgDL < 1 {
		avgDL = 20
	}
	score := computeBlockBM25(tfs, dl, avgDL, r.idf)
	if hasPhrase {
		score *= phraseBonus
	}
	return score
}

func computeBlockBM25(tfs []uint16, dl int, avgDL float64, idf []float64) float64 {
	if len(tfs) == 0 || dl <= 0 {
		return 0
	}
	if avgDL < 1 {
		avgDL = 1
	}
	normLen := bm25K1 * (1.0 - bm25B + bm25B*(float64(dl)/avgDL))
	score := 0.0
	for i, tfU := range tfs {
		if tfU == 0 || i >= len(idf) {
			continue
		}
		tf := float64(tfU)
		score += idf[i] * (tf * (bm25K1 + 1.0)) / (tf + normLen)
	}
	return score
}

// runL2Parallel batch-loads paper_docs (outline_json + text_z only, NEVER layout_z)
// for candidatePaperIDs, decompresses text_z across s.l2Workers goroutines, and
// computes pool-wide block BM25 (k1=1.2, b=0.75) with heading discount 0.5.
func (s *Searcher) runL2Parallel(
	ctx context.Context,
	candidatePaperIDs []string,
	terms []HighlightTerm,
	excludePrivate bool,
) (*l2Result, error) {
	matcher := newL2QueryMatcher(terms)
	res := &l2Result{
		docsByPaper: make(map[string][]*scoredDoc),
		paperScores: make(map[string]float64),
		matcher:     matcher,
	}
	if len(candidatePaperIDs) == 0 {
		return res, nil
	}
	if matcher == nil {
		// Pure-semantic vec-only searches[] have no lexical terms; still load a
		// bounded set of docs (outline + text) so semanticFallback snippets and
		// mode="forest" have outline/body context without running block BM25.
		loadIDs := candidatePaperIDs
		if len(loadIDs) > 100 {
			loadIDs = loadIDs[:100]
		}
		rawDocs, err := s.loadPaperDocsForL2(ctx, loadIDs, excludePrivate)
		if err != nil {
			return nil, err
		}
		for _, raw := range rawDocs {
			decBytes, derr := paperdoc.Decompress(raw.textZ)
			if derr != nil {
				slog.Warn("search: skipping corrupt paper_docs text_z", "seq", raw.seq, "paper_id", raw.paperID, "err", derr)
				continue
			}
			var outline docjson.Outline
			if raw.outlineJSON != "" && raw.outlineJSON != "{}" {
				_ = json.Unmarshal([]byte(raw.outlineJSON), &outline)
			}
			res.docsByPaper[raw.paperID] = append(res.docsByPaper[raw.paperID], &scoredDoc{
				seq:          raw.seq,
				attachmentID: raw.attachmentID,
				paperID:      raw.paperID,
				sha256:       raw.sha256,
				outline:      outline,
				text:         string(decBytes),
			})
		}
		return res, nil
	}

	rawDocs, err := s.loadPaperDocsForL2(ctx, candidatePaperIDs, excludePrivate)
	if err != nil {
		return nil, err
	}
	// Also load title + abstract for ALL L1 candidates so unparsed papers
	// (no paper_docs row) participate in L2 BM25 scoring on equal footing (P1-3).
	metaTexts, err := s.loadPaperTitleAbstractForL2(ctx, candidatePaperIDs, excludePrivate)
	if err != nil {
		return nil, err
	}
	if len(rawDocs) == 0 && len(metaTexts) == 0 {
		// Initialize fallback uniform IDF so note/annotation scoring still works.
		res.idf = make([]float64, len(matcher.terms))
		for i := range res.idf {
			res.idf[i] = 1.0
		}
		res.avgDL = 20
		return res, nil
	}

	numTerms := len(matcher.terms)
	type docWorkResult struct {
		doc          *scoredDoc
		nonRefBlocks int64
		totalDL      int64
		df           []int64
	}

	results := make([]docWorkResult, len(rawDocs))
	if len(rawDocs) > 0 {
		workers := s.l2Workers
		if workers <= 0 {
			workers = defaultL2Workers
		}
		if workers > len(rawDocs) {
			workers = len(rawDocs)
		}

		var nextIdx int
		var mu sync.Mutex
		var wg sync.WaitGroup
		wg.Add(workers)

		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for {
					if ctx.Err() != nil {
						return
					}
					mu.Lock()
					idx := nextIdx
					nextIdx++
					mu.Unlock()
					if idx >= len(rawDocs) {
						return
					}

					raw := rawDocs[idx]
					decBytes, derr := paperdoc.Decompress(raw.textZ)
					if derr != nil {
						// P2-11: skip corrupt text_z row with log instead of failing search.
						slog.Warn("search: skipping corrupt paper_docs text_z", "seq", raw.seq, "paper_id", raw.paperID, "err", derr)
						continue
					}
					text := string(decBytes)

					var outline docjson.Outline
					if raw.outlineJSON != "" && raw.outlineJSON != "{}" {
						_ = json.Unmarshal([]byte(raw.outlineJSON), &outline)
					}

					refSpans := collectRefByteSpans(outline.Nodes)
					headingOffs := collectHeadingByteOffsets(outline.Nodes)

					df := make([]int64, numTerms)
					var nonRefBlocks, totalDL int64
					var hitBlocks []scoredBlock

					lineIdx := 0
					off := 0
					for off <= len(text) {
						nl := strings.IndexByte(text[off:], '\n')
						var end int
						if nl < 0 {
							end = len(text)
						} else {
							end = off + nl
						}
						line := text[off:end]
						lineLen := end - off

						if lineLen > 0 && !byteOffsetInSpans(off, refSpans) {
							dl, tfs, matched, hasPhrase := matcher.matchBlock(line)
							if dl > 0 {
								nonRefBlocks++
								totalDL += int64(dl)
							}
							if matched {
								for ti, tf := range tfs {
									if tf > 0 {
										df[ti]++
									}
								}
								hitBlocks = append(hitBlocks, scoredBlock{
									lineIdx:   lineIdx,
									byteOff:   off,
									byteLen:   lineLen,
									isHeading: headingOffs[off],
									hasPhrase: hasPhrase,
									dl:        dl,
									tfs:       tfs,
								})
							}
						}

						lineIdx++
						if nl < 0 {
							break
						}
						off = end + 1
					}

					results[idx] = docWorkResult{
						doc: &scoredDoc{
							seq:          raw.seq,
							attachmentID: raw.attachmentID,
							paperID:      raw.paperID,
							sha256:       raw.sha256,
							outline:      outline,
							text:         text,
							blocks:       hitBlocks,
						},
						nonRefBlocks: nonRefBlocks,
						totalDL:      totalDL,
						df:           df,
					}
				}
			}()
		}
		wg.Wait()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Score title (1.5x boost) and abstract pseudo-blocks for all L1 candidates.
	type metaPseudoBlock struct {
		paperID   string
		boost     float64
		hasPhrase bool
		dl        int
		tfs       []uint16
	}
	var metaBlocks []metaPseudoBlock
	var totalBlocks, totalDL int64
	globalDF := make([]int64, numTerms)

	for _, mt := range metaTexts {
		for _, field := range []struct {
			text  string
			boost float64
		}{
			{mt.title, titleL2Boost},
			{mt.abstract, 1.0},
		} {
			if field.text == "" {
				continue
			}
			dl, tfs, matched, hasPhrase := matcher.matchBlock(field.text)
			if dl > 0 {
				totalBlocks++
				totalDL += int64(dl)
			}
			if matched {
				for ti, tf := range tfs {
					if tf > 0 {
						globalDF[ti]++
					}
				}
				metaBlocks = append(metaBlocks, metaPseudoBlock{
					paperID:   mt.paperID,
					boost:     field.boost,
					hasPhrase: hasPhrase,
					dl:        dl,
					tfs:       tfs,
				})
			}
		}
	}

	// Merge pool-wide block statistics from parsed docs.
	for _, wr := range results {
		if wr.doc == nil {
			continue
		}
		totalBlocks += wr.nonRefBlocks
		totalDL += wr.totalDL
		for i := 0; i < numTerms; i++ {
			globalDF[i] += wr.df[i]
		}
	}

	avgDL := 20.0
	if totalBlocks > 0 && totalDL > 0 {
		avgDL = float64(totalDL) / float64(totalBlocks)
		if avgDL < 1.0 {
			avgDL = 1.0
		}
	}
	idf := make([]float64, numTerms)
	B := float64(totalBlocks)
	if B < 1 {
		B = 1
	}
	for i := 0; i < numTerms; i++ {
		bt := float64(globalDF[i])
		// Spec §5.3: idf_t = ln(1 + (B - b_t + 0.5) / (b_t + 0.5))
		num := B - bt + 0.5
		if num < 0.5 {
			num = 0.5
		}
		idf[i] = math.Log(1.0 + num/(bt+0.5))
	}
	res.idf = idf
	res.avgDL = avgDL

	// Score title/abstract pseudo-blocks into res.paperScores.
	for _, mb := range metaBlocks {
		sc := computeBlockBM25(mb.tfs, mb.dl, avgDL, idf) * mb.boost
		if mb.hasPhrase {
			sc *= phraseBonus
		}
		if sc > res.paperScores[mb.paperID] {
			res.paperScores[mb.paperID] = sc
		}
	}

	// Score hit blocks and aggregate P(p) = max_b s(b).
	for _, wr := range results {
		d := wr.doc
		if d == nil {
			continue
		}
		var maxS float64
		for i := range d.blocks {
			b := &d.blocks[i]
			sc := computeBlockBM25(b.tfs, b.dl, avgDL, idf)
			if b.hasPhrase {
				sc *= phraseBonus
			}
			if b.isHeading {
				sc *= headingDiscount
			}
			b.score = sc
			if sc > maxS {
				maxS = sc
			}
		}
		d.maxScore = maxS
		res.docsByPaper[d.paperID] = append(res.docsByPaper[d.paperID], d)
		if maxS > res.paperScores[d.paperID] {
			res.paperScores[d.paperID] = maxS
		}
	}

	// Build L2 ranked paper list (descending P(p), deterministic paperID tie-break).
	type l2RankItem struct {
		paperID string
		score   float64
	}
	ranked := make([]l2RankItem, 0, len(res.paperScores))
	for pid, sc := range res.paperScores {
		if sc > 0 {
			ranked = append(ranked, l2RankItem{paperID: pid, score: sc})
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].paperID < ranked[j].paperID
	})
	res.rankedIDs = make([]string, len(ranked))
	for i, it := range ranked {
		res.rankedIDs[i] = it.paperID
	}

	return res, nil
}

func collectRefByteSpans(nodes []docjson.OutlineNode) [][2]int {
	var spans [][2]int
	for _, n := range nodes {
		if n.Kind == docjson.OutlineKindRefs && n.Len > 0 {
			spans = append(spans, [2]int{n.Off, n.Off + n.Len})
		}
	}
	return spans
}

func byteOffsetInSpans(off int, spans [][2]int) bool {
	for _, sp := range spans {
		if off >= sp[0] && off < sp[1] {
			return true
		}
	}
	return false
}

func collectHeadingByteOffsets(nodes []docjson.OutlineNode) map[int]bool {
	out := make(map[int]bool, len(nodes))
	for _, n := range nodes {
		if n.Kind == docjson.OutlineKindSection && n.Len > 0 && n.Title != "Front Matter" && n.Title != "Back Matter" {
			out[n.Off] = true
		}
	}
	return out
}

// findInnermostNode returns the most specific (smallest byte span, deepest level)
// OutlineNode covering byteOff, or nil if none matches.
func findInnermostNode(nodes []docjson.OutlineNode, byteOff int) *docjson.OutlineNode {
	var best *docjson.OutlineNode
	for i := range nodes {
		n := &nodes[i]
		if n.Len <= 0 {
			continue
		}
		if byteOff < n.Off || byteOff >= n.Off+n.Len {
			continue
		}
		if best == nil || n.Len < best.Len || (n.Len == best.Len && n.Level > best.Level) {
			best = n
		}
	}
	return best
}

func pageLabelFor(pages []docjson.OutlinePage, pageIdx int) string {
	if pageIdx >= 0 && pageIdx < len(pages) && pages[pageIdx].Label != "" {
		return pages[pageIdx].Label
	}
	if pageIdx >= 0 {
		return fmt.Sprintf("%d", pageIdx+1)
	}
	return ""
}

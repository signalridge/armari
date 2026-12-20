package parse

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
)

type bookmarkTier int

const (
	bookmarkTierIgnore bookmarkTier = iota
	bookmarkTierSkeleton
	bookmarkTierFull
)

type flatBookmark struct {
	Title     string
	NormTitle string
	PageIdx   int // 0-based page index.
	Level     int
}

var (
	latexCmdRe      = regexp.MustCompile(`\\[a-zA-Z]+\*?\{([^}]*)\}|\\[a-zA-Z]+\*?`)
	singleCounterRe = regexp.MustCompile(`(?i)^(?:chapter|section|part|appendix)\s+[0-9ivxlcdm]+$|^第[一二三四五六七八九十百千0-9]+[章节部分篇]$`)
	romanPrefixRe   = regexp.MustCompile(`^([IVXLCDM]+)\.\s+(.*)$`)
	sectionNumDotRe = regexp.MustCompile(`^(\d+(?:\.\d+)*|[a-zA-Z])[.:)]+\s+(.*)$`)
	leadingSecNumRe = regexp.MustCompile(`^(?:\d+(?:\.\d+)*|[a-z])\s+(.*)$`)
	numberedEngRe   = regexp.MustCompile(`^(\d+(?:\.\d+){0,3})\.?\s+(\S.*)$`)
	// P1-8: require standalone single counter or explicit delimiter (whitespace/colon/pause)
	// after 章节部分篇 so inline Chinese prose ("第3节中提到的...") never matches.
	chineseChapterRe = regexp.MustCompile(`^第[一二三四五六七八九十百千0-9]+[章节部分篇](?:$|[\s:：、]+\S.*)$`)
	chineseNumRe     = regexp.MustCompile(`^(?:[一二三四五六七八九十]+、|（[一二三四五六七八九十0-9]+）|\([0-9]+\))\s*\S.*$`)
	canonicalHeadRe  = regexp.MustCompile(`(?i)^(?:abstract|introduction|related\s+work|background|preliminaries|problem\s+formulation|method(?:ology)?|approach|model|architecture|experiments?|evaluation|results?|ablation(?:\s+study)?|discussion|limitations?|conclusions?|acknowledg(?:e)?ments?|references?|bibliography|appendix|appendices|ethics\s+statement|broader\s+impact|reproducibility\s+statement|摘要|引言|绪论|相关工作|研究背景|方法|实验|实验结果|结果与分析|讨论|结论|总结|致谢|参考文献|附录)$`)
	structHeadingRe  = regexp.MustCompile(`^H([1-6])$`)
	affiliationRe    = regexp.MustCompile(`(?i)\b(?:university|institute|department|college|laboratory|lab\b|faculty|school\s+of|research|google|microsoft|meta|deepmind|openai|anthropic|nvidia|amazon|huawei|alibaba|tencent|bytedance|tsinghua|peking|stanford|mit|berkeley|cmu|eth\s+zurich)\b|@|\b(?:大学|学院|研究所|实验室|研究院)\b`)
)

// normalizeBookmarkTitle strips simple LaTeX wrappers, normalizes leading Roman
// numerals to Arabic, strips trailing punctuation after leading section numbers
// (so "1  Introduction", "1. INTRODUCTION", and "I. INTRODUCTION" normalize
// identically), and lowercases/collapses whitespace.
func normalizeBookmarkTitle(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = latexCmdRe.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, "$", "")
	s = spaceRunRe.ReplaceAllString(strings.TrimSpace(s), " ")
	if m := romanPrefixRe.FindStringSubmatch(s); len(m) == 3 {
		if n := romanToInt(m[1]); n > 0 {
			s = strconv.Itoa(n) + " " + m[2]
		}
	}
	if m := sectionNumDotRe.FindStringSubmatch(s); len(m) == 3 {
		s = m[1] + " " + m[2]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func stripLeadingSectionNum(norm string) string {
	if m := leadingSecNumRe.FindStringSubmatch(norm); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return norm
}

func romanToInt(s string) int {
	vals := map[byte]int{'I': 1, 'V': 5, 'X': 10, 'L': 50, 'C': 100, 'D': 500, 'M': 1000}
	s = strings.ToUpper(s)
	total := 0
	for i := 0; i < len(s); i++ {
		v, ok := vals[s[i]]
		if !ok {
			return 0
		}
		if i+1 < len(s) && vals[s[i+1]] > v {
			total -= v
		} else {
			total += v
		}
	}
	return total
}

// classifyBookmarks flattens PDF bookmarks, applies PageIndex Flash noise
// filtering (keeping single-counter templates like "Chapter 1"/"第1章", dropping
// duplicates repeated >= 3 times or titles > 100 runes), and classifies into
// IGNORE / SKELETON / FULL (FULL requires max_level >= 2 and count >= max(6, pages/20)).
func classifyBookmarks(bms []pdftext.Bookmark, pageCount int) (bookmarkTier, []flatBookmark) {
	if len(bms) == 0 {
		return bookmarkTierIgnore, nil
	}
	var raw []flatBookmark
	var walk func(items []pdftext.Bookmark)
	walk = func(items []pdftext.Bookmark) {
		for _, b := range items {
			t := strings.TrimSpace(b.Title)
			if t != "" && utf8.RuneCountInString(t) <= 100 && b.Page > 0 {
				norm := normalizeBookmarkTitle(t)
				if norm != "" {
					raw = append(raw, flatBookmark{
						Title:     t,
						NormTitle: norm,
						PageIdx:   b.Page - 1,
						Level:     maxInt(1, b.Level),
					})
				}
			}
			walk(b.Children)
		}
	}
	walk(bms)
	if len(raw) == 0 {
		return bookmarkTierIgnore, nil
	}

	// Count repeated normalized titles; keep single-counter templates untouched.
	freq := make(map[string]int, len(raw))
	for _, b := range raw {
		freq[b.NormTitle]++
	}
	filtered := make([]flatBookmark, 0, len(raw))
	maxLevel := 0
	distinctPages := make(map[int]struct{})
	for _, b := range raw {
		if !singleCounterRe.MatchString(b.Title) && freq[b.NormTitle] >= 3 {
			continue
		}
		filtered = append(filtered, b)
		if b.Level > maxLevel {
			maxLevel = b.Level
		}
		distinctPages[b.PageIdx] = struct{}{}
	}
	if len(filtered) < 3 || (pageCount > 2 && len(distinctPages) < 2) {
		return bookmarkTierIgnore, filtered
	}
	fullThreshold := pageCount / 20
	if fullThreshold < 6 {
		fullThreshold = 6
	}
	if maxLevel >= 2 && len(filtered) >= fullThreshold {
		return bookmarkTierFull, filtered
	}
	return bookmarkTierSkeleton, filtered
}

// buildStructMCIDRoles flattens a tagged PDF page's StructTree into a map from
// Marked Content ID (MCID) to the nearest semantic structure role (H1..H6, Table,
// Caption, Artifact, etc.).
func buildStructMCIDRoles(nodes []pdftext.StructNode) map[int]string {
	if len(nodes) == 0 {
		return nil
	}
	roles := make(map[int]string)
	var walk func(list []pdftext.StructNode, inherited string)
	walk = func(list []pdftext.StructNode, inherited string) {
		for _, n := range list {
			role := inherited
			t := strings.TrimSpace(n.Type)
			if t != "" {
				switch {
				case structHeadingRe.MatchString(t), t == "H", t == "Title", t == "Table", t == "Caption", t == "Artifact", t == "Figure":
					role = t
				}
			}
			if role != "" {
				for _, mcid := range n.MCIDs {
					roles[mcid] = role
				}
			}
			walk(n.Children, role)
		}
	}
	walk(nodes, "")
	return roles
}

func resolveLineStructRole(words []layoutWord, roles map[int]string) string {
	if len(roles) == 0 {
		return ""
	}
	counts := make(map[string]int)
	for _, w := range words {
		if w.MCID != nil {
			if r, ok := roles[*w.MCID]; ok {
				counts[r]++
			}
		}
	}
	bestRole := ""
	bestN := 0
	for r, n := range counts {
		if n > bestN {
			bestRole = r
			bestN = n
		}
	}
	return bestRole
}

func isTitleLine(p, i, titleStart, titleEnd int) bool {
	return p == 0 && titleStart >= 0 && i >= titleStart && i <= titleEnd
}

// detectHeadings assigns heading levels (1..6) per page/line index using:
//  1. StructTree semantic H1..H6 roles when present;
//  2. 3-tier PDF bookmark reconciliation (FULL / SKELETON / IGNORE);
//  3. Numbered English/Chinese/Roman/canonical headings and calibrated style
//     clique filtering with standalone vertical spacing guards (P1-8).
func detectHeadings(
	pageLines [][]visualLine,
	pageHeights []float64,
	bookmarks []pdftext.Bookmark,
	bodyFS float64,
	titleStart, titleEnd int,
) []map[int]int {
	nPages := len(pageLines)
	levels := make([]map[int]int, nPages)
	for p := range levels {
		levels[p] = make(map[int]int)
	}

	// Pass 1: StructTree H1..H6 headings (highest priority).
	for p, lines := range pageLines {
		for i, ln := range lines {
			if ln.IsRef || isTitleLine(p, i, titleStart, titleEnd) {
				continue
			}
			if m := structHeadingRe.FindStringSubmatch(ln.StructRole); len(m) == 2 {
				lvl, _ := strconv.Atoi(m[1])
				levels[p][i] = lvl
			} else if ln.StructRole == "H" {
				levels[p][i] = 1
			}
		}
	}

	// Pass 2: 3-tier PDF bookmark reconciliation with sequential reading-order
	// cursor (pdfctx/outline.py style) and exact/length-guarded scoring so stray
	// short fragments never steal real section headings.
	tier, flatBMs := classifyBookmarks(bookmarks, nPages)
	matchedCount := 0
	if tier != bookmarkTierIgnore {
		cursorPage, cursorLine := 0, 0
		matched := make(map[[2]int]bool, len(flatBMs))
		for _, bm := range flatBMs {
			if p, idx, ok := matchBookmarkToLine(bm, pageLines, bodyFS, titleStart, titleEnd, cursorPage, cursorLine, matched); ok {
				if !isTitleLine(p, idx, titleStart, titleEnd) && !pageLines[p][idx].IsRef {
					levels[p][idx] = minInt(6, maxInt(1, bm.Level))
					matched[[2]int{p, idx}] = true
					if p > cursorPage || (p == cursorPage && idx >= cursorLine) {
						cursorPage, cursorLine = p, idx+1
					}
				}
			}
		}
		matchedCount = len(matched)
	}

	// In FULL bookmark mode, only skip heuristic heading detection when a
	// meaningful fraction of bookmarks actually matched page lines; otherwise
	// fall through to heuristic detection so bookmarked PDFs with mismatched
	// numbering (e.g. IEEE Roman/letter headings) never collapse to Front Matter.
	if tier == bookmarkTierFull && matchedCount >= 2 && matchedCount*2 >= len(flatBMs) {
		return levels
	}

	// Pass 3: Heuristic English + Chinese + style clique heading detection.
	type styleKey struct {
		fsHalf int
		bold   bool
	}
	styleCounts := make(map[styleKey]int)
	type cand struct {
		p, i     int
		lvl      int
		explicit bool
		sk       styleKey
	}
	var cands []cand

	for p, lines := range pageLines {
		ph := 792.0
		if p < len(pageHeights) && pageHeights[p] > 0 {
			ph = pageHeights[p]
		}
		usualGap := medianLineGap(lines, bodyFS)
		for i, ln := range lines {
			if ln.IsRef || isTitleLine(p, i, titleStart, titleEnd) || levels[p][i] > 0 {
				continue
			}
			if looksLikeAffiliationOrAuthorLine(ln, p, i, titleEnd, ph, bodyFS) {
				continue
			}
			if !isPlausibleHeadingLine(ln, bodyFS) {
				continue
			}
			standalone := isStandaloneHeadingLine(lines, i, usualGap, bodyFS)
			lvl, explicit := classifyHeadingCandidate(ln, bodyFS, standalone)
			if lvl <= 0 {
				continue
			}
			sk := styleKey{fsHalf: int(math.Round(ln.FontSize * 2)), bold: ln.Bold}
			cands = append(cands, cand{p: p, i: i, lvl: lvl, explicit: explicit, sk: sk})
			if !explicit {
				styleCounts[sk]++
			}
		}
	}

	// Style clique filtering: assign consistent levels across visual-only styles
	// by descending font size, and drop singleton outlier visual-only styles when
	// the document already has >= 2 repeated heading styles.
	var distinctStyles []styleKey
	for sk := range styleCounts {
		distinctStyles = append(distinctStyles, sk)
	}
	sort.Slice(distinctStyles, func(i, j int) bool {
		if distinctStyles[i].fsHalf != distinctStyles[j].fsHalf {
			return distinctStyles[i].fsHalf > distinctStyles[j].fsHalf
		}
		return distinctStyles[i].bold && !distinctStyles[j].bold
	})
	styleLevel := make(map[styleKey]int, len(distinctStyles))
	for idx, sk := range distinctStyles {
		styleLevel[sk] = minInt(3, idx+1)
	}
	hasRepeatedStyle := false
	for _, cnt := range styleCounts {
		if cnt >= 2 {
			hasRepeatedStyle = true
			break
		}
	}

	for _, c := range cands {
		if c.explicit {
			levels[c.p][c.i] = c.lvl
			continue
		}
		// Visual-only candidate: require either repeated clique or clear font jump >= 1.15x.
		if styleCounts[c.sk] >= 2 || (!hasRepeatedStyle && float64(c.sk.fsHalf)/2.0 >= bodyFS*1.12) {
			levels[c.p][c.i] = styleLevel[c.sk]
		}
	}
	return levels
}

func medianLineGap(lines []visualLine, bodyFS float64) float64 {
	var gaps []float64
	for i := 1; i < len(lines); i++ {
		if lines[i].RegionID != lines[i-1].RegionID {
			continue
		}
		g := lines[i].Rect[1] - lines[i-1].Rect[3]
		if g >= 0 && g < 3.0*bodyFS {
			gaps = append(gaps, g)
		}
	}
	if len(gaps) == 0 {
		return bodyFS * 0.35
	}
	sort.Float64s(gaps)
	return gaps[len(gaps)/2]
}

// isStandaloneHeadingLine implements pdfctx/blocks.py:143-152 standalone spacing
// checks so dense prose lines are not promoted to headings.
func isStandaloneHeadingLine(lines []visualLine, i int, usualGap, bodyFS float64) bool {
	ln := lines[i]
	var prev, nxt *visualLine
	if i > 0 {
		prev = &lines[i-1]
	}
	if i+1 < len(lines) {
		nxt = &lines[i+1]
	}
	newCol := prev == nil || prev.RegionID != ln.RegionID || ln.Rect[1] < prev.Rect[1]-bodyFS
	beforeOK := newCol
	if !beforeOK && prev != nil {
		gapBefore := ln.Rect[1] - prev.Rect[3]
		beforeOK = gapBefore > math.Max(usualGap*1.25, 2.0) || prev.FontSize > ln.FontSize*1.05
	}
	afterOK := nxt == nil || nxt.RegionID != ln.RegionID || nxt.Rect[1] < ln.Rect[1]-bodyFS
	if !afterOK && nxt != nil {
		gapAfter := nxt.Rect[1] - ln.Rect[3]
		afterOK = gapAfter > math.Max(usualGap*1.25, 2.0) || nxt.FontSize < ln.FontSize*0.92 || nxt.Bold != ln.Bold
	}
	return beforeOK && afterOK
}

// looksLikeAffiliationOrAuthorLine suppresses front-matter author/affiliation
// lines in the top half of page 0 from being mistaken for L1/L2 headings (P1-8).
func looksLikeAffiliationOrAuthorLine(ln visualLine, p, i, titleEnd int, pageH, bodyFS float64) bool {
	if p != 0 || ln.Rect[1] > pageH*0.52 {
		return false
	}
	t := strings.TrimSpace(ln.Text)
	if canonicalHeadRe.MatchString(t) || isExplicitNumberedSection(t) || chineseChapterRe.MatchString(t) || romanPrefixRe.MatchString(t) {
		return false
	}
	if affiliationRe.MatchString(t) {
		return true
	}
	// Right below the title (within 6 lines), comma-separated author lists without
	// section numbering are author blocks, not section headings.
	if titleEnd >= 0 && i > titleEnd && i <= titleEnd+6 && ln.FontSize < bodyFS*1.35 {
		if strings.Contains(t, ",") || strings.Contains(t, "∗") || strings.Contains(t, "*") || strings.Contains(t, "†") {
			return true
		}
	}
	return false
}

func hasMidLineSentenceBreak(t string) bool {
	if idx := strings.Index(t, ". "); idx > 0 && idx+2 < len(t) {
		// Allow "1. Introduction" or "II. Related Work" or "A. Appendix", reject
		// "Implementation details. We train using AdamW..."
		prefix := strings.TrimSpace(t[:idx])
		if utf8.RuneCountInString(prefix) >= 5 && !isRomanOrNumberPrefix(prefix) {
			return true
		}
	}
	if idx := strings.Index(t, "。"); idx > 0 && idx+len("。") < len(t) {
		return true
	}
	return false
}

func isRomanOrNumberPrefix(s string) bool {
	if _, err := strconv.Atoi(strings.ReplaceAll(s, ".", "")); err == nil {
		return true
	}
	return len(s) <= 5 && romanToInt(s) > 0
}

func isExplicitNumberedSection(t string) bool {
	m := numberedEngRe.FindStringSubmatch(t)
	if len(m) != 3 {
		return false
	}
	firstSeg := strings.Split(m[1], ".")[0]
	n, err := strconv.Atoi(firstSeg)
	return err == nil && n >= 1 && n <= 30
}

func isPlausibleHeadingLine(ln visualLine, bodyFS float64) bool {
	t := strings.TrimSpace(ln.Text)
	if t == "" || captionStartRe.MatchString(t) {
		return false
	}
	runes := utf8.RuneCountInString(t)
	if runes < 2 || runes > 90 {
		return false
	}
	// Global <= 14 word cap for Latin text (audit finding from pdfctx blocks.py).
	if len(strings.Fields(t)) > 14 {
		return false
	}
	if strings.HasSuffix(t, ",") || strings.HasSuffix(t, ";") || strings.HasSuffix(t, "，") || strings.HasSuffix(t, "；") || strings.HasSuffix(t, "。") {
		return false
	}
	// P1-8: reject bold/plain paragraph run-ins containing mid-line sentence breaks
	// like "Implementation details. We train using AdamW..."
	if hasMidLineSentenceBreak(t) {
		return false
	}
	// Reject prose sentences or numbered list items ending in period.
	if strings.HasSuffix(t, ".") {
		return false
	}
	// Reject pure numbers or formulas.
	hasLetter := false
	for _, r := range t {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return false
	}
	// Reject multi-column table rows (3+ widely separated cells).
	if len(splitLineCells(ln, bodyFS)) >= 3 {
		return false
	}
	return true
}

func classifyHeadingCandidate(ln visualLine, bodyFS float64, standalone bool) (level int, explicit bool) {
	t := strings.TrimSpace(ln.Text)

	// 1. Canonical academic section names (English & Chinese).
	// P2-21: require bold, clearly larger font, or standalone structural context
	// so plain body-size table/prose tokens like "Model" are never promoted.
	if canonicalHeadRe.MatchString(t) {
		if (ln.Bold && ln.FontSize >= bodyFS*0.95) || ln.FontSize >= bodyFS*1.05 ||
			(standalone && (strings.EqualFold(t, "abstract") || refHeadingRe.MatchString(t) || isAllUpperASCII(t))) {
			return 1, true
		}
	}

	// 2. Chinese headings (no Latin-letter requirement!; guarded against inline prose like "第3节中提到的...").
	if chineseChapterRe.MatchString(t) && utf8.RuneCountInString(t) <= 30 && (ln.Bold || ln.FontSize >= bodyFS*1.04 || standalone) {
		if strings.Contains(t, "节") {
			return 2, true
		}
		return 1, true
	}
	if chineseNumRe.MatchString(t) && utf8.RuneCountInString(t) <= 35 && (ln.Bold || ln.FontSize >= bodyFS*1.04) {
		if strings.HasPrefix(t, "（") || strings.HasPrefix(t, "(") {
			return 3, true
		}
		return 2, true
	}

	// 3. Numbered English / universal headings ("1 Introduction", "2.1.3 Details").
	if m := numberedEngRe.FindStringSubmatch(t); len(m) == 3 {
		numPart := m[1]
		rest := m[2]
		// Guard against years ("2024 Results") or huge numbers.
		firstSeg := strings.Split(numPart, ".")[0]
		if n, err := strconv.Atoi(firstSeg); err == nil && n >= 1 && n <= 30 && utf8.RuneCountInString(t) <= 70 {
			depth := strings.Count(numPart, ".") + 1
			if ln.Bold || ln.FontSize >= bodyFS*1.04 || (standalone && depth <= 2 && utf8.RuneCountInString(t) <= 60 && startsUpperOrCJK(rest)) {
				return minInt(4, depth), true
			}
		}
	}

	// 4. Roman numeral headings ("II. RELATED WORK").
	if m := romanPrefixRe.FindStringSubmatch(t); len(m) == 3 {
		if n := romanToInt(m[1]); n >= 1 && n <= 20 && (ln.Bold || ln.FontSize >= bodyFS*1.04 || (standalone && isAllUpperASCII(m[2]))) {
			return 1, true
		}
	}

	// 5. Appendix letter headings ("A Extended Derivations", "B.1 Datasets").
	if isAnnexHeading(t) && (ln.Bold || ln.FontSize >= bodyFS*1.02) {
		depth := strings.Count(strings.Fields(t)[0], ".") + 1
		return minInt(3, depth), true
	}

	// 6. Visual style-only candidate (calibrated on FPDFText_GetFontSize, requiring
	// standalone vertical spacing for bold body-size headings to avoid paragraph run-ins).
	if ln.FontSize >= bodyFS*1.12 {
		return 1, false
	}
	if standalone && ln.Bold && (ln.BoldRatio == 0 || ln.BoldRatio >= 0.75) && ln.FontSize >= bodyFS*0.98 && utf8.RuneCountInString(t) <= 60 {
		return 2, false
	}
	return 0, false
}

func startsUpperOrCJK(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsUpper(r) || isCJK(r)
}

func isAllUpperASCII(s string) bool {
	letters := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			letters++
			if unicode.IsLower(r) {
				return false
			}
		}
	}
	return letters >= 3
}

func matchBookmarkToLine(
	bm flatBookmark,
	pageLines [][]visualLine,
	bodyFS float64,
	titleStart, titleEnd int,
	cursorPage, cursorLine int,
	matched map[[2]int]bool,
) (int, int, bool) {
	if bm.NormTitle == "" {
		return 0, 0, false
	}
	searchPages := []int{bm.PageIdx}
	if bm.PageIdx+1 < len(pageLines) {
		searchPages = append(searchPages, bm.PageIdx+1)
	}
	if bm.PageIdx > 0 {
		searchPages = append(searchPages, bm.PageIdx-1)
	}
	bmPrefix := bm.NormTitle
	if len(bmPrefix) > 40 {
		bmPrefix = bmPrefix[:40]
	}
	bmBare := stripLeadingSectionNum(bm.NormTitle)

	bestP, bestI, bestScore := -1, -1, -1
	for _, p := range searchPages {
		if p < 0 || p >= len(pageLines) {
			continue
		}
		startIdx := 0
		if p == cursorPage {
			startIdx = cursorLine
		} else if p < cursorPage {
			// Avoid jumping backward before already-matched bookmarks unless
			// no forward match exists on bm.PageIdx / bm.PageIdx+1.
			continue
		}
		for i := startIdx; i < len(pageLines[p]); i++ {
			if matched[[2]int{p, i}] || isTitleLine(p, i, titleStart, titleEnd) {
				continue
			}
			ln := pageLines[p][i]
			if ln.IsRef {
				continue
			}
			norm := normalizeBookmarkTitle(ln.Text)
			if norm == "" {
				continue
			}
			normBare := stripLeadingSectionNum(norm)

			tier := 0
			switch {
			case norm == bm.NormTitle:
				tier = 3
			case len(bmPrefix) >= 4 && strings.HasPrefix(norm, bmPrefix) && len(norm) <= len(bm.NormTitle)+20:
				tier = 2
			case len(bmBare) >= 5 && normBare == bmBare:
				tier = 2
			case len(bm.NormTitle) >= 5 && len(norm) >= 4 &&
				((strings.Contains(norm, bm.NormTitle) && len(norm) <= len(bm.NormTitle)+12) ||
					(strings.Contains(bm.NormTitle, norm) && float64(len(norm)) >= 0.6*float64(len(bm.NormTitle)))):
				tier = 1
			default:
				continue
			}

			score := tier * 100
			if p == bm.PageIdx {
				score += 20
			}
			if ln.Bold {
				score += 15
			}
			if bodyFS > 0 && ln.FontSize >= bodyFS*1.06 {
				score += 15
			}
			if len(strings.Fields(ln.Text)) <= 14 {
				score += 10
			}
			diff := len(norm) - len(bm.NormTitle)
			if diff < 0 {
				diff = -diff
			}
			score -= diff
			if score > bestScore {
				bestScore = score
				bestP = p
				bestI = i
			}
		}
	}
	if bestP >= 0 {
		return bestP, bestI, true
	}
	return 0, 0, false
}

// buildV2Document runs the complete builtin 2.0 layout, table, outline, and
// references pipeline over LayoutResult and emits a validated DocJSON Document.
func buildV2Document(sha, cfgHash string, layout pdftext.LayoutResult) (*docjson.Document, int) {
	doc := &docjson.Document{
		Parser:           BuiltinName,
		ParserVersion:    BuiltinVersion,
		ConfigHash:       cfgHash,
		AttachmentSHA256: sha,
		Pages:            make([]docjson.Page, 0, len(layout.Pages)),
		Blocks:           make([]docjson.Block, 0, len(layout.Pages)*8),
	}

	nPages := len(layout.Pages)
	pageWords := make([][]layoutWord, nPages)
	pageHeights := make([]float64, nPages)
	pageIdxs := make([]int, nPages)
	pageHorizRules := make([][]model.Rect, nPages)
	pageStructRoles := make([]map[int]string, nPages)

	for i, pg := range layout.Pages {
		pageIdx := i
		if pg.Number > 0 {
			pageIdx = pg.Number - 1
		}
		pageIdxs[i] = pageIdx
		w := math.Max(0, pg.Width)
		h := math.Max(0, pg.Height)
		pageHeights[i] = h
		lbl := strings.TrimSpace(pg.Label)
		if lbl == "" {
			lbl = strconv.Itoa(pageIdx + 1)
		}
		if pg.Garbled {
			doc.HasGarbledPages = true
		}
		doc.Pages = append(doc.Pages, docjson.Page{
			Index:   pageIdx,
			Label:   lbl,
			Width:   w,
			Height:  h,
			Garbled: pg.Garbled,
		})

		words := convertPageWordsTopLeft(pg)
		roles := buildStructMCIDRoles(pg.StructTree)
		pageStructRoles[i] = roles
		if len(roles) > 0 {
			// Drop PDF/UA Artifact words (running headers/footers/line numbers).
			filtered := words[:0:0]
			for _, wd := range words {
				if wd.MCID != nil && roles[*wd.MCID] == "Artifact" {
					continue
				}
				filtered = append(filtered, wd)
			}
			words = filtered
		}
		words = stripMarginLineNumbers(words, w)
		pageWords[i] = words
		pageHorizRules[i] = convertHorizRulesTopLeft(pg.Rules, h)
	}

	bodyFS := estimateBodyFontSize(pageWords)

	// Per-page figure-axis filtering, recursive XY-cut column splitting, and visual line assembly.
	pageLines := make([][]visualLine, nPages)
	for i, pg := range layout.Pages {
		figs := convertRectsTopLeft(pg.Figures, pageHeights[i])
		words := filterFigureAxisText(pageWords[i], figs, bodyFS)
		regions := xyCutOrder(words, pg.Width, bodyFS, 0)
		var lines []visualLine
		for rID, regWords := range regions {
			regLines := assembleVisualLines(pageIdxs[i], rID, regWords, bodyFS)
			for li := range regLines {
				regLines[li].StructRole = resolveLineStructRole(regLines[li].Words, pageStructRoles[i])
			}
			lines = append(lines, regLines...)
		}
		pageLines[i] = lines
	}

	// Strip running headers/footers & isolated margin page numbers.
	pageLines = stripVisualRunningEdges(pageLines, pageHeights)

	// Build document hyphen vocabulary (keeping line-end break markers intact
	// until wrapped paragraph lines are joined by joinWrappedLinesWithVocab, P1-5).
	rawStrings := make([][]string, nPages)
	for p, lines := range pageLines {
		rawStrings[p] = make([]string, len(lines))
		for i, ln := range lines {
			lines[i].Text = stripControlChars(ln.Text)
			rawStrings[p][i] = lines[i].Text
		}
	}
	vocab := buildHyphenVocab(rawStrings)

	// Mark trailing reference lines via referenceMarks (using clean text without markers).
	for p, lines := range pageLines {
		rawStrings[p] = make([]string, len(lines))
		for i, ln := range lines {
			rawStrings[p][i] = vocab.repairBreakMarkers(ln.Text)
		}
	}
	refs := referenceMarks(rawStrings)
	for p, lines := range pageLines {
		for i := range lines {
			if i < len(refs[p]) && refs[p][i] {
				lines[i].IsRef = true
			}
		}
	}

	// Identify page-0 multi-line main title range (P1-8 + Minor 4).
	titleStart, titleEnd := detectTitleLineRange(pageLines, pageHeights, bodyFS)

	// Detect headings (StructTree -> Bookmarks -> English/CJK + style clique).
	headingLevels := detectHeadings(pageLines, pageHeights, layout.Bookmarks, bodyFS, titleStart, titleEnd)

	// Detect tables per page (booktabs rules + borderless T/Y runs) + cross-page header carry.
	pageTables := make([][]detectedTable, nPages)
	for p := range pageLines {
		pageTables[p] = detectPageTables(pageLines[p], pageHorizRules[p], bodyFS)
	}
	applyCrossPageHeaderCarry(pageTables, pageLines, headingLevels)

	// Emit DocJSON blocks in exact reading order with SectionPath tracking and RectSpans.
	var sectionStack []struct {
		level int
		title string
	}
	currentSectionPath := func() []string {
		if len(sectionStack) == 0 {
			return nil
		}
		path := make([]string, len(sectionStack))
		for i, s := range sectionStack {
			path[i] = s.title
		}
		return path
	}

	pagesOK := 0
	for p, lines := range pageLines {
		pageIdx := pageIdxs[p]
		blockNo := 0
		nextID := func() string {
			id := fmt.Sprintf("p%d-b%d", pageIdx, blockNo)
			blockNo++
			return id
		}

		// Index table start line -> table and exact consumed line indices so
		// non-table lines falling between table rows are never skipped.
		tableAtStart := make(map[int]detectedTable, len(pageTables[p]))
		tableConsumed := make(map[int]bool)
		for _, tbl := range pageTables[p] {
			tableAtStart[tbl.StartLine] = tbl
			if len(tbl.LineIndices) > 0 {
				for _, idx := range tbl.LineIndices {
					tableConsumed[idx] = true
				}
			} else {
				for idx := tbl.StartLine; idx < tbl.EndLine; idx++ {
					tableConsumed[idx] = true
				}
			}
		}

		var paraLines []visualLine
		paraRef := false
		flushPara := func() {
			if len(paraLines) == 0 {
				return
			}
			texts := make([]string, len(paraLines))
			rect := paraLines[0].Rect
			for k, pl := range paraLines {
				texts[k] = pl.Text
				rect = unionModelRect(rect, pl.Rect)
			}
			joined := joinWrappedLinesWithVocab(texts, &vocab)
			if joined != "" {
				bType := docjson.BlockParagraph
				secPath := currentSectionPath()
				if paraRef {
					bType = docjson.BlockReference
					secPath = []string{"References"}
				} else if captionStartRe.MatchString(joined) && utf8.RuneCountInString(joined) <= 450 {
					bType = docjson.BlockCaption
				}
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        bType,
					SectionPath: secPath,
					Text:        joined,
					Spans:       []docjson.Span{docjson.RectSpan(pageIdx, rect)},
				})
			}
			paraLines = paraLines[:0]
		}

		for i := 0; i < len(lines); {
			// Table block?
			if tbl, ok := tableAtStart[i]; ok {
				flushPara()
				md, plain := formatTableMarkdownAndText(tbl)
				md = vocab.repairBreakMarkers(md)
				plain = vocab.repairBreakMarkers(plain)
				if md != "" {
					doc.Blocks = append(doc.Blocks, docjson.Block{
						ID:          nextID(),
						Type:        docjson.BlockTable,
						SectionPath: currentSectionPath(),
						Text:        plain,
						Markdown:    md,
						Spans:       []docjson.Span{docjson.RectSpan(pageIdx, tbl.Rect)},
					})
				}
				i++
				continue
			}
			if tableConsumed[i] {
				i++
				continue
			}

			ln := lines[i]

			// Multi-line title block on page 0 (P1-8)?
			if p == 0 && titleStart >= 0 && i == titleStart {
				flushPara()
				titleTexts := make([]string, 0, titleEnd-titleStart+1)
				titleRect := lines[titleStart].Rect
				for ti := titleStart; ti <= titleEnd && ti < len(lines); ti++ {
					titleTexts = append(titleTexts, lines[ti].Text)
					titleRect = unionModelRect(titleRect, lines[ti].Rect)
				}
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:    nextID(),
					Type:  docjson.BlockTitle,
					Text:  joinWrappedLinesWithVocab(titleTexts, &vocab),
					Spans: []docjson.Span{docjson.RectSpan(pageIdx, titleRect)},
				})
				i = titleEnd + 1
				continue
			}

			// Heading block?
			if lvl := headingLevels[p][i]; lvl > 0 && !ln.IsRef {
				flushPara()
				cleanHeading := vocab.repairBreakMarkers(ln.Text)
				for len(sectionStack) > 0 && sectionStack[len(sectionStack)-1].level >= lvl {
					sectionStack = sectionStack[:len(sectionStack)-1]
				}
				sectionStack = append(sectionStack, struct {
					level int
					title string
				}{level: lvl, title: cleanHeading})
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockHeading,
					Level:       lvl,
					SectionPath: currentSectionPath(),
					Text:        cleanHeading,
					Spans:       []docjson.Span{docjson.RectSpan(pageIdx, ln.Rect)},
				})
				i++
				continue
			}

			// Paragraph / Reference accumulation with region & vertical-gap breaks.
			if len(paraLines) > 0 {
				prev := paraLines[len(paraLines)-1]
				vGap := ln.Rect[1] - prev.Rect[3]
				regionChanged := ln.RegionID != prev.RegionID
				refChanged := ln.IsRef != paraRef
				largeGap := vGap > math.Max(bodyFS*1.15, prev.FontSize*1.15) || vGap < -bodyFS
				newCaption := captionStartRe.MatchString(ln.Text)
				newRefItem := ln.IsRef && refEntryRe.MatchString(ln.Text) && len(paraLines) > 0
				if regionChanged || refChanged || largeGap || newCaption || newRefItem {
					flushPara()
				}
			}
			paraRef = ln.IsRef
			paraLines = append(paraLines, ln)
			i++
		}
		flushPara()
		if blockNo > 0 {
			pagesOK++
		}
	}
	return doc, pagesOK
}

// detectTitleLineRange finds the primary title on page 0 and merges contiguous
// same-font title lines into [start, end] (P1-8), guarding against year-prefixed
// titles like "2024 Survey of ..." being misread as numbered sections (Minor 4).
func detectTitleLineRange(pageLines [][]visualLine, pageHeights []float64, bodyFS float64) (int, int) {
	if len(pageLines) == 0 || len(pageLines[0]) == 0 {
		return -1, -1
	}
	lines := pageLines[0]
	ph := 792.0
	if len(pageHeights) > 0 && pageHeights[0] > 0 {
		ph = pageHeights[0]
	}
	bestIdx := -1
	bestFS := bodyFS * 1.18
	for i, ln := range lines {
		if ln.Rect[1] > ph*0.35 {
			break
		}
		t := strings.TrimSpace(ln.Text)
		// Once an explicit section heading appears (with <= 30 guard so "2024 Survey..."
		// is NOT aborted), nothing below it is the paper title.
		if isExplicitNumberedSection(t) || chineseChapterRe.MatchString(t) ||
			chineseNumRe.MatchString(t) || romanPrefixRe.MatchString(t) || canonicalHeadRe.MatchString(t) {
			break
		}
		if ln.FontSize > bestFS && utf8.RuneCountInString(t) >= 6 {
			bestFS = ln.FontSize
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return -1, -1
	}

	base := lines[bestIdx]
	sameTitleStyle := func(cand visualLine) bool {
		t := strings.TrimSpace(cand.Text)
		if t == "" || cand.RegionID != base.RegionID {
			return false
		}
		if isExplicitNumberedSection(t) || chineseChapterRe.MatchString(t) ||
			chineseNumRe.MatchString(t) || romanPrefixRe.MatchString(t) || canonicalHeadRe.MatchString(t) {
			return false
		}
		if affiliationRe.MatchString(t) {
			return false
		}
		return math.Abs(cand.FontSize-base.FontSize) <= base.FontSize*0.12 && cand.Bold == base.Bold
	}

	start, end := bestIdx, bestIdx
	for start > 0 && end-start < 4 {
		prev := lines[start-1]
		gap := lines[start].Rect[1] - prev.Rect[3]
		if gap > base.FontSize*1.25 || !sameTitleStyle(prev) {
			break
		}
		start--
	}
	for end+1 < len(lines) && end-start < 4 {
		nxt := lines[end+1]
		gap := nxt.Rect[1] - lines[end].Rect[3]
		if gap > base.FontSize*1.25 || !sameTitleStyle(nxt) {
			break
		}
		end++
	}
	return start, end
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

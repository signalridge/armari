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
	latexCmdRe       = regexp.MustCompile(`\\[a-zA-Z]+\*?\{([^}]*)\}|\\[a-zA-Z]+\*?`)
	singleCounterRe  = regexp.MustCompile(`(?i)^(?:chapter|section|part|appendix)\s+[0-9ivxlcdm]+$|^第[一二三四五六七八九十百千0-9]+[章节部分篇]$`)
	romanPrefixRe    = regexp.MustCompile(`^([IVXLCDM]+)\.\s+(.*)$`)
	numberedEngRe    = regexp.MustCompile(`^(\d+(?:\.\d+){0,3})\.?\s+(\S.*)$`)
	chineseChapterRe = regexp.MustCompile(`^第[一二三四五六七八九十百千0-9]+[章节部分篇](?:\s+\S.*|\S.*)$`)
	chineseNumRe     = regexp.MustCompile(`^(?:[一二三四五六七八九十]+、|（[一二三四五六七八九十0-9]+）|\([0-9]+\))\s*\S.*$`)
	canonicalHeadRe  = regexp.MustCompile(`(?i)^(?:abstract|introduction|related\s+work|background|preliminaries|problem\s+formulation|method(?:ology)?|approach|model|architecture|experiments?|evaluation|results?|ablation(?:\s+study)?|discussion|limitations?|conclusions?|acknowledg(?:e)?ments?|references?|bibliography|appendix|appendices|ethics\s+statement|broader\s+impact|reproducibility\s+statement|摘要|引言|绪论|相关工作|研究背景|方法|实验|实验结果|结果与分析|讨论|结论|总结|致谢|参考文献|附录)$`)
	structHeadingRe  = regexp.MustCompile(`^H([1-6])$`)
)

// normalizeBookmarkTitle strips simple LaTeX wrappers, normalizes leading Roman
// numerals to Arabic, and lowercases/collapses whitespace (PageIndex rules).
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
			s = strconv.Itoa(n) + ". " + m[2]
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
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

// detectHeadings assigns heading levels (1..6) per page/line index using:
//  1. StructTree semantic H1..H6 roles when present;
//  2. 3-tier PDF bookmark reconciliation (FULL / SKELETON / IGNORE);
//  3. Numbered English/Chinese/Roman/canonical headings and calibrated style
//     clique filtering (FPDFText_GetFontSize + font-name bold).
func detectHeadings(
	pageLines [][]visualLine,
	bookmarks []pdftext.Bookmark,
	bodyFS float64,
	titleLineIdx int,
) []map[int]int {
	nPages := len(pageLines)
	levels := make([]map[int]int, nPages)
	for p := range levels {
		levels[p] = make(map[int]int)
	}

	// Pass 1: StructTree H1..H6 headings (highest priority).
	for p, lines := range pageLines {
		for i, ln := range lines {
			if ln.IsRef || (p == 0 && i == titleLineIdx) {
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
	if tier != bookmarkTierIgnore {
		cursorPage, cursorLine := 0, 0
		matched := make(map[[2]int]bool, len(flatBMs))
		for _, bm := range flatBMs {
			if p, idx, ok := matchBookmarkToLine(bm, pageLines, bodyFS, titleLineIdx, cursorPage, cursorLine, matched); ok {
				if !(p == 0 && idx == titleLineIdx) && !pageLines[p][idx].IsRef {
					levels[p][idx] = minInt(6, maxInt(1, bm.Level))
					matched[[2]int{p, idx}] = true
					if p > cursorPage || (p == cursorPage && idx >= cursorLine) {
						cursorPage, cursorLine = p, idx+1
					}
				}
			}
		}
	}

	// In FULL bookmark mode, keep matched bookmarks + explicit StructTree headings;
	// references isolation runs independently via referenceMarks.
	if tier == bookmarkTierFull {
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
		for i, ln := range lines {
			if ln.IsRef || (p == 0 && i == titleLineIdx) || levels[p][i] > 0 {
				continue
			}
			if !isPlausibleHeadingLine(ln, bodyFS) {
				continue
			}
			lvl, explicit := classifyHeadingCandidate(ln, bodyFS)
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
	if strings.HasSuffix(t, ",") || strings.HasSuffix(t, ";") {
		return false
	}
	// Reject prose sentences ending in period (except short numbered headings like "1.").
	if strings.HasSuffix(t, ".") && runes > 30 && !numberedEngRe.MatchString(t) {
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

func classifyHeadingCandidate(ln visualLine, bodyFS float64) (level int, explicit bool) {
	t := strings.TrimSpace(ln.Text)

	// 1. Canonical academic section names (English & Chinese).
	if canonicalHeadRe.MatchString(t) {
		if ln.Bold || ln.FontSize >= bodyFS*0.95 {
			return 1, true
		}
	}

	// 2. Chinese headings (no Latin-letter requirement!).
	if chineseChapterRe.MatchString(t) {
		if strings.Contains(t, "节") {
			return 2, true
		}
		return 1, true
	}
	if chineseNumRe.MatchString(t) && (ln.Bold || ln.FontSize >= bodyFS*1.04) {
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
		if n, err := strconv.Atoi(firstSeg); err == nil && n >= 1 && n <= 30 {
			if ln.Bold || ln.FontSize >= bodyFS*1.04 || startsUpperOrCJK(rest) {
				depth := strings.Count(numPart, ".") + 1
				if ln.Bold || ln.FontSize >= bodyFS*1.04 || depth <= 2 && utf8.RuneCountInString(t) <= 60 {
					return minInt(4, depth), true
				}
			}
		}
	}

	// 4. Roman numeral headings ("II. RELATED WORK").
	if m := romanPrefixRe.FindStringSubmatch(t); len(m) == 3 {
		if n := romanToInt(m[1]); n >= 1 && n <= 20 && (ln.Bold || ln.FontSize >= bodyFS*1.04 || isAllUpperASCII(m[2])) {
			return 1, true
		}
	}

	// 5. Appendix letter headings ("A Extended Derivations", "B.1 Datasets").
	if isAnnexHeading(t) && (ln.Bold || ln.FontSize >= bodyFS*1.02) {
		depth := strings.Count(strings.Fields(t)[0], ".") + 1
		return minInt(3, depth), true
	}

	// 6. Visual style-only candidate (calibrated on FPDFText_GetFontSize, NOT loose char box height).
	if ln.FontSize >= bodyFS*1.12 {
		return 1, false
	}
	if ln.Bold && ln.FontSize >= bodyFS*0.98 && utf8.RuneCountInString(t) <= 60 && !strings.HasSuffix(t, ".") {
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
	titleLineIdx int,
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
			if matched[[2]int{p, i}] || (p == 0 && i == titleLineIdx) {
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

			tier := 0
			switch {
			case norm == bm.NormTitle:
				tier = 3
			case len(bmPrefix) >= 4 && strings.HasPrefix(norm, bmPrefix) && len(norm) <= len(bm.NormTitle)+20:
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

	// Repair PDFium U+FFFE / U+00AD break markers across visual lines.
	rawStrings := make([][]string, nPages)
	for p, lines := range pageLines {
		rawStrings[p] = make([]string, len(lines))
		for i, ln := range lines {
			rawStrings[p][i] = ln.Text
		}
	}
	vocab := buildHyphenVocab(rawStrings)
	for _, lines := range pageLines {
		for i := range lines {
			lines[i].Text = vocab.repairBreakMarkers(lines[i].Text)
		}
	}

	// Mark trailing reference lines via referenceMarks.
	for p, lines := range pageLines {
		rawStrings[p] = make([]string, len(lines))
		for i, ln := range lines {
			rawStrings[p][i] = ln.Text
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

	// Identify page-0 title line (largest font line in top 35% of page 0).
	titleLineIdx := detectTitleLineIndex(pageLines, pageHeights, bodyFS)

	// Detect headings (StructTree -> Bookmarks -> English/CJK + style clique).
	headingLevels := detectHeadings(pageLines, layout.Bookmarks, bodyFS, titleLineIdx)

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
			joined := joinWrappedLines(texts)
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

			// Title block on page 0?
			if p == 0 && i == titleLineIdx {
				flushPara()
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:    nextID(),
					Type:  docjson.BlockTitle,
					Text:  ln.Text,
					Spans: []docjson.Span{docjson.RectSpan(pageIdx, ln.Rect)},
				})
				i++
				continue
			}

			// Heading block?
			if lvl := headingLevels[p][i]; lvl > 0 && !ln.IsRef {
				flushPara()
				for len(sectionStack) > 0 && sectionStack[len(sectionStack)-1].level >= lvl {
					sectionStack = sectionStack[:len(sectionStack)-1]
				}
				sectionStack = append(sectionStack, struct {
					level int
					title string
				}{level: lvl, title: ln.Text})
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockHeading,
					Level:       lvl,
					SectionPath: currentSectionPath(),
					Text:        ln.Text,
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

func detectTitleLineIndex(pageLines [][]visualLine, pageHeights []float64, bodyFS float64) int {
	if len(pageLines) == 0 || len(pageLines[0]) == 0 {
		return -1
	}
	ph := 792.0
	if len(pageHeights) > 0 && pageHeights[0] > 0 {
		ph = pageHeights[0]
	}
	bestIdx := -1
	bestFS := bodyFS * 1.18
	for i, ln := range pageLines[0] {
		if ln.Rect[1] > ph*0.35 {
			break
		}
		t := strings.TrimSpace(ln.Text)
		// Once an explicit section heading appears, nothing below it is the paper title.
		if numberedEngRe.MatchString(t) || chineseChapterRe.MatchString(t) ||
			chineseNumRe.MatchString(t) || romanPrefixRe.MatchString(t) || canonicalHeadRe.MatchString(t) {
			break
		}
		if ln.FontSize > bestFS && utf8.RuneCountInString(t) >= 6 {
			bestFS = ln.FontSize
			bestIdx = i
		}
	}
	return bestIdx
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

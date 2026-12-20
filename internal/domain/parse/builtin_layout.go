package parse

import (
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

// layoutWord is a single word in top-left PDF page coordinates (§5.6).
type layoutWord struct {
	Text     string
	Rect     model.Rect // [x1, y1, x2, y2], top-left origin, Y downward.
	FontSize float64
	FontName string
	Bold     bool
	Italic   bool
	MCID     *int
}

// visualLine is a single reading-order line within one XY-cut leaf region.
type visualLine struct {
	PageIdx    int
	RegionID   int
	Text       string
	Words      []layoutWord
	Rect       model.Rect
	FontSize   float64
	FontName   string
	Bold       bool
	BoldRatio  float64
	Italic     bool
	StructRole string // Resolved from StructTree when tagged PDF ("H1".."H6", "Table", "Caption", etc.).
	IsRef      bool
}

var (
	marginLineNumRe = regexp.MustCompile(`^\d{1,4}$`)
	// P2-21: only match Arabic page numbers or canonical lowercase/uppercase
	// front-matter Roman numerals i..xxxix (never English words like "mid" or "CD").
	barePageNumRe  = regexp.MustCompile(`^(?:-?\s*\d{1,4}\s*-?|x{0,3}(?:ix|iv|v?i{0,3})|X{0,3}(?:IX|IV|V?I{0,3}))$`)
	captionStartRe = regexp.MustCompile(`^(?i)(?:fig(?:ure)?\.?|table|tab\.?)\s*\d+|^(?:图|表)\s*[0-9一二三四五六七八九十]+`)
	dotLeaderRe    = regexp.MustCompile(`(?:\.{3,}|·{3,}|…{2,})\s*\d*$`)
)

func convertPageWordsTopLeft(pg pdftext.Page) []layoutWord {
	pageH := pg.Height
	if pageH <= 0 {
		for _, w := range pg.Words {
			if w.Rect.Top > pageH {
				pageH = w.Rect.Top
			}
		}
		if pageH <= 0 {
			pageH = 792
		}
	}
	words := make([]layoutWord, 0, len(pg.Words))
	for _, w := range pg.Words {
		txt := strings.TrimSpace(w.Text)
		if txt == "" {
			continue
		}
		r := docjson.FromBottomLeftRect(w.Rect.Left, w.Rect.Bottom, w.Rect.Right, w.Rect.Top, pageH)
		fs := w.FontSize
		if fs <= 0 {
			fs = r[3] - r[1]
		}
		words = append(words, layoutWord{
			Text:     txt,
			Rect:     r,
			FontSize: fs,
			FontName: w.FontName,
			Bold:     w.Bold,
			Italic:   w.Italic,
			MCID:     w.MCID,
		})
	}
	return words
}

func convertRectsTopLeft(rects []pdftext.Rect, pageH float64) []model.Rect {
	if len(rects) == 0 {
		return nil
	}
	out := make([]model.Rect, 0, len(rects))
	for _, r := range rects {
		out = append(out, docjson.FromBottomLeftRect(r.Left, r.Bottom, r.Right, r.Top, pageH))
	}
	return out
}

func convertHorizRulesTopLeft(rules []pdftext.Rule, pageH float64) []model.Rect {
	if len(rules) == 0 {
		return nil
	}
	var out []model.Rect
	for _, r := range rules {
		if !r.Horizontal {
			continue
		}
		out = append(out, docjson.FromBottomLeftRect(r.Rect.Left, r.Rect.Bottom, r.Rect.Right, r.Rect.Top, pageH))
	}
	return out
}

// estimateBodyFontSize computes the character-weighted median font size across
// the entire document, clamped to a reasonable academic body range.
func estimateBodyFontSize(allPages [][]layoutWord) float64 {
	type sample struct {
		fs     float64
		weight int
	}
	var samples []sample
	total := 0
	for _, words := range allPages {
		for _, w := range words {
			if w.FontSize < 5 || w.FontSize > 40 {
				continue
			}
			n := utf8.RuneCountInString(w.Text)
			if n <= 0 {
				continue
			}
			samples = append(samples, sample{fs: math.Round(w.FontSize*2) / 2, weight: n})
			total += n
		}
	}
	if total == 0 {
		return 10.0
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].fs < samples[j].fs })
	target := total / 2
	acc := 0
	for _, s := range samples {
		acc += s.weight
		if acc >= target {
			if s.fs < 7.5 {
				return 7.5
			}
			if s.fs > 16.0 {
				return 16.0
			}
			return s.fs
		}
	}
	return 10.0
}

// stripMarginLineNumbers removes review-draft margin line numbers (e.g., ICLR,
// NeurIPS, ICML anonymous submissions with 001..054 down the left or right margin).
func stripMarginLineNumbers(words []layoutWord, pageW float64) []layoutWord {
	if len(words) < 6 || pageW <= 0 {
		return words
	}
	drop := make(map[int]bool)

	checkSide := func(leftSide bool) {
		type cand struct {
			idx int
			num int
			x1  float64
			x2  float64
			cx  float64
			y   float64
		}
		var cands []cand
		for i, w := range words {
			if !marginLineNumRe.MatchString(w.Text) {
				continue
			}
			if leftSide && w.Rect[2] > pageW*0.14 {
				continue
			}
			if !leftSide && w.Rect[0] < pageW*0.86 {
				continue
			}
			n, err := strconv.Atoi(w.Text)
			if err != nil {
				continue
			}
			cands = append(cands, cand{
				idx: i,
				num: n,
				x1:  w.Rect[0],
				x2:  w.Rect[2],
				cx:  (w.Rect[0] + w.Rect[2]) * 0.5,
				y:   (w.Rect[1] + w.Rect[3]) * 0.5,
			})
		}
		if len(cands) < 6 {
			return
		}
		// Cluster candidates by narrow horizontal strip (±16pt) so a section number
		// like "1" at the body margin never merges with or spoils the margin line-number strip.
		type strip struct {
			cx    float64
			items []cand
		}
		var strips []strip
		for _, c := range cands {
			placed := false
			for si := range strips {
				if math.Abs(c.cx-strips[si].cx) <= 16.0 {
					strips[si].items = append(strips[si].items, c)
					n := float64(len(strips[si].items))
					strips[si].cx = (strips[si].cx*(n-1) + c.cx) / n
					placed = true
					break
				}
			}
			if !placed {
				strips = append(strips, strip{cx: c.cx, items: []cand{c}})
			}
		}

		for _, st := range strips {
			if len(st.items) < 6 {
				continue
			}
			sort.Slice(st.items, func(i, j int) bool { return st.items[i].y < st.items[j].y })
			minX, maxX := st.items[0].x1, st.items[0].x2
			incPairs := 0
			for i := range st.items {
				if st.items[i].x1 < minX {
					minX = st.items[i].x1
				}
				if st.items[i].x2 > maxX {
					maxX = st.items[i].x2
				}
				if i > 0 && st.items[i].num > st.items[i-1].num && st.items[i].num-st.items[i-1].num <= 10 {
					incPairs++
				}
			}
			if maxX-minX <= 32.0 && incPairs*10 >= (len(st.items)-1)*7 {
				for _, c := range st.items {
					drop[c.idx] = true
				}
			}
		}
	}

	checkSide(true)
	checkSide(false)
	if len(drop) == 0 {
		return words
	}
	kept := make([]layoutWord, 0, len(words)-len(drop))
	for i, w := range words {
		if !drop[i] {
			kept = append(kept, w)
		}
	}
	return kept
}

// filterFigureAxisText drops small graphic axis/tick labels located strictly
// inside detected image/vector figure boxes while preserving captions.
func filterFigureAxisText(words []layoutWord, figures []model.Rect, bodyFS float64) []layoutWord {
	if len(words) == 0 || len(figures) == 0 {
		return words
	}
	// Quick pre-check: mark Y bands that start with "Figure N:" / "Table N:" so
	// captions slightly overlapping a graphic border are never stripped.
	captionYs := make([]float64, 0)
	for _, w := range words {
		if captionStartRe.MatchString(w.Text) {
			captionYs = append(captionYs, (w.Rect[1]+w.Rect[3])*0.5)
		}
	}
	isNearCaptionY := func(cy float64) bool {
		for _, y := range captionYs {
			if math.Abs(cy-y) <= bodyFS*0.8 {
				return true
			}
		}
		return false
	}

	const pad = 2.0
	kept := make([]layoutWord, 0, len(words))
	for _, w := range words {
		cx := (w.Rect[0] + w.Rect[2]) * 0.5
		cy := (w.Rect[1] + w.Rect[3]) * 0.5
		inFig := false
		for _, f := range figures {
			if cx >= f[0]-pad && cx <= f[2]+pad && cy >= f[1]-pad && cy <= f[3]+pad {
				inFig = true
				break
			}
		}
		if inFig && !isNearCaptionY(cy) && w.FontSize <= bodyFS*0.92 {
			continue
		}
		kept = append(kept, w)
	}
	return kept
}

// xyCutOrder recursively splits a page's words into reading-order regions using
// PageIndex-style XY-cut with full-width header band isolation, TOC dot-leader
// rejection, and >30% numeric-table guard.
func xyCutOrder(words []layoutWord, pageW, bodyFS float64, depth int) [][]layoutWord {
	if len(words) == 0 {
		return nil
	}
	if len(words) < 6 || depth >= 3 || pageW <= 0 {
		return [][]layoutWord{words}
	}

	minX, maxX := words[0].Rect[0], words[0].Rect[2]
	for _, w := range words[1:] {
		if w.Rect[0] < minX {
			minX = w.Rect[0]
		}
		if w.Rect[2] > maxX {
			maxX = w.Rect[2]
		}
	}
	regW := maxX - minX
	if regW < pageW*0.42 {
		return [][]layoutWord{words}
	}

	// 1. Try direct clean X-cut (vertical gutter across entire region).
	// If any horizontal line band crosses the candidate gutter (e.g. a full-width
	// title, author block, abstract, or spanning table above a 2-column body),
	// defer to mixed-layout Y-band isolation first so titles/authors are never
	// sliced vertically down the middle.
	var directGX float64
	hasDirectGX := false
	if gx, ok := findVerticalGutter(words, minX, maxX, pageW, bodyFS); ok {
		directGX = gx
		hasDirectGX = true
		if !hasBandCrossingGutter(words, gx, bodyFS) {
			var left, right []layoutWord
			for _, w := range words {
				if (w.Rect[0]+w.Rect[2])*0.5 < gx {
					left = append(left, w)
				} else {
					right = append(right, w)
				}
			}
			if validateColumnSplit(left, right, pageW, bodyFS) {
				out := xyCutOrder(left, pageW, bodyFS, depth+1)
				out = append(out, xyCutOrder(right, pageW, bodyFS, depth+1)...)
				return out
			}
		}
	}

	// 2. Mixed layout (e.g. full-width title/abstract/spanning table + multi-column body):
	// Group words into horizontal Y-bands and search for a gutter that cleanly
	// separates >= 50% of bands while isolating crossing full-width bands via Y-cut.
	bands := groupWordsIntoYBands(words, bodyFS)
	if len(bands) >= 4 {
		bestGX, crossing := findMixedLayoutGutter(bands, minX, maxX, pageW, bodyFS)
		if bestGX > 0 {
			// Partition contiguous crossing vs non-crossing runs into Y-cut strips.
			type strip struct {
				isCrossing bool
				words      []layoutWord
			}
			var strips []strip
			for bi, band := range bands {
				isCross := crossing[bi]
				if len(strips) == 0 || strips[len(strips)-1].isCrossing != isCross {
					strips = append(strips, strip{isCrossing: isCross})
				}
				strips[len(strips)-1].words = append(strips[len(strips)-1].words, band...)
			}
			if len(strips) > 1 {
				var out [][]layoutWord
				for _, st := range strips {
					if st.isCrossing {
						out = append(out, st.words)
					} else {
						// Do not increment depth for Y-strips: len(strips) > 1 strictly
						// reduces band count, so recursion terminates without exhausting
						// the X-cut depth budget on pages with title + author + footnote strips.
						out = append(out, xyCutOrder(st.words, pageW, bodyFS, depth)...)
					}
				}
				return out
			}
		}
	}

	// 3. Fallback to direct X-cut if a valid gutter was found but mixed-layout
	// strip partitioning could not separate it (e.g. stray watermark noise).
	if hasDirectGX {
		var left, right []layoutWord
		for _, w := range words {
			if (w.Rect[0]+w.Rect[2])*0.5 < directGX {
				left = append(left, w)
			} else {
				right = append(right, w)
			}
		}
		if validateColumnSplit(left, right, pageW, bodyFS) {
			out := xyCutOrder(left, pageW, bodyFS, depth+1)
			out = append(out, xyCutOrder(right, pageW, bodyFS, depth+1)...)
			return out
		}
	}
	return [][]layoutWord{words}
}

// hasBandCrossingGutter reports whether any horizontal text band crosses gx
// (either a word overlaps the gutter band or left/right words in the same line
// are separated by less than minGutter across gx).
func hasBandCrossingGutter(words []layoutWord, gx, bodyFS float64) bool {
	if bodyFS <= 0 {
		bodyFS = 10.0
	}
	minGutter := math.Max(6.0, 0.6*bodyFS)
	halfGap := minGutter * 0.5
	for _, w := range words {
		if w.Rect[0] < gx+halfGap && w.Rect[2] > gx-halfGap {
			return true
		}
	}
	bands := groupWordsIntoYBands(words, bodyFS)
	for _, band := range bands {
		hasL, hasR := false, false
		maxLeft := -1e9
		minRight := 1e9
		for _, w := range band {
			if w.Rect[2] <= gx {
				hasL = true
				if w.Rect[2] > maxLeft {
					maxLeft = w.Rect[2]
				}
			} else if w.Rect[0] >= gx {
				hasR = true
				if w.Rect[0] < minRight {
					minRight = w.Rect[0]
				}
			}
		}
		if hasL && hasR && (minRight-maxLeft) < minGutter {
			return true
		}
	}
	return false
}

func findVerticalGutter(words []layoutWord, minX, maxX, pageW, bodyFS float64) (float64, bool) {
	regW := maxX - minX
	const step = 2.0
	nBins := int(math.Ceil(regW/step)) + 1
	if nBins < 20 || nBins > 4096 {
		return 0, false
	}
	occ := make([]int, nBins)
	for _, w := range words {
		x0 := int(math.Floor((w.Rect[0] - minX) / step))
		x1 := int(math.Ceil((w.Rect[2]-minX)/step)) - 1
		if x1 < x0 {
			x1 = x0
		}
		if x0 < 0 {
			x0 = 0
		}
		if x1 >= nBins {
			x1 = nBins - 1
		}
		for x := x0; x <= x1; x++ {
			occ[x]++
		}
	}

	// P1-7: 2pt histogram with <= 1% word noise tolerance (pdfctx lines.py:88-118)
	// and minGutter = max(6pt, 0.6*bodyFS) so narrow 8.3pt academic gutters split.
	if bodyFS <= 0 {
		bodyFS = 10.0
	}
	minGutter := math.Max(6.0, 0.6*bodyFS)
	maxNoise := int(float64(len(words)) * 0.01)
	lo := int(math.Floor((regW * 0.18) / step))
	hi := int(math.Ceil((regW * 0.82) / step))
	if hi > nBins {
		hi = nBins
	}
	center := regW * 0.5

	bestScore := -1.0
	bestCenter := 0.0
	for i := lo; i < hi; {
		if occ[i] > maxNoise {
			i++
			continue
		}
		j := i
		for j < hi && occ[j] <= maxNoise {
			j++
		}
		gapW := float64(j-i) * step
		if gapW >= minGutter {
			mid := (float64(i+j) * 0.5) * step
			// Prefer wide gutters near the horizontal center.
			distPenalty := 1.0 - math.Abs(mid-center)/regW
			score := gapW * (0.5 + distPenalty)
			if score > bestScore {
				bestScore = score
				bestCenter = minX + mid
			}
		}
		i = j
	}
	return bestCenter, bestScore > 0
}

func groupWordsIntoYBands(words []layoutWord, bodyFS float64) [][]layoutWord {
	sorted := append([]layoutWord(nil), words...)
	sort.Slice(sorted, func(i, j int) bool {
		yi := (sorted[i].Rect[1] + sorted[i].Rect[3]) * 0.5
		yj := (sorted[j].Rect[1] + sorted[j].Rect[3]) * 0.5
		if math.Abs(yi-yj) > 1.0 {
			return yi < yj
		}
		return sorted[i].Rect[0] < sorted[j].Rect[0]
	})

	tol := math.Max(2.5, bodyFS*0.45)
	var bands [][]layoutWord
	var bandY []float64
	for _, w := range sorted {
		cy := (w.Rect[1] + w.Rect[3]) * 0.5
		if len(bands) > 0 && math.Abs(cy-bandY[len(bandY)-1]) <= tol {
			bands[len(bands)-1] = append(bands[len(bands)-1], w)
			n := float64(len(bands[len(bands)-1]))
			bandY[len(bandY)-1] = (bandY[len(bandY)-1]*(n-1) + cy) / n
		} else {
			bands = append(bands, []layoutWord{w})
			bandY = append(bandY, cy)
		}
	}
	return bands
}

func findMixedLayoutGutter(bands [][]layoutWord, minX, maxX, pageW, bodyFS float64) (float64, []bool) {
	regW := maxX - minX
	if bodyFS <= 0 {
		bodyFS = 10.0
	}
	minGutter := math.Max(6.0, 0.6*bodyFS)
	halfGap := minGutter * 0.5

	// Test candidate gutter X values across [25%, 75%] of region width at 2pt
	// granularity so narrow 8.3pt gutters are never stepped over (P1-7 + Minor 5).
	bestGX := 0.0
	bestSplitCount := 0
	var bestCrossing []bool

	const step = 2.0
	for gx := minX + regW*0.25; gx <= minX+regW*0.75; gx += step {
		crossing := make([]bool, len(bands))
		splitBands := 0
		crossCount := 0
		bothSidesBands := 0
		for bi, band := range bands {
			hasL, hasR, crosses := false, false, false
			for _, w := range band {
				if w.Rect[0] < gx+halfGap && w.Rect[2] > gx-halfGap {
					crosses = true
					break
				}
				if w.Rect[2] <= gx-halfGap {
					hasL = true
				}
				if w.Rect[0] >= gx+halfGap {
					hasR = true
				}
			}
			// Also detect wide single-line prose crossing gx even if a space falls right on gx:
			// a band with gap across gx < minGutter*1.1 is a continuous full-width line!
			if !crosses && hasL && hasR {
				maxLeft := -1e9
				minRight := 1e9
				for _, w := range band {
					if w.Rect[2] <= gx && w.Rect[2] > maxLeft {
						maxLeft = w.Rect[2]
					}
					if w.Rect[0] >= gx && w.Rect[0] < minRight {
						minRight = w.Rect[0]
					}
				}
				if minRight-maxLeft < minGutter {
					crosses = true
				}
			}
			if crosses {
				crossing[bi] = true
				crossCount++
			} else {
				splitBands++
				if hasL && hasR {
					bothSidesBands++
				}
			}
		}
		// Require genuine mixed layout: at least 1 crossing band and >= 2 two-column bands.
		if crossCount >= 1 && bothSidesBands >= 2 && splitBands > bestSplitCount && splitBands*2 >= len(bands) {
			bestSplitCount = splitBands
			bestGX = gx
			bestCrossing = crossing
		}
	}
	return bestGX, bestCrossing
}

// validateColumnSplit enforces PageIndex + pdfctx anti-false-split guards:
//   - each side has >= 2 lines and >= 3 words and width >= 15% of pageW;
//   - TOC dot-leader lines are not split into columns;
//   - numeric tables (>30% numeric tokens on either side with aligned Y baselines) are kept intact.
func validateColumnSplit(left, right []layoutWord, pageW, bodyFS float64) bool {
	if len(left) < 3 || len(right) < 3 {
		return false
	}
	leftLines := assembleVisualLines(0, 0, left, bodyFS)
	rightLines := assembleVisualLines(0, 0, right, bodyFS)
	if len(leftLines) < 2 || len(rightLines) < 2 {
		return false
	}

	lw := wordsSpanWidth(left)
	rw := wordsSpanWidth(right)
	if lw < pageW*0.15 || rw < pageW*0.15 {
		return false
	}

	// TOC dot-leader guard.
	dotLines := 0
	for _, ln := range leftLines {
		if dotLeaderRe.MatchString(ln.Text) {
			dotLines++
		}
	}
	if dotLines*5 >= len(leftLines)*2 && dotLines >= 2 {
		return false
	}

	// Numeric-table guard (>30% numeric tokens on either side AND >= 50% aligned Y baselines).
	if numericWordRatio(left) > 0.30 || numericWordRatio(right) > 0.30 {
		aligned := 0
		tol := math.Max(3.0, bodyFS*0.5)
		for _, ll := range leftLines {
			ly := (ll.Rect[1] + ll.Rect[3]) * 0.5
			for _, rl := range rightLines {
				ry := (rl.Rect[1] + rl.Rect[3]) * 0.5
				if math.Abs(ly-ry) <= tol {
					aligned++
					break
				}
			}
		}
		minLines := len(leftLines)
		if len(rightLines) < minLines {
			minLines = len(rightLines)
		}
		if minLines > 0 && aligned*2 >= minLines {
			return false
		}
	}
	return true
}

func wordsSpanWidth(words []layoutWord) float64 {
	if len(words) == 0 {
		return 0
	}
	minX, maxX := words[0].Rect[0], words[0].Rect[2]
	for _, w := range words[1:] {
		if w.Rect[0] < minX {
			minX = w.Rect[0]
		}
		if w.Rect[2] > maxX {
			maxX = w.Rect[2]
		}
	}
	return maxX - minX
}

func numericWordRatio(words []layoutWord) float64 {
	if len(words) == 0 {
		return 0
	}
	num := 0
	for _, w := range words {
		if isNumericToken(w.Text) {
			num++
		}
	}
	return float64(num) / float64(len(words))
}

func isNumericToken(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	digits := 0
	other := 0
	for _, r := range s {
		switch {
		case unicode.IsDigit(r):
			digits++
		case strings.ContainsRune(".,%+-±×/()[]—–-:*~<>", r):
			// numeric punctuation
		default:
			other++
		}
	}
	if digits == 0 {
		// Common table checkmark/dash symbols.
		return s == "-" || s == "—" || s == "–" || s == "✓" || s == "✗" || s == "N/A"
	}
	return other <= 2 && digits >= other
}

func assembleVisualLines(pageIdx, regionID int, words []layoutWord, bodyFS float64) []visualLine {
	if len(words) == 0 {
		return nil
	}
	bands := groupWordsIntoYBands(words, bodyFS)
	lines := make([]visualLine, 0, len(bands))
	for _, band := range bands {
		sort.Slice(band, func(i, j int) bool { return band[i].Rect[0] < band[j].Rect[0] })

		rect := band[0].Rect
		totalChars := 0
		boldChars := 0
		italicChars := 0
		fsWeighted := 0.0
		fontCounts := make(map[string]int)

		var sb strings.Builder
		for i, w := range band {
			rect = unionModelRect(rect, w.Rect)
			n := utf8.RuneCountInString(w.Text)
			totalChars += n
			if w.Bold {
				boldChars += n
			}
			if w.Italic {
				italicChars += n
			}
			fsWeighted += w.FontSize * float64(n)
			if w.FontName != "" {
				fontCounts[w.FontName] += n
			}

			if i > 0 {
				prev := band[i-1]
				gap := w.Rect[0] - prev.Rect[2]
				if shouldInsertSpaceBetweenWords(prev.Text, w.Text, gap, w.FontSize) {
					sb.WriteByte(' ')
				}
			}
			sb.WriteString(w.Text)
		}

		fs := bodyFS
		if totalChars > 0 {
			fs = fsWeighted / float64(totalChars)
		}
		var topFont string
		topFontN := 0
		for fn, c := range fontCounts {
			if c > topFontN {
				topFont = fn
				topFontN = c
			}
		}

		txt := strings.TrimSpace(sb.String())
		if txt == "" {
			continue
		}
		boldRatio := 0.0
		if totalChars > 0 {
			boldRatio = float64(boldChars) / float64(totalChars)
		}
		lines = append(lines, visualLine{
			PageIdx:   pageIdx,
			RegionID:  regionID,
			Text:      txt,
			Words:     band,
			Rect:      rect,
			FontSize:  fs,
			FontName:  topFont,
			Bold:      totalChars > 0 && boldChars*2 >= totalChars,
			BoldRatio: boldRatio,
			Italic:    totalChars > 0 && italicChars*2 >= totalChars,
		})
	}
	return lines
}

func shouldInsertSpaceBetweenWords(prev, next string, gap, fs float64) bool {
	lastPrev, _ := utf8.DecodeLastRuneInString(prev)
	firstNext, _ := utf8.DecodeRuneInString(next)
	if isCJK(lastPrev) && isCJK(firstNext) && gap <= fs*0.45 {
		return false
	}
	return true
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFF00 && r <= 0xFFEF) ||
		(r >= 0x3040 && r <= 0x30FF)
}

func unionModelRect(a, b model.Rect) model.Rect {
	return model.Rect{
		math.Min(a[0], b[0]),
		math.Min(a[1], b[1]),
		math.Max(a[2], b[2]),
		math.Max(a[3], b[3]),
	}
}

// stripVisualRunningEdges removes repeating running headers/footers and isolated
// margin page numbers while preserving visualLine coordinates and font styles.
func stripVisualRunningEdges(pages [][]visualLine, pageHeights []float64) [][]visualLine {
	// 1. Remove isolated bare page numbers in top 7% or bottom 7% margins.
	for p, lines := range pages {
		ph := 792.0
		if p < len(pageHeights) && pageHeights[p] > 0 {
			ph = pageHeights[p]
		}
		kept := lines[:0:0]
		for _, ln := range lines {
			t := strings.TrimSpace(ln.Text)
			inTopOrBottom := ln.Rect[1] < ph*0.07 || ln.Rect[3] > ph*0.93
			if inTopOrBottom && t != "" && barePageNumRe.MatchString(t) {
				continue
			}
			kept = append(kept, ln)
		}
		pages[p] = kept
	}

	// 2. Remove repeating top/bottom edge lines across pages (same rules as stripRunningEdges).
	n := len(pages)
	if n < edgeMinPages {
		return pages
	}
	threshold := int(math.Ceil(edgeMinShare * float64(n)))
	if threshold < edgeMinPages {
		threshold = edgeMinPages
	}
	counts := map[string]int{}
	for _, lines := range pages {
		seen := map[string]struct{}{}
		for i, ln := range lines {
			if i >= edgeLineWindow && i < len(lines)-edgeLineWindow {
				continue
			}
			if utf8.RuneCountInString(ln.Text) > edgeMaxLineLen {
				continue
			}
			key := normalizeEdgeLine(ln.Text)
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
		kept := lines[:0:0]
		for i, ln := range lines {
			isEdge := i < edgeLineWindow || i >= len(lines)-edgeLineWindow
			if isEdge && utf8.RuneCountInString(ln.Text) <= edgeMaxLineLen && counts[normalizeEdgeLine(ln.Text)] >= threshold {
				continue
			}
			kept = append(kept, ln)
		}
		pages[p] = kept
	}
	return pages
}

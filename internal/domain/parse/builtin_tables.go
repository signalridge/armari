package parse

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/model"
)

var eqNumRe = regexp.MustCompile(`^[\(\[]\d+(?:\.\d+)*[\)\]]$`)

type tableCell struct {
	Text string
	X1   float64
	X2   float64
}

type detectedTable struct {
	PageIdx     int
	RegionID    int
	StartLine   int   // Inclusive index into page's visualLines (first matched row).
	EndLine     int   // Exclusive index into page's visualLines (last matched row + 1).
	LineIndices []int // Exact sorted line indices consumed by this table.
	Header      []string
	Rows        [][]string
	Caption     string
	Rect        model.Rect
	HasCaption  bool
}

type lineTableKind int

const (
	lineKindProse lineTableKind = iota
	lineKindY                   // Multi-cell text/header candidate.
	lineKindT                   // Multi-cell table data row (numeric/symbol or >=3 cols or rule-bracketed).
)

// detectPageTables finds booktabs-ruled and borderless T/Y tables on a single
// page. Borderless runs follow pdfctx's strict constraint: must begin with a
// T/Y line and contain at least 2 T rows.
func detectPageTables(lines []visualLine, horizRules []model.Rect, bodyFS float64) []detectedTable {
	if len(lines) < 2 {
		return nil
	}

	used := make([]bool, len(lines))
	var tables []detectedTable

	// 1. Booktabs strong prior: group horizontal rules with overlapping X spans
	// into table vertical bands [topRuleY, bottomRuleY].
	type ruleBand struct {
		x1, x2     float64
		topY, botY float64
		midYs      []float64
	}
	var bands []ruleBand
	sortedRules := append([]model.Rect(nil), horizRules...)
	sort.Slice(sortedRules, func(i, j int) bool { return sortedRules[i][1] < sortedRules[j][1] })

	for _, r := range sortedRules {
		rw := r[2] - r[0]
		if rw < 100 {
			continue
		}
		ry := (r[1] + r[3]) * 0.5
		attached := false
		for bi := range bands {
			b := &bands[bi]
			ov := math.Min(r[2], b.x2) - math.Max(r[0], b.x1)
			minW := math.Min(rw, b.x2-b.x1)
			if ov >= minW*0.65 && ry-b.botY <= 220 {
				if ry > b.botY {
					b.midYs = append(b.midYs, b.botY)
					b.botY = ry
				}
				b.x1 = math.Min(b.x1, r[0])
				b.x2 = math.Max(b.x2, r[2])
				attached = true
				break
			}
		}
		if !attached {
			bands = append(bands, ruleBand{x1: r[0], x2: r[2], topY: ry, botY: ry})
		}
	}

	for _, b := range bands {
		if b.botY-b.topY < bodyFS*1.5 {
			continue
		}
		// Group lines matching the rule band by RegionID so a rule touching an
		// adjacent column never swallows prose/headings from another region or
		// intervening non-matching lines.
		byRegion := make(map[int][]int)
		var regionOrder []int
		for i, ln := range lines {
			if used[i] || ln.IsRef || captionStartRe.MatchString(ln.Text) {
				continue
			}
			cy := (ln.Rect[1] + ln.Rect[3]) * 0.5
			if cy >= b.topY-4 && cy <= b.botY+4 && ln.Rect[2] >= b.x1-10 && ln.Rect[0] <= b.x2+10 {
				if _, seen := byRegion[ln.RegionID]; !seen {
					regionOrder = append(regionOrder, ln.RegionID)
				}
				byRegion[ln.RegionID] = append(byRegion[ln.RegionID], i)
			}
		}
		midY := 0.0
		if len(b.midYs) > 1 {
			midY = b.midYs[1] // first rule after topRule is midrule
		}
		for _, rid := range regionOrder {
			indices := byRegion[rid]
			if len(indices) < 2 {
				continue
			}
			// Require at least 2 multi-cell rows inside the rule band for this
			// region so decorative horizontal rules under titles/abstracts or
			// slight overlap with an adjacent prose column aren't mistaken for tables.
			multiCellRows := 0
			for _, idx := range indices {
				if len(splitLineCells(lines[idx], bodyFS)) >= 2 {
					multiCellRows++
				}
			}
			if multiCellRows < 2 {
				continue
			}
			if tbl, ok := buildTableFromIndices(lines, indices, midY, bodyFS); ok {
				tables = append(tables, tbl)
				for _, idx := range indices {
					used[idx] = true
				}
			}
		}
	}

	// 2. Borderless T/Y runs on remaining lines.
	kinds := make([]lineTableKind, len(lines))
	for i, ln := range lines {
		if used[i] {
			continue
		}
		kinds[i] = classifyTableLine(ln, bodyFS)
	}

	for i := 0; i < len(lines); {
		if used[i] || (kinds[i] != lineKindT && kinds[i] != lineKindY) {
			i++
			continue
		}
		start := i
		regionID := lines[i].RegionID
		tCount := 0
		end := i
		for j := i; j < len(lines); j++ {
			if used[j] || lines[j].RegionID != regionID {
				break
			}
			if j > i && lines[j].Rect[1]-lines[j-1].Rect[3] > bodyFS*3.2 {
				break
			}
			if kinds[j] == lineKindT {
				tCount++
				end = j + 1
				continue
			}
			if kinds[j] == lineKindY {
				end = j + 1
				continue
			}
			// Allow a single short non-caption bridge line bounded by T lines.
			if j+1 < len(lines) && !used[j+1] && kinds[j+1] == lineKindT &&
				utf8.RuneCountInString(lines[j].Text) <= 45 && !captionStartRe.MatchString(lines[j].Text) {
				end = j + 1
				continue
			}
			break
		}
		// Trim trailing Y lines that have no T line after them.
		for end > start && kinds[end-1] != lineKindT {
			end--
		}
		if tCount >= 2 && end-start >= 2 {
			indices := make([]int, 0, end-start)
			for k := start; k < end; k++ {
				indices = append(indices, k)
			}
			if tbl, ok := buildTableFromIndices(lines, indices, 0, bodyFS); ok {
				tables = append(tables, tbl)
				for _, k := range indices {
					used[k] = true
				}
			}
		}
		if end > i {
			i = end
		} else {
			i++
		}
	}

	sort.Slice(tables, func(i, j int) bool { return tables[i].StartLine < tables[j].StartLine })
	return tables
}

func splitLineCells(ln visualLine, bodyFS float64) []tableCell {
	if len(ln.Words) == 0 {
		return nil
	}
	fs := ln.FontSize
	if fs <= 0 {
		fs = bodyFS
	}
	gapThresh := math.Max(10.0, fs*1.35)

	var cells []tableCell
	var curWords []string
	curX1 := ln.Words[0].Rect[0]
	curX2 := ln.Words[0].Rect[2]
	curWords = append(curWords, ln.Words[0].Text)

	for i := 1; i < len(ln.Words); i++ {
		w := ln.Words[i]
		if w.Rect[0]-curX2 >= gapThresh {
			cells = append(cells, tableCell{
				Text: strings.Join(curWords, " "),
				X1:   curX1,
				X2:   curX2,
			})
			curWords = curWords[:0]
			curX1 = w.Rect[0]
		}
		curWords = append(curWords, w.Text)
		if w.Rect[2] > curX2 {
			curX2 = w.Rect[2]
		}
	}
	cells = append(cells, tableCell{
		Text: strings.Join(curWords, " "),
		X1:   curX1,
		X2:   curX2,
	})
	return cells
}

func classifyTableLine(ln visualLine, bodyFS float64) lineTableKind {
	if ln.IsRef || captionStartRe.MatchString(ln.Text) {
		return lineKindProse
	}
	cells := splitLineCells(ln, bodyFS)
	if len(cells) < 2 {
		return lineKindProse
	}
	// Reject numbered reference lines or list items split by an indent gap.
	if len(cells) == 2 && refEntryRe.MatchString(ln.Text) {
		return lineKindProse
	}
	// P2-21: reject displayed equation lines with right-aligned equation numbers
	// like "y = Wx + b   (1)" and math formula lines.
	if len(cells) == 2 {
		c1 := strings.TrimSpace(cells[1].Text)
		if eqNumRe.MatchString(c1) {
			return lineKindProse
		}
		if containsMathOperator(cells[0].Text) && !cellLooksNumeric(c1) {
			return lineKindProse
		}
	}
	// P2-21: reject monotonic chart axis tick sequences like "0  20  40  60".
	if isMonotonicTickRow(cells) {
		return lineKindProse
	}
	numCells := 0
	for _, c := range cells[1:] {
		if cellLooksNumeric(c.Text) {
			numCells++
		}
	}
	if numCells >= 1 || len(cells) >= 3 {
		return lineKindT
	}
	return lineKindY
}

func containsMathOperator(s string) bool {
	return strings.ContainsAny(s, "=∑∫∈∀∃→≈≤≥≠∝∂∇")
}

// isMonotonicTickRow identifies pure chart axis tick rows (>=3 strictly
// monotonic bare numbers with no letters, percentages, or ± error bars).
func isMonotonicTickRow(cells []tableCell) bool {
	if len(cells) < 3 {
		return false
	}
	prev := math.Inf(-1)
	for _, c := range cells {
		t := strings.TrimSpace(c.Text)
		if t == "" || strings.ContainsAny(t, "%±") {
			return false
		}
		v, err := strconv.ParseFloat(t, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
		if v <= prev {
			return false
		}
		prev = v
	}
	return true
}

func cellLooksNumeric(s string) bool {
	parts := strings.Fields(s)
	if len(parts) == 0 {
		return false
	}
	num := 0
	for _, p := range parts {
		if isNumericToken(p) {
			num++
		}
	}
	return num > 0 && num*2 >= len(parts)
}

func buildTableFromIndices(lines []visualLine, indices []int, midRuleY, bodyFS float64) (detectedTable, bool) {
	if len(indices) < 2 {
		return detectedTable{}, false
	}
	start := indices[0]
	end := indices[len(indices)-1] + 1
	rowCells := make([][]tableCell, 0, len(indices))
	rect := lines[start].Rect
	for _, idx := range indices {
		rect = unionModelRect(rect, lines[idx].Rect)
		rowCells = append(rowCells, splitLineCells(lines[idx], bodyFS))
	}

	// Cluster cell X-intervals into columns.
	type colSpan struct {
		x1, x2 float64
	}
	var allCells []tableCell
	for _, rc := range rowCells {
		allCells = append(allCells, rc...)
	}
	sort.Slice(allCells, func(i, j int) bool { return allCells[i].X1 < allCells[j].X1 })

	var cols []colSpan
	for _, c := range allCells {
		merged := false
		for ci := range cols {
			if c.X1 <= cols[ci].x2+6.0 && c.X2 >= cols[ci].x1-6.0 {
				cols[ci].x1 = math.Min(cols[ci].x1, c.X1)
				cols[ci].x2 = math.Max(cols[ci].x2, c.X2)
				merged = true
				break
			}
		}
		if !merged {
			cols = append(cols, colSpan{x1: c.X1, x2: c.X2})
		}
	}
	if len(cols) < 2 || len(cols) > 20 {
		return detectedTable{}, false
	}
	sort.Slice(cols, func(i, j int) bool { return cols[i].x1 < cols[j].x1 })

	grid := make([][]string, 0, len(rowCells))
	for _, rc := range rowCells {
		row := make([]string, len(cols))
		for _, c := range rc {
			cx := (c.X1 + c.X2) * 0.5
			bestCol := 0
			bestDist := math.Inf(1)
			for ci, col := range cols {
				var dist float64
				if cx >= col.x1 && cx <= col.x2 {
					dist = 0
				} else if cx < col.x1 {
					dist = col.x1 - cx
				} else {
					dist = cx - col.x2
				}
				if dist < bestDist {
					bestDist = dist
					bestCol = ci
				}
			}
			if row[bestCol] != "" {
				row[bestCol] += " " + c.Text
			} else {
				row[bestCol] = c.Text
			}
		}
		grid = append(grid, row)
	}

	// P2-21: reject borderless mid-page pure-numeric clusters with zero letters
	// and zero percent/± markers (typical figure tick/coordinate grids), while
	// still keeping top-of-page continuations (start == 0 on page > 0) and metric rows.
	if midRuleY == 0 && (lines[start].PageIdx == 0 || start > 0) {
		hasAlphaOrMetric := false
		for _, r := range grid {
			for _, cell := range r {
				if strings.ContainsAny(cell, "%±") {
					hasAlphaOrMetric = true
					break
				}
				for _, ch := range cell {
					if unicode.IsLetter(ch) {
						hasAlphaOrMetric = true
						break
					}
				}
				if hasAlphaOrMetric {
					break
				}
			}
			if hasAlphaOrMetric {
				break
			}
		}
		if !hasAlphaOrMetric {
			return detectedTable{}, false
		}
	}

	// Determine header vs body rows: use booktabs midRuleY if available; otherwise
	// treat first row as header if it is bold or non-numeric while row 1 is numeric.
	headerRows := 0
	if midRuleY > 0 {
		for _, idx := range indices {
			if (lines[idx].Rect[1]+lines[idx].Rect[3])*0.5 < midRuleY {
				headerRows++
			}
		}
	} else if len(grid) >= 2 {
		firstLine := lines[start]
		firstIsNum := false
		for _, cell := range grid[0][1:] {
			if cellLooksNumeric(cell) {
				firstIsNum = true
				break
			}
		}
		secondIsNum := false
		for _, cell := range grid[1][1:] {
			if cellLooksNumeric(cell) {
				secondIsNum = true
				break
			}
		}
		if firstLine.Bold || (!firstIsNum && secondIsNum) {
			headerRows = 1
		}
	}

	var header []string
	var body [][]string
	if headerRows > 0 && headerRows < len(grid) {
		header = make([]string, len(cols))
		for r := 0; r < headerRows; r++ {
			for c := range cols {
				if grid[r][c] != "" {
					if header[c] != "" {
						header[c] += " "
					}
					header[c] += grid[r][c]
				}
			}
		}
		body = grid[headerRows:]
	} else {
		body = grid
	}

	caption := ""
	hasCap := false
	if start > 0 && captionStartRe.MatchString(lines[start-1].Text) {
		caption = strings.TrimSpace(lines[start-1].Text)
		hasCap = true
	} else if end < len(lines) && captionStartRe.MatchString(lines[end].Text) {
		caption = strings.TrimSpace(lines[end].Text)
		hasCap = true
	}

	return detectedTable{
		PageIdx:     lines[start].PageIdx,
		RegionID:    lines[start].RegionID,
		StartLine:   start,
		EndLine:     end,
		LineIndices: append([]int(nil), indices...),
		Header:      header,
		Rows:        body,
		Caption:     caption,
		Rect:        rect,
		HasCaption:  hasCap,
	}, true
}

// applyCrossPageHeaderCarry implements pdfctx's strict cross-page continuation
// rule: a table at the top of page p (with no preceding heading or table on
// page p), whose caption is empty / matches prev / contains "continued" or "续表",
// and whose column count matches prev.Header, inherits prev.Header.
func applyCrossPageHeaderCarry(pageTables [][]detectedTable, pageLines [][]visualLine, headingLines []map[int]int) {
	for p := 1; p < len(pageTables); p++ {
		if len(pageTables[p]) == 0 || len(pageTables[p-1]) == 0 {
			continue
		}
		prev := pageTables[p-1][len(pageTables[p-1])-1]
		cur := &pageTables[p][0]
		if len(prev.Header) == 0 || len(cur.Header) > 0 || len(cur.Rows) == 0 {
			continue
		}
		// Must have NO heading before cur on page p.
		hasPriorHeading := false
		for idx := 0; idx < cur.StartLine; idx++ {
			if headingLines[p][idx] > 0 {
				hasPriorHeading = true
				break
			}
		}
		if hasPriorHeading {
			continue
		}
		// Caption must be empty, equal to prev.Caption, or contain continued/续表.
		capLow := strings.ToLower(cur.Caption)
		capOK := cur.Caption == "" ||
			(prev.Caption != "" && strings.EqualFold(cur.Caption, prev.Caption)) ||
			strings.Contains(capLow, "continued") ||
			strings.Contains(cur.Caption, "续表")
		if !capOK {
			continue
		}
		// Column count must match prev.Header (exact or len(prev.Header)-1).
		maxCols := 0
		for _, r := range cur.Rows {
			if len(r) > maxCols {
				maxCols = len(r)
			}
		}
		// P2-21: column alignment for cross-page header carry. When prev.Header has
		// a leading blank row-label column and the continuation page has only value
		// columns (maxCols == len(prev.Header)-1), keep prev.Header[1:] instead of
		// truncating the last value column.
		if maxCols == len(prev.Header) {
			cur.Header = append([]string(nil), prev.Header...)
		} else if maxCols == len(prev.Header)-1 && strings.TrimSpace(prev.Header[0]) == "" {
			cur.Header = append([]string(nil), prev.Header[1:]...)
		}
	}
}

func formatTableMarkdownAndText(tbl detectedTable) (markdown string, plain string) {
	cols := len(tbl.Header)
	for _, r := range tbl.Rows {
		if len(r) > cols {
			cols = len(r)
		}
	}
	if cols == 0 {
		return "", ""
	}
	escapeCell := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.ReplaceAll(s, "|", `\|`)
		return s
	}
	padRow := func(r []string) []string {
		out := make([]string, cols)
		for i := 0; i < cols && i < len(r); i++ {
			out[i] = escapeCell(r[i])
		}
		return out
	}

	var md, txt strings.Builder
	header := tbl.Header
	body := tbl.Rows
	if len(header) == 0 && len(body) > 0 {
		header = body[0]
		body = body[1:]
	}
	hRow := padRow(header)
	md.WriteString("| " + strings.Join(hRow, " | ") + " |\n")
	sep := make([]string, cols)
	for i := range sep {
		sep[i] = "---"
	}
	md.WriteString("| " + strings.Join(sep, " | ") + " |")
	txt.WriteString(strings.Join(hRow, "\t"))

	for _, r := range body {
		pr := padRow(r)
		md.WriteString("\n| " + strings.Join(pr, " | ") + " |")
		txt.WriteString("\n" + strings.Join(pr, "\t"))
	}
	return md.String(), txt.String()
}

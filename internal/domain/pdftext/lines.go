package pdftext

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

type extractedSpan struct {
	Line
	SpaceBefore  bool
	HasSpaceInfo bool
}

// isVerticalSpan reports whether a bounding box is substantially taller than it
// is wide for a multi-character string (typically a 90-degree rotated margin watermark).
func isVerticalSpan(r Rect, fontSize float64, text string) bool {
	if len([]rune(strings.TrimSpace(text))) < 4 {
		return false
	}
	w := r.Right - r.Left
	h := r.Top - r.Bottom
	if w <= 0 || h <= 0 {
		return false
	}
	if fontSize > 0 && h <= fontSize*1.8 {
		return false
	}
	return h > w*1.5
}

// mergeSpansToLines sorts spans top-to-bottom then left-to-right and merges
// horizontally adjacent spans on the same baseline into logical lines.
func mergeSpansToLines(spans []Line) []Line {
	if len(spans) == 0 {
		return nil
	}
	wrapped := make([]extractedSpan, len(spans))
	for i, s := range spans {
		wrapped[i] = extractedSpan{Line: s}
	}
	return mergeExtractedSpans(wrapped)
}

func mergeExtractedSpans(spans []extractedSpan) []Line {
	if len(spans) == 0 {
		return nil
	}

	// Separate vertical rotated spans so they do not merge with horizontal lines.
	var horiz []extractedSpan
	var vert []Line
	for _, s := range spans {
		s.Text = normalizeSpaces(s.Text)
		if s.Text == "" {
			continue
		}
		if isVerticalSpan(s.Rect, s.FontSize, s.Text) {
			vert = append(vert, s.Line)
			continue
		}
		horiz = append(horiz, s)
	}

	// Strict weak ordering: Top descending, then Left ascending.
	sort.SliceStable(horiz, func(i, j int) bool {
		if horiz[i].Rect.Top != horiz[j].Rect.Top {
			return horiz[i].Rect.Top > horiz[j].Rect.Top
		}
		return horiz[i].Rect.Left < horiz[j].Rect.Left
	})

	type lineBand struct {
		bottom float64
		top    float64
		midY   float64
		maxFS  float64
		items  []extractedSpan
	}

	var bands []lineBand
	for _, cur := range horiz {
		curFS := effectiveFontSize(cur.Line)
		curMid := (cur.Rect.Top + cur.Rect.Bottom) / 2
		placed := false
		for bi := len(bands) - 1; bi >= 0; bi-- {
			b := &bands[bi]
			if b.bottom-cur.Rect.Top > math.Max(12.0, b.maxFS*1.5) {
				break
			}
			maxFS := math.Max(b.maxFS, curFS)
			yTol := math.Max(2.5, 0.45*maxFS)
			if math.Abs(b.bottom-cur.Rect.Bottom) <= yTol || math.Abs(b.midY-curMid) <= yTol {
				b.items = append(b.items, cur)
				if !isFootnoteMarkerText(cur.Text) {
					if curFS > b.maxFS {
						b.maxFS = curFS
					}
					if cur.Rect.Bottom < b.bottom {
						b.bottom = cur.Rect.Bottom
					}
					if cur.Rect.Top > b.top {
						b.top = cur.Rect.Top
					}
					b.midY = (b.top + b.bottom) / 2
				}
				placed = true
				break
			}
		}
		if !placed {
			bands = append(bands, lineBand{
				bottom: cur.Rect.Bottom,
				top:    cur.Rect.Top,
				midY:   curMid,
				maxFS:  curFS,
				items:  []extractedSpan{cur},
			})
		}
	}

	var merged []Line
	for _, b := range bands {
		sort.SliceStable(b.items, func(i, j int) bool {
			if b.items[i].Rect.Left != b.items[j].Rect.Left {
				return b.items[i].Rect.Left < b.items[j].Rect.Left
			}
			return b.items[i].Rect.Top > b.items[j].Rect.Top
		})
		var bandMerged []extractedSpan
		for _, cur := range b.items {
			if len(bandMerged) == 0 {
				bandMerged = append(bandMerged, cur)
				continue
			}
			prev := &bandMerged[len(bandMerged)-1]
			if canMergeLine(prev.Line, cur.Line) {
				mergeInto(prev, cur)
			} else {
				bandMerged = append(bandMerged, cur)
			}
		}
		for _, m := range bandMerged {
			merged = append(merged, m.Line)
		}
	}

	out := append(merged, vert...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Rect.Top != out[j].Rect.Top {
			return out[i].Rect.Top > out[j].Rect.Top
		}
		return out[i].Rect.Left < out[j].Rect.Left
	})
	return out
}

func effectiveFontSize(l Line) float64 {
	fs := l.FontSize
	if fs <= 0 {
		fs = l.Rect.Top - l.Rect.Bottom
	}
	if fs <= 0 {
		fs = 10
	}
	return fs
}

func canMergeLine(a, b Line) bool {
	maxFS := math.Max(effectiveFontSize(a), effectiveFontSize(b))

	// Baseline / vertical band check.
	yTol := math.Max(2.5, 0.45*maxFS)
	aMid := (a.Rect.Top + a.Rect.Bottom) / 2
	bMid := (b.Rect.Top + b.Rect.Bottom) / 2
	if math.Abs(a.Rect.Bottom-b.Rect.Bottom) > yTol && math.Abs(aMid-bMid) > yTol {
		return false
	}

	// Must progress left-to-right without crossing a column/tabular gutter.
	if b.Rect.Left < a.Rect.Left-2.0 {
		return false
	}
	gap := b.Rect.Left - a.Rect.Right
	if gap > math.Max(9.0, 0.80*maxFS) {
		return false
	}

	// Allow superscript/footnote markers (short symbols no larger than the host line)
	// to merge into the host line, while preventing large drop caps from merging.
	if isSuperscriptMerge(a, b) {
		return true
	}

	// Font size must be reasonably compatible.
	if a.FontSize > 0 && b.FontSize > 0 {
		if math.Abs(a.FontSize-b.FontSize) > math.Max(1.8, 0.30*maxFS) {
			return false
		}
	}
	return true
}

func mergeInto(dst *extractedSpan, src extractedSpan) {
	maxFS := math.Max(effectiveFontSize(dst.Line), effectiveFontSize(src.Line))
	gap := src.Rect.Left - dst.Rect.Right

	isFoot := isFootnoteMarkerSpan(dst.Line, src.Line)
	attachingPunct := startsWithAttachingPunct(src.Text)
	alreadySpaced := strings.HasSuffix(dst.Text, " ") || strings.HasPrefix(src.Text, " ")

	var needSpace bool
	switch {
	case alreadySpaced || isFoot:
		needSpace = false
	case src.HasSpaceInfo:
		if src.SpaceBefore {
			needSpace = !(attachingPunct && gap < 0.28*maxFS)
		} else {
			needSpace = !attachingPunct && gap > math.Max(2.0, 0.26*maxFS)
		}
	default:
		needSpace = !(attachingPunct && gap < 0.28*maxFS) && gap > math.Max(1.0, 0.20*maxFS)
	}

	if needSpace {
		dst.Text += " " + src.Text
	} else {
		dst.Text += src.Text
	}

	if !isFoot && src.FontSize > dst.FontSize {
		dst.FontSize = src.FontSize
	}
	if dst.FontName == "" {
		dst.FontName = src.FontName
	}
	if src.Rect.Left < dst.Rect.Left {
		dst.Rect.Left = src.Rect.Left
	}
	if src.Rect.Bottom < dst.Rect.Bottom {
		dst.Rect.Bottom = src.Rect.Bottom
	}
	if src.Rect.Right > dst.Rect.Right {
		dst.Rect.Right = src.Rect.Right
	}
	if src.Rect.Top > dst.Rect.Top {
		dst.Rect.Top = src.Rect.Top
	}
}

func startsWithAttachingPunct(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	switch s[0] {
	case ':', ';', ',', '.', '!', '?', ')', ']', '}':
		return true
	default:
		return false
	}
}

func isSuperscriptMerge(a, b Line) bool {
	if isFootnoteMarkerSpan(a, b) {
		return true
	}
	if isFootnoteMarkerSpan(b, a) {
		return true
	}
	return false
}

// isFootnoteMarkerSpan reports whether marker is a superscript/footnote marker
// attached to host. Numeric markers (like "1", "16") must actually be smaller
// or raised above host's baseline so numbers in titles (e.g. "Worth 16x16")
// are never misclassified as footnote markers.
func isFootnoteMarkerSpan(host, marker Line) bool {
	if !isFootnoteMarkerText(marker.Text) {
		return false
	}
	if marker.FontSize > 0 && host.FontSize > 0 && marker.FontSize > host.FontSize*1.05 {
		return false
	}
	if hasASCIIDigit(marker.Text) {
		smaller := marker.FontSize > 0 && host.FontSize > 0 && marker.FontSize <= host.FontSize*0.85
		raised := host.FontSize > 0 && marker.Rect.Bottom > host.Rect.Bottom+0.15*host.FontSize
		return smaller || raised
	}
	return true
}

func hasASCIIDigit(s string) bool {
	for _, r := range s {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func isFootnoteMarkerText(s string) bool {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) == 0 || len(runes) > 4 {
		return false
	}
	hasSymbolOrDigit := false
	for _, r := range runes {
		switch {
		case r == '*' || r == '∗' || r == '⋆' || r == '†' || r == '‡' || r == '§' || r == '¶' || r == '⋄' || r == '♢' || r == '◊' || r == '✉':
			hasSymbolOrDigit = true
		case r == '¹' || r == '²' || r == '³' || r == '⁴' || r == '⁵' || r == '⁶' || r == '⁷' || r == '⁸' || r == '⁹' || r == '⁰':
			hasSymbolOrDigit = true
		case r == 'α' || r == 'β' || r == 'γ' || r == 'δ':
			hasSymbolOrDigit = true
		case unicode.IsDigit(r):
			hasSymbolOrDigit = true
		case r == ',' || r == ' ':
		default:
			return false
		}
	}
	return hasSymbolOrDigit
}

func normalizeSpaces(s string) string {
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	// Collapse runs of spaces/tabs inside a single line.
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

// linesToPlainText builds reading-order plain text from lines.
func linesToPlainText(lines []Line) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l.Text)
	}
	return b.String()
}

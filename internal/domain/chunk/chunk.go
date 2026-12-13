package chunk

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

// Chunk kind values stored in chunks.kind (migrations/0001_init.sql).
const (
	KindAbstract   = "abstract"
	KindText       = "text"
	KindTable      = "table"
	KindCaption    = "caption"
	KindEquation   = "equation"
	KindAnnotation = "annotation"
	KindNote       = "note"
)

// Default chunking parameters from spec.md §8.6.
const (
	DefaultTargetTokens = 400
	DefaultMaxTokens    = 512
	DefaultOverlapRatio = 0.15
)

// Options configures chunk sizing and overlap behavior.
type Options struct {
	TargetTokens int
	MaxTokens    int
	OverlapRatio float64
}

func (o Options) withDefaults() Options {
	if o.TargetTokens <= 0 {
		o.TargetTokens = DefaultTargetTokens
	}
	if o.MaxTokens <= 0 {
		o.MaxTokens = DefaultMaxTokens
	}
	if o.TargetTokens > o.MaxTokens {
		o.TargetTokens = o.MaxTokens
	}
	if o.OverlapRatio <= 0 || o.OverlapRatio >= 0.5 {
		o.OverlapRatio = DefaultOverlapRatio
	}
	return o
}

func (o Options) overlapTokens() int {
	return int(math.Round(float64(o.TargetTokens) * o.OverlapRatio))
}

// Item represents one generated chunk before persistence.
type Item struct {
	Kind        string
	SectionPath string
	Ordinal     int
	Text        string
	PageStart   *int
	PageEnd     *int
	Spans       []docjson.Span
	TokenCount  int
}

type proseUnit struct {
	text   string
	tokens int
	spans  []docjson.Span
}

// CountTokens estimates the token count of s in pure Go without external
// tokenizers. CJK characters count as 1 token each; non-CJK alphanumeric runs
// count as ceil(len/4) tokens, and standalone punctuation runs count as 1.
func CountTokens(s string) int {
	total := 0
	nonCJKRun := 0
	inWord := false

	flushWord := func() {
		if nonCJKRun > 0 {
			total += (nonCJKRun + 3) / 4
			nonCJKRun = 0
		}
		inWord = false
	}

	for _, r := range s {
		if unicode.IsSpace(r) {
			flushWord()
			continue
		}
		if ftsindex.IsCJK(r) {
			flushWord()
			total++
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			nonCJKRun++
			inWord = true
			continue
		}
		if inWord {
			flushWord()
		}
		total++
	}
	flushWord()
	return total
}

// SplitDocument splits a validated DocJSON Document into ordered chunks
// following spec.md §8.6:
//   - references are excluded
//   - tables, captions, equations each become standalone chunks
//   - prose blocks are merged within section boundaries (when section info exists)
//     or within page boundaries (when no section info exists) up to TargetTokens
//     (~400), capped at MaxTokens (512), with ~15% overlap between consecutive
//     prose chunks in the same boundary.
func SplitDocument(doc *docjson.Document, opts Options) ([]Item, error) {
	if doc == nil {
		return nil, fmt.Errorf("chunk: document is nil")
	}
	if err := doc.Validate(); err != nil {
		return nil, fmt.Errorf("chunk: invalid document: %w", err)
	}
	opts = opts.withDefaults()

	hasSections := docHasSections(doc)

	var out []Item
	var buf []proseUnit
	curBoundary := ""
	curSectionPath := ""

	flushProse := func() {
		if len(buf) == 0 {
			return
		}
		chunks := packProseUnits(buf, curSectionPath, opts)
		for _, ch := range chunks {
			ch.Ordinal = len(out)
			out = append(out, ch)
		}
		buf = buf[:0]
	}

	inRefSection := false
	refHeadingLevel := 0

	for _, b := range doc.Blocks {
		if b.Type == docjson.BlockReference {
			continue
		}
		if len(b.SectionPath) > 0 && isReferenceSectionPath(b.SectionPath) {
			continue
		}

		// Track heading-based references when blocks lack explicit SectionPath.
		if b.Type == docjson.BlockHeading {
			lvl := b.Level
			if lvl <= 0 {
				lvl = 1
			}
			if isReferenceHeading(b.Text) {
				flushProse()
				inRefSection = true
				refHeadingLevel = lvl
				continue
			}
			if inRefSection && lvl <= refHeadingLevel {
				inRefSection = false
			}
		}
		if inRefSection {
			continue
		}

		secPath := strings.Join(b.SectionPath, " > ")

		switch b.Type {
		case docjson.BlockTable, docjson.BlockCaption, docjson.BlockEquation, docjson.BlockFigure:
			text := strings.TrimSpace(b.Text)
			if (b.Type == docjson.BlockTable || b.Type == docjson.BlockEquation) && strings.TrimSpace(b.Markdown) != "" {
				text = strings.TrimSpace(b.Markdown)
			}
			if text == "" {
				continue
			}
			flushProse()

			kind := KindCaption
			switch b.Type {
			case docjson.BlockTable:
				kind = KindTable
			case docjson.BlockEquation:
				kind = KindEquation
			case docjson.BlockCaption, docjson.BlockFigure:
				kind = KindCaption
			}

			pageStart, pageEnd, rectSpans := extractSpanBounds(b.Spans)
			out = append(out, Item{
				Kind:        kind,
				SectionPath: secPath,
				Ordinal:     len(out),
				Text:        text,
				PageStart:   pageStart,
				PageEnd:     pageEnd,
				Spans:       rectSpans,
				TokenCount:  CountTokens(text),
			})

		default:
			// Prose blocks: title, heading, paragraph, list, footnote.
			text := strings.TrimSpace(b.Text)
			if text == "" {
				continue
			}
			boundary := pageBoundaryKey(b)
			if hasSections {
				boundary = secPath
			}
			if len(buf) > 0 && boundary != curBoundary {
				flushProse()
			}
			curBoundary = boundary
			curSectionPath = secPath
			buf = append(buf, proseUnit{
				text:   text,
				tokens: CountTokens(text),
				spans:  cloneSpans(b.Spans),
			})
		}
	}
	flushProse()

	return out, nil
}

// SplitText splits plain text (such as a paper abstract, note, or annotation)
// into one or more chunks of the given kind using the same length/overlap rules.
func SplitText(kind, sectionPath, text string, pageIndex *int, rects []model.Rect, opts Options) []Item {
	opts = opts.withDefaults()
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}

	var spans []docjson.Span
	if pageIndex != nil {
		if len(rects) == 0 {
			spans = []docjson.Span{docjson.PageSpan(*pageIndex)}
		} else {
			for _, r := range rects {
				spans = append(spans, docjson.RectSpan(*pageIndex, r))
			}
		}
	}

	paras := splitNonEmptyParagraphs(text)
	units := make([]proseUnit, 0, len(paras))
	for _, p := range paras {
		units = append(units, proseUnit{
			text:   p,
			tokens: CountTokens(p),
			spans:  cloneSpans(spans),
		})
	}
	items := packProseUnits(units, sectionPath, opts)
	for i := range items {
		items[i].Kind = kind
		items[i].Ordinal = i
	}
	return items
}

func docHasSections(doc *docjson.Document) bool {
	for _, b := range doc.Blocks {
		if b.Type == docjson.BlockReference {
			continue
		}
		if b.Type == docjson.BlockHeading || len(b.SectionPath) > 0 {
			return true
		}
	}
	return false
}

func pageBoundaryKey(b docjson.Block) string {
	if len(b.Spans) == 0 {
		return "none"
	}
	minPage := b.Spans[0].Page
	for _, s := range b.Spans[1:] {
		if s.Page < minPage {
			minPage = s.Page
		}
	}
	return strconv.Itoa(minPage)
}

var headingNumPrefixRe = regexp.MustCompile(`^(?:[0-9]+(?:\.[0-9]+)*|[ivxlcdmIVXLCDM]+|[A-Za-z])\.?\s+`)

func isReferenceSectionPath(path []string) bool {
	for _, seg := range path {
		if isReferenceHeading(seg) {
			return true
		}
	}
	return false
}

func isReferenceHeading(heading string) bool {
	s := strings.TrimSpace(heading)
	if s == "" {
		return false
	}
	s = headingNumPrefixRe.ReplaceAllString(s, "")
	s = strings.ToLower(strings.TrimSpace(strings.TrimRight(s, ".:：")))
	switch s {
	case "references", "reference", "bibliography", "works cited", "参考文献":
		return true
	default:
		return false
	}
}

func packProseUnits(units []proseUnit, sectionPath string, opts Options) []Item {
	// Expand any unit exceeding MaxTokens into <= MaxTokens pieces first.
	expanded := make([]proseUnit, 0, len(units))
	for _, u := range units {
		if u.tokens <= opts.MaxTokens {
			expanded = append(expanded, u)
			continue
		}
		pieces := splitOversizedText(u.text, opts.TargetTokens, opts.MaxTokens, opts.overlapTokens())
		for _, p := range pieces {
			expanded = append(expanded, proseUnit{
				text:   p,
				tokens: CountTokens(p),
				spans:  cloneSpans(u.spans),
			})
		}
	}

	var items []Item
	var cur []proseUnit
	curTokens := 0
	overlapCap := opts.overlapTokens()

	emit := func() {
		if len(cur) == 0 {
			return
		}
		items = append(items, buildChunkItem(KindText, sectionPath, cur))
	}

	for _, u := range expanded {
		if len(cur) == 0 {
			cur = append(cur, u)
			curTokens = u.tokens
			continue
		}

		if curTokens < opts.TargetTokens && curTokens+u.tokens <= opts.MaxTokens {
			cur = append(cur, u)
			curTokens += u.tokens
			continue
		}

		// Emit current chunk, then carry ~15% overlap into the next chunk if it fits.
		emit()
		overlapUnits := trailingOverlapUnits(cur, overlapCap, opts.MaxTokens-u.tokens)
		cur = make([]proseUnit, 0, len(overlapUnits)+1)
		curTokens = 0
		for _, ov := range overlapUnits {
			cur = append(cur, ov)
			curTokens += ov.tokens
		}
		cur = append(cur, u)
		curTokens += u.tokens
	}
	emit()

	return items
}

func trailingOverlapUnits(units []proseUnit, targetOverlap, maxAllowed int) []proseUnit {
	if targetOverlap <= 0 || maxAllowed <= 0 || len(units) == 0 {
		return nil
	}
	capTokens := targetOverlap
	if maxAllowed < capTokens {
		capTokens = maxAllowed
	}
	if capTokens <= 0 {
		return nil
	}

	var selected []proseUnit
	used := 0
	for i := len(units) - 1; i >= 0; i-- {
		u := units[i]
		if used+u.tokens <= capTokens {
			selected = append(selected, u)
			used += u.tokens
			continue
		}
		if len(selected) == 0 {
			// Take a sentence/word suffix from the trailing unit so overlap is still ~15%.
			tail := takeTrailingTokens(u.text, capTokens)
			if tail != "" {
				selected = append(selected, proseUnit{
					text:   tail,
					tokens: CountTokens(tail),
					spans:  cloneSpans(u.spans),
				})
			}
		}
		break
	}

	// Reverse back into reading order.
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	return selected
}

func takeTrailingTokens(text string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	sentences := splitSentences(text)
	if len(sentences) > 1 {
		var picked []string
		used := 0
		for i := len(sentences) - 1; i >= 0; i-- {
			t := CountTokens(sentences[i])
			if used+t <= maxTokens {
				picked = append(picked, sentences[i])
				used += t
			} else {
				break
			}
		}
		if len(picked) > 0 {
			for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
				picked[i], picked[j] = picked[j], picked[i]
			}
			return joinSegments(picked)
		}
	}

	// Fall back to word/segment suffix.
	segments := splitSegments(text)
	var picked []string
	used := 0
	for i := len(segments) - 1; i >= 0; i-- {
		t := CountTokens(segments[i])
		if used+t > maxTokens {
			break
		}
		picked = append(picked, segments[i])
		used += t
	}
	for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
		picked[i], picked[j] = picked[j], picked[i]
	}
	return joinSegments(picked)
}

func splitOversizedText(text string, targetTokens, maxTokens, overlapTokens int) []string {
	segments := splitSentences(text)
	if len(segments) <= 1 {
		segments = splitSegments(text)
	}

	// Ensure every single segment is <= maxTokens.
	var bounded []string
	for _, seg := range segments {
		if CountTokens(seg) <= maxTokens {
			bounded = append(bounded, seg)
			continue
		}
		words := splitSegments(seg)
		if len(words) > 1 {
			for _, w := range words {
				if CountTokens(w) <= maxTokens {
					bounded = append(bounded, w)
				} else {
					bounded = append(bounded, splitByRunes(w, maxTokens)...)
				}
			}
		} else {
			bounded = append(bounded, splitByRunes(seg, maxTokens)...)
		}
	}

	var pieces []string
	var cur []string
	curTokens := 0

	for _, seg := range bounded {
		st := CountTokens(seg)
		if len(cur) == 0 {
			cur = append(cur, seg)
			curTokens = st
			continue
		}
		if curTokens < targetTokens && curTokens+st <= maxTokens {
			cur = append(cur, seg)
			curTokens += st
			continue
		}
		pieceText := joinSegments(cur)
		pieces = append(pieces, pieceText)

		// Carry overlap segments into next piece.
		capOv := overlapTokens
		if rem := maxTokens - st; rem < capOv {
			capOv = rem
		}
		var nextCur []string
		nextTokens := 0
		if capOv > 0 {
			for i := len(cur) - 1; i >= 0; i-- {
				t := CountTokens(cur[i])
				if nextTokens+t <= capOv {
					nextCur = append(nextCur, cur[i])
					nextTokens += t
				} else {
					break
				}
			}
			for i, j := 0, len(nextCur)-1; i < j; i, j = i+1, j-1 {
				nextCur[i], nextCur[j] = nextCur[j], nextCur[i]
			}
		}
		nextCur = append(nextCur, seg)
		cur = nextCur
		curTokens = nextTokens + st
	}
	if len(cur) > 0 {
		pieces = append(pieces, joinSegments(cur))
	}
	return pieces
}

func splitSentences(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var out []string
	var cur strings.Builder
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		cur.WriteRune(r)
		isTerm := r == '。' || r == '！' || r == '？' || r == '\n'
		if !isTerm && (r == '.' || r == '!' || r == '?') {
			if i+1 == len(runes) || unicode.IsSpace(runes[i+1]) {
				isTerm = true
			}
		}
		if isTerm {
			s := strings.TrimSpace(cur.String())
			if s != "" {
				out = append(out, s)
			}
			cur.Reset()
		}
	}
	if rem := strings.TrimSpace(cur.String()); rem != "" {
		out = append(out, rem)
	}
	return out
}

func splitSegments(text string) []string {
	var out []string
	var ascii strings.Builder
	flushASCII := func() {
		if ascii.Len() > 0 {
			out = append(out, ascii.String())
			ascii.Reset()
		}
	}
	for _, r := range text {
		if unicode.IsSpace(r) {
			flushASCII()
			continue
		}
		if ftsindex.IsCJK(r) {
			flushASCII()
			out = append(out, string(r))
			continue
		}
		ascii.WriteRune(r)
	}
	flushASCII()
	return out
}

func joinSegments(segs []string) string {
	var b strings.Builder
	prevCJK := false
	for _, s := range segs {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		first, _ := utf8.DecodeRuneInString(s)
		curCJK := ftsindex.IsCJK(first)
		if b.Len() > 0 && !(prevCJK && curCJK) {
			b.WriteByte(' ')
		}
		b.WriteString(s)
		last, _ := utf8.DecodeLastRuneInString(s)
		prevCJK = ftsindex.IsCJK(last)
	}
	return b.String()
}

func splitByRunes(s string, maxTokens int) []string {
	if maxTokens <= 0 {
		maxTokens = 1
	}
	var out []string
	var cur strings.Builder
	for _, r := range s {
		cur.WriteRune(r)
		if CountTokens(cur.String()) >= maxTokens {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func splitNonEmptyParagraphs(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	var out []string
	var cur []string
	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(cur, "\n"))
		if joined != "" {
			out = append(out, joined)
		}
		cur = cur[:0]
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		cur = append(cur, strings.TrimSpace(line))
	}
	flush()
	return out
}

func buildChunkItem(kind, sectionPath string, units []proseUnit) Item {
	var b strings.Builder
	var allSpans []docjson.Span
	for i, u := range units {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(u.text)
		allSpans = append(allSpans, u.spans...)
	}
	text := b.String()
	pageStart, pageEnd, rectSpans := extractSpanBounds(allSpans)
	return Item{
		Kind:        kind,
		SectionPath: sectionPath,
		Text:        text,
		PageStart:   pageStart,
		PageEnd:     pageEnd,
		Spans:       rectSpans,
		TokenCount:  CountTokens(text),
	}
}

func extractSpanBounds(spans []docjson.Span) (pageStart, pageEnd *int, rectSpans []docjson.Span) {
	if len(spans) == 0 {
		return nil, nil, nil
	}
	minP, maxP := spans[0].Page, spans[0].Page
	for _, s := range spans {
		if s.Page < minP {
			minP = s.Page
		}
		if s.Page > maxP {
			maxP = s.Page
		}
		if s.Rect != nil {
			r := *s.Rect
			rectSpans = append(rectSpans, docjson.Span{Page: s.Page, Rect: &r})
		}
	}
	return &minP, &maxP, rectSpans
}

func cloneSpans(spans []docjson.Span) []docjson.Span {
	if len(spans) == 0 {
		return nil
	}
	out := make([]docjson.Span, len(spans))
	for i, s := range spans {
		out[i] = docjson.Span{Page: s.Page}
		if s.Rect != nil {
			r := *s.Rect
			out[i].Rect = &r
		}
	}
	return out
}

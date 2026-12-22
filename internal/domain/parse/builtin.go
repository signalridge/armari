package parse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/pdftext"
)

const (
	// BuiltinName is the parser identifier for the in-process pure-Go extractor.
	BuiltinName = "builtin"
	// BuiltinVersion is the version string recorded in paper_docs and derived paths.
	BuiltinVersion = "2.0.0"
)

// BuiltinOption configures BuiltinParser.
type BuiltinOption func(*BuiltinParser)

// BuiltinParser implements Parser using internal/pdftext to extract per-page
// plain text and detect whether a PDF has an embedded text layer (spec.md §8.4).
type BuiltinParser struct {
	ext          pdftext.Extractor
	minTextChars int
	configHash   string
}

// NewBuiltin returns a BuiltinParser backed by ext. If ext is nil, it falls
// back to pdftext.NewLedongthucExtractor().
func NewBuiltin(ext pdftext.Extractor, opts ...BuiltinOption) *BuiltinParser {
	if ext == nil {
		ext = pdftext.NewLedongthucExtractor()
	}
	p := &BuiltinParser{
		ext:          ext,
		minTextChars: DefaultMinTextChars,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	p.configHash = shortSHA256(fmt.Sprintf("%s:%s:min_chars=%d", BuiltinName, BuiltinVersion, p.minTextChars))
	return p
}

// Name returns "builtin".
func (p *BuiltinParser) Name() string {
	return BuiltinName
}

// Version returns the built-in parser version string.
func (p *BuiltinParser) Version(ctx context.Context) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return BuiltinVersion, nil
}

// ConfigHash returns a deterministic hash of the built-in parser configuration.
func (p *BuiltinParser) ConfigHash() string {
	return p.configHash
}

// Capabilities declares that builtin 2.0 produces sections, bounding-box
// coordinates, and structured tables using pure-Go PDFium WASM layout analysis.
func (p *BuiltinParser) Capabilities() Capabilities {
	return Capabilities{
		HasSections: true,
		HasCoords:   true,
		HasTables:   true,
	}
}

// Available always returns true because the built-in parser runs in-process.
func (p *BuiltinParser) Available(ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return true
}

// Parse extracts pages from pdfPath using pdftext and produces a DocJSON
// Document containing per-page paragraph blocks without coordinates.
func (p *BuiltinParser) Parse(ctx context.Context, pdfPath string) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(pdfPath) == "" {
		return nil, errors.New("parse: builtin: pdfPath is required")
	}

	sha, err := sha256File(pdfPath)
	if err != nil {
		return nil, err
	}

	// Prefer rich PDFium layout extraction (words, bookmarks, rules, figures, StructTree)
	// when supported by the backing extractor. On non-cancellation errors (e.g. 64 MiB
	// worker response limit on very long books/theses), fall back cleanly to ExtractPages (P1-6).
	if le, ok := p.ext.(pdftext.LayoutExtractor); ok {
		layout, lerr := le.ExtractLayout(ctx, pdfPath, 0)
		if lerr == nil {
			if hasLayoutWords(layout.Pages) {
				doc, pagesOK := buildV2Document(sha, p.configHash, layout)
				return &Result{
					Doc:     doc,
					PagesOK: pagesOK,
				}, nil
			}
			// Empty / scanned PDF or text-only pages without word boxes: fall through
			// to page-text path using the already-extracted pages.
			return p.buildPlainPagesResult(sha, layout.Pages), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(lerr, context.DeadlineExceeded) || errors.Is(lerr, context.Canceled) {
			return nil, fmt.Errorf("parse: builtin extract layout: %w", lerr)
		}
		slog.Warn("parse: builtin ExtractLayout failed, falling back to ExtractPages", "err", lerr)
	}

	pages, err := p.ext.ExtractPages(ctx, pdfPath, 0)
	if err != nil {
		return nil, fmt.Errorf("parse: builtin extract pages: %w", err)
	}
	return p.buildPlainPagesResult(sha, pages), nil
}

func hasLayoutWords(pages []pdftext.Page) bool {
	for _, pg := range pages {
		if len(pg.Words) > 0 {
			return true
		}
	}
	return false
}

func (p *BuiltinParser) buildPlainPagesResult(sha string, pages []pdftext.Page) *Result {
	doc := &docjson.Document{
		Parser:           BuiltinName,
		ParserVersion:    BuiltinVersion,
		ConfigHash:       p.configHash,
		AttachmentSHA256: sha,
		Pages:            make([]docjson.Page, 0, len(pages)),
		Blocks:           make([]docjson.Block, 0, len(pages)),
	}

	pageLines := make([][]string, len(pages))
	pageIdxs := make([]int, len(pages))
	for i, pg := range pages {
		pageIdx := i
		if pg.Number > 0 {
			pageIdx = pg.Number - 1
		}
		pageIdxs[i] = pageIdx
		w := pg.Width
		if w < 0 {
			w = 0
		}
		h := pg.Height
		if h < 0 {
			h = 0
		}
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

		rawText := strings.TrimSpace(pg.Text)
		if rawText == "" && len(pg.Lines) > 0 {
			rawText = linesToText(pg.Lines)
		}
		pageLines[i] = splitLines(rawText)
	}

	// Text clean-up passes (see builtin_text.go): drop running headers and
	// footers, rejoin words split by line-end hyphen markers, and mark the
	// trailing reference list so indexing leaves it out of body passages.
	pageLines = stripRunningEdges(pageLines)
	pageLines = repairLineBreakHyphens(pageLines)
	refs := referenceMarks(pageLines)

	pagesOK := 0
	for i, lines := range pageLines {
		pageIdx := pageIdxs[i]
		type segment struct {
			lines []string
			ref   bool
		}
		var segs []segment
		for j, l := range lines {
			isRef := refs[i][j]
			if len(segs) == 0 || segs[len(segs)-1].ref != isRef {
				segs = append(segs, segment{ref: isRef})
			}
			segs[len(segs)-1].lines = append(segs[len(segs)-1].lines, l)
		}
		blockNo := 0
		for _, seg := range segs {
			typ := docjson.BlockParagraph
			if seg.ref {
				typ = docjson.BlockReference
			}
			for _, para := range splitParagraphs(strings.Join(seg.lines, "\n")) {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:    fmt.Sprintf("p%d-b%d", pageIdx, blockNo),
					Type:  typ,
					Text:  para,
					Spans: []docjson.Span{docjson.PageSpan(pageIdx)},
				})
				blockNo++
			}
		}
		if blockNo > 0 {
			pagesOK++
		}
	}

	return &Result{
		Doc:     doc,
		PagesOK: pagesOK,
	}
}

// HasTextLayer reports whether doc contains enough extracted text to indicate
// an embedded PDF text layer rather than a scanned image PDF.
func (p *BuiltinParser) HasTextLayer(doc *docjson.Document) bool {
	return InspectDoc(doc, 0, p.minTextChars).HasTextLayer
}

func linesToText(lines []pdftext.Line) string {
	var b strings.Builder
	for i, l := range lines {
		t := strings.TrimSpace(l.Text)
		if t == "" {
			continue
		}
		if b.Len() > 0 && i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(t)
	}
	return b.String()
}

// splitLines splits page text into trimmed lines, keeping blank lines as
// paragraph separators.
func splitLines(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return lines
}

func splitParagraphs(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}

	lines := strings.Split(text, "\n")
	var paras []string
	var cur []string

	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := joinWrappedLines(cur)
		if joined != "" {
			paras = append(paras, joined)
		}
		cur = cur[:0]
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			continue
		}
		cur = append(cur, trimmed)
	}
	flush()
	return paras
}

func joinWrappedLines(lines []string) string {
	return joinWrappedLinesWithVocab(lines, nil)
}

func joinWrappedLinesWithVocab(lines []string, vocab *hyphenVocab) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	for i, rawLine := range lines {
		line := stripControlChars(rawLine)
		if i == 0 {
			b.WriteString(line)
			continue
		}
		prev := strings.TrimRight(b.String(), " \t")
		next := strings.TrimLeft(line, " \t")
		if next == "" {
			continue
		}
		if prev == "" {
			b.Reset()
			b.WriteString(next)
			continue
		}
		lastPrev, lastSize := utf8.DecodeLastRuneInString(prev)
		firstNext, _ := utf8.DecodeRuneInString(next)

		// P1-5: join PDFium soft-hyphen line-end markers (U+FFFE, U+00AD, U+0002)
		// directly with the next line so repairBreakMarkers can resolve the split word.
		if isBreakMarker(lastPrev) {
			b.Reset()
			b.WriteString(prev)
			b.WriteString(next)
			continue
		}
		if lastPrev == '-' && len(prev) > lastSize && isASCIIAlpha(prev[len(prev)-lastSize-1]) && len(next) > 0 && isASCIIAlpha(next[0]) {
			// De-hyphenate wrapped ASCII words across line breaks (using vocab if available).
			if vocab != nil {
				b.Reset()
				b.WriteString(prev[:len(prev)-lastSize])
				b.WriteRune(hyphenFFFE)
				b.WriteString(next)
			} else {
				b.Reset()
				b.WriteString(prev[:len(prev)-lastSize])
				b.WriteString(next)
			}
			continue
		}
		// P2-21: join wrapped CJK lines without inserting a spurious ASCII space.
		if isCJK(lastPrev) && isCJK(firstNext) {
			b.Reset()
			b.WriteString(prev)
			b.WriteString(next)
			continue
		}
		b.Reset()
		b.WriteString(prev)
		b.WriteByte(' ')
		b.WriteString(next)
	}
	out := strings.TrimSpace(b.String())
	if vocab != nil {
		out = vocab.repairBreakMarkers(out)
	} else {
		var empty hyphenVocab
		out = empty.repairBreakMarkers(out)
	}
	return strings.TrimSpace(out)
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

package pdftext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/ledongthuc/pdf"
)

// LedongthucExtractor extracts PDF text and layout lines using the pure-Go
// github.com/ledongthuc/pdf parser.
type LedongthucExtractor struct{}

// NewLedongthucExtractor returns a new LedongthucExtractor.
func NewLedongthucExtractor() *LedongthucExtractor {
	return &LedongthucExtractor{}
}

func (e *LedongthucExtractor) open(ctx context.Context, path string) (doc *ledongDocument, err error) {
	if ctx != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
	}
	defer func() {
		if r := recover(); r != nil {
			doc = nil
			err = fmt.Errorf("ledongthuc pdf panic on %q: %v", path, r)
		}
	}()

	f, r, err := pdf.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open pdf %q: %w", path, err)
	}
	return &ledongDocument{
		path:   path,
		file:   f,
		reader: r,
	}, nil
}

// Inspect opens the PDF once and extracts page count, document metadata, and
// up to maxPages pages using the same opened handle.
func (e *LedongthucExtractor) Inspect(ctx context.Context, path string, maxPages int) (InspectResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	doc, err := e.open(ctx, path)
	if err != nil {
		return InspectResult{}, err
	}
	defer doc.Close()

	pages, err := doc.ExtractPages(ctx, maxPages)
	if err != nil {
		return InspectResult{}, err
	}
	count, err := doc.PageCount(ctx)
	if err != nil {
		return InspectResult{}, err
	}
	meta, err := doc.ExtractMetadata(ctx)
	if err != nil {
		return InspectResult{}, err
	}
	return InspectResult{
		PageCount: count,
		Metadata:  meta,
		Pages:     pages,
	}, nil
}

// PageCount returns the total number of pages in the PDF at path.
func (e *LedongthucExtractor) PageCount(ctx context.Context, path string) (int, error) {
	doc, err := e.open(ctx, path)
	if err != nil {
		return 0, err
	}
	defer doc.Close()
	return doc.PageCount(ctx)
}

// ExtractMetadata reads document info dictionary strings from the PDF at path.
func (e *LedongthucExtractor) ExtractMetadata(ctx context.Context, path string) (DocumentMetadata, error) {
	doc, err := e.open(ctx, path)
	if err != nil {
		return DocumentMetadata{}, err
	}
	defer doc.Close()
	return doc.ExtractMetadata(ctx)
}

// ExtractPages extracts up to maxPages pages starting from page 1.
// If maxPages <= 0, all pages in the document are extracted.
func (e *LedongthucExtractor) ExtractPages(ctx context.Context, path string, maxPages int) ([]Page, error) {
	doc, err := e.open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer doc.Close()
	return doc.ExtractPages(ctx, maxPages)
}

type ledongDocument struct {
	mu     sync.Mutex
	path   string
	file   *os.File
	reader *pdf.Reader
	closed bool
}

func (d *ledongDocument) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	var err error
	if d.file != nil {
		err = d.file.Close()
	}
	d.file = nil
	d.reader = nil
	return err
}

func (d *ledongDocument) PageCount(ctx context.Context) (count int, err error) {
	if ctx != nil {
		if cerr := ctx.Err(); cerr != nil {
			return 0, cerr
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, errors.New("ledongthuc document is closed")
	}
	defer func() {
		if r := recover(); r != nil {
			count = 0
			err = fmt.Errorf("ledongthuc pdf panic on %q: %v", d.path, r)
		}
	}()
	return d.reader.NumPage(), nil
}

func (d *ledongDocument) ExtractMetadata(ctx context.Context) (meta DocumentMetadata, err error) {
	if ctx != nil {
		if cerr := ctx.Err(); cerr != nil {
			return DocumentMetadata{}, cerr
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return DocumentMetadata{}, errors.New("ledongthuc document is closed")
	}
	defer func() {
		if r := recover(); r != nil {
			meta = DocumentMetadata{}
			err = fmt.Errorf("ledongthuc pdf panic on %q: %v", d.path, r)
		}
	}()

	var xmp *XMPMetadata
	if rc := d.reader.Trailer().Key("Root").Key("Metadata").Reader(); rc != nil {
		if raw, rerr := io.ReadAll(io.LimitReader(rc, maxCatalogXMPBytes)); rerr == nil && len(raw) > 0 {
			xmp = parseXMPPacket(raw)
		}
		_ = rc.Close()
	}

	info := d.reader.Trailer().Key("Info")
	if info.IsNull() {
		return DocumentMetadata{XMP: xmp}, nil
	}
	return DocumentMetadata{
		Title:    strings.TrimSpace(info.Key("Title").Text()),
		Subject:  strings.TrimSpace(info.Key("Subject").Text()),
		Keywords: strings.TrimSpace(info.Key("Keywords").Text()),
		Author:   strings.TrimSpace(info.Key("Author").Text()),
		Creator:  strings.TrimSpace(info.Key("Creator").Text()),
		XMP:      xmp,
	}, nil
}

func (d *ledongDocument) ExtractPages(ctx context.Context, maxPages int) (pages []Page, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errors.New("ledongthuc document is closed")
	}
	defer func() {
		if r := recover(); r != nil {
			pages = nil
			err = fmt.Errorf("ledongthuc pdf panic on %q: %v", d.path, r)
		}
	}()

	total := d.reader.NumPage()
	limit := total
	if maxPages > 0 && maxPages < limit {
		limit = maxPages
	}

	pages = make([]Page, 0, limit)
	for i := 1; i <= limit; i++ {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}

		p := d.reader.Page(i)
		if p.V.IsNull() {
			pages = append(pages, Page{Number: i})
			continue
		}

		width, height := pageMediaBox(p)
		content := extractLedongthucPageContent(p)
		lines, rotatedText := buildLedongthucLines(content.Text)

		plainText := linesToPlainText(lines)
		if rotatedText != "" {
			if plainText != "" {
				plainText = rotatedText + "\n" + plainText
			} else {
				plainText = rotatedText
			}
		}
		if strings.TrimSpace(plainText) == "" {
			if raw, rawErr := p.GetPlainText(nil); rawErr == nil {
				plainText = strings.TrimSpace(raw)
			}
		}

		pages = append(pages, Page{
			Number: i,
			Width:  width,
			Height: height,
			Text:   plainText,
			Lines:  lines,
		})
	}
	return pages, nil
}

func extractLedongthucPageContent(p pdf.Page) (c pdf.Content) {
	defer func() {
		if recover() != nil {
			c = pdf.Content{}
		}
	}()
	return p.Content()
}

func pageMediaBox(p pdf.Page) (width, height float64) {
	box := findInheritedPageValue(p.V, "CropBox")
	if box.IsNull() || box.Kind() != pdf.Array || box.Len() != 4 {
		box = findInheritedPageValue(p.V, "MediaBox")
	}
	if box.IsNull() || box.Kind() != pdf.Array || box.Len() != 4 {
		return 0, 0
	}
	x0 := box.Index(0).Float64()
	y0 := box.Index(1).Float64()
	x1 := box.Index(2).Float64()
	y1 := box.Index(3).Float64()
	return math.Abs(x1 - x0), math.Abs(y1 - y0)
}

func findInheritedPageValue(v pdf.Value, key string) pdf.Value {
	for cur := v; !cur.IsNull(); cur = cur.Key("Parent") {
		if r := cur.Key(key); !r.IsNull() {
			return r
		}
	}
	return pdf.Value{}
}

func buildLedongthucLines(glyphs []pdf.Text) ([]Line, string) {
	if len(glyphs) == 0 {
		return nil, ""
	}

	var horiz []pdf.Text
	var rotated []pdf.Text
	for _, g := range glyphs {
		if g.S == "" {
			continue
		}
		if g.FontSize <= 0.1 {
			rotated = append(rotated, g)
			continue
		}
		horiz = append(horiz, g)
	}

	lines := assembleHorizontalGlyphs(horiz)
	rotText := assembleRotatedGlyphs(rotated)
	return lines, rotText
}

func assembleHorizontalGlyphs(glyphs []pdf.Text) []Line {
	if len(glyphs) == 0 {
		return nil
	}

	sort.SliceStable(glyphs, func(i, j int) bool {
		tol := math.Max(1.5, 0.35*math.Max(glyphs[i].FontSize, glyphs[j].FontSize))
		if math.Abs(glyphs[i].Y-glyphs[j].Y) > tol {
			return glyphs[i].Y > glyphs[j].Y
		}
		return glyphs[i].X < glyphs[j].X
	})

	var lines []Line
	var curLine Line
	var curRight, prevX float64
	hasCur := false

	flush := func() {
		if !hasCur {
			return
		}
		curLine.Text = normalizeSpaces(curLine.Text)
		if curLine.Text != "" {
			lines = append(lines, curLine)
		}
		hasCur = false
	}

	for _, g := range glyphs {
		adv := glyphAdvance(g)
		if !hasCur {
			curLine = Line{
				Text:     g.S,
				FontSize: g.FontSize,
				FontName: g.Font,
				Rect: Rect{
					Left:   g.X,
					Bottom: g.Y,
					Right:  g.X + adv,
					Top:    g.Y + g.FontSize,
				},
			}
			curRight = g.X + adv
			prevX = g.X
			hasCur = true
			continue
		}

		maxFS := math.Max(curLine.FontSize, g.FontSize)
		yTol := math.Max(2.0, 0.40*maxFS)
		sameY := math.Abs(g.Y-curLine.Rect.Bottom) <= yTol
		sameZeroAdvance := math.Abs(g.X-prevX) <= 0.05 && g.W == 0
		gap := g.X - curRight
		sameColumn := (sameZeroAdvance || g.X >= curLine.Rect.Left-2.0) && gap <= math.Max(9.0, 0.80*maxFS)
		gLine := Line{Text: g.S, FontSize: g.FontSize, Rect: Rect{Left: g.X, Bottom: g.Y, Right: g.X + adv, Top: g.Y + g.FontSize}}
		isFoot := isFootnoteMarkerSpan(curLine, gLine)
		compatibleSize := math.Abs(g.FontSize-curLine.FontSize) <= math.Max(1.8, 0.30*maxFS) ||
			isSuperscriptMerge(curLine, gLine)

		if sameY && sameColumn && compatibleSize {
			if !sameZeroAdvance &&
				gap > math.Max(1.0, 0.22*maxFS) &&
				!strings.HasSuffix(curLine.Text, " ") &&
				g.S != " " &&
				!startsWithAttachingPunct(g.S) &&
				!isFoot {
				curLine.Text += " "
			}
			curLine.Text += g.S
			if !isFoot && g.FontSize > curLine.FontSize {
				curLine.FontSize = g.FontSize
			}
			if sameZeroAdvance {
				curRight += adv
			} else if g.X+adv > curRight {
				curRight = g.X + adv
			}
			prevX = g.X
			if curRight > curLine.Rect.Right {
				curLine.Rect.Right = curRight
			}
			if g.Y+g.FontSize > curLine.Rect.Top {
				curLine.Rect.Top = g.Y + g.FontSize
			}
			continue
		}

		flush()
		curLine = Line{
			Text:     g.S,
			FontSize: g.FontSize,
			FontName: g.Font,
			Rect: Rect{
				Left:   g.X,
				Bottom: g.Y,
				Right:  g.X + adv,
				Top:    g.Y + g.FontSize,
			},
		}
		curRight = g.X + adv
		prevX = g.X
		hasCur = true
	}
	flush()

	return mergeSpansToLines(lines)
}

func glyphAdvance(g pdf.Text) float64 {
	if g.W > 0 {
		return g.W
	}
	// When CIDFont /W widths are missing, estimate advance from glyph class.
	for _, r := range g.S {
		if unicode.IsSpace(r) {
			return 0.28 * g.FontSize
		}
		switch r {
		case 'i', 'l', 'I', 'j', 'f', 't', 'r', '.', ',', ':', ';', '!', '|', '\'', '`':
			return 0.28 * g.FontSize
		case 'm', 'w', 'M', 'W':
			return 0.75 * g.FontSize
		}
	}
	return 0.50 * g.FontSize
}

func assembleRotatedGlyphs(glyphs []pdf.Text) string {
	if len(glyphs) == 0 {
		return ""
	}
	// Group rotated glyphs by X coordinate (vertical margin stamps share X).
	sort.SliceStable(glyphs, func(i, j int) bool {
		if math.Abs(glyphs[i].X-glyphs[j].X) > 3.0 {
			return glyphs[i].X < glyphs[j].X
		}
		return glyphs[i].Y < glyphs[j].Y
	})
	var b strings.Builder
	prevX := glyphs[0].X
	prevY := glyphs[0].Y
	for i, g := range glyphs {
		if i > 0 {
			if math.Abs(g.X-prevX) > 3.0 {
				b.WriteByte('\n')
			} else if g.Y-prevY > 6.5 {
				b.WriteByte(' ')
			}
		}
		b.WriteString(g.S)
		prevX = g.X
		prevY = g.Y
	}
	return strings.TrimSpace(b.String())
}

// Verify file exists and is readable at compile time (avoid unused os import if needed).
var _ = os.ErrNotExist

package parse

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

// This file converts the result of a PaddleOCR layout-parsing run into DocJSON.
//
// One converter serves every deployment. PaddleX serving (`POST /layout-parsing`
// of PaddleOCR-VL and PP-StructureV3) and the Baidu AI Studio async jobs API
// return the same `layoutParsingResults[]` entries (prunedResult, markdown,
// optional images); only the wrapper differs:
//
//   - self-hosted: one JSON document {"logId","errorCode","errorMsg","result":{...}}
//   - AI Studio:   a JSONL file, each line {"result":{...}}, pages in order
//
// ParsePaddleLayoutResults reads both through one JSON stream decoder.
//
// Block coordinates are pixels of the page image the server rendered (PaddleX
// renders PDFs with pypdfium2 at PDF_RENDER_SCALE 2.0 by default, shrunk when a
// page would exceed the pixel limit), so the scale is taken per page from the
// image size the result itself reports and never assumed.

// paddleAspectTolerance is the largest relative difference between the aspect
// ratio of the rendered page image and of the PDF page that still maps pixels
// to points. A larger gap means another page box or a rotation was rendered.
const paddleAspectTolerance = 0.03

// paddleNum is a JSON number, or a list whose first element is the number
// (PaddleOCRVLResult._page_image_width unwraps lists the same way).
type paddleNum float64

// UnmarshalJSON implements json.Unmarshaler.
func (n *paddleNum) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	if b[0] == '[' {
		var list []float64
		if err := json.Unmarshal(b, &list); err != nil {
			return err
		}
		if len(list) > 0 {
			*n = paddleNum(list[0])
		}
		return nil
	}
	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	*n = paddleNum(f)
	return nil
}

type paddleEnvelope struct {
	ErrorCode *int          `json:"errorCode"`
	ErrorMsg  string        `json:"errorMsg"`
	Result    *paddleResult `json:"result"`
}

type paddleResult struct {
	LayoutParsingResults []paddleLayoutItem `json:"layoutParsingResults"`
	DataInfo             struct {
		Pages []struct {
			Width  paddleNum `json:"width"`
			Height paddleNum `json:"height"`
		} `json:"pages"`
	} `json:"dataInfo"`
}

type paddleLayoutItem struct {
	PrunedResult *paddlePruned `json:"prunedResult"`
}

type paddlePruned struct {
	Width         paddleNum `json:"width"`
	Height        paddleNum `json:"height"`
	ModelSettings struct {
		MarkdownIgnoreLabels []string `json:"markdown_ignore_labels"`
	} `json:"model_settings"`
	ParsingResList []paddleBlockJSON `json:"parsing_res_list"`
}

type paddleBlockJSON struct {
	Label   string    `json:"block_label"`
	Content string    `json:"block_content"`
	BBox    []float64 `json:"block_bbox"`
}

// paddlePage is one rendered page in the normalised form both transports are
// reduced to before conversion.
type paddlePage struct {
	width, height float64 // page image size in pixels; 0 when unknown
	blocks        []paddleBlockJSON
	ignore        map[string]bool
}

// decodePaddleResults reads one self-hosted response or a whole AI Studio JSONL
// file into pages. It is the single place where the two transports differ.
func decodePaddleResults(raw []byte) ([]paddlePage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var pages []paddlePage
	seen := 0
	for {
		var env paddleEnvelope
		if err := dec.Decode(&env); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("paddleocr: result is not JSON: %w", err)
		}
		seen++
		if env.ErrorCode != nil && *env.ErrorCode != 0 {
			return nil, fmt.Errorf("paddleocr: service error %d: %s", *env.ErrorCode, strings.TrimSpace(env.ErrorMsg))
		}
		if env.Result == nil {
			return nil, errors.New("paddleocr: result has no \"result\" object")
		}
		for i, item := range env.Result.LayoutParsingResults {
			if item.PrunedResult == nil {
				return nil, errors.New("paddleocr: layoutParsingResults entry has no prunedResult")
			}
			pr := item.PrunedResult
			pg := paddlePage{width: float64(pr.Width), height: float64(pr.Height), blocks: pr.ParsingResList}
			if (pg.width <= 0 || pg.height <= 0) && i < len(env.Result.DataInfo.Pages) {
				pg.width = float64(env.Result.DataInfo.Pages[i].Width)
				pg.height = float64(env.Result.DataInfo.Pages[i].Height)
			}
			if len(pr.ModelSettings.MarkdownIgnoreLabels) > 0 {
				pg.ignore = make(map[string]bool, len(pr.ModelSettings.MarkdownIgnoreLabels))
				for _, l := range pr.ModelSettings.MarkdownIgnoreLabels {
					pg.ignore[strings.ToLower(strings.TrimSpace(l))] = true
				}
			}
			pages = append(pages, pg)
		}
	}
	if seen == 0 {
		return nil, errors.New("paddleocr: empty result")
	}
	if len(pages) == 0 {
		return nil, errors.New("paddleocr: result has no layoutParsingResults pages")
	}
	return pages, nil
}

// ParsePaddleLayoutResults converts the raw result of a layout-parsing run
// (a PaddleX serving response or an AI Studio result JSONL) into DocJSON,
// front matter and raw reference entries. pageBoxes are the PDF's page boxes,
// used to scale pixel boxes to §5.6 PDF points; without them blocks keep their
// page but no rectangle.
func ParsePaddleLayoutResults(raw []byte, sha256Hex, version, configHash string, pageBoxes []PageBox) (*ParseOutput, error) {
	pages, err := decodePaddleResults(raw)
	if err != nil {
		return nil, err
	}
	return convertPaddlePages(pages, sha256Hex, version, configHash, pageBoxes), nil
}

type paddleConv struct {
	doc         *docjson.Document
	seq         int
	sectionPath []string
	titleSeen   bool
	inRefs      bool
	refs        []RefEntry
}

func convertPaddlePages(pages []paddlePage, sha256Hex, version, configHash string, pageBoxes []PageBox) *ParseOutput {
	doc := &docjson.Document{
		Parser:           string(ServicePaddleOCR),
		ParserVersion:    version,
		ConfigHash:       configHash,
		AttachmentSHA256: sha256Hex,
		Pages:            buildPagesFromBoxes(pageBoxes),
	}
	c := &paddleConv{doc: doc}
	for pageIdx, pg := range pages {
		var box *PageBox
		if pageIdx < len(pageBoxes) {
			nb := pageBoxes[pageIdx].Normalize()
			box = &nb
		}
		for _, blk := range pg.blocks {
			c.block(pageIdx, pg, box, blk)
		}
	}
	ensureDocPages(doc)
	stats := InspectDoc(doc, len(pages), DefaultMinTextChars)
	out := &ParseOutput{
		Result:      &Result{Doc: doc, PagesOK: stats.PagesOK},
		Stats:       stats,
		References:  c.refs,
		RefsRawOnly: len(c.refs) > 0,
	}
	return out
}

func (c *paddleConv) nextID() string {
	c.seq++
	return "b" + strconv.Itoa(c.seq)
}

func (c *paddleConv) add(b docjson.Block) {
	b.ID = c.nextID()
	c.doc.Blocks = append(c.doc.Blocks, b)
}

// addInSection adds a block carrying the current section path.
func (c *paddleConv) addInSection(typ, text, md string, spans []docjson.Span) {
	c.add(docjson.Block{Type: typ, SectionPath: copySlice(c.sectionPath), Text: text, Markdown: md, Spans: spans})
}

func (c *paddleConv) heading(level int, txt string, spans []docjson.Span) {
	if level < 1 {
		level = 1
	}
	if level <= len(c.sectionPath) {
		c.sectionPath = append([]string(nil), c.sectionPath[:level-1]...)
	}
	c.sectionPath = append(c.sectionPath, txt)
	c.add(docjson.Block{Type: docjson.BlockHeading, Level: level, SectionPath: copySlice(c.sectionPath), Text: txt, Spans: spans})
	c.inRefs = isReferencesHeading(txt)
}

// spans maps a pixel box of page image pg to PDF points. It returns the bare
// page when the size of the page image or of the PDF page is unknown or the
// two do not have the same shape.
func (c *paddleConv) spans(pageIdx int, pg paddlePage, box *PageBox, bbox []float64) []docjson.Span {
	if len(bbox) != 4 || pg.width <= 0 || pg.height <= 0 || box == nil || box.RotatedWidth <= 0 || box.RotatedHeight <= 0 {
		return []docjson.Span{docjson.PageSpan(pageIdx)}
	}
	imgRatio := pg.width / pg.height
	pdfRatio := box.RotatedWidth / box.RotatedHeight
	if math.Abs(imgRatio-pdfRatio)/pdfRatio > paddleAspectTolerance {
		return []docjson.Span{docjson.PageSpan(pageIdx)}
	}
	sx := box.RotatedWidth / pg.width
	sy := box.RotatedHeight / pg.height
	clamp := func(v, hi float64) float64 { return math.Min(math.Max(v, 0), hi) }
	r := model.Rect{
		clamp(bbox[0]*sx, box.RotatedWidth), clamp(bbox[1]*sy, box.RotatedHeight),
		clamp(bbox[2]*sx, box.RotatedWidth), clamp(bbox[3]*sy, box.RotatedHeight),
	}
	return []docjson.Span{docjson.RectSpan(pageIdx, r)}
}

var (
	reAbstractLead = regexp.MustCompile(`(?is)^\s*(abstract|摘\s*要)\s*[:：.\-—–]?\s*`)
	reRefHeading   = regexp.MustCompile(`(?i)^\s*(references?|bibliography|literature cited|参考文献|参考资料)\s*:?\s*$`)
	reRefLead      = regexp.MustCompile(`(?i)^\s*(references?|bibliography|参考文献)\s*:?\s*\n`)
	reRefMarker    = regexp.MustCompile(`^\s*(?:\[\d{1,3}\]|\(\d{1,3}\)|\d{1,3}\.)\s+`)
	reRefMarkerAny = regexp.MustCompile(`(?m)^\s*(\[\d{1,3}\]|\(\d{1,3}\)|\d{1,3}\.)\s+`)
	reDOI          = regexp.MustCompile(`(?i)10\.\d{4,9}/[^\s"<>]+`)
	reYear         = regexp.MustCompile(`\b(?:19|20)\d{2}\b`)
	reNumHeading   = regexp.MustCompile(`^(\d+(?:\.\d+)*)\.?(?:\s|$)`)
	reAppxHeading  = regexp.MustCompile(`^[A-Z]((?:\.\d+)+)\.?(?:\s|$)`)
	reRomanHeading = regexp.MustCompile(`^[IVX]+\.\s`)
	reLetterDot    = regexp.MustCompile(`^[A-Z]\.\s`)
)

func isReferencesHeading(txt string) bool { return reRefHeading.MatchString(txt) }

// paddleHeadingLevel derives a heading level from its numbering (PaddleX gives
// no level in its JSON): "2.1 X" is level 2,
// "II. X" and unnumbered headings are level 1, "A. X" (IEEE subsection) is 2.
func paddleHeadingLevel(txt string) int {
	txt = strings.TrimSpace(txt)
	if m := reNumHeading.FindStringSubmatch(txt); m != nil {
		return strings.Count(m[1], ".") + 1
	}
	if m := reAppxHeading.FindStringSubmatch(txt); m != nil {
		return strings.Count(m[1], ".") + 1
	}
	if reRomanHeading.MatchString(txt) {
		return 1
	}
	if reLetterDot.MatchString(txt) {
		return 2
	}
	return 1
}

// paddleText collapses line wraps like PaddleX's own markdown does: a soft
// hyphen at a line end is dropped, every other line break becomes a space.
func paddleText(s string) string {
	return cleanText(strings.ReplaceAll(s, "-\n", ""))
}

// stripPaddleMathDelimiters removes the $...$, $$...$$, \[...\] or \(...\)
// wrapper the VL model leaves around a formula; the DocJSON keeps the bare LaTeX.
func stripPaddleMathDelimiters(s string) string {
	s = strings.TrimSpace(s)
	for {
		switch {
		case len(s) >= 4 && strings.HasPrefix(s, "$$") && strings.HasSuffix(s, "$$"):
			s = strings.TrimSpace(s[2 : len(s)-2])
		case len(s) >= 4 && strings.HasPrefix(s, `\[`) && strings.HasSuffix(s, `\]`):
			s = strings.TrimSpace(s[2 : len(s)-2])
		case len(s) >= 4 && strings.HasPrefix(s, `\(`) && strings.HasSuffix(s, `\)`):
			s = strings.TrimSpace(s[2 : len(s)-2])
		case len(s) >= 2 && strings.HasPrefix(s, "$") && strings.HasSuffix(s, "$"):
			s = strings.TrimSpace(s[1 : len(s)-1])
		default:
			return s
		}
	}
}

// splitPaddleReferenceEntries splits a block of references into entries. A
// block whose lines carry at least two numbering markers ("[1]", "(2)", "3.")
// is split at the markers; any other block is one entry, as the layout model
// usually gives one block per reference.
func splitPaddleReferenceEntries(content string) []string {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}
	idx := refMarkerStarts(content)
	if len(idx) < 2 {
		if t := paddleText(stripRefMarker(content)); t != "" {
			return []string{t}
		}
		return nil
	}
	var out []string
	for i, loc := range idx {
		end := len(content)
		if i+1 < len(idx) {
			end = idx[i+1]
		}
		if t := paddleText(stripRefMarker(content[loc:end])); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// refMarkerStarts returns the offsets of the line-leading numbering markers
// that really number the entries: all of the first marker's form, counting up
// by one. A wrapped line that starts with a year or a page range ("2017. ...")
// is another form or breaks the count and stays inside its entry.
func refMarkerStarts(content string) []int {
	var starts []int
	var form byte
	prev := 0
	for _, m := range reRefMarkerAny.FindAllStringSubmatchIndex(content, -1) {
		tok := content[m[2]:m[3]]
		f := tok[0]
		if f != '[' && f != '(' {
			f = '.'
		}
		n, _ := strconv.Atoi(strings.Trim(tok, "[]().")) // digits only by the regex
		if len(starts) > 0 && (f != form || n != prev+1) {
			continue
		}
		form, prev = f, n
		starts = append(starts, m[0])
	}
	return starts
}

func stripRefMarker(s string) string {
	return reRefMarker.ReplaceAllString(strings.TrimSpace(s), "")
}

func (c *paddleConv) addReferences(content string, spans []docjson.Span) {
	for _, entry := range splitPaddleReferenceEntries(content) {
		c.add(docjson.Block{Type: docjson.BlockReference, SectionPath: copySlice(c.sectionPath), Text: entry, Spans: spans})
		ref := RefEntry{Ordinal: len(c.refs) + 1, Raw: entry}
		if m := reDOI.FindString(entry); m != "" {
			ref.DOI = strings.TrimRight(m, ".,;)")
		}
		if m := reYear.FindString(entry); m != "" {
			if y, err := strconv.Atoi(m); err == nil {
				ref.Year = &y
			}
		}
		c.refs = append(c.refs, ref)
	}
}

// paddleSkipLabels are page furniture and stamps: they are not part of the
// paper's content, whatever markdown_ignore_labels the run was given.
var paddleSkipLabels = map[string]bool{
	"header": true, "header_image": true, "footer": true, "footer_image": true,
	"aside_text": true, "number": true, "formula_number": true, "seal": true,
}

func (c *paddleConv) block(pageIdx int, pg paddlePage, box *PageBox, blk paddleBlockJSON) {
	label := strings.ToLower(strings.TrimSpace(blk.Label))
	if paddleSkipLabels[label] || pg.ignore[label] {
		return
	}
	spans := c.spans(pageIdx, pg, box, blk.BBox)
	switch label {
	case "doc_title":
		txt := paddleText(blk.Content)
		if txt == "" {
			return
		}
		if !c.titleSeen {
			c.titleSeen = true
			c.add(docjson.Block{Type: docjson.BlockTitle, Text: txt, Spans: spans})
			return
		}
		c.heading(1, txt, spans)

	case "paragraph_title", "abstract_title", "reference_title", "content_title":
		txt := paddleText(blk.Content)
		if txt == "" {
			return
		}
		c.heading(paddleHeadingLevel(txt), txt, spans)

	case "abstract":
		lead := reAbstractLead.FindString(blk.Content)
		body := paddleText(blk.Content[len(lead):])
		if lead != "" {
			c.heading(1, cleanText(strings.TrimRight(strings.TrimSpace(lead), ":：.-—– ")), spans)
		}
		if body != "" {
			c.addInSection(docjson.BlockParagraph, body, "", spans)
		}

	case "reference":
		content := blk.Content
		if m := reRefLead.FindString(content); m != "" {
			c.heading(1, cleanText(strings.TrimRight(strings.TrimSpace(m), ":")), spans)
			content = content[len(m):]
		} else if t := cleanText(content); isReferencesHeading(t) {
			c.heading(1, t, spans)
			return
		}
		c.inRefs = true
		c.addReferences(content, spans)

	case "reference_content":
		c.addReferences(blk.Content, spans)

	case "text", "ocr", "vertical_text", "spotting":
		txt := paddleText(blk.Content)
		if txt == "" {
			return
		}
		if c.inRefs {
			c.addReferences(blk.Content, spans)
			return
		}
		c.addInSection(docjson.BlockParagraph, txt, "", spans)

	case "display_formula", "formula", "inline_formula":
		if tex := stripPaddleMathDelimiters(blk.Content); tex != "" {
			c.addInSection(docjson.BlockEquation, tex, tex, spans)
		}

	case "table":
		md, plain := htmlTableToMarkdown(blk.Content)
		if plain == "" {
			plain = cleanText(blk.Content)
		}
		if plain != "" {
			c.addInSection(docjson.BlockTable, plain, md, spans)
		}

	case "image":
		// The picture itself; text recognised inside it is not paper text.
		c.addInSection(docjson.BlockFigure, "", "", spans)

	case "chart":
		data := strings.TrimSpace(blk.Content)
		c.addInSection(docjson.BlockFigure, data, paddleChartMarkdown(data), spans)

	case "figure_title", "table_title", "chart_title", "figure_table_chart_title":
		if txt := paddleText(blk.Content); txt != "" {
			c.addInSection(docjson.BlockCaption, txt, "", spans)
		}

	case "footnote", "vision_footnote":
		if txt := paddleText(blk.Content); txt != "" {
			c.addInSection(docjson.BlockFootnote, txt, "", spans)
		}

	case "algorithm":
		if code := strings.Trim(blk.Content, "\r\n"); strings.TrimSpace(code) != "" {
			c.addInSection(docjson.BlockParagraph, code, fencedCode(code), spans)
		}

	case "content":
		var lines []string
		for _, l := range strings.Split(blk.Content, "\n") {
			if t := cleanText(l); t != "" {
				lines = append(lines, "- "+t)
			}
		}
		if len(lines) > 0 {
			c.addInSection(docjson.BlockList, strings.Join(lines, "\n"), "", spans)
		}

	default:
		// A label this reader does not know: keep the text rather than lose it.
		if txt := paddleText(blk.Content); txt != "" {
			c.addInSection(docjson.BlockParagraph, txt, "", spans)
		}
	}
}

// paddleChartMarkdown renders PaddleOCR-VL chart recognition output
// ("head|head\nrow|row", the format PaddleX turns into an HTML table) as a
// Markdown table. It returns "" for anything that is not that shape.
func paddleChartMarkdown(data string) string {
	lines := strings.Split(strings.TrimSpace(data), "\n")
	if len(lines) < 2 || !strings.Contains(lines[0], "|") {
		return ""
	}
	var grid [][]string
	cols := 0
	for _, l := range lines {
		cells := strings.Split(l, "|")
		for i := range cells {
			cells[i] = cleanText(cells[i])
		}
		if len(cells) > cols {
			cols = len(cells)
		}
		grid = append(grid, cells)
	}
	md, _ := renderMarkdownTable(grid, cols)
	return md
}

package parse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

// MinerU 4.x writes its intermediate result as a docvortex.middle document
// (middle_json.json in the result ZIP; the DocVortex 0.8 schema, see
// docs/next/middle-json in the MinerU repository): schema "docvortex.middle",
// schema_version "2.0", pages[].blocks[] in reading order with bbox normalized
// to [0,1] on the displayed page, InlineSpan content for natural-language
// blocks, and the page size in extensions.docvortex_layout.
const (
	docvortexMiddleSchema  = "docvortex.middle"
	docvortexSchemaVersion = "2.0"
	// docvortexMaxListDepth bounds recursion through nested list/index blocks.
	docvortexMaxListDepth = 32
)

type docvortexDoc struct {
	Schema        string `json:"schema"`
	SchemaVersion string `json:"schema_version"`
	Metadata      struct {
		Producer struct {
			Version string `json:"version"`
		} `json:"producer"`
	} `json:"metadata"`
	Extensions struct {
		Layout *struct {
			Pages []struct {
				PageIdx  int     `json:"page_idx"`
				WidthPt  float64 `json:"width_pt"`
				HeightPt float64 `json:"height_pt"`
			} `json:"pages"`
		} `json:"docvortex_layout"`
	} `json:"extensions"`
	Pages []struct {
		PageIdx int            `json:"page_idx"`
		Blocks  []docvortexBlk `json:"blocks"`
	} `json:"pages"`
}

type docvortexBlk struct {
	Type    string          `json:"type"`
	BBox    []float64       `json:"bbox"`
	Level   int             `json:"level"`
	SubType string          `json:"sub_type"`
	Content json.RawMessage `json:"content"`
}

type docvortexSpan struct {
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
}

// docvortexSchemaID returns the "schema" identity of a JSON object, or "".
func docvortexSchemaID(raw []byte) string {
	var probe struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return ""
	}
	return probe.Schema
}

// convertMinerUDocvortex converts a docvortex.middle document into the DocJSON
// model. Anything but the exact schema identity and version is an error: a
// document read under the wrong assumptions would silently be wrong.
func convertMinerUDocvortex(raw []byte, sha256Hex, version, configHash string, pageBoxes []PageBox) (*ParseOutput, error) {
	var in docvortexDoc
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("mineru: decode docvortex middle json: %w", err)
	}
	if in.Schema != docvortexMiddleSchema {
		return nil, fmt.Errorf("mineru: unsupported schema %q (want %s; a docvortex.model file is not a middle json)", in.Schema, docvortexMiddleSchema)
	}
	if in.SchemaVersion != docvortexSchemaVersion {
		return nil, fmt.Errorf("mineru: unsupported %s schema_version %q (this build reads %s)", docvortexMiddleSchema, in.SchemaVersion, docvortexSchemaVersion)
	}
	if v := strings.TrimSpace(in.Metadata.Producer.Version); v != "" {
		version = v
	}

	pages := buildPagesFromBoxes(pageBoxes)
	byIdx := make(map[int]docjson.Page, len(pages))
	for _, p := range pages {
		byIdx[p.Index] = p
	}
	// The layout extension describes the frame the bboxes are in (whole points).
	layout := map[int][2]float64{}
	if in.Extensions.Layout != nil {
		for _, lp := range in.Extensions.Layout.Pages {
			if lp.WidthPt > 0 && lp.HeightPt > 0 {
				layout[lp.PageIdx] = [2]float64{lp.WidthPt, lp.HeightPt}
			}
		}
	}
	maxIdx := len(pages) - 1
	for _, pg := range in.Pages {
		if pg.PageIdx > maxIdx {
			maxIdx = pg.PageIdx
		}
	}
	for idx, lw := range layout {
		if idx > maxIdx {
			maxIdx = idx
		}
		cur, ok := byIdx[idx]
		// The PDF's own box is exact; the layout size is rounded to whole
		// points. Use the layout size only when the PDF gives none or
		// disagrees (another orientation or box), as it is the bbox frame.
		if !ok || cur.Width <= 0 || math.Abs(cur.Width-lw[0]) > 1.5 || math.Abs(cur.Height-lw[1]) > 1.5 {
			byIdx[idx] = docjson.Page{Index: idx, Label: strconv.Itoa(idx + 1), Width: lw[0], Height: lw[1]}
		}
	}
	if maxIdx > 100000 {
		return nil, fmt.Errorf("mineru: page index %d is out of range", maxIdx)
	}
	pageList := make([]docjson.Page, 0, maxIdx+1)
	for i := 0; i <= maxIdx; i++ {
		if p, ok := byIdx[i]; ok {
			pageList = append(pageList, p)
		} else {
			pageList = append(pageList, docjson.Page{Index: i, Label: strconv.Itoa(i + 1)})
		}
	}

	doc := &docjson.Document{
		Parser:           string(ServiceMinerU),
		ParserVersion:    version,
		ConfigHash:       configHash,
		AttachmentSHA256: sha256Hex,
		Pages:            pageList,
	}
	cv := &docvortexConv{doc: doc, pages: pageList}
	for _, pg := range in.Pages {
		for _, blk := range pg.Blocks {
			if err := cv.block(pg.PageIdx, blk); err != nil {
				return nil, err
			}
		}
	}

	ensureDocPages(doc)
	stats := InspectDoc(doc, 0, DefaultMinTextChars)
	return &ParseOutput{
		Result: &Result{Doc: doc, PagesOK: stats.PagesOK},
		Stats:  stats,
	}, nil
}

type docvortexConv struct {
	doc         *docjson.Document
	pages       []docjson.Page
	sectionPath []string
	titleSeen   bool
	seq         int
}

func (c *docvortexConv) add(b docjson.Block) {
	c.seq++
	b.ID = fmt.Sprintf("b%d", c.seq)
	if b.Type != docjson.BlockTitle && b.Type != docjson.BlockHeading {
		b.SectionPath = copySlice(c.sectionPath)
	}
	c.doc.Blocks = append(c.doc.Blocks, b)
}

// spans maps a normalized bbox (own, else the parent's) to PDF points. Without
// a page size there is nothing to scale by, and a 0..1 box is not a PDF-point
// box, so no coordinates are stored.
func (c *docvortexConv) spans(pageIdx int, own, parent []float64) []docjson.Span {
	bbox := own
	if len(bbox) != 4 {
		bbox = parent
	}
	if len(bbox) != 4 || pageIdx < 0 || pageIdx >= len(c.pages) {
		return nil
	}
	w, h := c.pages[pageIdx].Width, c.pages[pageIdx].Height
	if w <= 0 || h <= 0 {
		return nil
	}
	for _, v := range bbox {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
	}
	return []docjson.Span{docjson.RectSpan(pageIdx, model.Rect{bbox[0] * w, bbox[1] * h, bbox[2] * w, bbox[3] * h})}
}

func (c *docvortexConv) block(pageIdx int, blk docvortexBlk) error {
	spans := c.spans(pageIdx, blk.BBox, nil)
	switch strings.ToLower(strings.TrimSpace(blk.Type)) {
	case "header", "footer", "page_number", "aside_text":
		// Page furniture: the old schema kept it in discarded_blocks.
		return nil

	case "doc_title":
		txt, err := docvortexText(blk.Content)
		if err != nil {
			return err
		}
		if txt == "" {
			return nil
		}
		if !c.titleSeen {
			c.titleSeen = true
			c.add(docjson.Block{Type: docjson.BlockTitle, Text: txt, Spans: spans})
			return nil
		}
		c.heading(1, txt, spans)

	case "paragraph_title":
		txt, err := docvortexText(blk.Content)
		if err != nil {
			return err
		}
		if txt == "" {
			return nil
		}
		// doc_title is level 1 and paragraph_title 2..6; the first section is level 1 here.
		c.heading(max(blk.Level-1, 1), txt, spans)

	case "text", "ref_text":
		txt, err := docvortexText(blk.Content)
		if err != nil {
			return err
		}
		if txt != "" {
			c.add(docjson.Block{Type: docjson.BlockParagraph, Text: txt, Spans: spans})
		}

	case "page_footnote":
		txt, err := docvortexText(blk.Content)
		if err != nil {
			return err
		}
		if txt != "" {
			c.add(docjson.Block{Type: docjson.BlockFootnote, Text: txt, Spans: spans})
		}

	case "equation":
		s, err := docvortexString(blk.Content)
		if err != nil {
			return fmt.Errorf("mineru: equation block: %w", err)
		}
		if txt := cleanText(s); txt != "" {
			c.add(docjson.Block{Type: docjson.BlockEquation, Text: txt, Markdown: txt, Spans: spans})
		}

	case "list", "index":
		var lines []string
		if err := c.listLines(blk.Content, 0, &lines); err != nil {
			return err
		}
		if len(lines) > 0 {
			c.add(docjson.Block{Type: docjson.BlockList, Text: strings.Join(lines, "\n"), Spans: spans})
		}

	case "image", "table", "chart", "code":
		return c.visual(pageIdx, strings.ToLower(strings.TrimSpace(blk.Type)), blk)

	default:
		// A block type this reader does not know: keep any plain text it
		// carries rather than dropping content silently.
		if txt, err := docvortexText(blk.Content); err == nil && txt != "" {
			c.add(docjson.Block{Type: docjson.BlockParagraph, Text: txt, Spans: spans})
		}
	}
	return nil
}

func (c *docvortexConv) heading(level int, txt string, spans []docjson.Span) {
	if level <= len(c.sectionPath) {
		c.sectionPath = append([]string(nil), c.sectionPath[:level-1]...)
	}
	c.sectionPath = append(c.sectionPath, txt)
	c.add(docjson.Block{Type: docjson.BlockHeading, Level: level, SectionPath: copySlice(c.sectionPath), Text: txt, Spans: spans})
}

// listLines flattens nested list/index content into "- item" lines, two spaces
// of indent per nesting level.
func (c *docvortexConv) listLines(content json.RawMessage, depth int, out *[]string) error {
	if depth > docvortexMaxListDepth {
		return fmt.Errorf("mineru: list nesting deeper than %d", docvortexMaxListDepth)
	}
	var kids []docvortexBlk
	if err := json.Unmarshal(content, &kids); err != nil {
		return fmt.Errorf("mineru: list block: %w", err)
	}
	for _, k := range kids {
		switch strings.ToLower(k.Type) {
		case "list", "index":
			if err := c.listLines(k.Content, depth+1, out); err != nil {
				return err
			}
		default:
			txt, err := docvortexText(k.Content)
			if err != nil {
				return err
			}
			if txt != "" {
				*out = append(*out, strings.Repeat("  ", depth)+"- "+txt)
			}
		}
	}
	return nil
}

// visual converts an image, table, chart or code parent with its body,
// caption and footnote children, in the order the file lists them.
func (c *docvortexConv) visual(pageIdx int, kind string, parent docvortexBlk) error {
	var kids []docvortexBlk
	if err := json.Unmarshal(parent.Content, &kids); err != nil {
		return fmt.Errorf("mineru: %s block: %w", kind, err)
	}
	for _, k := range kids {
		spans := c.spans(pageIdx, k.BBox, parent.BBox)
		switch strings.ToLower(k.Type) {
		case "image_caption", "table_caption", "chart_caption", "code_caption":
			txt, err := docvortexText(k.Content)
			if err != nil {
				return err
			}
			if txt != "" {
				c.add(docjson.Block{Type: docjson.BlockCaption, Text: txt, Spans: spans})
			}
		case "image_footnote", "table_footnote", "chart_footnote", "code_footnote":
			txt, err := docvortexText(k.Content)
			if err != nil {
				return err
			}
			if txt != "" {
				c.add(docjson.Block{Type: docjson.BlockFootnote, Text: txt, Spans: spans})
			}
		case "image_body":
			// Figures carry no text (the body holds OCR or a description of the picture).
			if len(spans) > 0 {
				c.add(docjson.Block{Type: docjson.BlockFigure, Spans: spans})
			}
		case "chart_body":
			s, err := docvortexString(k.Content)
			if err != nil {
				return fmt.Errorf("mineru: chart body: %w", err)
			}
			md, plain := htmlTableToMarkdown(s)
			if plain == "" {
				plain = cleanText(reHTMLTag.ReplaceAllString(s, " "))
			}
			if len(spans) > 0 {
				c.add(docjson.Block{Type: docjson.BlockFigure, Text: plain, Markdown: md, Spans: spans})
			}
		case "table_body":
			s, err := docvortexString(k.Content)
			if err != nil {
				return fmt.Errorf("mineru: table body: %w", err)
			}
			md, plain := htmlTableToMarkdown(s)
			if plain != "" {
				c.add(docjson.Block{Type: docjson.BlockTable, Text: plain, Markdown: md, Spans: spans})
			}
		case "code_body":
			s, err := docvortexString(k.Content)
			if err != nil {
				return fmt.Errorf("mineru: code body: %w", err)
			}
			if code := strings.Trim(s, "\r\n"); strings.TrimSpace(code) != "" {
				c.add(docjson.Block{Type: docjson.BlockParagraph, Text: code, Markdown: fencedCode(code), Spans: spans})
			}
		case "algorithm_body":
			spansIn, err := docvortexSpans(k.Content)
			if err != nil {
				return err
			}
			if code := strings.Trim(docvortexRaw(spansIn), "\r\n"); strings.TrimSpace(code) != "" {
				c.add(docjson.Block{Type: docjson.BlockParagraph, Text: code, Markdown: fencedCode(code), Spans: spans})
			}
		}
	}
	return nil
}

func docvortexSpans(raw json.RawMessage) ([]docvortexSpan, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	var spans []docvortexSpan
	if err := json.Unmarshal(trimmed, &spans); err != nil {
		return nil, fmt.Errorf("mineru: inline content: %w", err)
	}
	return spans, nil
}

// docvortexRaw concatenates the spans' visible text without touching
// whitespace, which code needs. Equations and links reduce to their content.
func docvortexRaw(spans []docvortexSpan) string {
	var sb strings.Builder
	for _, sp := range spans {
		var s string
		if json.Unmarshal(sp.Content, &s) == nil {
			sb.WriteString(s)
			continue
		}
		// hyperlink: nested spans
		if nested, err := docvortexSpans(sp.Content); err == nil {
			sb.WriteString(docvortexRaw(nested))
		}
	}
	return sb.String()
}

// docvortexText is the whitespace-normalized text of an InlineSpan list.
func docvortexText(raw json.RawMessage) (string, error) {
	spans, err := docvortexSpans(raw)
	if err != nil {
		return "", err
	}
	return cleanText(docvortexRaw(spans)), nil
}

// docvortexString reads a string-valued content field (equation, table, chart
// and code bodies); a missing or null field is the empty string.
func docvortexString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", err
	}
	return s, nil
}

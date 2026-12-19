package docjson

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// Block type constants defined by spec.md §8.4.
const (
	BlockTitle     = "title"
	BlockHeading   = "heading"
	BlockParagraph = "paragraph"
	BlockList      = "list"
	BlockTable     = "table"
	BlockFigure    = "figure"
	BlockCaption   = "caption"
	BlockEquation  = "equation"
	BlockFootnote  = "footnote"
	BlockReference = "reference"
)

// Document is the unified parsed-document representation produced by every
// parser adapter and consumed by indexing and extraction (spec.md §8.4).
type Document struct {
	Parser           string  `json:"parser"`
	ParserVersion    string  `json:"parser_version"`
	ConfigHash       string  `json:"config_hash"`
	AttachmentSHA256 string  `json:"attachment_sha256"`
	HasGarbledPages  bool    `json:"has_garbled_pages,omitempty"`
	Pages            []Page  `json:"pages"`
	Blocks           []Block `json:"blocks"`
}

// Page describes one physical page after applying PDF CropBox and rotation.
type Page struct {
	Index   int     `json:"index"`
	Label   string  `json:"label,omitempty"`
	Width   float64 `json:"width"`
	Height  float64 `json:"height"`
	Garbled bool    `json:"garbled,omitempty"`
}

// Block is one structural element of a parsed document.
type Block struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Level       int      `json:"level,omitempty"`
	SectionPath []string `json:"section_path,omitempty"`
	Text        string   `json:"text"`
	Markdown    string   `json:"markdown,omitempty"`
	Spans       []Span   `json:"spans,omitempty"`
}

// Span links a block to a 0-based page index and optional bounding box in
// §5.6 page coordinates (CropBox top-left origin, post-rotation, PDF points).
type Span struct {
	Page int         `json:"page"`
	Rect *model.Rect `json:"rect,omitempty"`
}

// PageSpan creates a Span referencing page without bounding coordinates.
func PageSpan(page int) Span {
	return Span{Page: page}
}

// RectSpan creates a Span referencing page with normalized bounding coordinates.
func RectSpan(page int, rect model.Rect) Span {
	r := NormalizeRect(rect)
	return Span{Page: page, Rect: &r}
}

// ValidBlockType reports whether t is one of the allowed DocJSON block types.
func ValidBlockType(t string) bool {
	switch t {
	case BlockTitle,
		BlockHeading,
		BlockParagraph,
		BlockList,
		BlockTable,
		BlockFigure,
		BlockCaption,
		BlockEquation,
		BlockFootnote,
		BlockReference:
		return true
	default:
		return false
	}
}

// Validate checks structural, type, page-reference, and coordinate invariants.
func (d *Document) Validate() error {
	if d == nil {
		return errors.New("docjson: document is nil")
	}
	if strings.TrimSpace(d.Parser) == "" {
		return errors.New("docjson: parser is required")
	}
	if strings.TrimSpace(d.AttachmentSHA256) == "" {
		return errors.New("docjson: attachment_sha256 is required")
	}

	pageSet := make(map[int]struct{}, len(d.Pages))
	for i, p := range d.Pages {
		if p.Index < 0 {
			return fmt.Errorf("docjson: page[%d] has negative index %d", i, p.Index)
		}
		if _, exists := pageSet[p.Index]; exists {
			return fmt.Errorf("docjson: duplicate page index %d", p.Index)
		}
		if !isFiniteNonNeg(p.Width) || !isFiniteNonNeg(p.Height) {
			return fmt.Errorf("docjson: page %d has invalid dimensions (%v, %v)", p.Index, p.Width, p.Height)
		}
		pageSet[p.Index] = struct{}{}
	}

	blockIDs := make(map[string]struct{}, len(d.Blocks))
	for i, b := range d.Blocks {
		if strings.TrimSpace(b.ID) == "" {
			return fmt.Errorf("docjson: block[%d] id is required", i)
		}
		if _, exists := blockIDs[b.ID]; exists {
			return fmt.Errorf("docjson: duplicate block id %q", b.ID)
		}
		blockIDs[b.ID] = struct{}{}

		if !ValidBlockType(b.Type) {
			return fmt.Errorf("docjson: block %q has invalid type %q", b.ID, b.Type)
		}
		if b.Level < 0 {
			return fmt.Errorf("docjson: block %q has negative heading level %d", b.ID, b.Level)
		}
		if b.Level > 0 && b.Type != BlockHeading {
			return fmt.Errorf("docjson: block %q of type %q must not set heading level %d", b.ID, b.Type, b.Level)
		}

		for j, s := range b.Spans {
			if s.Page < 0 {
				return fmt.Errorf("docjson: block %q span[%d] has negative page %d", b.ID, j, s.Page)
			}
			if len(pageSet) > 0 {
				if _, ok := pageSet[s.Page]; !ok {
					return fmt.Errorf("docjson: block %q span[%d] references unknown page %d", b.ID, j, s.Page)
				}
			}
			if s.Rect != nil {
				if err := ValidateRect(*s.Rect); err != nil {
					return fmt.Errorf("docjson: block %q span[%d]: %w", b.ID, j, err)
				}
			}
		}
	}

	return nil
}

// ValidateRect verifies that r has finite coordinates with x1 <= x2 and y1 <= y2.
func ValidateRect(r model.Rect) error {
	for i, v := range r {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("rect[%d] is not finite (%v)", i, v)
		}
	}
	if r[0] > r[2] || r[1] > r[3] {
		return fmt.Errorf("rect %v has inverted bounds", r)
	}
	return nil
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// Encode validates and serializes doc to pretty-printed JSON.
func Encode(doc *Document) ([]byte, error) {
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("docjson: marshal document: %w", err)
	}
	return append(data, '\n'), nil
}

// Decode parses JSON bytes into a Document and validates it.
func Decode(data []byte) (*Document, error) {
	var doc Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("docjson: unmarshal document: %w", err)
	}
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	return &doc, nil
}

// ReadFile reads and validates a DocJSON file from disk.
func ReadFile(path string) (*Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("docjson: read %q: %w", path, err)
	}
	return Decode(data)
}

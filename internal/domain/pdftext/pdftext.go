// Package pdftext extracts text from PDF files in pure Go, for identification
// and as the fallback full-text source (spec.md §4, V2).
package pdftext

import "context"

// Rect represents a bounding box in PDF page points (origin at bottom-left,
// Y increasing upward).
type Rect struct {
	Left   float64
	Bottom float64
	Right  float64
	Top    float64
}

// Line represents a single visual line (or text span) on a PDF page, along
// with its font size and bounding box for title guessing.
type Line struct {
	Text     string
	FontSize float64 // Effective font size in points.
	FontName string  // Font family/postscript name, when available.
	Rect     Rect    // Bounding box in PDF points.
}

// Word represents a single visual word aggregated from characters inside the
// PDFium worker process.
type Word struct {
	Text     string  `json:"text"`
	Rect     Rect    `json:"rect"`               // Bounding box in PDF points (bottom-left origin).
	FontSize float64 `json:"fontSize"`           // Effective rendered font size in points.
	FontName string  `json:"fontName,omitempty"` // Font family/postscript name.
	Bold     bool    `json:"bold,omitempty"`
	Italic   bool    `json:"italic,omitempty"`
	MCID     *int    `json:"mcid,omitempty"` // Marked Content ID when page has StructTree.
}

// Rule represents a horizontal or vertical graphic rule (e.g., LaTeX booktabs
// rule) on a PDF page in PDF bottom-left coordinates.
type Rule struct {
	Rect       Rect `json:"rect"`
	Horizontal bool `json:"horizontal,omitempty"`
}

// StructNode represents a node in a tagged PDF page's structure tree.
type StructNode struct {
	Type       string       `json:"type"`
	ActualText string       `json:"actualText,omitempty"`
	AltText    string       `json:"altText,omitempty"`
	MCIDs      []int        `json:"mcids,omitempty"`
	Children   []StructNode `json:"children,omitempty"`
}

// Bookmark represents a node in a PDF document's embedded outline tree.
type Bookmark struct {
	Title    string     `json:"title"`
	Page     int        `json:"page"` // 1-based target page number; 0 if unresolved.
	Level    int        `json:"level"`
	Children []Bookmark `json:"children,omitempty"`
}

// Page holds extracted text and layout primitives for a single 1-based PDF page.
type Page struct {
	Number     int          `json:"number"`               // 1-based page number.
	Label      string       `json:"label,omitempty"`      // Printed page label (e.g., "iv", "5").
	Width      float64      `json:"width"`                // Page width in points (0 if unknown).
	Height     float64      `json:"height"`               // Page height in points (0 if unknown).
	Text       string       `json:"text"`                 // Extracted plain text of the page.
	Lines      []Line       `json:"lines,omitempty"`      // Ordered text lines with font size and position.
	Words      []Word       `json:"words,omitempty"`      // Worker-aggregated visual words (populated by ExtractLayout).
	Rules      []Rule       `json:"rules,omitempty"`      // Horizontal/vertical vector rules for table detection.
	Figures    []Rect       `json:"figures,omitempty"`    // Image/graphic figure bounding boxes.
	StructTree []StructNode `json:"structTree,omitempty"` // Tagged PDF structure tree when present.
	Garbled    bool         `json:"garbled,omitempty"`    // True when Unicode map errors indicate garbled glyph mapping.
}

// XMPMetadata holds selected bibliographic fields from the PDF Catalog's
// /Metadata XMP stream (never from embedded image/figure XMP packets).
type XMPMetadata struct {
	Title       string   `json:"title,omitempty"`
	Authors     []string `json:"authors,omitempty"`
	DOI         string   `json:"doi,omitempty"`
	ArXivID     string   `json:"arxivId,omitempty"`
	Description string   `json:"description,omitempty"`
	Subjects    []string `json:"subjects,omitempty"`
	Identifiers []string `json:"identifiers,omitempty"`
	Date        string   `json:"date,omitempty"`
}

// DocumentMetadata holds document info dictionary strings and optional Catalog
// XMP metadata from a PDF.
type DocumentMetadata struct {
	Title    string       `json:"title,omitempty"`
	Subject  string       `json:"subject,omitempty"`
	Keywords string       `json:"keywords,omitempty"`
	Author   string       `json:"author,omitempty"`
	Creator  string       `json:"creator,omitempty"`
	XMP      *XMPMetadata `json:"xmp,omitempty"`
}

// Extractor extracts text and page counts from PDF files.
type Extractor interface {
	// ExtractPages extracts up to maxPages pages starting from page 1.
	// If maxPages <= 0, all pages in the document are extracted.
	ExtractPages(ctx context.Context, path string, maxPages int) ([]Page, error)

	// PageCount returns the total number of pages in the PDF at path.
	PageCount(ctx context.Context, path string) (int, error)
}

// MetadataExtractor is an optional interface implemented by extractors that
// can read PDF document info dictionary metadata.
type MetadataExtractor interface {
	ExtractMetadata(ctx context.Context, path string) (DocumentMetadata, error)
}

// InspectResult holds page count, metadata, and extracted pages retrieved from
// a single open document handle.
type InspectResult struct {
	PageCount int
	Metadata  DocumentMetadata
	Pages     []Page
}

// Inspector extracts page count, metadata, and up to maxPages pages while
// reusing one opened document handle.
type Inspector interface {
	Inspect(ctx context.Context, path string, maxPages int) (InspectResult, error)
}

// LayoutResult holds full document layout information extracted from a single
// open PDF document handle, including embedded bookmarks, page labels,
// worker-aggregated words, vector rules, figure boxes, and tagged structure trees.
type LayoutResult struct {
	PageCount int              `json:"pageCount"`
	Metadata  DocumentMetadata `json:"metadata"`
	Bookmarks []Bookmark       `json:"bookmarks,omitempty"`
	Pages     []Page           `json:"pages,omitempty"`
}

// LayoutExtractor extracts rich layout data for structured PDF parsing while
// reusing one opened document handle.
type LayoutExtractor interface {
	ExtractLayout(ctx context.Context, path string, maxPages int) (LayoutResult, error)
}

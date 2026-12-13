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

// Page holds extracted text and layout lines for a single 1-based PDF page.
type Page struct {
	Number int     // 1-based page number.
	Width  float64 // Page width in points (0 if unknown).
	Height float64 // Page height in points (0 if unknown).
	Text   string  // Extracted plain text of the page.
	Lines  []Line  // Ordered text lines with font size and position.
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

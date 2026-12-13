package importer

import "github.com/signalridge/armari/internal/domain/model"

// ZoteroImportOptions configures Zotero 7 SQLite and Zotero/Paperlib CSV parsing.
type ZoteroImportOptions struct {
	// DataDir is the Zotero data directory containing zotero.sqlite and storage/.
	// When empty during SQLite import, defaults to the directory containing sqlitePath.
	DataDir string
	// LinkedAttachmentBaseDir optionally resolves Zotero "attachments:<relpath>"
	// linked file paths.
	LinkedAttachmentBaseDir string
	// LibraryID optionally restricts SQLite import to a single Zotero libraryID.
	// When 0, user libraries (libraries.type = 'user') are imported by default.
	LibraryID int64
	// IncludeGroupLibraries includes group libraries when LibraryID == 0.
	IncludeGroupLibraries bool
	// Private marks imported papers as private.
	Private bool
	// SkipPDFCoordinateConversion disables opening local PDFs to read CropBox/Rotate
	// when converting Zotero 7 itemAnnotations coordinates into §5.6 page coordinates.
	SkipPDFCoordinateConversion bool
	// AllowAttachmentPath optionally validates and resolves each candidate local
	// attachment path before any file read, PDF coordinate conversion, or copy.
	// When non-nil and returning ok=false, the attachment is treated as unavailable.
	AllowAttachmentPath func(path string) (string, bool)
}

// ZoteroImportResult holds the complete normalized output of a Zotero 7 SQLite
// or Zotero/Paperlib CSV import.
type ZoteroImportResult struct {
	Source          string             // "zotero-sqlite", "zotero-csv", or "paperlib-csv"
	Collections     []ZoteroCollection // Topologically ordered (parents before children)
	Tags            []ZoteroTag        // Deduplicated tags with optional Zotero hex colors
	Items           []ZoteroItem       // Top-level bibliographic items
	StandaloneNotes []ZoteroNote       // Top-level notes without a parent bibliographic item
	Warnings        []string           // Non-fatal warnings encountered during import
}

// ZoteroCollection represents a folder in the Zotero collection hierarchy.
type ZoteroCollection struct {
	ZoteroID  int64
	Key       string
	ParentKey string // Empty for root collections
	Name      string
	Path      string // Slash-delimited hierarchy path (e.g. "NLP/Transformers")
}

// ZoteroTag represents a Zotero manual or automatic tag with optional color.
type ZoteroTag struct {
	Name   string
	Color  string // Hex "#RRGGBB" if assigned in Zotero, else empty
	Source string // "user" or "auto"
}

// ZoteroItem represents one bibliographic entry imported from Zotero or Paperlib,
// together with its collection memberships, tags, notes, attachments, and PDF annotations.
type ZoteroItem struct {
	ZoteroID       int64
	ZoteroKey      string
	ZoteroType     string
	Paper          model.Paper
	PreferredKey   string
	Complete       bool
	CollectionKeys []string
	Tags           []ZoteroTag
	Notes          []ZoteroNote
	Attachments    []ZoteroAttachment
}

// ZoteroNote represents a rich-text Zotero note sanitized and converted to Markdown.
type ZoteroNote struct {
	ZoteroID  int64
	ZoteroKey string
	Title     string
	BodyMD    string
	RawHTML   string
	CreatedAt int64
	UpdatedAt int64
}

// ZoteroAttachment represents a child attachment (stored PDF, linked file, or URL)
// and any Zotero 7 native PDF annotations belonging to it.
type ZoteroAttachment struct {
	ZoteroID     int64
	ZoteroKey    string
	Title        string
	LinkMode     string // "managed", "linked", or "url"
	ZoteroMode   int    // Original Zotero linkMode integer (0..4)
	ContentType  string
	RawPath      string
	ResolvedPath string
	Exists       bool
	IsPDF        bool
	Annotations  []ZoteroAnnotation
}

// ZoteroAnnotation represents a Zotero 7 native PDF annotation from itemAnnotations.
type ZoteroAnnotation struct {
	ZoteroID       int64
	ZoteroKey      string
	Annotation     model.Annotation
	Author         string
	RawColor       string // Original hex color string from Zotero (e.g. "#ffd400")
	RawType        string // Original Zotero annotation kind (highlight, underline, note, image, ink, text)
	CoordsInPage56 bool   // True if rects were converted via PDF CropBox+Rotate into §5.6 coordinates
}

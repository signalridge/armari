package parse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"

	"github.com/ledongthuc/pdf"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

// DetailedParser is an optional interface implemented by adapters that also
// produce front-matter metadata, extracted references, and inspected stats
// alongside the standard parse.Result (for papers and refs tables).
type DetailedParser interface {
	Parser
	ParseDetailed(ctx context.Context, pdfPath string) (*ParseOutput, error)
}

// Creator represents a person or organization extracted from document front matter.
type Creator struct {
	Family  string `json:"family,omitempty"`
	Given   string `json:"given,omitempty"`
	Literal string `json:"literal,omitempty"`
	ORCID   string `json:"orcid,omitempty"`
	Role    string `json:"role,omitempty"`
}

// FrontMetadata holds bibliographic metadata extracted from a paper's header
// (primarily by GROBID TEI header parsing).
type FrontMetadata struct {
	Title     string    `json:"title,omitempty"`
	Abstract  string    `json:"abstract,omitempty"`
	Authors   []Creator `json:"authors,omitempty"`
	Year      *int      `json:"year,omitempty"`
	Date      string    `json:"date,omitempty"`
	Venue     string    `json:"venue,omitempty"`
	Publisher string    `json:"publisher,omitempty"`
	Volume    string    `json:"volume,omitempty"`
	Issue     string    `json:"issue,omitempty"`
	Pages     string    `json:"pages,omitempty"`
	DOI       string    `json:"doi,omitempty"`
	Keywords  []string  `json:"keywords,omitempty"`
}

// RefEntry holds a parsed bibliographic reference matching the refs table (spec.md §5.3).
type RefEntry struct {
	Ordinal int    `json:"ordinal"`
	Raw     string `json:"raw"`
	Title   string `json:"title,omitempty"`
	Authors string `json:"authors,omitempty"`
	Year    *int   `json:"year,omitempty"`
	DOI     string `json:"doi,omitempty"`
}

// ParseOutput bundles the standard parse.Result with front-matter metadata,
// extracted references, and InspectDoc stats.
type ParseOutput struct {
	Result     *Result        `json:"result"`
	Metadata   *FrontMetadata `json:"metadata,omitempty"`
	References []RefEntry     `json:"references,omitempty"`
	Stats      Stats          `json:"stats"`
	// RefsRawOnly marks References as raw citation strings without parsed
	// title or authors (layout engines without a citation parser, such as
	// PaddleOCR). The pipeline then does not let them replace structured
	// references that GROBID already stored for the paper.
	RefsRawOnly bool `json:"refs_raw_only,omitempty"`
}

// PDFRect represents a rectangle [llx, lly, urx, ury] in unrotated PDF user space.
type PDFRect struct {
	X1 float64
	Y1 float64
	X2 float64
	Y2 float64
}

// PageBox holds the PDF page dictionary geometry needed to convert coordinates
// into spec.md §5.6 page coordinates via docjson.
type PageBox struct {
	Index         int
	MediaBox      PDFRect
	CropBox       PDFRect
	Rotate        int     // 0, 90, 180, or 270 clockwise
	RotatedWidth  float64 // Display width in PDF points after CropBox + Rotate
	RotatedHeight float64 // Display height in PDF points after CropBox + Rotate
}

// CropBoxArray returns CropBox as [x0, y0, x1, y1] for docjson coordinate helpers.
func (pb PageBox) CropBoxArray() [4]float64 {
	return [4]float64{pb.CropBox.X1, pb.CropBox.Y1, pb.CropBox.X2, pb.CropBox.Y2}
}

// Normalize builds consistent MediaBox, CropBox, Rotate, and rotated display dimensions.
func (pb PageBox) Normalize() PageBox {
	pb.MediaBox = normalizePDFRect(pb.MediaBox)
	if pb.CropBox == (PDFRect{}) {
		pb.CropBox = pb.MediaBox
	} else {
		pb.CropBox = normalizePDFRect(pb.CropBox)
		if pb.MediaBox.Width() > 0 && pb.MediaBox.Height() > 0 {
			pb.CropBox = intersectPDFRect(pb.CropBox, pb.MediaBox)
		}
	}
	if rot, err := docjson.NormalizeRotation(pb.Rotate); err == nil {
		pb.Rotate = rot
	} else {
		pb.Rotate = 0
	}
	if w, h, err := docjson.RotatedPageSize(pb.CropBoxArray(), pb.Rotate); err == nil {
		pb.RotatedWidth = w
		pb.RotatedHeight = h
	}
	return pb
}

// Width returns the horizontal extent of the PDFRect.
func (r PDFRect) Width() float64 { return math.Abs(r.X2 - r.X1) }

// Height returns the vertical extent of the PDFRect.
func (r PDFRect) Height() float64 { return math.Abs(r.Y2 - r.Y1) }

func normalizePDFRect(r PDFRect) PDFRect {
	if r.X1 > r.X2 {
		r.X1, r.X2 = r.X2, r.X1
	}
	if r.Y1 > r.Y2 {
		r.Y1, r.Y2 = r.Y2, r.Y1
	}
	return r
}

func intersectPDFRect(a, b PDFRect) PDFRect {
	res := PDFRect{
		X1: math.Max(a.X1, b.X1),
		Y1: math.Max(a.Y1, b.Y1),
		X2: math.Min(a.X2, b.X2),
		Y2: math.Min(a.Y2, b.Y2),
	}
	if res.X2 < res.X1 || res.Y2 < res.Y1 {
		return a
	}
	return res
}

// NormalizedTopLeftToPageRect scales a [0..1000] top-left normalized box
// (used by MinerU content_list.json) into PDF points in spec.md §5.6 coordinates.
func NormalizedTopLeftToPageRect(pageWidth, pageHeight, x0, y0, x1, y1 float64) model.Rect {
	return docjson.NormalizeRect(model.Rect{
		x0 / 1000.0 * pageWidth,
		y0 / 1000.0 * pageHeight,
		x1 / 1000.0 * pageWidth,
		y1 / 1000.0 * pageHeight,
	})
}

// ReadPDFPageBoxes reads MediaBox, CropBox, and Rotate for all pages of pdfPath
// using the pure-Go PDF parser (CGO_ENABLED=0).
func ReadPDFPageBoxes(pdfPath string) (boxes []PageBox, err error) {
	defer func() {
		if r := recover(); r != nil {
			boxes = nil
			err = fmt.Errorf("read pdf page boxes %q: panic: %v", pdfPath, r)
		}
	}()

	f, r, err := pdf.Open(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("open pdf %q: %w", pdfPath, err)
	}
	defer f.Close()

	n := r.NumPage()
	boxes = make([]PageBox, 0, n)
	for i := 1; i <= n; i++ {
		p := r.Page(i)
		pb := PageBox{Index: i - 1}
		if !p.V.IsNull() {
			if mb, ok := readPDFBox(p.V, "MediaBox"); ok {
				pb.MediaBox = mb
			}
			if cb, ok := readPDFBox(p.V, "CropBox"); ok {
				pb.CropBox = cb
			} else {
				pb.CropBox = pb.MediaBox
			}
			if rotVal := findInheritedPDFValue(p.V, "Rotate"); !rotVal.IsNull() {
				pb.Rotate = int(rotVal.Int64())
			}
		}
		boxes = append(boxes, pb.Normalize())
	}
	return boxes, nil
}

func readPDFBox(v pdf.Value, key string) (PDFRect, bool) {
	box := findInheritedPDFValue(v, key)
	if box.IsNull() || box.Kind() != pdf.Array || box.Len() != 4 {
		return PDFRect{}, false
	}
	return normalizePDFRect(PDFRect{
		X1: box.Index(0).Float64(),
		Y1: box.Index(1).Float64(),
		X2: box.Index(2).Float64(),
		Y2: box.Index(3).Float64(),
	}), true
}

func findInheritedPDFValue(v pdf.Value, key string) pdf.Value {
	for cur := v; !cur.IsNull(); cur = cur.Key("Parent") {
		if r := cur.Key(key); !r.IsNull() {
			return r
		}
	}
	return pdf.Value{}
}

func buildPagesFromBoxes(boxes []PageBox) []docjson.Page {
	if len(boxes) == 0 {
		return nil
	}
	pages := make([]docjson.Page, len(boxes))
	for i, b := range boxes {
		nb := b.Normalize()
		pages[i] = docjson.Page{
			Index:  nb.Index,
			Label:  strconv.Itoa(nb.Index + 1),
			Width:  nb.RotatedWidth,
			Height: nb.RotatedHeight,
		}
	}
	return pages
}

// HashConfig returns a short deterministic config hash for key-value options.
func HashConfig(kv map[string]string) string {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%s=%s\n", k, kv[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

package pdfannot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// Sentinel errors returned by PDF annotation operations.
var (
	ErrSameSourceAndDest = errors.New("pdfannot: export destination must not overwrite source PDF")
	ErrInvalidPDF        = errors.New("pdfannot: input file is not a valid PDF")
	ErrEngineClosed      = errors.New("pdfannot: pdfium annotation engine is closed")
)

// PageBox describes the normalized page geometry of a single PDF page.
type PageBox struct {
	PageIndex     int        // 0-based physical page index
	MediaBox      [4]float64 // [left, bottom, right, top] in unrotated PDF user space
	CropBox       [4]float64 // [left, bottom, right, top] in unrotated PDF user space
	Rotate        int        // Clockwise page rotation in degrees: 0, 90, 180, or 270
	RotatedWidth  float64    // Display width in PDF points after CropBox + Rotate
	RotatedHeight float64    // Display height in PDF points after CropBox + Rotate
	PageLabel     string     // Logical PDF page label if present
}

// ImportedAnnotation wraps a normalized model.Annotation extracted from a PDF
// along with source metadata and a deterministic deduplication fingerprint.
type ImportedAnnotation struct {
	Annotation  model.Annotation
	Subtype     string // Original PDF annotation subtype (Highlight, Underline, Squiggly, Text, FreeText, Square)
	Author      string // PDF /T author/title field if present
	PDFName     string // PDF /NM unique annotation identifier if present
	RawColorHex string // Source RGB hex "#RRGGBB" if present in the PDF
	Fingerprint string // Deterministic SHA-256 hex digest for idempotent import deduplication
}

// ImportOptions configures PDF annotation extraction.
type ImportOptions struct {
	// AttachmentID is stamped onto each returned model.Annotation.AttachmentID.
	AttachmentID string
	// SkipTextExtraction disables FPDFText_GetBoundedText extraction of underlying
	// page text for highlight/underline annotations when set to true.
	SkipTextExtraction bool
}

// ExportOptions configures writing annotations into an exported PDF copy.
type ExportOptions struct {
	// Author sets the PDF /T (title/author) dictionary entry on created annotations.
	// Defaults to "armari" when empty.
	Author string
}

// BuildSortIndex computes armari's canonical lexical sort_index (`page.y.x`)
// matching spec.md §5.2 and library.BuildAnnotationSortIndex.
func BuildSortIndex(pageIndex int, rects []model.Rect) string {
	if pageIndex < 0 {
		pageIndex = 0
	}
	var x, y int
	if len(rects) > 0 {
		x = int(math.Max(0, math.Round(rects[0][0]*10)))
		y = int(math.Max(0, math.Round(rects[0][1]*10)))
	}
	return fmt.Sprintf("%05d.%06d.%06d", pageIndex, y, x)
}

// AnnotationFingerprint returns a deterministic SHA-256 hex digest for an
// annotation based on its page index, type, normalized comment, and rects
// quantized to 0.5 pt (including normalized text only when no rects exist,
// because PDF markup dictionaries do not persist selected text and bounded-text
// extraction can differ from DOM selection).
func AnnotationFingerprint(a model.Annotation) string {
	var b strings.Builder
	txt := ""
	if len(a.Rects) == 0 {
		txt = normalizeFingerprintText(a.Text)
	}
	fmt.Fprintf(&b, "p=%d|t=%s|c=%s|txt=%s|r=",
		a.PageIndex,
		strings.ToLower(strings.TrimSpace(a.Type)),
		normalizeFingerprintText(a.Comment),
		txt,
	)
	for i, r := range a.Rects {
		if i > 0 {
			b.WriteByte(';')
		}
		fmt.Fprintf(&b, "%d,%d,%d,%d",
			quantizeHalfPt(r[0]),
			quantizeHalfPt(r[1]),
			quantizeHalfPt(r[2]),
			quantizeHalfPt(r[3]),
		)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// DeduplicateImported filters incoming PDF annotations against existing library
// annotations and against duplicates within incoming itself using both
// AnnotationFingerprint and PDF /NM -> model.Annotation.ID matching.
func DeduplicateImported(existing []model.Annotation, incoming []ImportedAnnotation) []ImportedAnnotation {
	seenFP := make(map[string]struct{}, len(existing)+len(incoming))
	seenIDs := make(map[string]struct{}, len(existing)+len(incoming))
	for _, e := range existing {
		seenFP[AnnotationFingerprint(e)] = struct{}{}
		if id := strings.TrimSpace(e.ID); id != "" {
			seenIDs[id] = struct{}{}
		}
	}
	out := make([]ImportedAnnotation, 0, len(incoming))
	for _, inc := range incoming {
		if name := strings.TrimSpace(inc.PDFName); name != "" {
			if _, dup := seenIDs[name]; dup {
				continue
			}
		}
		fp := inc.Fingerprint
		if fp == "" {
			fp = AnnotationFingerprint(inc.Annotation)
			inc.Fingerprint = fp
		}
		if _, dup := seenFP[fp]; dup {
			continue
		}
		seenFP[fp] = struct{}{}
		if name := strings.TrimSpace(inc.PDFName); name != "" {
			seenIDs[name] = struct{}{}
		}
		out = append(out, inc)
	}
	return out
}

func quantizeHalfPt(v float64) int64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return int64(math.Round(v * 2))
}

func normalizeFingerprintText(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

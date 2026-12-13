// Package pdfannot provides pure-Go (CGO_ENABLED=0) PDF annotation import,
// export-to-copy, and page-geometry inspection built on the embedded PDFium
// WebAssembly module (spec.md §5.6 and §7 P1).
//
// Imported annotations are converted from PDF user-space coordinates into
// armari's §5.6 coordinate system (CropBox top-left origin, after clockwise
// page rotation, x right, y down, in PDF points). Export always writes to a
// new PDF copy and never modifies the source PDF file.
package pdfannot

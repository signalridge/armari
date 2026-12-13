package model

// Rect is [x1, y1, x2, y2] in page coordinates: CropBox top-left origin,
// after rotation, x right, y down, PDF points (spec.md §5.6).
type Rect [4]float64

// Locator points at a place in a PDF (spec.md §5.6).
type Locator struct {
	AttachmentID string `json:"attachment_id"`
	SHA256       string `json:"sha256"`
	PageIndex    int    `json:"page_index"`
	PageLabel    string `json:"page_label,omitempty"`
	Rects        []Rect `json:"rects,omitempty"`
	Quote        string `json:"quote,omitempty"`
}

package docjson

import (
	"fmt"
	"math"

	"github.com/signalridge/armari/internal/domain/model"
)

// NormalizeRect returns r with x1 <= x2 and y1 <= y2.
func NormalizeRect(r model.Rect) model.Rect {
	if r[0] > r[2] {
		r[0], r[2] = r[2], r[0]
	}
	if r[1] > r[3] {
		r[1], r[3] = r[3], r[1]
	}
	return r
}

// RotatedPageSize returns the page width and height after applying cropBox
// [x0, y0, x1, y1] and clockwise rotation rotateDeg (0, 90, 180, 270).
func RotatedPageSize(cropBox [4]float64, rotateDeg int) (width, height float64, err error) {
	_, _, cw, ch, err := ValidateCropBox(cropBox)
	if err != nil {
		return 0, 0, err
	}
	rot, err := NormalizeRotation(rotateDeg)
	if err != nil {
		return 0, 0, err
	}
	if rot == 90 || rot == 270 {
		return ch, cw, nil
	}
	return cw, ch, nil
}

// FromPDFPoint converts an unrotated PDF user-space point (origin at bottom-left,
// y increasing upward) into §5.6 page coordinates (CropBox top-left origin,
// after clockwise rotation rotateDeg, x right, y down).
func FromPDFPoint(x, y float64, cropBox [4]float64, rotateDeg int) (float64, float64, error) {
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
		return 0, 0, fmt.Errorf("docjson: point (%v, %v) is not finite", x, y)
	}
	x0, y0, cw, ch, err := ValidateCropBox(cropBox)
	if err != nil {
		return 0, 0, err
	}
	rot, err := NormalizeRotation(rotateDeg)
	if err != nil {
		return 0, 0, err
	}

	lx := x - x0
	ly := y - y0

	switch rot {
	case 0:
		return lx, ch - ly, nil
	case 90:
		return ly, lx, nil
	case 180:
		return cw - lx, ly, nil
	case 270:
		return ch - ly, cw - lx, nil
	default:
		return 0, 0, fmt.Errorf("docjson: unsupported rotation %d", rotateDeg)
	}
}

// FromPDFRect converts an unrotated PDF user-space rectangle [left, bottom, right, top]
// into §5.6 page coordinates [x1, y1, x2, y2].
func FromPDFRect(rect [4]float64, cropBox [4]float64, rotateDeg int) (model.Rect, error) {
	x1, y1, err := FromPDFPoint(rect[0], rect[1], cropBox, rotateDeg)
	if err != nil {
		return model.Rect{}, err
	}
	x2, y2, err := FromPDFPoint(rect[2], rect[3], cropBox, rotateDeg)
	if err != nil {
		return model.Rect{}, err
	}
	return NormalizeRect(model.Rect{x1, y1, x2, y2}), nil
}

// FromBottomLeftRect converts a rectangle [left, bottom, right, top] that is
// already in rotated CropBox-relative bottom-left coordinates (such as PDFium's
// display coordinates) into §5.6 top-left coordinates.
func FromBottomLeftRect(left, bottom, right, top, pageHeight float64) model.Rect {
	return NormalizeRect(model.Rect{
		left,
		pageHeight - top,
		right,
		pageHeight - bottom,
	})
}

// FromTopLeftWH converts a top-left origin [x, y, width, height] rectangle
// (such as GROBID coordinates) into §5.6 [x1, y1, x2, y2].
func FromTopLeftWH(x, y, w, h float64) model.Rect {
	return NormalizeRect(model.Rect{x, y, x + w, y + h})
}

// ValidateCropBox checks that cropBox [x0, y0, x1, y1] contains finite
// coordinates with positive width and height, returning origin (x0, y0) and
// dimensions (w, h).
func ValidateCropBox(cropBox [4]float64) (x0, y0, w, h float64, err error) {
	for i, v := range cropBox {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, 0, 0, 0, fmt.Errorf("docjson: cropBox[%d] is not finite (%v)", i, v)
		}
	}
	w = cropBox[2] - cropBox[0]
	h = cropBox[3] - cropBox[1]
	if w <= 0 || h <= 0 {
		return 0, 0, 0, 0, fmt.Errorf("docjson: cropBox %v must have positive width and height", cropBox)
	}
	return cropBox[0], cropBox[1], w, h, nil
}

// NormalizeRotation normalizes a PDF clockwise page rotation angle into
// {0, 90, 180, 270}, returning an error when rotateDeg is not a multiple of 90.
func NormalizeRotation(rotateDeg int) (int, error) {
	rot := ((rotateDeg % 360) + 360) % 360
	switch rot {
	case 0, 90, 180, 270:
		return rot, nil
	default:
		return 0, fmt.Errorf("docjson: rotation %d must be a multiple of 90", rotateDeg)
	}
}

package pdfannot

import (
	"fmt"
	"math"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

// ToPDFPoint converts a §5.6 page-coordinate point (CropBox top-left origin,
// after clockwise rotation rotateDeg, x right, y down) back into unrotated
// PDF user-space coordinates (bottom-left origin, y up).
// It is the exact algebraic inverse of docjson.FromPDFPoint.
func ToPDFPoint(px, py float64, cropBox [4]float64, rotateDeg int) (float64, float64, error) {
	if math.IsNaN(px) || math.IsInf(px, 0) || math.IsNaN(py) || math.IsInf(py, 0) {
		return 0, 0, fmt.Errorf("pdfannot: point (%v, %v) is not finite", px, py)
	}
	x0, y0, cw, ch, err := docjson.ValidateCropBox(cropBox)
	if err != nil {
		return 0, 0, err
	}
	rot, err := docjson.NormalizeRotation(rotateDeg)
	if err != nil {
		return 0, 0, err
	}

	var lx, ly float64
	switch rot {
	case 0:
		lx = px
		ly = ch - py
	case 90:
		lx = py
		ly = px
	case 180:
		lx = cw - px
		ly = py
	case 270:
		lx = cw - py
		ly = ch - px
	default:
		return 0, 0, fmt.Errorf("pdfannot: unsupported rotation %d", rotateDeg)
	}
	return x0 + lx, y0 + ly, nil
}

// ToPDFRect converts a §5.6 page-coordinate rectangle [x1, y1, x2, y2] into
// an unrotated PDF user-space rectangle [left, bottom, right, top] with
// left <= right and bottom <= top.
func ToPDFRect(rect model.Rect, cropBox [4]float64, rotateDeg int) ([4]float64, error) {
	nr := docjson.NormalizeRect(rect)
	x1, y1, err := ToPDFPoint(nr[0], nr[1], cropBox, rotateDeg)
	if err != nil {
		return [4]float64{}, err
	}
	x2, y2, err := ToPDFPoint(nr[2], nr[3], cropBox, rotateDeg)
	if err != nil {
		return [4]float64{}, err
	}
	left := math.Min(x1, x2)
	right := math.Max(x1, x2)
	bottom := math.Min(y1, y2)
	top := math.Max(y1, y2)
	return [4]float64{left, bottom, right, top}, nil
}

// RectToQuadPoints converts a §5.6 rectangle [x1, y1, x2, y2] into PDF
// QuadPoints [x1,y1, x2,y2, x3,y3, x4,y4] in unrotated PDF user space using
// the standard visual order (top-left, top-right, bottom-left, bottom-right).
func RectToQuadPoints(rect model.Rect, cropBox [4]float64, rotateDeg int) ([8]float64, error) {
	nr := docjson.NormalizeRect(rect)
	tlx, tly, err := ToPDFPoint(nr[0], nr[1], cropBox, rotateDeg)
	if err != nil {
		return [8]float64{}, err
	}
	trx, try, err := ToPDFPoint(nr[2], nr[1], cropBox, rotateDeg)
	if err != nil {
		return [8]float64{}, err
	}
	blx, bly, err := ToPDFPoint(nr[0], nr[3], cropBox, rotateDeg)
	if err != nil {
		return [8]float64{}, err
	}
	brx, bry, err := ToPDFPoint(nr[2], nr[3], cropBox, rotateDeg)
	if err != nil {
		return [8]float64{}, err
	}
	return [8]float64{tlx, tly, trx, try, blx, bly, brx, bry}, nil
}

// QuadPointsToRect converts one PDF QuadPoints tuple (8 user-space floats:
// four (x, y) corners in any winding order) into a normalized §5.6 rectangle
// [x1, y1, x2, y2].
func QuadPointsToRect(quad [8]float64, cropBox [4]float64, rotateDeg int) (model.Rect, error) {
	minX := math.Inf(1)
	minY := math.Inf(1)
	maxX := math.Inf(-1)
	maxY := math.Inf(-1)
	for i := 0; i < 4; i++ {
		px, py, err := docjson.FromPDFPoint(quad[i*2], quad[i*2+1], cropBox, rotateDeg)
		if err != nil {
			return model.Rect{}, err
		}
		if px < minX {
			minX = px
		}
		if py < minY {
			minY = py
		}
		if px > maxX {
			maxX = px
		}
		if py > maxY {
			maxY = py
		}
	}
	return roundRect(model.Rect{minX, minY, maxX, maxY}), nil
}

// FromPDFRect converts an unrotated PDF user-space rectangle [left, bottom, right, top]
// into a rounded §5.6 rectangle [x1, y1, x2, y2].
func FromPDFRect(pdfRect [4]float64, cropBox [4]float64, rotateDeg int) (model.Rect, error) {
	r, err := docjson.FromPDFRect(pdfRect, cropBox, rotateDeg)
	if err != nil {
		return model.Rect{}, err
	}
	return roundRect(r), nil
}

func roundRect(r model.Rect) model.Rect {
	r = docjson.NormalizeRect(r)
	return model.Rect{
		round2(r[0]),
		round2(r[1]),
		round2(r[2]),
		round2(r[3]),
	}
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

package library

import (
	"errors"
	"math"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestValidateAnnotationRects(t *testing.T) {
	good := []model.Rect{{72, 100, 300, 112}, {72, 114, 180, 126}}
	if err := validateAnnotationRects(good); err != nil {
		t.Fatalf("valid rects rejected: %v", err)
	}
	if err := validateAnnotationRects(nil); err != nil {
		t.Fatalf("no rects must stay valid (note annotations): %v", err)
	}
	bad := map[string]model.Rect{
		"zero area":  {0, 0, 0, 0},
		"inverted x": {300, 100, 72, 112},
		"inverted y": {72, 112, 300, 100},
		"negative":   {-5, 10, 100, 20},
		"nan":        {math.NaN(), 0, 10, 10},
		"infinite":   {0, 0, math.Inf(1), 10},
	}
	for name, r := range bad {
		err := validateAnnotationRects([]model.Rect{r})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: validateAnnotationRects(%v) = %v, want ErrInvalidInput", name, r, err)
		}
	}
}

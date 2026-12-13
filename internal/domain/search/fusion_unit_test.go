package search

import (
	"math"
	"testing"
)

func TestFuseRRF(t *testing.T) {
	scores, order := fuseRRF([]int64{1, 2, 3}, []int64{2, 1}, nil)
	if want := 1.0/61 + 1.0/62; math.Abs(scores[1]-want) > 1e-12 {
		t.Fatalf("score(1) = %v, want %v", scores[1], want)
	}
	if len(order) != 3 || order[0] != 1 || order[2] != 3 {
		t.Fatalf("first-seen order = %v", order)
	}
}

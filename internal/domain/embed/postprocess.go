package embed

import (
	"errors"
	"fmt"
	"math"
)

// QuantizeScale is the uniform symmetric scale factor used to convert L2-normalized
// float32 vectors (components in [-1, 1]) into int8 values (in [-127, 127]).
//
// Because embeddings.vec stores only int8 bytes without a per-vector scale factor
// (spec.md §5.3, §9.3), every vector and query must share a fixed scale so raw
// int8 dot products remain proportional to cosine similarity:
//
//	dot(q_a, q_b) ≈ 127^2 * cos(a, b)
const QuantizeScale = 127.0

var (
	// ErrVectorDim indicates a provider returned fewer dimensions than expected,
	// or a non-truncatable vector had an unexpected length.
	ErrVectorDim = errors.New("embed: unexpected embedding vector dimension")
	// ErrInvalidFloat indicates NaN or Inf values in a raw embedding vector.
	ErrInvalidFloat = errors.New("embed: invalid float value in embedding")
)

// ProcessVector truncates raw to targetDim (when supportsTruncation is true) and
// applies L2 normalization (spec.md §9.4).
func ProcessVector(raw []float32, targetDim int, supportsTruncation bool) ([]float32, error) {
	if targetDim <= 0 {
		return nil, fmt.Errorf("%w: target dim %d must be positive", ErrVectorDim, targetDim)
	}
	if len(raw) < targetDim {
		return nil, fmt.Errorf("%w: got %d dims, need at least %d", ErrVectorDim, len(raw), targetDim)
	}
	if !supportsTruncation && len(raw) != targetDim {
		return nil, fmt.Errorf("%w: got %d dims, want %d (truncation disabled)", ErrVectorDim, len(raw), targetDim)
	}
	return NormalizeL2(raw[:targetDim])
}

// NormalizeL2 returns a unit-L2-norm copy of vec. A zero vector is returned as
// all zeros without NaN. NaN or Inf inputs return ErrInvalidFloat.
func NormalizeL2(vec []float32) ([]float32, error) {
	out := make([]float32, len(vec))
	var sumSq float64
	for _, x := range vec {
		fx := float64(x)
		if math.IsNaN(fx) || math.IsInf(fx, 0) {
			return nil, ErrInvalidFloat
		}
		sumSq += fx * fx
	}
	if math.IsInf(sumSq, 0) || math.IsNaN(sumSq) {
		return nil, ErrInvalidFloat
	}
	if sumSq == 0 {
		return out, nil
	}
	invNorm := 1.0 / math.Sqrt(sumSq)
	for i, x := range vec {
		out[i] = float32(float64(x) * invNorm)
	}
	return out, nil
}

// QuantizeInt8 converts an L2-normalized float32 vector into signed int8 values
// using uniform symmetric scaling by QuantizeScale (127.0), clamped to [-127, 127].
func QuantizeInt8(vec []float32) []int8 {
	out := make([]int8, len(vec))
	for i, x := range vec {
		scaled := math.Round(float64(x) * QuantizeScale)
		if scaled > QuantizeScale {
			scaled = QuantizeScale
		} else if scaled < -QuantizeScale {
			scaled = -QuantizeScale
		}
		out[i] = int8(scaled)
	}
	return out
}

// DequantizeInt8 converts quantized int8 values back to approximate float32
// components by dividing by QuantizeScale (127.0).
func DequantizeInt8(q []int8) []float32 {
	out := make([]float32, len(q))
	for i, x := range q {
		out[i] = float32(float64(x) / QuantizeScale)
	}
	return out
}

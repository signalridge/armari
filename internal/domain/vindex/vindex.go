package vindex

import "errors"

var (
	// ErrInvalidID indicates a negative or invalid chunk identifier.
	ErrInvalidID = errors.New("vindex: chunk id must be non-negative")
	// ErrEmptyVector indicates an empty vector was supplied.
	ErrEmptyVector = errors.New("vindex: vector must not be empty")
	// ErrDimMismatch indicates a vector's dimension does not match the index dimension.
	ErrDimMismatch = errors.New("vindex: vector dimension mismatch")
)

// Hit represents a single vector search match.
// Score is the similarity score (higher is more similar). For Flat, Score is
// the integer dot product converted to float64.
type Hit struct {
	ID    int64
	Score float64
}

// VectorIndex stores chunk embeddings in memory and answers top-k similarity queries (spec.md §9.3).
type VectorIndex interface {
	Upsert(id int64, vec []int8) error
	Delete(id int64) error
	// Search returns up to k hits ordered by descending similarity.
	// allow == nil means no filtering.
	// allow != nil and empty means no candidates, returning empty results immediately.
	Search(query []int8, k int, allow *Bitmap) ([]Hit, error)
}

// EncodeInt8 converts an int8 slice into its raw two's-complement byte representation
// for storing in SQLite BLOB columns.
func EncodeInt8(v []int8) []byte {
	if len(v) == 0 {
		return nil
	}
	b := make([]byte, len(v))
	for i, x := range v {
		b[i] = byte(x)
	}
	return b
}

// DecodeInt8 converts raw SQLite BLOB bytes into an int8 slice.
func DecodeInt8(b []byte) []int8 {
	if len(b) == 0 {
		return nil
	}
	v := make([]int8, len(b))
	for i, x := range b {
		v[i] = int8(x)
	}
	return v
}

// decodeInt8Into copies raw bytes into dst (growing dst only if needed) and returns it.
func decodeInt8Into(dst []int8, b []byte) []int8 {
	if cap(dst) < len(b) {
		dst = make([]int8, len(b))
	} else {
		dst = dst[:len(b)]
	}
	for i, x := range b {
		dst[i] = int8(x)
	}
	return dst
}

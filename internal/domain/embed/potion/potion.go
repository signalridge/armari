package potion

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/nlpodyssey/safetensors"
)

type tokenizer interface {
	tokenize(sentence string) ([]int, error)
}

type tokenizerFile struct {
	Normalizer   json.RawMessage `json:"normalizer"`
	PreTokenizer json.RawMessage `json:"pre_tokenizer"`
	Model        json.RawMessage `json:"model"`
}

// Potion holds a read-only memory-mapped (or heap-loaded) static POTION model
// and its tokenizer for offline in-process encoding.
type Potion struct {
	embeddings []float32
	dimensions int
	weights    []float64
	mapping    []int64
	tok        tokenizer
	unmap      func() error
}

func l2(v []float64) float64 {
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	return math.Sqrt(sum)
}

func float16ToFloat32(h uint16) float32 {
	sign := uint32(h>>15) << 31
	exp := uint32(h>>10) & 0x1F
	mant := uint32(h) & 0x3FF

	switch exp {
	case 0:
		if mant == 0 {
			return math.Float32frombits(sign)
		}
		e := uint32(127 - 15 + 1)
		for mant&0x400 == 0 {
			mant <<= 1
			e--
		}
		mant &= 0x3FF
		return math.Float32frombits(sign | e<<23 | mant<<13)
	case 0x1F:
		return math.Float32frombits(sign | 0xFF<<23 | mant<<13)
	default:
		return math.Float32frombits(sign | (exp+127-15)<<23 | mant<<13)
	}
}

var hostLittleEndian = binary.NativeEndian.Uint16([]byte{0x01, 0x02}) == binary.LittleEndian.Uint16([]byte{0x01, 0x02})

func tensorFloat32(t safetensors.TensorView) (out []float32, aliased bool, err error) {
	data := t.Data()
	switch t.DType() {
	case safetensors.F32:
		if len(data) >= 4 && hostLittleEndian && uintptr(unsafe.Pointer(&data[0]))%4 == 0 {
			return unsafe.Slice((*float32)(unsafe.Pointer(&data[0])), len(data)/4), true, nil
		}
		out = make([]float32, len(data)/4)
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[i*4:]))
		}
		return out, false, nil
	case safetensors.F16:
		out = make([]float32, len(data)/2)
		for i := range out {
			out[i] = float16ToFloat32(binary.LittleEndian.Uint16(data[i*2:]))
		}
		return out, false, nil
	default:
		return nil, false, fmt.Errorf("unsupported tensor dtype: %s", t.DType())
	}
}

func loadEmbeddings(safetensorsPath string) (embeddings []float32, dimensions int, weights []float64, mapping []int64, unmap func() error, err error) {
	data, unmapData, mmapErr := mmapFile(safetensorsPath)
	if mmapErr != nil {
		data, err = os.ReadFile(safetensorsPath)
		if err != nil {
			return nil, 0, nil, nil, nil, err
		}
	}
	aliased := false
	defer func() {
		if unmapData != nil && !aliased {
			_ = unmapData()
		}
	}()

	st, err := safetensors.Deserialize(data)
	if err != nil {
		return nil, 0, nil, nil, nil, err
	}

	tensor, ok := st.Tensor("embeddings")
	if !ok {
		return nil, 0, nil, nil, nil, fmt.Errorf("embeddings tensor not found")
	}
	shape := tensor.Shape()
	if len(shape) != 2 || shape[1] <= 0 {
		return nil, 0, nil, nil, nil, fmt.Errorf("invalid embeddings tensor shape: %v", shape)
	}
	embeddings, aliased, err = tensorFloat32(tensor)
	if err != nil {
		return nil, 0, nil, nil, nil, fmt.Errorf("embeddings: %w", err)
	}
	dimensions = int(shape[1])

	if t, ok := st.Tensor("weights"); ok {
		if t.DType() != safetensors.F64 {
			aliased = false
			return nil, 0, nil, nil, nil, fmt.Errorf("weights: unsupported tensor dtype: %s", t.DType())
		}
		raw := t.Data()
		weights = make([]float64, len(raw)/8)
		for i := range weights {
			weights[i] = math.Float64frombits(binary.LittleEndian.Uint64(raw[i*8:]))
		}
	}

	if t, ok := st.Tensor("mapping"); ok {
		if t.DType() != safetensors.I64 {
			aliased = false
			return nil, 0, nil, nil, nil, fmt.Errorf("mapping: unsupported tensor dtype: %s", t.DType())
		}
		raw := t.Data()
		mapping = make([]int64, len(raw)/8)
		for i := range mapping {
			mapping[i] = int64(binary.LittleEndian.Uint64(raw[i*8:]))
		}
	}

	if aliased {
		unmap = unmapData
	}
	return embeddings, dimensions, weights, mapping, unmap, nil
}

func loadTokenizer(tokenizerPath string) (tokenizer, error) {
	data, err := os.ReadFile(tokenizerPath)
	if err != nil {
		return nil, err
	}

	var file tokenizerFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}

	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(file.Model, &probe); err != nil {
		return nil, fmt.Errorf("tokenizer model section: %w", err)
	}

	switch probe.Type {
	case "Unigram":
		return newUnigramTokenizer(file)
	case "WordPiece", "":
		return newWordPieceTokenizer(file)
	default:
		return nil, fmt.Errorf("unsupported tokenizer model type: %s", probe.Type)
	}
}

// NewFromFiles opens pre-verified local safetensors and tokenizer.json files
// in read-only mode without modifying files on disk or performing any network I/O.
func NewFromFiles(safetensorsPath, tokenizerPath string) (*Potion, error) {
	embeddings, dimensions, weights, mapping, unmap, err := loadEmbeddings(safetensorsPath)
	if err != nil {
		return nil, err
	}

	tok, err := loadTokenizer(tokenizerPath)
	if err != nil {
		if unmap != nil {
			_ = unmap()
		}
		return nil, err
	}

	return &Potion{
		embeddings: embeddings,
		dimensions: dimensions,
		weights:    weights,
		mapping:    mapping,
		tok:        tok,
		unmap:      unmap,
	}, nil
}

// Close releases any memory-mapped model weights.
func (p *Potion) Close() error {
	if p == nil || p.unmap == nil {
		return nil
	}
	unmap := p.unmap
	p.unmap = nil
	p.embeddings = nil
	return unmap()
}

// Dimensions returns the width of the embeddings produced by the model.
func (p *Potion) Dimensions() int {
	return p.dimensions
}

// Encode converts a single sentence into an L2-normalized embedding vector.
func (p *Potion) Encode(sentence string) ([]float32, error) {
	if sentence == "" {
		return make([]float32, p.dimensions), nil
	}

	tokens, err := p.tok.tokenize(sentence)
	if err != nil {
		return nil, err
	}

	if len(tokens) == 0 {
		return make([]float32, p.dimensions), nil
	}

	if p.weights != nil {
		return p.poolWeighted(tokens)
	}
	return p.poolMean(tokens)
}

func (p *Potion) poolMean(tokens []int) ([]float32, error) {
	out := make([]float32, p.dimensions)
	if p.mapping != nil {
		rows := make([]int, len(tokens))
		for i, token := range tokens {
			if uint(token) >= uint(len(p.mapping)) {
				return nil, fmt.Errorf("potion: token %d out of range for mapping length %d", token, len(p.mapping))
			}
			rows[i] = int(p.mapping[token])
		}
		tokens = rows
	}

	rows := len(p.embeddings) / p.dimensions
	for _, token := range tokens {
		if uint(token) >= uint(rows) {
			return nil, fmt.Errorf("potion: token %d out of range for %d embedding rows", token, rows)
		}
	}
	sumRows(out, p.embeddings, tokens)

	n := float32(len(tokens))
	for i := range out {
		out[i] /= n
	}

	var sum float64
	for _, v := range out {
		sum += float64(v) * float64(v)
	}
	norm := float32(math.Sqrt(sum))
	if norm > 0 {
		for i := range out {
			out[i] /= norm
		}
	}
	return out, nil
}

func (p *Potion) rowOf(token int) []float32 {
	if p.mapping != nil {
		token = int(p.mapping[token])
	}
	start := token * p.dimensions
	return p.embeddings[start : start+p.dimensions]
}

func (p *Potion) poolWeighted(tokens []int) ([]float32, error) {
	acc := make([]float64, p.dimensions)
	rows := len(p.embeddings) / p.dimensions
	for _, token := range tokens {
		if uint(token) >= uint(len(p.weights)) {
			return nil, fmt.Errorf("potion: token %d out of range for weights length %d", token, len(p.weights))
		}
		rowIdx := token
		if p.mapping != nil {
			if uint(token) >= uint(len(p.mapping)) {
				return nil, fmt.Errorf("potion: token %d out of range for mapping length %d", token, len(p.mapping))
			}
			rowIdx = int(p.mapping[token])
		}
		if uint(rowIdx) >= uint(rows) {
			return nil, fmt.Errorf("potion: row %d out of range for %d embedding rows", rowIdx, rows)
		}
		vec := p.rowOf(token)[:len(acc)]
		w := p.weights[token]
		for i, v := range vec {
			acc[i] += float64(v) * w
		}
	}

	for i := range acc {
		acc[i] /= float64(len(tokens))
	}

	n := l2(acc)
	out := make([]float32, p.dimensions)
	if n > 0 {
		for i := range acc {
			out[i] = float32(acc[i] / n)
		}
	}
	return out, nil
}

// EncodeMany converts multiple sentences into embeddings across GOMAXPROCS workers,
// stopping cleanly when ctx is canceled between items.
func (p *Potion) EncodeMany(ctx context.Context, sentences []string) ([][]float32, error) {
	if len(sentences) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make([][]float32, len(sentences))
	workers := min(runtime.GOMAXPROCS(0), len(sentences))

	var (
		wg       sync.WaitGroup
		next     atomic.Int64
		mu       sync.Mutex
		firstErr error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if err := ctx.Err(); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				i := int(next.Add(1)) - 1
				if i >= len(sentences) {
					return
				}
				embedding, err := p.Encode(sentences[i])
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("sentence %d: %w", i, err)
					}
					mu.Unlock()
					return
				}
				results[i] = embedding
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	return results, nil
}

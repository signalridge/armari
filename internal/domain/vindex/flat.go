package vindex

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
)

const (
	// minParallelItems avoids spawning worker goroutines for small indices.
	minParallelItems = 4096
	// sparseFilterRatio triggers direct slot lookup instead of a full scan when
	// allow.Len() * sparseFilterRatio <= len(ids).
	sparseFilterRatio = 16
)

type pendingOp struct {
	delete bool
	id     int64
	vec    []int8
}

// Flat is a concurrency-safe, flat in-memory VectorIndex over int8 vectors
// scored by dot product (spec.md §9.3).
type Flat struct {
	mu       sync.RWMutex
	dim      int
	ids      []int64
	vecs     []int8
	slotByID map[int64]int

	loadMu         sync.Mutex
	modelID        string
	loaded         bool
	loading        bool
	loadingModelID string
	pending        []pendingOp
}

// NewFlat creates an empty Flat index for vectors of dimension dim.
// If dim is 0, it adopts the dimension of the first inserted or loaded vector.
func NewFlat(dim int) *Flat {
	return &Flat{
		dim:      dim,
		slotByID: make(map[int64]int),
	}
}

// Len returns the number of vectors currently stored in the index.
func (f *Flat) Len() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.ids)
}

// Dim returns the vector dimension of the index (0 if not yet initialized).
func (f *Flat) Dim() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.dim
}

// ModelID returns the model identifier currently loaded in the index.
func (f *Flat) ModelID() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.modelID
}

// LoadedModel returns the loaded model identifier, or "" if not yet loaded.
func (f *Flat) LoadedModel() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.loaded {
		return ""
	}
	return f.modelID
}

// UpsertForModel updates the in-memory index only if modelID is currently loaded.
// Used by the resident daemon after committing embedding writes to SQLite (spec.md §9.3).
func (f *Flat) UpsertForModel(modelID string, id int64, vec []int8) error {
	if id < 0 {
		return ErrInvalidID
	}
	if len(vec) == 0 {
		return ErrEmptyVector
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loading && f.loadingModelID == modelID {
		f.pending = append(f.pending, pendingOp{id: id, vec: slices.Clone(vec)})
	}
	if !f.loaded || f.modelID != modelID {
		return nil
	}
	return f.upsertLocked(id, vec)
}

// DeleteBatch removes all chunk IDs in ids from the in-memory index if loaded.
func (f *Flat) DeleteBatch(ids []int64) {
	if len(ids) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loading {
		for _, id := range ids {
			if id >= 0 {
				f.pending = append(f.pending, pendingOp{delete: true, id: id})
			}
		}
	}
	if !f.loaded {
		return
	}
	for _, id := range ids {
		if id >= 0 {
			f.deleteLocked(id)
		}
	}
}

// Reset clears the in-memory index and marks it unloaded so the next EnsureLoaded
// scans the current database state.
func (f *Flat) Reset() {
	f.loadMu.Lock()
	defer f.loadMu.Unlock()
	f.mu.Lock()
	f.dim = 0
	f.ids = nil
	f.vecs = nil
	f.slotByID = make(map[int64]int)
	f.modelID = ""
	f.loaded = false
	f.mu.Unlock()
}

// Upsert inserts or replaces the vector for chunk id.
func (f *Flat) Upsert(id int64, vec []int8) error {
	if id < 0 {
		return ErrInvalidID
	}
	if len(vec) == 0 {
		return ErrEmptyVector
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	return f.upsertLocked(id, vec)
}

func (f *Flat) upsertLocked(id int64, vec []int8) error {
	if f.dim == 0 {
		f.dim = len(vec)
	} else if len(vec) != f.dim {
		return fmt.Errorf("%w: got %d, want %d", ErrDimMismatch, len(vec), f.dim)
	}

	if slot, ok := f.slotByID[id]; ok {
		off := slot * f.dim
		copy(f.vecs[off:off+f.dim], vec)
		return nil
	}

	slot := len(f.ids)
	f.ids = append(f.ids, id)
	f.vecs = append(f.vecs, vec...)
	f.slotByID[id] = slot
	return nil
}

// Delete removes chunk id from the index if present.
func (f *Flat) Delete(id int64) error {
	if id < 0 {
		return ErrInvalidID
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteLocked(id)
	return nil
}

func (f *Flat) deleteLocked(id int64) {
	slot, ok := f.slotByID[id]
	if !ok {
		return
	}

	last := len(f.ids) - 1
	dim := f.dim
	if slot != last {
		lastID := f.ids[last]
		f.ids[slot] = lastID
		copy(f.vecs[slot*dim:(slot+1)*dim], f.vecs[last*dim:(last+1)*dim])
		f.slotByID[lastID] = slot
	}
	delete(f.slotByID, id)
	f.ids = f.ids[:last]
	f.vecs = f.vecs[:last*dim]

	// Shrink backing arrays after large deletions so memory can be reclaimed.
	if cap(f.ids) > 1024 && len(f.ids)*4 < cap(f.ids) {
		newCap := len(f.ids) * 2
		if newCap < 256 {
			newCap = 256
		}
		newIDs := make([]int64, len(f.ids), newCap)
		copy(newIDs, f.ids)
		f.ids = newIDs

		newVecs := make([]int8, len(f.vecs), newCap*dim)
		copy(newVecs, f.vecs)
		f.vecs = newVecs
	}
}

// Search returns up to k hits ordered by descending dot product (and ascending ID
// on ties). allow == nil searches all vectors; a non-nil empty allow returns an
// empty slice immediately.
func (f *Flat) Search(query []int8, k int, allow *Bitmap) ([]Hit, error) {
	if k <= 0 {
		return nil, nil
	}
	if allow != nil && allow.IsEmpty() {
		return nil, nil
	}
	if len(query) == 0 {
		return nil, ErrEmptyVector
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	n := len(f.ids)
	if n == 0 {
		return nil, nil
	}
	if len(query) != f.dim {
		return nil, fmt.Errorf("%w: query dim %d, index dim %d", ErrDimMismatch, len(query), f.dim)
	}

	if k > n {
		k = n
	}

	// Sparse filter fast-path: probe slotByID instead of scanning all N vectors.
	if allow != nil && allow.Len()*sparseFilterRatio <= n {
		return f.searchSparseLocked(query, k, allow), nil
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if n < minParallelItems || workers == 1 {
		h := scanRange(query, f.ids, f.vecs, f.dim, 0, n, k, allow)
		return drainSortedDesc(h), nil
	}
	if workers > n {
		workers = n
	}

	partials := make([]hitMinHeap, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	chunk := (n + workers - 1) / workers
	for w := 0; w < workers; w++ {
		start := w * chunk
		end := start + chunk
		if end > n {
			end = n
		}
		if start >= end {
			wg.Done()
			continue
		}
		go func(workerIdx, s, e int) {
			defer wg.Done()
			partials[workerIdx] = scanRange(query, f.ids, f.vecs, f.dim, s, e, k, allow)
		}(w, start, end)
	}
	wg.Wait()

	merged := make(hitMinHeap, 0, k)
	for _, part := range partials {
		for _, item := range part {
			merged.pushTopK(item, k)
		}
	}
	return drainSortedDesc(merged), nil
}

func (f *Flat) searchSparseLocked(query []int8, k int, allow *Bitmap) []Hit {
	dim := f.dim
	h := make(hitMinHeap, 0, k)
	allow.ForEach(func(id int64) bool {
		slot, ok := f.slotByID[id]
		if !ok {
			return true
		}
		off := slot * dim
		score := float64(dotInt8(query, f.vecs[off:off+dim]))
		h.pushTopK(Hit{ID: id, Score: score}, k)
		return true
	})
	return drainSortedDesc(h)
}

func scanRange(query []int8, ids []int64, vecs []int8, dim, start, end, k int, allow *Bitmap) hitMinHeap {
	h := make(hitMinHeap, 0, k)
	off := start * dim
	for i := start; i < end; i++ {
		id := ids[i]
		if allow == nil || allow.Contains(id) {
			score := float64(dotInt8(query, vecs[off:off+dim]))
			h.pushTopK(Hit{ID: id, Score: score}, k)
		}
		off += dim
	}
	return h
}

// Load replaces the entire index state from src for modelID in a single snapshot.
func (f *Flat) Load(ctx context.Context, src Source, modelID string) error {
	f.loadMu.Lock()
	defer f.loadMu.Unlock()
	return f.loadLocked(ctx, src, modelID)
}

// EnsureLoaded loads modelID from src if not yet loaded or if modelID changed.
// When modelID is already loaded, it returns immediately without querying SQLite
// because the resident daemon updates the in-memory index directly on mutation (spec.md §9.3).
func (f *Flat) EnsureLoaded(ctx context.Context, src Source, modelID string) error {
	if src == nil {
		return fmt.Errorf("vindex: nil source")
	}
	f.mu.RLock()
	if f.loaded && f.modelID == modelID {
		f.mu.RUnlock()
		return nil
	}
	f.mu.RUnlock()

	f.loadMu.Lock()
	defer f.loadMu.Unlock()

	f.mu.RLock()
	alreadyLoaded := f.loaded && f.modelID == modelID
	f.mu.RUnlock()
	if alreadyLoaded {
		return nil
	}
	return f.loadLocked(ctx, src, modelID)
}

func (f *Flat) loadLocked(ctx context.Context, src Source, modelID string) error {
	if src == nil {
		return fmt.Errorf("vindex: nil source")
	}

	f.mu.Lock()
	dim := 0
	if !f.loaded || f.modelID == modelID {
		dim = f.dim
	}
	f.loading = true
	f.loadingModelID = modelID
	f.pending = nil
	f.mu.Unlock()

	var (
		newIDs      []int64
		newVecs     []int8
		newSlotByID = make(map[int64]int)
	)

	err := src.ScanAll(ctx, modelID, func(chunkID int64, vec []int8) error {
		if chunkID < 0 {
			return ErrInvalidID
		}
		if len(vec) == 0 {
			return ErrEmptyVector
		}
		if dim == 0 {
			dim = len(vec)
		} else if len(vec) != dim {
			return fmt.Errorf("%w: chunk %d has dim %d, want %d", ErrDimMismatch, chunkID, len(vec), dim)
		}
		if slot, exists := newSlotByID[chunkID]; exists {
			off := slot * dim
			copy(newVecs[off:off+dim], vec)
			return nil
		}
		newSlotByID[chunkID] = len(newIDs)
		newIDs = append(newIDs, chunkID)
		newVecs = append(newVecs, vec...)
		return nil
	})
	if err != nil {
		f.mu.Lock()
		f.loading = false
		f.loadingModelID = ""
		f.pending = nil
		f.mu.Unlock()
		return err
	}

	f.mu.Lock()
	f.dim = dim
	f.ids = newIDs
	f.vecs = newVecs
	f.slotByID = newSlotByID
	f.modelID = modelID
	f.loaded = true
	for _, op := range f.pending {
		if op.delete {
			f.deleteLocked(op.id)
		} else {
			_ = f.upsertLocked(op.id, op.vec)
		}
	}
	f.loading = false
	f.loadingModelID = ""
	f.pending = nil
	f.mu.Unlock()
	return nil
}

// dotInt8 computes the dot product of two equal-length int8 slices using
// 8-way unrolled accumulation with bounds check elimination.
func dotInt8(a, b []int8) int64 {
	n := len(a)
	if n == 0 {
		return 0
	}
	_ = b[n-1]
	var s0, s1, s2, s3 int64
	i := 0
	for ; i <= n-8; i += 8 {
		s0 += int64(a[i])*int64(b[i]) + int64(a[i+4])*int64(b[i+4])
		s1 += int64(a[i+1])*int64(b[i+1]) + int64(a[i+5])*int64(b[i+5])
		s2 += int64(a[i+2])*int64(b[i+2]) + int64(a[i+6])*int64(b[i+6])
		s3 += int64(a[i+3])*int64(b[i+3]) + int64(a[i+7])*int64(b[i+7])
	}
	sum := s0 + s1 + s2 + s3
	for ; i < n; i++ {
		sum += int64(a[i]) * int64(b[i])
	}
	return sum
}

// hitMinHeap maintains the top-k best hits with the worst hit at index 0.
type hitMinHeap []Hit

func hitWorse(a, b Hit) bool {
	return a.Score < b.Score || (a.Score == b.Score && a.ID > b.ID)
}

func (h *hitMinHeap) pushTopK(item Hit, k int) {
	if len(*h) < k {
		*h = append(*h, item)
		h.siftUp(len(*h) - 1)
		return
	}
	if hitWorse((*h)[0], item) {
		(*h)[0] = item
		h.siftDown(0)
	}
}

func (h hitMinHeap) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !hitWorse(h[i], h[p]) {
			break
		}
		h[i], h[p] = h[p], h[i]
		i = p
	}
}

func (h hitMinHeap) siftDown(i int) {
	n := len(h)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && hitWorse(h[right], h[left]) {
			smallest = right
		}
		if !hitWorse(h[smallest], h[i]) {
			break
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}

func drainSortedDesc(h hitMinHeap) []Hit {
	n := len(h)
	if n == 0 {
		return nil
	}
	out := make([]Hit, n)
	for i := n - 1; i >= 0; i-- {
		out[i] = h[0]
		last := len(h) - 1
		h[0] = h[last]
		h = h[:last]
		if len(h) > 0 {
			h.siftDown(0)
		}
	}
	return out
}

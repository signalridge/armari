package vindex

import "math/bits"

const (
	bitmapPageBits  = 12
	bitmapPageSize  = 1 << bitmapPageBits // 4096 bits per page
	bitmapPageWords = bitmapPageSize / 64 // 64 uint64 words = 512 bytes
	densePageLimit  = 65536               // up to ~268M IDs in direct slice before overflow map
)

type bitmapPage struct {
	words [bitmapPageWords]uint64
	count uint16
}

// Bitmap is a compact, pure-Go set of non-negative int64 chunk IDs used for
// filtering vector searches.
//
// A paged bitset is used instead of an external roaring bitmap library so the
// package remains dependency-free while achieving O(1) Contains lookups on
// SQLite AUTOINCREMENT chunk IDs without binary search overhead.
type Bitmap struct {
	dense    []*bitmapPage
	overflow map[uint64]*bitmapPage
	count    int
}

// NewBitmap returns a Bitmap initialized with the given non-negative IDs.
func NewBitmap(ids ...int64) *Bitmap {
	b := &Bitmap{}
	b.Add(ids...)
	return b
}

// Add inserts one or more non-negative IDs into the bitmap. Negative IDs are ignored.
func (b *Bitmap) Add(ids ...int64) {
	if b == nil {
		return
	}
	for _, id := range ids {
		if id < 0 {
			continue
		}
		uid := uint64(id)
		pageIdx := uid >> bitmapPageBits
		p := b.getOrCreatePage(pageIdx)
		wordIdx := (uid >> 6) & (bitmapPageWords - 1)
		mask := uint64(1) << (uid & 63)
		if (p.words[wordIdx] & mask) == 0 {
			p.words[wordIdx] |= mask
			p.count++
			b.count++
		}
	}
}

// Remove deletes id from the bitmap if present.
func (b *Bitmap) Remove(id int64) {
	if b == nil || id < 0 {
		return
	}
	uid := uint64(id)
	pageIdx := uid >> bitmapPageBits
	p := b.getPage(pageIdx)
	if p == nil {
		return
	}
	wordIdx := (uid >> 6) & (bitmapPageWords - 1)
	mask := uint64(1) << (uid & 63)
	if (p.words[wordIdx] & mask) != 0 {
		p.words[wordIdx] &^= mask
		p.count--
		b.count--
		if p.count == 0 {
			b.deletePage(pageIdx)
		}
	}
}

// Contains reports whether id is in the bitmap.
func (b *Bitmap) Contains(id int64) bool {
	if b == nil || id < 0 {
		return false
	}
	uid := uint64(id)
	pageIdx := uid >> bitmapPageBits
	var p *bitmapPage
	if pageIdx < uint64(len(b.dense)) {
		p = b.dense[pageIdx]
	} else if b.overflow != nil {
		p = b.overflow[pageIdx]
	}
	if p == nil {
		return false
	}
	wordIdx := (uid >> 6) & (bitmapPageWords - 1)
	return (p.words[wordIdx] & (uint64(1) << (uid & 63))) != 0
}

// Len returns the number of IDs in the bitmap.
func (b *Bitmap) Len() int {
	if b == nil {
		return 0
	}
	return b.count
}

// IsEmpty reports whether the bitmap contains zero IDs.
func (b *Bitmap) IsEmpty() bool {
	return b == nil || b.count == 0
}

// ForEach invokes fn for each ID in the bitmap in ascending order until fn
// returns false or all elements have been visited.
func (b *Bitmap) ForEach(fn func(id int64) bool) {
	if b == nil || b.count == 0 {
		return
	}
	for pageIdx, p := range b.dense {
		if p == nil {
			continue
		}
		if !forEachInPage(uint64(pageIdx), p, fn) {
			return
		}
	}
	if len(b.overflow) == 0 {
		return
	}
	// Collect and sort overflow page indices for ascending order.
	keys := make([]uint64, 0, len(b.overflow))
	for k := range b.overflow {
		keys = append(keys, k)
	}
	sortUint64s(keys)
	for _, pageIdx := range keys {
		if !forEachInPage(pageIdx, b.overflow[pageIdx], fn) {
			return
		}
	}
}

func forEachInPage(pageIdx uint64, p *bitmapPage, fn func(id int64) bool) bool {
	base := pageIdx << bitmapPageBits
	for w := 0; w < bitmapPageWords; w++ {
		word := p.words[w]
		for word != 0 {
			tz := bits.TrailingZeros64(word)
			id := base + uint64(w*64+tz)
			// Skip IDs that exceed MaxInt64 (cannot happen via Add(int64), kept as guard).
			if id <= uint64(1<<63-1) {
				if !fn(int64(id)) {
					return false
				}
			}
			word &= word - 1
		}
	}
	return true
}

// Slice returns all IDs in the bitmap in ascending order.
func (b *Bitmap) Slice() []int64 {
	if b.IsEmpty() {
		return nil
	}
	out := make([]int64, 0, b.count)
	b.ForEach(func(id int64) bool {
		out = append(out, id)
		return true
	})
	return out
}

// Clone returns an independent copy of the bitmap.
func (b *Bitmap) Clone() *Bitmap {
	if b == nil {
		return nil
	}
	c := &Bitmap{count: b.count}
	if len(b.dense) > 0 {
		c.dense = make([]*bitmapPage, len(b.dense))
		for i, p := range b.dense {
			if p != nil {
				cp := *p
				c.dense[i] = &cp
			}
		}
	}
	if len(b.overflow) > 0 {
		c.overflow = make(map[uint64]*bitmapPage, len(b.overflow))
		for k, p := range b.overflow {
			cp := *p
			c.overflow[k] = &cp
		}
	}
	return c
}

// And returns a new Bitmap containing the intersection of b and other.
func (b *Bitmap) And(other *Bitmap) *Bitmap {
	out := &Bitmap{}
	if b.IsEmpty() || other.IsEmpty() {
		return out
	}
	minDense := len(b.dense)
	if len(other.dense) < minDense {
		minDense = len(other.dense)
	}
	for i := 0; i < minDense; i++ {
		pa, pb := b.dense[i], other.dense[i]
		if pa == nil || pb == nil {
			continue
		}
		var dst bitmapPage
		for w := 0; w < bitmapPageWords; w++ {
			v := pa.words[w] & pb.words[w]
			dst.words[w] = v
			dst.count += uint16(bits.OnesCount64(v))
		}
		if dst.count > 0 {
			out.ensureDenseLen(i + 1)
			out.dense[i] = &dst
			out.count += int(dst.count)
		}
	}
	for k, pa := range b.overflow {
		pb := other.getPage(k)
		if pb == nil {
			continue
		}
		var dst bitmapPage
		for w := 0; w < bitmapPageWords; w++ {
			v := pa.words[w] & pb.words[w]
			dst.words[w] = v
			dst.count += uint16(bits.OnesCount64(v))
		}
		if dst.count > 0 {
			if out.overflow == nil {
				out.overflow = make(map[uint64]*bitmapPage)
			}
			out.overflow[k] = &dst
			out.count += int(dst.count)
		}
	}
	return out
}

// Or returns a new Bitmap containing the union of b and other.
func (b *Bitmap) Or(other *Bitmap) *Bitmap {
	if b.IsEmpty() {
		if other == nil {
			return &Bitmap{}
		}
		return other.Clone()
	}
	if other.IsEmpty() {
		return b.Clone()
	}
	out := b.Clone()
	for i, pb := range other.dense {
		if pb == nil {
			continue
		}
		out.orPage(uint64(i), pb)
	}
	for k, pb := range other.overflow {
		out.orPage(k, pb)
	}
	return out
}

func (b *Bitmap) orPage(pageIdx uint64, pb *bitmapPage) {
	pa := b.getOrCreatePage(pageIdx)
	var newCount uint16
	for w := 0; w < bitmapPageWords; w++ {
		v := pa.words[w] | pb.words[w]
		pa.words[w] = v
		newCount += uint16(bits.OnesCount64(v))
	}
	b.count += int(newCount) - int(pa.count)
	pa.count = newCount
}

func (b *Bitmap) getPage(pageIdx uint64) *bitmapPage {
	if pageIdx < uint64(len(b.dense)) {
		return b.dense[pageIdx]
	}
	if b.overflow != nil {
		return b.overflow[pageIdx]
	}
	return nil
}

func (b *Bitmap) getOrCreatePage(pageIdx uint64) *bitmapPage {
	if pageIdx < densePageLimit {
		idx := int(pageIdx)
		b.ensureDenseLen(idx + 1)
		if b.dense[idx] == nil {
			b.dense[idx] = &bitmapPage{}
		}
		return b.dense[idx]
	}
	if b.overflow == nil {
		b.overflow = make(map[uint64]*bitmapPage)
	}
	p, ok := b.overflow[pageIdx]
	if !ok {
		p = &bitmapPage{}
		b.overflow[pageIdx] = p
	}
	return p
}

func (b *Bitmap) deletePage(pageIdx uint64) {
	if pageIdx < uint64(len(b.dense)) {
		b.dense[pageIdx] = nil
		return
	}
	if b.overflow != nil {
		delete(b.overflow, pageIdx)
	}
}

func (b *Bitmap) ensureDenseLen(n int) {
	if n <= len(b.dense) {
		return
	}
	if n <= cap(b.dense) {
		b.dense = b.dense[:n]
		return
	}
	newCap := cap(b.dense) * 2
	if newCap < n {
		newCap = n
	}
	if newCap > densePageLimit {
		newCap = densePageLimit
	}
	grown := make([]*bitmapPage, n, newCap)
	copy(grown, b.dense)
	b.dense = grown
}

func sortUint64s(s []uint64) {
	// Insertion/quicksort for typically tiny overflow slices without importing slices/sort.
	if len(s) < 2 {
		return
	}
	for i := 1; i < len(s); i++ {
		v := s[i]
		j := i - 1
		for j >= 0 && s[j] > v {
			s[j+1] = s[j]
			j--
		}
		s[j+1] = v
	}
}

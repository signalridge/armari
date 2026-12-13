package graph

import "sort"

// stratifiedPick chooses up to slots nodes from candidates when a hop would
// exceed the maxNodes cap. It is deterministic and avoids the recency skew of
// upstream pages (newest first):
//
//  1. direct references of the seeds (directRefs), best cited first, up to half
//     of the slots;
//  2. the most cited remaining nodes, up to a quarter of what is left;
//  3. the rest round-robin across publication-year buckets (oldest year first,
//     unknown year last; within a bucket best cited first, then by ID).
//
// The boolean reports whether candidates were dropped.
func stratifiedPick(candidates []*Node, directRefs map[string]bool, slots int) ([]*Node, bool) {
	if slots <= 0 {
		return nil, len(candidates) > 0
	}
	if len(candidates) <= slots {
		out := append([]*Node(nil), candidates...)
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out, false
	}
	pool := append([]*Node(nil), candidates...)
	sort.Slice(pool, func(i, j int) bool { return moreImportant(pool[i], pool[j]) })

	picked := make([]*Node, 0, slots)
	taken := make(map[string]bool, slots)
	take := func(n *Node) {
		picked = append(picked, n)
		taken[n.ID] = true
	}

	refCap := (slots + 1) / 2
	for _, n := range pool {
		if len(picked) >= refCap {
			break
		}
		if directRefs[n.ID] {
			take(n)
		}
	}
	topCap := (slots - len(picked)) / 4
	for _, n := range pool {
		if topCap <= 0 {
			break
		}
		if !taken[n.ID] {
			take(n)
			topCap--
		}
	}

	buckets := map[int][]*Node{}
	var years []int
	for _, n := range pool { // pool order keeps each bucket best-cited first
		if taken[n.ID] {
			continue
		}
		y := unknownYearBucket
		if n.Year != nil {
			y = *n.Year
		}
		if _, ok := buckets[y]; !ok {
			years = append(years, y)
		}
		buckets[y] = append(buckets[y], n)
	}
	sort.Ints(years)
	for len(picked) < slots {
		progressed := false
		for _, y := range years {
			if len(picked) >= slots {
				break
			}
			if b := buckets[y]; len(b) > 0 {
				take(b[0])
				buckets[y] = b[1:]
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	return picked, true
}

// unknownYearBucket sorts after every real publication year.
const unknownYearBucket = 1 << 30

func moreImportant(a, b *Node) bool {
	ca, cb := citationCountOrZero(a), citationCountOrZero(b)
	if ca != cb {
		return ca > cb
	}
	return a.ID < b.ID
}

func citationCountOrZero(n *Node) int {
	if n.CitationCount == nil {
		return 0
	}
	return *n.CitationCount
}

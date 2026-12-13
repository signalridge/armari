package search

// fuseRRF fuses ranked chunk or paper ID lists with reciprocal rank fusion 1/(k+rank) (spec.md §9.2).
// It returns the scores and the IDs in first-seen order.
func fuseRRF(lists ...[]int64) (map[int64]float64, []int64) {
	n := 0
	for _, l := range lists {
		n += len(l)
	}
	scores := make(map[int64]float64, n)
	order := make([]int64, 0, n)
	for _, l := range lists {
		for i, id := range l {
			if _, ok := scores[id]; !ok {
				order = append(order, id)
			}
			scores[id] += 1.0 / (rrfK + float64(i+1))
		}
	}
	return scores, order
}

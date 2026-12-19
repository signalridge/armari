package search

// weightedPaperList pairs a ranked list of paper IDs with its RRF weight.
type weightedPaperList struct {
	weight float64
	ids    []string
}

// fuseWeightedPaperRRF fuses ranked paper ID lists using weighted reciprocal
// rank fusion: score(p) = sum_l w_l / (rrfK + rank_l(p)), where rank is 1-based.
// Duplicate paper IDs within a single list are counted once at their best rank.
func fuseWeightedPaperRRF(lists ...weightedPaperList) (map[string]float64, []string) {
	capHint := 0
	for _, l := range lists {
		capHint += len(l.ids)
	}
	scores := make(map[string]float64, capHint)
	order := make([]string, 0, capHint)

	for _, l := range lists {
		if l.weight <= 0 || len(l.ids) == 0 {
			continue
		}
		seenInList := make(map[string]struct{}, len(l.ids))
		rank := 0
		for _, id := range l.ids {
			if _, dup := seenInList[id]; dup {
				continue
			}
			seenInList[id] = struct{}{}
			rank++
			if _, ok := scores[id]; !ok {
				order = append(order, id)
			}
			scores[id] += l.weight / (rrfK + float64(rank))
		}
	}
	return scores, order
}

// fuseRRF fuses ranked int64 ID lists with unit-weight reciprocal rank fusion
// 1/(rrfK+rank), returning scores and first-seen ID order.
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

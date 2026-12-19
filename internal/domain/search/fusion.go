package search

import "sort"

// weightedPaperList pairs a ranked list of paper IDs with its RRF weight.
type weightedPaperList struct {
	weight float64
	ids    []string
}

// fuseWeightedPaperRRF fuses ranked paper ID lists using weighted reciprocal
// rank fusion with qmd-style top-rank bonuses (+0.05 for #1, +0.02 for #2-#3):
// score(p) = sum_l w_l / (rrfK + rank_l(p)) + topRankBonus(p), where rank is 1-based.
// Duplicate paper IDs within a single list are counted once at their best rank.
func fuseWeightedPaperRRF(lists ...weightedPaperList) (map[string]float64, []string) {
	capHint := 0
	for _, l := range lists {
		capHint += len(l.ids)
	}
	scores := make(map[string]float64, capHint)
	topRank := make(map[string]int, capHint)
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
				topRank[id] = rank
			} else if rank < topRank[id] {
				topRank[id] = rank
			}
			scores[id] += l.weight / (rrfK + float64(rank))
		}
	}
	for id, best := range topRank {
		if best == 1 {
			scores[id] += rrfTop1Bonus
		} else if best <= 3 {
			scores[id] += rrfTop3Bonus
		}
	}
	return scores, order
}

// mergeBodyRankHits merges body-AND and body-NEAR recall lists into a single
// body ranked list using each paper's best rank across the two lists (breaking
// ties in favor of papers appearing in both AND and NEAR), preventing
// double-counting whole-document FTS prior in RRF (Opus §3.1).
func mergeBodyRankHits(andHits, nearHits []paperRankHit) []string {
	if len(nearHits) == 0 {
		return hitPaperIDs(andHits)
	}
	if len(andHits) == 0 {
		return hitPaperIDs(nearHits)
	}
	type entry struct {
		id       string
		bestRank int
		both     bool
		sumRank  int
	}
	byID := make(map[string]*entry, len(andHits)+len(nearHits))
	for i, h := range andHits {
		rank := i + 1
		if _, ok := byID[h.paperID]; !ok {
			byID[h.paperID] = &entry{id: h.paperID, bestRank: rank, sumRank: rank}
		}
	}
	for i, h := range nearHits {
		rank := i + 1
		if cur, ok := byID[h.paperID]; ok {
			cur.both = true
			cur.sumRank += rank
			if rank < cur.bestRank {
				cur.bestRank = rank
			}
		} else {
			byID[h.paperID] = &entry{id: h.paperID, bestRank: rank, sumRank: rank + len(andHits) + 1}
		}
	}
	items := make([]*entry, 0, len(byID))
	for _, e := range byID {
		items = append(items, e)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].bestRank != items[j].bestRank {
			return items[i].bestRank < items[j].bestRank
		}
		if items[i].both != items[j].both {
			return items[i].both
		}
		if items[i].sumRank != items[j].sumRank {
			return items[i].sumRank < items[j].sumRank
		}
		return items[i].id < items[j].id
	})
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.id
	}
	return out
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

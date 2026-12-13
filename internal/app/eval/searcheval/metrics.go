package searcheval

import (
	"math"
	"sort"
	"strings"
	"time"
)

// PaperRecallAtK computes Recall@K for a single paper-level query:
// |retrieved[:k] ∩ relevant| / |relevant|.
func PaperRecallAtK(retrieved []string, relevant map[string]struct{}, k int) float64 {
	if len(relevant) == 0 || k <= 0 {
		return 0
	}
	limit := min(k, len(retrieved))
	seen := make(map[string]struct{}, limit)
	hits := 0
	for _, id := range retrieved[:limit] {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if _, ok := relevant[id]; ok {
			hits++
		}
	}
	return float64(hits) / float64(len(relevant))
}

// PaperMRR computes reciprocal rank of the first relevant paper within top k.
func PaperMRR(retrieved []string, relevant map[string]struct{}, k int) float64 {
	if len(relevant) == 0 || k <= 0 {
		return 0
	}
	limit := min(k, len(retrieved))
	for i, id := range retrieved[:limit] {
		if _, ok := relevant[id]; ok {
			return 1.0 / float64(i+1)
		}
	}
	return 0
}

// PassageMatchesQuotes reports whether passageText contains any expected quote
// (case-insensitive, whitespace-collapsed), implementing §9.5's chunk-ID-independent judgment.
func PassageMatchesQuotes(passageText string, quotes []string) bool {
	normText := normalizeQuoteText(passageText)
	if normText == "" {
		return false
	}
	for _, q := range quotes {
		nq := normalizeQuoteText(q)
		if nq != "" && strings.Contains(normText, nq) {
			return true
		}
	}
	return false
}

func normalizeQuoteText(s string) string {
	// PDFium emits U+FFFE at line-end hyphens and may leave soft hyphens, so
	// gold quotes must match regardless of hyphenation artifacts.
	s = strings.NewReplacer("￾", "", "­", "", "-", "").Replace(s)
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// PassageRecallAndMRR evaluates a ranked list of passage texts against expected quotes.
// Recall@K measures the fraction of expected quotes covered by at least one passage in top k;
// MRR is the reciprocal rank of the first passage containing any expected quote.
func PassageRecallAndMRR(passages []string, expectedQuotes []string, k int) (recall float64, mrr float64) {
	if len(expectedQuotes) == 0 || k <= 0 {
		return 0, 0
	}
	limit := min(k, len(passages))
	normPassages := make([]string, limit)
	for i := 0; i < limit; i++ {
		normPassages[i] = normalizeQuoteText(passages[i])
	}

	for i, np := range normPassages {
		matched := false
		for _, q := range expectedQuotes {
			nq := normalizeQuoteText(q)
			if nq != "" && strings.Contains(np, nq) {
				matched = true
				break
			}
		}
		if matched {
			mrr = 1.0 / float64(i+1)
			break
		}
	}

	covered := 0
	validQuotes := 0
	for _, q := range expectedQuotes {
		nq := normalizeQuoteText(q)
		if nq == "" {
			continue
		}
		validQuotes++
		for _, np := range normPassages {
			if strings.Contains(np, nq) {
				covered++
				break
			}
		}
	}
	if validQuotes == 0 {
		return 0, 0
	}
	recall = float64(covered) / float64(validQuotes)
	return recall, mrr
}

// LatencyStats summarizes latency measurements in milliseconds.
type LatencyStats struct {
	Count  int     `json:"count"`
	MinMS  float64 `json:"min_ms"`
	P50MS  float64 `json:"p50_ms"`
	P95MS  float64 `json:"p95_ms"`
	P99MS  float64 `json:"p99_ms"`
	MaxMS  float64 `json:"max_ms"`
	MeanMS float64 `json:"mean_ms"`
}

// SummarizeLatencies computes min, p50, p95, p99, max, and mean in milliseconds.
func SummarizeLatencies(durations []time.Duration) LatencyStats {
	if len(durations) == 0 {
		return LatencyStats{}
	}
	ms := make([]float64, len(durations))
	var sum float64
	for i, d := range durations {
		v := float64(d.Microseconds()) / 1000.0
		ms[i] = v
		sum += v
	}
	sort.Float64s(ms)

	return LatencyStats{
		Count:  len(ms),
		MinMS:  ms[0],
		P50MS:  percentileSorted(ms, 0.50),
		P95MS:  percentileSorted(ms, 0.95),
		P99MS:  percentileSorted(ms, 0.99),
		MaxMS:  ms[len(ms)-1],
		MeanMS: sum / float64(len(ms)),
	}
}

func percentileSorted(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := p * float64(len(sorted)-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return sorted[lo]
	}
	frac := rank - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

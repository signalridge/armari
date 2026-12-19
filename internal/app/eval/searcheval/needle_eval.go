package searcheval

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
)

// NeedleEvalConfig configures the known-source body-sentence needle benchmark.
type NeedleEvalConfig struct {
	// Samples is the number of random body sentences to evaluate (defaults to 300).
	Samples int
	// Seed makes sentence sampling deterministic (defaults to 42).
	Seed int64
	// MinWords and MaxWords bound the number of content words extracted per sentence
	// (defaults to 3..5).
	MinWords int
	MaxWords int
	// DisableSemantic evaluates the pure keyword L1 (AND ∪ NEAR) + L2 pipeline when true.
	DisableSemantic bool
	// MaxDocs caps how many paper_docs rows are scanned to collect candidate sentences
	// (0 means scan all rows).
	MaxDocs int
}

// NeedleSample is a single known-source sentence query drawn from a paper's body.
type NeedleSample struct {
	PaperID string
	Page    int // 1-based physical page
	Query   string
}

// NeedleEvalReport summarizes accuracy and latency of the known-source needle benchmark.
type NeedleEvalReport struct {
	TotalQueries       int
	PaperHitAt10       int
	PageHitInTop3      int
	PaperRecallAt10    float64
	PageInTop3Excerpts float64
	P50MS              float64
	P95MS              float64
}

var needleStopwords = map[string]struct{}{
	"about": {}, "above": {}, "after": {}, "again": {}, "against": {}, "all": {}, "also": {},
	"among": {}, "and": {}, "another": {}, "any": {}, "are": {}, "because": {}, "been": {},
	"before": {}, "being": {}, "between": {}, "both": {}, "but": {}, "can": {}, "could": {},
	"does": {}, "during": {}, "each": {}, "either": {}, "every": {}, "few": {}, "for": {},
	"from": {}, "further": {}, "have": {}, "having": {}, "here": {}, "however": {}, "into": {},
	"its": {}, "just": {}, "less": {}, "like": {}, "make": {}, "many": {}, "may": {}, "might": {},
	"more": {}, "most": {}, "much": {}, "must": {}, "neither": {}, "never": {}, "not": {},
	"only": {}, "other": {}, "our": {}, "ours": {}, "out": {}, "over": {}, "own": {}, "same": {},
	"several": {}, "should": {}, "show": {}, "shown": {}, "shows": {}, "since": {}, "some": {},
	"still": {}, "such": {}, "table": {}, "than": {}, "that": {}, "the": {}, "their": {},
	"theirs": {}, "them": {}, "then": {}, "there": {}, "these": {}, "they": {}, "this": {},
	"those": {}, "through": {}, "thus": {}, "under": {}, "until": {}, "used": {}, "using": {},
	"very": {}, "was": {}, "well": {}, "were": {}, "what": {}, "when": {}, "where": {},
	"which": {}, "while": {}, "who": {}, "will": {}, "with": {}, "within": {}, "without": {},
	"would": {}, "figure": {}, "section": {}, "paper": {}, "method": {}, "model": {}, "models": {},
	"results": {}, "result": {}, "based": {}, "data": {}, "approach": {}, "study": {}, "work": {},
}

// RunKnownSourceNeedleEval samples random body sentences from paper_docs in db,
// extracts 3-5 content words per sentence, runs SearchPapers, and measures
// paper R@10 and whether the exact source page appears in the top-3 excerpts.
func RunKnownSourceNeedleEval(ctx context.Context, db *sql.DB, searcher *search.Searcher, cfg NeedleEvalConfig) (NeedleEvalReport, error) {
	if db == nil || searcher == nil {
		return NeedleEvalReport{}, fmt.Errorf("searcheval: nil db or searcher")
	}
	if cfg.Samples <= 0 {
		cfg.Samples = 300
	}
	if cfg.Seed == 0 {
		cfg.Seed = 42
	}
	if cfg.MinWords <= 0 {
		cfg.MinWords = 3
	}
	if cfg.MaxWords < cfg.MinWords {
		cfg.MaxWords = max(cfg.MinWords, 5)
	}

	candidates, err := collectNeedleCandidates(ctx, db, cfg)
	if err != nil {
		return NeedleEvalReport{}, err
	}
	if len(candidates) == 0 {
		return NeedleEvalReport{}, fmt.Errorf("searcheval: no eligible body sentences found in paper_docs")
	}

	rng := rand.New(rand.NewSource(cfg.Seed))
	rng.Shuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})
	if len(candidates) > cfg.Samples {
		candidates = candidates[:cfg.Samples]
	}

	latencies := make([]float64, 0, len(candidates))
	var rep NeedleEvalReport
	rep.TotalQueries = len(candidates)

	for _, sample := range candidates {
		t0 := time.Now()
		res, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{
			Query:           sample.Query,
			Limit:           10,
			DisableSemantic: cfg.DisableSemantic,
		})
		if err != nil {
			return NeedleEvalReport{}, fmt.Errorf("searcheval needle query %q: %w", sample.Query, err)
		}
		latencies = append(latencies, float64(time.Since(t0).Microseconds())/1000.0)

		for _, hit := range res.Hits {
			if hit.PaperID != sample.PaperID {
				continue
			}
			rep.PaperHitAt10++
			limit := min(3, len(hit.Snippets))
			for i := 0; i < limit; i++ {
				if hit.Snippets[i].Locator != nil && hit.Snippets[i].Locator.PageIndex+1 == sample.Page {
					rep.PageHitInTop3++
					break
				}
			}
			break
		}
	}

	if rep.TotalQueries > 0 {
		rep.PaperRecallAt10 = float64(rep.PaperHitAt10) / float64(rep.TotalQueries)
		rep.PageInTop3Excerpts = float64(rep.PageHitInTop3) / float64(rep.TotalQueries)
	}
	sort.Float64s(latencies)
	if len(latencies) > 0 {
		rep.P50MS = latencies[len(latencies)*50/100]
		p95Idx := min(len(latencies)-1, len(latencies)*95/100)
		rep.P95MS = latencies[p95Idx]
	}
	return rep, nil
}

func collectNeedleCandidates(ctx context.Context, db *sql.DB, cfg NeedleEvalConfig) ([]NeedleSample, error) {
	query := `
		SELECT d.paper_id, d.text_z, d.layout_z
		FROM paper_docs d
		JOIN papers p ON p.id = d.paper_id
		WHERE d.status = 'ok' AND p.deleted_at IS NULL
		ORDER BY d.seq ASC
	`
	var args []any
	if cfg.MaxDocs > 0 {
		query += ` LIMIT ?`
		args = append(args, cfg.MaxDocs)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query paper_docs for needle eval: %w", err)
	}
	defer rows.Close()

	rng := rand.New(rand.NewSource(cfg.Seed + 1))
	var out []NeedleSample
	for rows.Next() {
		var paperID string
		var textZ, layoutZ []byte
		if err := rows.Scan(&paperID, &textZ, &layoutZ); err != nil {
			return nil, err
		}
		text, err := paperdoc.DecompressText(textZ)
		if err != nil {
			continue
		}
		layout, err := paperdoc.DecodeLayout(layoutZ)
		if err != nil {
			continue
		}
		blocks := strings.Split(text, "\n")
		for idx, blockText := range blocks {
			page := 1
			if idx < len(layout) {
				if layout[idx].Type == "heading" || layout[idx].Type == "reference" {
					continue
				}
				page = layout[idx].Page + 1
			}
			for _, sent := range splitEvalSentences(blockText) {
				words := extractContentWords(sent)
				if len(words) < cfg.MinWords {
					continue
				}
				want := cfg.MinWords
				if cfg.MaxWords > cfg.MinWords {
					want += rng.Intn(cfg.MaxWords - cfg.MinWords + 1)
				}
				if want > len(words) {
					want = len(words)
				}
				// Sample 3-5 distinct content words in their original sentence order.
				picked := sampleContentWords(rng, words, want)
				out = append(out, NeedleSample{
					PaperID: paperID,
					Page:    page,
					Query:   strings.Join(picked, " "),
				})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func splitEvalSentences(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var out []string
	var cur strings.Builder
	for _, r := range text {
		cur.WriteRune(r)
		if r == '.' || r == '!' || r == '?' || r == '。' || r == '！' || r == '？' {
			s := strings.TrimSpace(cur.String())
			if len(s) >= 24 {
				out = append(out, s)
			}
			cur.Reset()
		}
	}
	if tail := strings.TrimSpace(cur.String()); len(tail) >= 24 {
		out = append(out, tail)
	}
	return out
}

func extractContentWords(sentence string) []string {
	var words []string
	seen := make(map[string]struct{})
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		w := strings.ToLower(cur.String())
		cur.Reset()
		if len([]rune(w)) < 4 {
			return
		}
		allDigits := true
		for _, r := range w {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			return
		}
		if _, stop := needleStopwords[w]; stop {
			return
		}
		if _, dup := seen[w]; dup {
			return
		}
		seen[w] = struct{}{}
		words = append(words, w)
	}
	for _, r := range sentence {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return words
}

func sampleContentWords(rng *rand.Rand, words []string, k int) []string {
	if len(words) <= k {
		return words
	}
	idxs := rng.Perm(len(words))[:k]
	slices.Sort(idxs)
	out := make([]string, k)
	for i, idx := range idxs {
		out[i] = words[idx]
	}
	return out
}

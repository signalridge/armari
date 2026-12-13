package search

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/vindex"
)

type paperFTSHit struct {
	paperID string
	addedAt int64
	bm25    float64
}

func escapeLikePattern(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// searchPaperIdentifiers matches citation-key exact/prefix (with optional leading "@"),
// exact DOI, and exact/versioned arXiv ID across the full library within candidates.
func (s *Searcher) searchPaperIdentifiers(
	ctx context.Context,
	terms []HighlightTerm,
	candidates candidateSet,
	excludePrivate bool,
	limit int,
) ([]paperFTSHit, error) {
	if len(terms) != 1 || limit <= 0 {
		return nil, nil
	}
	raw := strings.TrimSpace(terms[0].Text)
	if raw == "" {
		return nil, nil
	}
	clean := strings.TrimPrefix(raw, "@")
	clean = strings.TrimSpace(clean)
	if clean == "" || len([]rune(clean)) < 2 {
		return nil, nil
	}
	lower := strings.ToLower(clean)
	keyPrefix := escapeLikePattern(lower) + "%"
	arxivVersionPrefix := escapeLikePattern(lower) + "v%"
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.added_at,
			CASE
				WHEN LOWER(COALESCE(p.citation_key, '')) = ?
				  OR LOWER(COALESCE(p.doi, '')) = ?
				  OR LOWER(COALESCE(p.arxiv_id, '')) = ? THEN 0
				ELSE 1
			END AS exact_rank
		FROM papers p
		WHERE p.deleted_at IS NULL`+privClause+`
		  AND (
			LOWER(COALESCE(p.citation_key, '')) LIKE ? ESCAPE '\'
			OR LOWER(COALESCE(p.doi, '')) = ?
			OR LOWER(COALESCE(p.arxiv_id, '')) = ?
			OR LOWER(COALESCE(p.arxiv_id, '')) LIKE ? ESCAPE '\'
		  )
		ORDER BY exact_rank ASC, p.added_at DESC, p.id ASC`,
		lower, lower, lower, keyPrefix, lower, lower, arxivVersionPrefix,
	)
	if err != nil {
		return nil, fmt.Errorf("search: query paper identifiers: %w", err)
	}
	defer rows.Close()

	var hits []paperFTSHit
	for rows.Next() {
		var paperID string
		var addedAt int64
		var exactRank int
		if err := rows.Scan(&paperID, &addedAt, &exactRank); err != nil {
			return nil, fmt.Errorf("search: scan paper identifier: %w", err)
		}
		if !candidates.AllPapers {
			if _, ok := candidates.ByID[paperID]; !ok {
				continue
			}
		}
		score := -1000.0
		if exactRank > 0 {
			score = -500.0
		}
		hits = append(hits, paperFTSHit{
			paperID: paperID,
			addedAt: addedAt,
			bm25:    score,
		})
		if len(hits) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate paper identifiers: %w", err)
	}
	return hits, nil
}

func mergePaperMetaHits(identHits, ftsHits []paperFTSHit, limit int) []paperFTSHit {
	if len(identHits) == 0 {
		return ftsHits
	}
	out := make([]paperFTSHit, 0, min(len(identHits)+len(ftsHits), limit))
	seen := make(map[string]bool, len(identHits)+len(ftsHits))
	for _, h := range identHits {
		if !seen[h.paperID] {
			seen[h.paperID] = true
			out = append(out, h)
			if len(out) >= limit {
				return out
			}
		}
	}
	for _, h := range ftsHits {
		if !seen[h.paperID] {
			seen[h.paperID] = true
			out = append(out, h)
			if len(out) >= limit {
				return out
			}
		}
	}
	return out
}

func (s *Searcher) searchPaperFTS(ctx context.Context, matchExpr string, candidates candidateSet, excludePrivate bool, limit int) ([]paperFTSHit, error) {
	if candidates.AllPapers {
		privClause := ""
		if excludePrivate {
			privClause = " AND p.private = 0"
		}
		rows, err := s.db.QueryContext(ctx, `
			SELECT p.id, p.added_at, bm25(paper_fts) AS score
			FROM paper_fts
			JOIN papers p ON p.seq = paper_fts.rowid
			WHERE paper_fts MATCH ? AND p.deleted_at IS NULL`+privClause+`
			ORDER BY score ASC, p.added_at DESC, p.id ASC
			LIMIT ?`, matchExpr, limit)
		if err != nil {
			return nil, fmt.Errorf("search: query paper_fts: %w", err)
		}
		defer rows.Close()

		var hits []paperFTSHit
		for rows.Next() {
			var h paperFTSHit
			if err := rows.Scan(&h.paperID, &h.addedAt, &h.bm25); err != nil {
				return nil, fmt.Errorf("search: scan paper_fts: %w", err)
			}
			hits = append(hits, h)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("search: iterate paper_fts: %w", err)
		}
		return hits, nil
	}

	// Filtered: scan paper_fts matches and filter against candidateSeq map in Go
	// so complex filter subqueries are never re-evaluated per FTS match.
	rows, err := s.db.QueryContext(ctx,
		`SELECT rowid, bm25(paper_fts) FROM paper_fts WHERE paper_fts MATCH ?`,
		matchExpr,
	)
	if err != nil {
		return nil, fmt.Errorf("search: query filtered paper_fts: %w", err)
	}
	defer rows.Close()

	var hits []paperFTSHit
	for rows.Next() {
		var seq int64
		var score float64
		if err := rows.Scan(&seq, &score); err != nil {
			return nil, fmt.Errorf("search: scan filtered paper_fts: %w", err)
		}
		cand, ok := candidates.BySeq[seq]
		if !ok {
			continue
		}
		hits = append(hits, paperFTSHit{
			paperID: cand.ID,
			addedAt: cand.AddedAt,
			bm25:    score,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate filtered paper_fts: %w", err)
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].bm25 != hits[j].bm25 {
			return hits[i].bm25 < hits[j].bm25
		}
		if hits[i].addedAt != hits[j].addedAt {
			return hits[i].addedAt > hits[j].addedAt
		}
		return hits[i].paperID < hits[j].paperID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func compilePaperCombinedFTSSQL(expr ftsindex.Expr) (string, []any, error) {
	switch e := expr.(type) {
	case nil:
		return "", nil, nil
	case ftsindex.TermExpr:
		m, err := ftsindex.TryMatchExpr(ftsindex.TermExpr{
			Term: ftsindex.Term{
				Text:   e.Term.Text,
				Phrase: e.Term.Phrase,
			},
		})
		if err != nil || m == "" {
			return "", nil, nil
		}
		clause := `(p.seq IN (SELECT rowid FROM paper_fts WHERE paper_fts MATCH ?) OR EXISTS (SELECT 1 FROM chunks c WHERE c.paper_id = p.id AND c.id IN (SELECT rowid FROM chunk_fts WHERE chunk_fts MATCH ?)))`
		if e.Term.Negated {
			clause = "NOT " + clause
		}
		return clause, []any{m, m}, nil
	case ftsindex.NotExpr:
		childSQL, childArgs, err := compilePaperCombinedFTSSQL(e.Child)
		if err != nil || childSQL == "" {
			return "", nil, err
		}
		return "NOT (" + childSQL + ")", childArgs, nil
	case ftsindex.AndExpr:
		lSQL, lArgs, err := compilePaperCombinedFTSSQL(e.Left)
		if err != nil {
			return "", nil, err
		}
		rSQL, rArgs, err := compilePaperCombinedFTSSQL(e.Right)
		if err != nil {
			return "", nil, err
		}
		if lSQL == "" {
			return rSQL, rArgs, nil
		}
		if rSQL == "" {
			return lSQL, lArgs, nil
		}
		return "(" + lSQL + " AND " + rSQL + ")", append(lArgs, rArgs...), nil
	case ftsindex.OrExpr:
		lSQL, lArgs, err := compilePaperCombinedFTSSQL(e.Left)
		if err != nil {
			return "", nil, err
		}
		rSQL, rArgs, err := compilePaperCombinedFTSSQL(e.Right)
		if err != nil {
			return "", nil, err
		}
		if lSQL == "" {
			return rSQL, rArgs, nil
		}
		if rSQL == "" {
			return lSQL, lArgs, nil
		}
		return "(" + lSQL + " OR " + rSQL + ")", append(lArgs, rArgs...), nil
	default:
		return "", nil, nil
	}
}

func (s *Searcher) searchPaperFTSSQL(ctx context.Context, expr ftsindex.Expr, candidates candidateSet, excludePrivate bool, limit int) ([]paperFTSHit, error) {
	where, args, err := compilePaperCombinedFTSSQL(expr)
	if err != nil || where == "" {
		return nil, err
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	querySQL := `SELECT p.id, p.added_at FROM papers p WHERE p.deleted_at IS NULL` + privClause + ` AND (` + where + `) ORDER BY p.added_at DESC, p.id ASC`
	if candidates.AllPapers {
		querySQL += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("search: query paper_fts fallback SQL: %w", err)
	}
	defer rows.Close()

	var hits []paperFTSHit
	for rows.Next() {
		var h paperFTSHit
		if err := rows.Scan(&h.paperID, &h.addedAt); err != nil {
			return nil, fmt.Errorf("search: scan paper_fts fallback SQL: %w", err)
		}
		if !candidates.AllPapers {
			if _, ok := candidates.ByID[h.paperID]; !ok {
				continue
			}
		}
		hits = append(hits, h)
		if len(hits) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate paper_fts fallback SQL: %w", err)
	}
	return hits, nil
}

func (s *Searcher) filterPaperIDsByCombinedFTSSQL(ctx context.Context, paperIDs []string, expr ftsindex.Expr, excludePrivate bool) (map[string]bool, error) {
	allowed := make(map[string]bool, len(paperIDs))
	where, ftsArgs, err := compilePaperCombinedFTSSQL(expr)
	if err != nil {
		return nil, err
	}
	if where == "" {
		return s.filterVisiblePaperIDs(ctx, paperIDs, excludePrivate)
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	ph := make([]string, len(paperIDs))
	args := make([]any, 0, len(paperIDs)+len(ftsArgs))
	for i, id := range paperIDs {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, ftsArgs...)
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.id FROM papers p WHERE p.id IN (`+strings.Join(ph, ",")+`) AND p.deleted_at IS NULL`+privClause+` AND (`+where+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("search: filter papers by FTS boolean predicate: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("search: scan filtered paper id: %w", err)
		}
		allowed[id] = true
	}
	return allowed, rows.Err()
}

func (s *Searcher) searchChunkFTSSQL(ctx context.Context, expr ftsindex.Expr, allow *vindex.Bitmap, excludePrivate bool, limit int) ([]int64, error) {
	where, args, err := ftsindex.CompileSQL(expr, "chunk_fts", "c.id")
	if err != nil || where == "" {
		return nil, err
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	querySQL := `
		SELECT c.id
		FROM chunks c
		JOIN papers p ON p.id = c.paper_id
		WHERE p.deleted_at IS NULL` + privClause + ` AND (` + where + `)
		ORDER BY p.added_at DESC, c.ordinal ASC, c.id ASC`
	if allow == nil {
		querySQL += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("search: query chunk_fts fallback SQL: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("search: scan chunk_fts fallback SQL: %w", err)
		}
		if allow != nil && !allow.Contains(id) {
			continue
		}
		ids = append(ids, id)
		if len(ids) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate chunk_fts fallback SQL: %w", err)
	}
	return ids, nil
}

func (s *Searcher) filterChunkIDsByFTSSQL(ctx context.Context, chunkIDs []int64, expr ftsindex.Expr, excludePrivate bool) ([]int64, error) {
	where, ftsArgs, err := ftsindex.CompileSQL(expr, "chunk_fts", "c.id")
	if err != nil || where == "" {
		return chunkIDs, err
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	ph := make([]string, len(chunkIDs))
	args := make([]any, 0, len(chunkIDs)+len(ftsArgs))
	for i, id := range chunkIDs {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, ftsArgs...)
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.id FROM chunks c JOIN papers p ON p.id = c.paper_id WHERE c.id IN (`+strings.Join(ph, ",")+`) AND p.deleted_at IS NULL`+privClause+` AND (`+where+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("search: filter semantic chunks by FTS predicate: %w", err)
	}
	defer rows.Close()
	allowed := make(map[int64]bool, len(chunkIDs))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("search: scan filtered semantic chunk id: %w", err)
		}
		allowed[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]int64, 0, len(allowed))
	for _, id := range chunkIDs {
		if allowed[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

type fusedPassage struct {
	chunkID       int64
	paperID       string
	paperTitle    string
	paperPrivate  bool
	addedAt       int64
	ordinal       int
	kind          string
	sectionPath   string
	text          string
	tokenCount    int
	pageStart     sql.NullInt64
	rects         sql.NullString
	attachmentID  sql.NullString
	locatorSHA256 string
	score         float64
}

func (s *Searcher) retrievePassages(
	ctx context.Context,
	pq parsedQuery,
	candidates candidateSet,
	excludePrivate bool,
	disableKeyword bool,
	disableSemantic bool,
) ([]fusedPassage, bool, string, error) {
	var allowBitmap *vindex.Bitmap
	if !candidates.AllPapers {
		var err error
		allowBitmap, err = s.buildAllowBitmap(ctx, candidates)
		if err != nil {
			return nil, false, "", err
		}
		if allowBitmap.IsEmpty() {
			semAvail, degraded := s.initialSemanticStatus(ctx, disableSemantic)
			return nil, semAvail, degraded, nil
		}
	}

	// 1. Keyword chunk path.
	var kwChunkIDs []int64
	if !disableKeyword {
		var err error
		if pq.MatchExpr != "" {
			kwChunkIDs, err = s.searchChunkFTS(ctx, pq.MatchExpr, allowBitmap, topKPerPath)
		} else if pq.UseFTSSQL {
			kwChunkIDs, err = s.searchChunkFTSSQL(ctx, pq.FTSExpr, allowBitmap, excludePrivate, topKPerPath)
		}
		if err != nil {
			return nil, false, "", err
		}
	}

	// 2. Semantic chunk path.
	semAvail, degraded := s.initialSemanticStatus(ctx, disableSemantic)
	var vecChunkIDs []int64
	if !disableSemantic && s.embedder != nil && pq.SemanticText != "" {
		qVec, err := s.embedder.EmbedQuery(ctx, pq.SemanticText)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, "", ctx.Err()
			}
			semAvail = false
			degraded = fmt.Sprintf("embedding 服务不可用，已退化为关键词检索: %v", err)
			if s.semanticStatusFn != nil {
				if _, reason := s.semanticStatusFn(ctx, true); reason != "" {
					degraded = reason
				}
			}
		} else {
			if err := s.syncVectorIndex(ctx, s.embedder.ModelID()); err != nil {
				if ctx.Err() != nil {
					return nil, false, "", ctx.Err()
				}
				semAvail = false
				degraded = fmt.Sprintf("向量索引加载失败，已退化为关键词检索: %v", err)
			} else {
				qInt8 := embed.QuantizeInt8(qVec)
				hits, err := s.vindex.Search(qInt8, topKPerPath, allowBitmap)
				if err != nil {
					semAvail = false
					degraded = fmt.Sprintf("向量检索失败，已退化为关键词检索: %v", err)
				} else {
					vecChunkIDs = make([]int64, len(hits))
					for i, h := range hits {
						vecChunkIDs[i] = h.ID
					}
					if pq.HasNegation && pq.FTSExpr != nil && len(vecChunkIDs) > 0 {
						filtered, ferr := s.filterChunkIDsByFTSSQL(ctx, vecChunkIDs, pq.FTSExpr, excludePrivate)
						if ferr != nil {
							return nil, false, "", ferr
						}
						vecChunkIDs = filtered
					}
				}
			}
		}
	}

	if len(kwChunkIDs) == 0 && len(vecChunkIDs) == 0 {
		return nil, semAvail, degraded, nil
	}

	// 3. RRF fusion of chunk IDs .
	scores, allIDs := fuseRRF(kwChunkIDs, vecChunkIDs)

	hydrated, err := s.loadChunks(ctx, allIDs, candidates, excludePrivate)
	if err != nil {
		return nil, false, "", err
	}
	for i := range hydrated {
		hydrated[i].score = scores[hydrated[i].chunkID]
	}

	sort.Slice(hydrated, func(i, j int) bool {
		if hydrated[i].score != hydrated[j].score {
			return hydrated[i].score > hydrated[j].score
		}
		if hydrated[i].addedAt != hydrated[j].addedAt {
			return hydrated[i].addedAt > hydrated[j].addedAt
		}
		if hydrated[i].ordinal != hydrated[j].ordinal {
			return hydrated[i].ordinal < hydrated[j].ordinal
		}
		return hydrated[i].chunkID < hydrated[j].chunkID
	})

	if s.reranker != nil && !disableSemantic && pq.SemanticText != "" && len(hydrated) > 1 {
		var rErr error
		degraded, rErr = s.applyRerank(ctx, pq.SemanticText, hydrated, degraded)
		if rErr != nil {
			return nil, false, "", rErr
		}
	}

	return hydrated, semAvail, degraded, nil
}

// applyRerank reorders up to the top-K (default 10, cap 30) RRF-fused candidate
// passages using the configured built-in or remote cross-encoder reranker (spec.md §9.2).
// Reranker relevance scores are NEVER mixed with RRF fusion scores: each passage
// retains its fused score and slice order is the authoritative post-rerank order.
func (s *Searcher) applyRerank(ctx context.Context, query string, hydrated []fusedPassage, degraded string) (string, error) {
	k := clampRerankTopK(s.rerankTopK)
	if k > len(hydrated) {
		k = len(hydrated)
	}
	if k <= 1 {
		return degraded, nil
	}

	// Never send private paper passages to a non-loopback (remote) reranker (spec.md §13.3).
	if loc, ok := s.reranker.(LocalityReporter); ok && !loc.IsLoopback() {
		for i := 0; i < k; i++ {
			if hydrated[i].paperPrivate {
				return degraded, nil
			}
		}
	}

	docs := make([]string, k)
	for i := 0; i < k; i++ {
		docs[i] = embed.FormatChunkInput(hydrated[i].paperTitle, hydrated[i].sectionPath, hydrated[i].text)
	}
	rScores, err := s.reranker.Rerank(ctx, query, docs)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return degraded, ctx.Err()
		}
		if degraded == "" {
			degraded = fmt.Sprintf("rerank 服务不可用，已回退为混合检索排序: %v", err)
		}
		// Fail open on runtime reranker errors so search still returns RRF-fused candidates.
		return degraded, nil
	}
	if len(rScores) != k {
		return degraded, nil
	}

	type rerankEntry struct {
		origIdx int
		score   float64
		passage fusedPassage
	}
	entries := make([]rerankEntry, k)
	for i := 0; i < k; i++ {
		entries[i] = rerankEntry{
			origIdx: i,
			score:   rScores[i],
			passage: hydrated[i],
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].score != entries[j].score {
			return entries[i].score > entries[j].score
		}
		return entries[i].origIdx < entries[j].origIdx
	})

	for rank, entry := range entries {
		hydrated[rank] = entry.passage
	}
	return degraded, nil
}

type rawFTSChunk struct {
	id   int64
	bm25 float64
}

func (s *Searcher) searchChunkFTS(ctx context.Context, matchExpr string, allow *vindex.Bitmap, limit int) ([]int64, error) {
	if allow == nil {
		// Unfiltered: fetch slightly past limit to check exact BM25 ties cleanly,
		// or fast-path LIMIT when no tie at cutoff.
		rows, err := s.db.QueryContext(ctx, `
			SELECT rowid, bm25(chunk_fts) AS score
			FROM chunk_fts
			WHERE chunk_fts MATCH ?
			ORDER BY score ASC, rowid ASC
			LIMIT ?`, matchExpr, limit+64)
		if err != nil {
			return nil, fmt.Errorf("search: query chunk_fts: %w", err)
		}
		defer rows.Close()

		var raw []rawFTSChunk
		for rows.Next() {
			var r rawFTSChunk
			if err := rows.Scan(&r.id, &r.bm25); err != nil {
				return nil, fmt.Errorf("search: scan chunk_fts: %w", err)
			}
			raw = append(raw, r)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("search: iterate chunk_fts: %w", err)
		}
		return s.resolveChunkFTSTies(ctx, raw, limit)
	}

	// Filtered: stream (rowid, bm25) from FTS5 without SQL sort or join,
	// filter against allow bitmap, and keep top-k in a bounded heap.
	rows, err := s.db.QueryContext(ctx,
		`SELECT rowid, bm25(chunk_fts) FROM chunk_fts WHERE chunk_fts MATCH ?`,
		matchExpr,
	)
	if err != nil {
		return nil, fmt.Errorf("search: query filtered chunk_fts: %w", err)
	}
	defer rows.Close()

	h := make(ftsMinHeap, 0, limit)
	for rows.Next() {
		var id int64
		var score float64
		if err := rows.Scan(&id, &score); err != nil {
			return nil, fmt.Errorf("search: scan filtered chunk_fts: %w", err)
		}
		if !allow.Contains(id) {
			continue
		}
		h.pushTopK(rawFTSChunk{id: id, bm25: score}, limit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate filtered chunk_fts: %w", err)
	}

	raw := h.drainAsc()
	return s.resolveChunkFTSTies(ctx, raw, limit)
}

// resolveChunkFTSTies trims raw to limit, using deterministic (added_at DESC, ordinal ASC, id ASC)
// only if multiple chunks share the exact cutoff BM25 score.
func (s *Searcher) resolveChunkFTSTies(ctx context.Context, raw []rawFTSChunk, limit int) ([]int64, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) <= limit {
		// Still check if ties exist among returned items? No, within top limit all items are included
		// and exact rank order among tied BM25 items should also be deterministic.
	}

	// Check if there are any equal adjacent BM25 scores; if not, avoid extra SQL lookup.
	hasTies := false
	for i := 1; i < len(raw); i++ {
		if raw[i].bm25 == raw[i-1].bm25 {
			hasTies = true
			break
		}
	}
	if !hasTies {
		n := min(len(raw), limit)
		out := make([]int64, n)
		for i := 0; i < n; i++ {
			out[i] = raw[i].id
		}
		return out, nil
	}

	// Hydrate (added_at, ordinal) for deterministic tie breaking.
	ids := make([]int64, len(raw))
	for i, r := range raw {
		ids[i] = r.id
	}
	orderMeta, err := s.loadChunkSortMeta(ctx, ids)
	if err != nil {
		return nil, err
	}

	sort.Slice(raw, func(i, j int) bool {
		if raw[i].bm25 != raw[j].bm25 {
			return raw[i].bm25 < raw[j].bm25
		}
		mi, oki := orderMeta[raw[i].id]
		mj, okj := orderMeta[raw[j].id]
		if oki && okj {
			if mi.addedAt != mj.addedAt {
				return mi.addedAt > mj.addedAt
			}
			if mi.ordinal != mj.ordinal {
				return mi.ordinal < mj.ordinal
			}
		}
		return raw[i].id < raw[j].id
	})

	n := min(len(raw), limit)
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		out[i] = raw[i].id
	}
	return out, nil
}

// ftsMinHeap keeps the k best (smallest/most-negative bm25) items, with the worst
// item (largest bm25, or larger ID on ties) at index 0.
type ftsMinHeap []rawFTSChunk

func ftsWorse(a, b rawFTSChunk) bool {
	return a.bm25 > b.bm25 || (a.bm25 == b.bm25 && a.id > b.id)
}

func (h *ftsMinHeap) pushTopK(item rawFTSChunk, k int) {
	if k <= 0 {
		return
	}
	if len(*h) < k {
		*h = append(*h, item)
		h.siftUp(len(*h) - 1)
		return
	}
	if ftsWorse((*h)[0], item) {
		(*h)[0] = item
		h.siftDown(0)
	}
}

func (h ftsMinHeap) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !ftsWorse(h[i], h[p]) {
			break
		}
		h[i], h[p] = h[p], h[i]
		i = p
	}
}

func (h ftsMinHeap) siftDown(i int) {
	n := len(h)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		worst := left
		if right := left + 1; right < n && ftsWorse(h[right], h[left]) {
			worst = right
		}
		if !ftsWorse(h[worst], h[i]) {
			break
		}
		h[i], h[worst] = h[worst], h[i]
		i = worst
	}
}

func (h ftsMinHeap) drainAsc() []rawFTSChunk {
	n := len(h)
	if n == 0 {
		return nil
	}
	out := make([]rawFTSChunk, n)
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

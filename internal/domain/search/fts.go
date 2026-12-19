package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/vindex"
)

type paperRankHit struct {
	paperID string
	addedAt int64
	score   float64 // FTS5 bm25 (lower/more-negative is better) or vector score (higher is better)
}

// isSemanticEnabled reports whether paper-level semantic search is enabled in
// library settings (settings['indexing.semantic_enabled']). Defaults to true
// when the key is absent so fresh/in-memory test DBs keep semantic search active.
func (s *Searcher) isSemanticEnabled(ctx context.Context) bool {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'indexing.semantic_enabled'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return true
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	var b bool
	if err := json.Unmarshal([]byte(raw), &b); err == nil {
		return b
	}
	return !strings.EqualFold(raw, "false") && raw != "0"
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
) ([]paperRankHit, error) {
	if len(terms) != 1 || limit <= 0 {
		return nil, nil
	}
	raw := strings.TrimSpace(terms[0].Text)
	if raw == "" {
		return nil, nil
	}
	clean := strings.TrimSpace(strings.TrimPrefix(raw, "@"))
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

	var hits []paperRankHit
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
		hits = append(hits, paperRankHit{
			paperID: paperID,
			addedAt: addedAt,
			score:   score,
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

func mergePaperMetaHits(identHits, ftsHits []paperRankHit, limit int) []paperRankHit {
	if len(identHits) == 0 {
		return ftsHits
	}
	out := make([]paperRankHit, 0, min(len(identHits)+len(ftsHits), limit))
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

// searchPaperFTS queries paper_fts with weighted BM25 (title:8, creators:4,
// abstract:5, venue:2, tags:3, notes/annotations:3) inside a MATERIALIZED CTE
// so SQLite always drives from the FTS5 index first and always enforces
// deleted_at IS NULL and ExcludePrivate (Spec §5.3).
func (s *Searcher) searchPaperFTS(ctx context.Context, matchExpr string, candidates candidateSet, excludePrivate bool, limit int) ([]paperRankHit, error) {
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}

	if candidates.AllPapers {
		rows, err := s.db.QueryContext(ctx, `
			WITH h AS MATERIALIZED (
				SELECT rowid, bm25(paper_fts, 8.0, 4.0, 5.0, 2.0, 3.0, 3.0) AS score
				FROM paper_fts
				WHERE paper_fts MATCH ?
			)
			SELECT p.id, p.added_at, h.score
			FROM h
			JOIN papers p ON p.seq = h.rowid
			WHERE p.deleted_at IS NULL`+privClause+`
			ORDER BY h.score ASC, p.added_at DESC, p.id ASC
			LIMIT ?`, matchExpr, limit)
		if err != nil {
			return nil, fmt.Errorf("search: query paper_fts: %w", err)
		}
		defer rows.Close()

		var hits []paperRankHit
		for rows.Next() {
			var h paperRankHit
			if err := rows.Scan(&h.paperID, &h.addedAt, &h.score); err != nil {
				return nil, fmt.Errorf("search: scan paper_fts: %w", err)
			}
			hits = append(hits, h)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("search: iterate paper_fts: %w", err)
		}
		return hits, nil
	}

	// Filtered: materialize FTS matches first, join papers for deleted/private
	// safety, and filter against candidateSeq map in Go without inner LIMIT.
	rows, err := s.db.QueryContext(ctx, `
		WITH h AS MATERIALIZED (
			SELECT rowid, bm25(paper_fts, 8.0, 4.0, 5.0, 2.0, 3.0, 3.0) AS score
			FROM paper_fts
			WHERE paper_fts MATCH ?
		)
		SELECT p.seq, p.id, p.added_at, h.score
		FROM h
		JOIN papers p ON p.seq = h.rowid
		WHERE p.deleted_at IS NULL`+privClause, matchExpr)
	if err != nil {
		return nil, fmt.Errorf("search: query filtered paper_fts: %w", err)
	}
	defer rows.Close()

	var hits []paperRankHit
	for rows.Next() {
		var seq int64
		var h paperRankHit
		if err := rows.Scan(&seq, &h.paperID, &h.addedAt, &h.score); err != nil {
			return nil, fmt.Errorf("search: scan filtered paper_fts: %w", err)
		}
		if _, ok := candidates.BySeq[seq]; !ok {
			continue
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate filtered paper_fts: %w", err)
	}

	sortFTSHitsAsc(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// searchBodyFTS queries paper_body_fts (one row per PDF attachment) on s.bodyDB.
// Per Opus Audit Fix #1 & Spec §5.3, it ALWAYS uses a MATERIALIZED CTE joined
// with paper_docs + papers enforcing status='ok', deleted_at IS NULL, and
// ExcludePrivate so trashed/private papers never occupy Top-200 slots or leak.
func (s *Searcher) searchBodyFTS(ctx context.Context, matchExpr string, candidates candidateSet, excludePrivate bool, limit int) ([]paperRankHit, error) {
	if matchExpr == "" || limit <= 0 {
		return nil, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}

	db := s.bodyDB
	if db == nil {
		db = s.db
	}

	if candidates.AllPapers {
		// Fetch slightly past limit so multi-attachment papers deduplicate cleanly.
		fetchLimit := limit + 64
		rows, err := db.QueryContext(ctx, `
			WITH h AS MATERIALIZED (
				SELECT rowid, rank AS score
				FROM paper_body_fts
				WHERE paper_body_fts MATCH ?
			)
			SELECT p.id, p.added_at, h.score
			FROM h
			JOIN paper_docs d ON d.seq = h.rowid
			JOIN papers p ON p.id = d.paper_id
			WHERE d.status = 'ok' AND p.deleted_at IS NULL`+privClause+`
			ORDER BY h.score ASC, p.added_at DESC, p.id ASC
			LIMIT ?`, matchExpr, fetchLimit)
		if err != nil {
			return nil, fmt.Errorf("search: query paper_body_fts: %w", err)
		}
		defer rows.Close()

		hits := make([]paperRankHit, 0, min(limit, 64))
		seen := make(map[string]struct{}, limit)
		for rows.Next() {
			var h paperRankHit
			if err := rows.Scan(&h.paperID, &h.addedAt, &h.score); err != nil {
				return nil, fmt.Errorf("search: scan paper_body_fts: %w", err)
			}
			if _, dup := seen[h.paperID]; dup {
				continue
			}
			seen[h.paperID] = struct{}{}
			hits = append(hits, h)
			if len(hits) >= limit {
				break
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("search: iterate paper_body_fts: %w", err)
		}
		return hits, nil
	}

	// Filtered: materialize FTS hits, join paper_docs + papers without inner LIMIT,
	// filter against candidates.BySeq, and keep best attachment score per paper.
	rows, err := db.QueryContext(ctx, `
		WITH h AS MATERIALIZED (
			SELECT rowid, rank AS score
			FROM paper_body_fts
			WHERE paper_body_fts MATCH ?
		)
		SELECT p.seq, p.id, p.added_at, h.score
		FROM h
		JOIN paper_docs d ON d.seq = h.rowid
		JOIN papers p ON p.id = d.paper_id
		WHERE d.status = 'ok' AND p.deleted_at IS NULL`+privClause, matchExpr)
	if err != nil {
		return nil, fmt.Errorf("search: query filtered paper_body_fts: %w", err)
	}
	defer rows.Close()

	bestByPaper := make(map[string]paperRankHit)
	for rows.Next() {
		var seq int64
		var h paperRankHit
		if err := rows.Scan(&seq, &h.paperID, &h.addedAt, &h.score); err != nil {
			return nil, fmt.Errorf("search: scan filtered paper_body_fts: %w", err)
		}
		if _, ok := candidates.BySeq[seq]; !ok {
			continue
		}
		if cur, exists := bestByPaper[h.paperID]; !exists || h.score < cur.score {
			bestByPaper[h.paperID] = h
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate filtered paper_body_fts: %w", err)
	}

	hits := make([]paperRankHit, 0, len(bestByPaper))
	for _, h := range bestByPaper {
		hits = append(hits, h)
	}
	sortFTSHitsAsc(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func sortFTSHitsAsc(hits []paperRankHit) {
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score < hits[j].score
		}
		if hits[i].addedAt != hits[j].addedAt {
			return hits[i].addedAt > hits[j].addedAt
		}
		return hits[i].paperID < hits[j].paperID
	})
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
		clause := `(p.seq IN (SELECT rowid FROM paper_fts WHERE paper_fts MATCH ?) OR EXISTS (SELECT 1 FROM paper_docs d WHERE d.paper_id = p.id AND d.status = 'ok' AND d.seq IN (SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ?)))`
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

func (s *Searcher) searchPaperFTSSQL(ctx context.Context, expr ftsindex.Expr, candidates candidateSet, excludePrivate bool, limit int) ([]paperRankHit, error) {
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

	var hits []paperRankHit
	for rows.Next() {
		var h paperRankHit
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
	if len(paperIDs) == 0 {
		return allowed, nil
	}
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
	const batchSize = 400
	for start := 0; start < len(paperIDs); start += batchSize {
		end := min(start+batchSize, len(paperIDs))
		part := paperIDs[start:end]
		ph := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, 0, len(part)+len(ftsArgs))
		for _, id := range part {
			args = append(args, id)
		}
		args = append(args, ftsArgs...)
		rows, err := s.db.QueryContext(ctx,
			`SELECT p.id FROM papers p WHERE p.id IN (`+ph+`) AND p.deleted_at IS NULL`+privClause+` AND (`+where+`)`,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("search: filter papers by FTS boolean predicate: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan filtered paper id: %w", err)
			}
			allowed[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return allowed, nil
}

// buildPaperAllowBitmap builds a paper_seq allow bitmap in O(N) with zero SQL queries.
func buildPaperAllowBitmap(candidates candidateSet) *vindex.Bitmap {
	if candidates.AllPapers {
		return nil
	}
	bm := vindex.NewBitmap()
	for _, p := range candidates.Papers {
		bm.Add(p.Seq)
	}
	return bm
}

// searchPaperVec runs paper-level semantic search against paper_embeddings
// keyed by papers.seq.
func (s *Searcher) searchPaperVec(
	ctx context.Context,
	semanticText string,
	candidates candidateSet,
	excludePrivate bool,
	disableSemantic bool,
	semanticEnabled bool,
) ([]paperRankHit, bool, string, error) {
	semAvail, degraded := s.initialSemanticStatus(ctx, disableSemantic, semanticEnabled)
	if disableSemantic || !semanticEnabled || s.embedder == nil || strings.TrimSpace(semanticText) == "" {
		return nil, semAvail, degraded, nil
	}

	qVec, err := s.embedder.EmbedQuery(ctx, semanticText)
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
		return nil, semAvail, degraded, nil
	}

	if err := s.syncVectorIndex(ctx, s.embedder.ModelID()); err != nil {
		if ctx.Err() != nil {
			return nil, false, "", ctx.Err()
		}
		semAvail = false
		degraded = fmt.Sprintf("向量索引加载失败，已退化为关键词检索: %v", err)
		return nil, semAvail, degraded, nil
	}

	allow := buildPaperAllowBitmap(candidates)
	qInt8 := embed.QuantizeInt8(qVec)
	vecHits, err := s.vindex.Search(qInt8, topKPerPath, allow)
	if err != nil {
		semAvail = false
		degraded = fmt.Sprintf("向量检索失败，已退化为关键词检索: %v", err)
		return nil, semAvail, degraded, nil
	}
	if len(vecHits) == 0 {
		return nil, semAvail, degraded, nil
	}

	// Resolve paper.seq -> (paperID, addedAt).
	if !candidates.AllPapers {
		out := make([]paperRankHit, 0, len(vecHits))
		for _, vh := range vecHits {
			if c, ok := candidates.BySeq[vh.ID]; ok {
				out = append(out, paperRankHit{
					paperID: c.ID,
					addedAt: c.AddedAt,
					score:   vh.Score,
				})
			}
		}
		return out, semAvail, degraded, nil
	}

	seqs := make([]int64, len(vecHits))
	for i, vh := range vecHits {
		seqs[i] = vh.ID
	}
	bySeq, err := s.lookupPapersBySeq(ctx, seqs, excludePrivate)
	if err != nil {
		return nil, false, "", err
	}
	out := make([]paperRankHit, 0, len(vecHits))
	for _, vh := range vecHits {
		if info, ok := bySeq[vh.ID]; ok {
			out = append(out, paperRankHit{
				paperID: info.ID,
				addedAt: info.AddedAt,
				score:   vh.Score,
			})
		}
	}
	return out, semAvail, degraded, nil
}

type l1LegResult struct {
	metaHits     []paperRankHit
	bodyANDHits  []paperRankHit
	bodyNEARHits []paperRankHit
	vecHits      []paperRankHit
	semAvail     bool
	degraded     string
}

// runL1Parallel executes the four L1 recall legs (meta, body-AND, body-NEAR, vec)
// in parallel goroutines (Spec §5.3).
func (s *Searcher) runL1Parallel(
	ctx context.Context,
	pq parsedQuery,
	candidates candidateSet,
	excludePrivate bool,
	disableKeyword bool,
	disableSemantic bool,
	semanticEnabled bool,
	allowOrFallback bool,
	minBodyCount int,
) (l1LegResult, error) {
	var (
		res     l1LegResult
		metaErr error
		andErr  error
		nearErr error
		vecErr  error
		wg      sync.WaitGroup
	)

	// Leg 1: meta (identifier exact/prefix + weighted paper_fts).
	if !disableKeyword && (pq.MatchExpr != "" || pq.UseFTSSQL || (pq.BareTermOnly && len(pq.IdentifierTerms) > 0)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var identHits []paperRankHit
			if pq.BareTermOnly {
				identHits, metaErr = s.searchPaperIdentifiers(ctx, pq.IdentifierTerms, candidates, excludePrivate, topKPerPath)
				if metaErr != nil {
					return
				}
			}
			var ftsHits []paperRankHit
			if pq.MatchExpr != "" {
				ftsHits, metaErr = s.searchPaperFTS(ctx, pq.MatchExpr, candidates, excludePrivate, topKPerPath)
			} else if pq.UseFTSSQL {
				ftsHits, metaErr = s.searchPaperFTSSQL(ctx, pq.FTSExpr, candidates, excludePrivate, topKPerPath)
			}
			if metaErr != nil {
				return
			}
			res.metaHits = mergePaperMetaHits(identHits, ftsHits, topKPerPath)
		}()
	}

	// Leg 2: body-AND on paper_body_fts (dedicated read conn 1).
	if !disableKeyword && pq.MatchExpr != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res.bodyANDHits, andErr = s.searchBodyFTS(ctx, pq.MatchExpr, candidates, excludePrivate, topKPerPath)
		}()
	}

	// Leg 3: body-NEAR(150) on paper_body_fts (dedicated read conn 2), skipped
	// cleanly when BuildNearQuery returns false (e.g. single term, CJK OR, NOT).
	if !disableKeyword && pq.FTSExpr != nil {
		if nearExpr, ok := ftsindex.BuildNearQuery(pq.FTSExpr, defaultNearDistance); ok {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res.bodyNEARHits, nearErr = s.searchBodyFTS(ctx, nearExpr, candidates, excludePrivate, topKPerPath)
			}()
		}
	}

	// Leg 4: paper-level vector search (optional).
	wg.Add(1)
	go func() {
		defer wg.Done()
		res.vecHits, res.semAvail, res.degraded, vecErr = s.searchPaperVec(
			ctx, pq.SemanticText, candidates, excludePrivate, disableSemantic, semanticEnabled,
		)
	}()

	wg.Wait()

	for _, err := range []error{metaErr, andErr, nearErr, vecErr} {
		if err != nil {
			return l1LegResult{}, err
		}
	}

	// Optional relaxed OR fallback when AND ∪ NEAR returns fewer than minBodyCount papers.
	if allowOrFallback && !disableKeyword && pq.FTSExpr != nil {
		seen := make(map[string]struct{}, len(res.bodyANDHits)+len(res.bodyNEARHits))
		for _, h := range res.bodyANDHits {
			seen[h.paperID] = struct{}{}
		}
		for _, h := range res.bodyNEARHits {
			seen[h.paperID] = struct{}{}
		}
		if len(seen) < minBodyCount {
			if orExpr, ok := ftsindex.BuildOrQuery(pq.FTSExpr); ok {
				orHits, err := s.searchBodyFTS(ctx, orExpr, candidates, excludePrivate, topKPerPath)
				if err != nil {
					return l1LegResult{}, err
				}
				for _, h := range orHits {
					if _, dup := seen[h.paperID]; !dup {
						seen[h.paperID] = struct{}{}
						res.bodyANDHits = append(res.bodyANDHits, h)
						if len(res.bodyANDHits) >= topKPerPath {
							break
						}
					}
				}
			}
		}
	}

	return res, nil
}

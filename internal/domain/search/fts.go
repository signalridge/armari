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
	"github.com/signalridge/armari/internal/domain/ident"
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

// searchPaperIdentifiers matches citation-key exact/prefix (with optional leading "@"),
// exact normalized DOI, and exact/versioned normalized arXiv ID across the library
// using indexed lookups (P2-17), returning both ranked hits and exact-match paper IDs
// for direct top-of-results pinning (P1-3).
func (s *Searcher) searchPaperIdentifiers(
	ctx context.Context,
	terms []HighlightTerm,
	candidates candidateSet,
	excludePrivate bool,
	limit int,
) (hits []paperRankHit, exactIDs []string, err error) {
	if len(terms) != 1 || limit <= 0 {
		return nil, nil, nil
	}
	raw := strings.TrimSpace(terms[0].Text)
	if raw == "" {
		return nil, nil, nil
	}
	clean := strings.TrimSpace(strings.TrimPrefix(raw, "@"))
	if clean == "" || len([]rune(clean)) < 2 {
		return nil, nil, nil
	}
	lower := strings.ToLower(clean)
	normDOI, okDOI := ident.NormalizeDOI(clean)
	if !okDOI || normDOI == "" {
		normDOI = lower
	}
	normArXiv, arxivVer, okArXiv := ident.NormalizeArXiv(clean)
	if !okArXiv || normArXiv == "" {
		normArXiv = lower
	}
	normArXivVersioned := normArXiv
	if arxivVer != "" {
		normArXivVersioned = normArXiv + arxivVer
	}
	// Prefix range bounds for B-tree index scan on citation_key and arxiv_id.
	keyRangeEnd := clean + "\uffff"
	lowerKeyRangeEnd := lower + "\uffff"
	arxivVStart := normArXiv + "v"
	arxivVEnd := normArXiv + "v\uffff"

	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}

	// Small candidate scope: query scoped papers directly by primary key and
	// match in Go so global LIMIT never truncates prefix hits (e.g. wang20 with --ids).
	if !candidates.AllPapers {
		if len(candidates.Papers) == 0 {
			return nil, nil, nil
		}
		if len(candidates.Papers) <= maxInlinePaperIDs {
			ph := strings.Repeat("?,", len(candidates.Papers)-1) + "?"
			args := make([]any, 0, len(candidates.Papers))
			for _, pc := range candidates.Papers {
				args = append(args, pc.ID)
			}
			rows, qErr := s.db.QueryContext(ctx, `
				SELECT p.id, p.added_at, COALESCE(p.citation_key, ''), COALESCE(p.doi, ''), COALESCE(p.arxiv_id, '')
				FROM papers p
				WHERE p.id IN (`+ph+`) AND p.deleted_at IS NULL`+privClause, args...)
			if qErr != nil {
				return nil, nil, fmt.Errorf("search: query scoped paper identifiers: %w", qErr)
			}
			defer rows.Close()

			type scopedIdentMatch struct {
				paperID   string
				addedAt   int64
				exactRank int
			}
			var matched []scopedIdentMatch
			arxivVPrefix := normArXiv + "v"
			for rows.Next() {
				var id, citekey, doi, arxiv string
				var addedAt int64
				if err := rows.Scan(&id, &addedAt, &citekey, &doi, &arxiv); err != nil {
					return nil, nil, fmt.Errorf("search: scan scoped paper identifier: %w", err)
				}
				exact := (citekey != "" && (citekey == clean || citekey == lower)) ||
					(doi != "" && (doi == normDOI || doi == clean)) ||
					(arxiv != "" && (arxiv == normArXiv || arxiv == normArXivVersioned || arxiv == clean))
				if exact {
					matched = append(matched, scopedIdentMatch{paperID: id, addedAt: addedAt, exactRank: 0})
					continue
				}
				prefix := (citekey != "" && (strings.HasPrefix(citekey, clean) || strings.HasPrefix(citekey, lower))) ||
					(arxiv != "" && strings.HasPrefix(arxiv, arxivVPrefix))
				if prefix {
					matched = append(matched, scopedIdentMatch{paperID: id, addedAt: addedAt, exactRank: 1})
				}
			}
			if err := rows.Err(); err != nil {
				return nil, nil, fmt.Errorf("search: iterate scoped paper identifiers: %w", err)
			}
			sort.Slice(matched, func(i, j int) bool {
				if matched[i].exactRank != matched[j].exactRank {
					return matched[i].exactRank < matched[j].exactRank
				}
				if matched[i].addedAt != matched[j].addedAt {
					return matched[i].addedAt > matched[j].addedAt
				}
				return matched[i].paperID < matched[j].paperID
			})
			for _, m := range matched {
				score := -1000.0
				if m.exactRank == 0 {
					exactIDs = append(exactIDs, m.paperID)
				} else {
					score = -500.0
				}
				hits = append(hits, paperRankHit{
					paperID: m.paperID,
					addedAt: m.addedAt,
					score:   score,
				})
				if len(hits) >= limit {
					break
				}
			}
			return hits, exactIDs, nil
		}
	}

	// Drive exact lookups from indexed columns (papers_citekey, papers_doi, papers_arxiv)
	// via UNION ALL, keeping exact matches ranked 0 and prefix matches ranked 1.
	// Only apply SQL LIMIT when AllPapers is true so filtered queries never truncate
	// candidate matches before filtering by candidates.ByID.
	identSQL := `
		SELECT id, added_at, MIN(exact_rank) AS erank
		FROM (
			SELECT p.id, p.added_at, 0 AS exact_rank
			FROM papers p
			WHERE p.deleted_at IS NULL` + privClause + `
			  AND p.citation_key IS NOT NULL
			  AND (p.citation_key = ? OR p.citation_key = ?)
			UNION ALL
			SELECT p.id, p.added_at, 0 AS exact_rank
			FROM papers p
			WHERE p.deleted_at IS NULL` + privClause + `
			  AND p.doi IS NOT NULL AND (p.doi = ? OR p.doi = ?)
			UNION ALL
			SELECT p.id, p.added_at, 0 AS exact_rank
			FROM papers p
			WHERE p.deleted_at IS NULL` + privClause + `
			  AND p.arxiv_id IS NOT NULL AND (p.arxiv_id = ? OR p.arxiv_id = ? OR p.arxiv_id = ?)
			UNION ALL
			SELECT p.id, p.added_at, 1 AS exact_rank
			FROM papers p
			WHERE p.deleted_at IS NULL` + privClause + `
			  AND p.citation_key IS NOT NULL AND p.citation_key >= ? AND p.citation_key < ?
			UNION ALL
			SELECT p.id, p.added_at, 1 AS exact_rank
			FROM papers p
			WHERE p.deleted_at IS NULL` + privClause + `
			  AND p.citation_key IS NOT NULL AND p.citation_key >= ? AND p.citation_key < ?
			UNION ALL
			SELECT p.id, p.added_at, 1 AS exact_rank
			FROM papers p
			WHERE p.deleted_at IS NULL` + privClause + `
			  AND p.arxiv_id IS NOT NULL AND p.arxiv_id >= ? AND p.arxiv_id < ?
		)
		GROUP BY id
		ORDER BY erank ASC, added_at DESC, id ASC`
	identArgs := []any{
		clean, lower,
		normDOI, clean,
		normArXiv, normArXivVersioned, clean,
		clean, keyRangeEnd,
		lower, lowerKeyRangeEnd,
		arxivVStart, arxivVEnd,
	}
	if candidates.AllPapers {
		identSQL += ` LIMIT ?`
		identArgs = append(identArgs, limit)
	}
	rows, qErr := s.db.QueryContext(ctx, identSQL, identArgs...)
	if qErr != nil {
		return nil, nil, fmt.Errorf("search: query paper identifiers: %w", qErr)
	}
	defer rows.Close()

	for rows.Next() {
		var paperID string
		var addedAt int64
		var exactRank int
		if err := rows.Scan(&paperID, &addedAt, &exactRank); err != nil {
			return nil, nil, fmt.Errorf("search: scan paper identifier: %w", err)
		}
		if !candidates.AllPapers {
			if _, ok := candidates.ByID[paperID]; !ok {
				continue
			}
		}
		score := -1000.0
		if exactRank == 0 {
			exactIDs = append(exactIDs, paperID)
		} else {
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
		return nil, nil, fmt.Errorf("search: iterate paper identifiers: %w", err)
	}
	return hits, exactIDs, nil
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
		// Inner ORDER BY + adaptive LIMIT avoids joining papers for tens of
		// thousands of lower-ranked FTS hits on 156k-row corpora while still
		// guaranteeing up to limit visible papers when trashed/private rows exist (P1-1).
		fetchLimit := max(limit*2, 256)
		for attempt := 0; attempt < 5; attempt++ {
			var (
				rows *sql.Rows
				err  error
			)
			if attempt < 4 {
				rows, err = s.db.QueryContext(ctx, `
					WITH h AS MATERIALIZED (
						SELECT rowid, bm25(paper_fts, 8.0, 4.0, 5.0, 2.0, 3.0, 3.0) AS score
						FROM paper_fts
						WHERE paper_fts MATCH ?
						ORDER BY score ASC
						LIMIT ?
					)
					SELECT h.rowid, COALESCE(p.id, ''), COALESCE(p.added_at, 0), h.score,
					       CASE WHEN p.id IS NOT NULL AND p.deleted_at IS NULL`+privClause+` THEN 1 ELSE 0 END AS visible
					FROM h
					LEFT JOIN papers p ON p.seq = h.rowid
					ORDER BY h.score ASC, p.added_at DESC, p.id ASC`, matchExpr, fetchLimit)
			} else {
				rows, err = s.db.QueryContext(ctx, `
					WITH h AS MATERIALIZED (
						SELECT rowid, bm25(paper_fts, 8.0, 4.0, 5.0, 2.0, 3.0, 3.0) AS score
						FROM paper_fts
						WHERE paper_fts MATCH ?
					)
					SELECT h.rowid, p.id, p.added_at, h.score, 1 AS visible
					FROM h
					JOIN papers p ON p.seq = h.rowid
					WHERE p.deleted_at IS NULL`+privClause+`
					ORDER BY h.score ASC, p.added_at DESC, p.id ASC
					LIMIT ?`, matchExpr, limit)
			}
			if err != nil {
				return nil, fmt.Errorf("search: query paper_fts: %w", err)
			}
			hits := make([]paperRankHit, 0, min(limit, 64))
			innerCount := 0
			for rows.Next() {
				var rowid int64
				var h paperRankHit
				var visible int
				if err := rows.Scan(&rowid, &h.paperID, &h.addedAt, &h.score, &visible); err != nil {
					rows.Close()
					return nil, fmt.Errorf("search: scan paper_fts: %w", err)
				}
				innerCount++
				if visible == 1 && len(hits) < limit {
					hits = append(hits, h)
				}
			}
			rerr := rows.Err()
			rows.Close()
			if rerr != nil {
				return nil, fmt.Errorf("search: iterate paper_fts: %w", rerr)
			}
			if len(hits) >= limit || attempt == 4 || innerCount < fetchLimit {
				return hits, nil
			}
			fetchLimit *= 2
		}
		return nil, nil
	}

	// Small candidate scope: push candidate seqs directly into FTS5 rowid IN (...)
	// to avoid scanning the full posting list on scoped/single-paper queries (#7).
	const smallMetaCandidateLimit = 100
	if len(candidates.Papers) == 0 {
		return nil, nil
	}
	if len(candidates.Papers) <= smallMetaCandidateLimit {
		ph := strings.Repeat("?,", len(candidates.Papers)-1) + "?"
		args := make([]any, 0, len(candidates.Papers)+1)
		args = append(args, matchExpr)
		for _, pc := range candidates.Papers {
			args = append(args, pc.Seq)
		}
		rows, err := s.db.QueryContext(ctx, `
			SELECT rowid, bm25(paper_fts, 8.0, 4.0, 5.0, 2.0, 3.0, 3.0) AS score
			FROM paper_fts
			WHERE paper_fts MATCH ? AND rowid IN (`+ph+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("search: query scoped paper_fts: %w", err)
		}
		defer rows.Close()
		var hits []paperRankHit
		for rows.Next() {
			var seq int64
			var score float64
			if err := rows.Scan(&seq, &score); err != nil {
				return nil, fmt.Errorf("search: scan scoped paper_fts: %w", err)
			}
			if c, ok := candidates.BySeq[seq]; ok {
				hits = append(hits, paperRankHit{
					paperID: c.ID,
					addedAt: c.AddedAt,
					score:   score,
				})
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("search: iterate scoped paper_fts: %w", err)
		}
		sortFTSHitsAsc(hits)
		if len(hits) > limit {
			hits = hits[:limit]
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
		// Inner ORDER BY rank LIMIT over-fetch avoids per-row JOIN lookups into
		// paper_docs + papers across all 116k posting-list matches (2-5x faster
		// per 116k benchmark) while doubling when deleted/private/multi-attachment
		// rows leave fewer than limit visible papers (P1-1).
		fetchLimit := max(limit*2, 256)
		for attempt := 0; attempt < 5; attempt++ {
			var (
				rows *sql.Rows
				err  error
			)
			if attempt < 4 {
				rows, err = db.QueryContext(ctx, `
					WITH h AS MATERIALIZED (
						SELECT rowid, rank AS score
						FROM paper_body_fts
						WHERE paper_body_fts MATCH ?
						ORDER BY rank
						LIMIT ?
					)
					SELECT h.rowid, COALESCE(p.id, ''), COALESCE(p.added_at, 0), h.score,
					       CASE WHEN d.status = 'ok' AND p.id IS NOT NULL AND p.deleted_at IS NULL`+privClause+` THEN 1 ELSE 0 END AS visible
					FROM h
					LEFT JOIN paper_docs d ON d.seq = h.rowid
					LEFT JOIN papers p ON p.id = d.paper_id
					ORDER BY h.score ASC, p.added_at DESC, p.id ASC`, matchExpr, fetchLimit)
			} else {
				// Bounded fallback when trashed/private/multi-attachment rows exhaust
				// inner over-fetch slots: filter visible rows first and bound the sort
				// heap with LIMIT instead of sorting the full posting list.
				fallbackLimit := max(limit*4, 400)
				rows, err = db.QueryContext(ctx, `
					WITH h AS MATERIALIZED (
						SELECT rowid, rank AS score
						FROM paper_body_fts
						WHERE paper_body_fts MATCH ?
					)
					SELECT h.rowid, p.id, p.added_at, h.score, 1 AS visible
					FROM h
					JOIN paper_docs d ON d.seq = h.rowid
					JOIN papers p ON p.id = d.paper_id
					WHERE d.status = 'ok' AND p.deleted_at IS NULL`+privClause+`
					ORDER BY h.score ASC, p.added_at DESC, p.id ASC
					LIMIT ?`, matchExpr, fallbackLimit)
			}
			if err != nil {
				return nil, fmt.Errorf("search: query paper_body_fts: %w", err)
			}
			hits := make([]paperRankHit, 0, min(limit, 64))
			seen := make(map[string]struct{}, limit)
			innerCount := 0
			for rows.Next() {
				var rowid int64
				var h paperRankHit
				var visible int
				if err := rows.Scan(&rowid, &h.paperID, &h.addedAt, &h.score, &visible); err != nil {
					rows.Close()
					return nil, fmt.Errorf("search: scan paper_body_fts: %w", err)
				}
				innerCount++
				if visible != 1 || h.paperID == "" {
					continue
				}
				if _, dup := seen[h.paperID]; dup {
					continue
				}
				seen[h.paperID] = struct{}{}
				hits = append(hits, h)
				if len(hits) >= limit && attempt == 4 {
					break
				}
			}
			rerr := rows.Err()
			rows.Close()
			if rerr != nil {
				return nil, fmt.Errorf("search: iterate paper_body_fts: %w", rerr)
			}
			if len(hits) > limit {
				hits = hits[:limit]
			}
			if len(hits) >= limit || attempt == 4 || innerCount < fetchLimit {
				return hits, nil
			}
			fetchLimit *= 2
		}
		return nil, nil
	}

	// Small candidate scope: resolve candidate attachment seqs first and push rowid
	// IN (...) into FTS5 so single-paper/small-set --ids searches run in <5ms instead
	// of scanning the full 133k-doc posting list (#7).
	const smallBodyCandidateLimit = 25
	if len(candidates.Papers) == 0 {
		return nil, nil
	}
	if len(candidates.Papers) <= smallBodyCandidateLimit {
		ph := strings.Repeat("?,", len(candidates.Papers)-1) + "?"
		idArgs := make([]any, 0, len(candidates.Papers))
		for _, pc := range candidates.Papers {
			idArgs = append(idArgs, pc.ID)
		}
		docRows, err := db.QueryContext(ctx, `
			SELECT d.seq, d.paper_id
			FROM paper_docs d
			WHERE d.status = 'ok' AND d.paper_id IN (`+ph+`)`, idArgs...)
		if err != nil {
			return nil, fmt.Errorf("search: query scoped paper_docs: %w", err)
		}
		docToPaper := make(map[int64]paperCandidate, len(candidates.Papers))
		docSeqs := make([]int64, 0, len(candidates.Papers))
		for docRows.Next() {
			var docSeq int64
			var pid string
			if err := docRows.Scan(&docSeq, &pid); err != nil {
				docRows.Close()
				return nil, fmt.Errorf("search: scan scoped paper_docs: %w", err)
			}
			if pc, ok := candidates.ByID[pid]; ok {
				docToPaper[docSeq] = pc
				docSeqs = append(docSeqs, docSeq)
			}
		}
		rerr := docRows.Err()
		docRows.Close()
		if rerr != nil {
			return nil, fmt.Errorf("search: iterate scoped paper_docs: %w", rerr)
		}
		if len(docSeqs) == 0 {
			return nil, nil
		}
		if len(docSeqs) <= smallBodyCandidateLimit {
			docPH := strings.Repeat("?,", len(docSeqs)-1) + "?"
			ftsArgs := make([]any, 0, len(docSeqs)+1)
			ftsArgs = append(ftsArgs, matchExpr)
			for _, seq := range docSeqs {
				ftsArgs = append(ftsArgs, seq)
			}
			rows, err := db.QueryContext(ctx, `
				SELECT rowid, rank AS score
				FROM paper_body_fts
				WHERE paper_body_fts MATCH ? AND rowid IN (`+docPH+`)`, ftsArgs...)
			if err != nil {
				return nil, fmt.Errorf("search: query scoped paper_body_fts: %w", err)
			}
			defer rows.Close()

			bestByPaper := make(map[string]paperRankHit, len(docSeqs))
			for rows.Next() {
				var docSeq int64
				var score float64
				if err := rows.Scan(&docSeq, &score); err != nil {
					return nil, fmt.Errorf("search: scan scoped paper_body_fts: %w", err)
				}
				pc, ok := docToPaper[docSeq]
				if !ok {
					continue
				}
				h := paperRankHit{paperID: pc.ID, addedAt: pc.AddedAt, score: score}
				if cur, exists := bestByPaper[h.paperID]; !exists || h.score < cur.score {
					bestByPaper[h.paperID] = h
				}
			}
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("search: iterate scoped paper_body_fts: %w", err)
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
		clause := `(p.seq IN (SELECT rowid FROM paper_fts WHERE paper_fts MATCH ?) OR p.id IN (SELECT d.paper_id FROM paper_docs d JOIN paper_body_fts ON paper_body_fts.rowid = d.seq WHERE d.status = 'ok' AND paper_body_fts MATCH ?))`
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
	querySQL := `SELECT p.id, p.added_at FROM papers p WHERE p.deleted_at IS NULL` + privClause
	if !candidates.AllPapers {
		if len(candidates.Papers) == 0 {
			return nil, nil
		}
		if len(candidates.Papers) <= maxInlinePaperIDs {
			ph := strings.Repeat("?,", len(candidates.Papers)-1) + "?"
			idArgs := make([]any, 0, len(candidates.Papers)+len(args))
			for _, pc := range candidates.Papers {
				idArgs = append(idArgs, pc.ID)
			}
			args = append(idArgs, args...)
			querySQL += ` AND p.id IN (` + ph + `)`
		}
	}
	querySQL += ` AND (` + where + `) ORDER BY p.added_at DESC, p.id ASC`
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

	// Filtered path: bitmap already encodes exact visibility & user filter.
	if !candidates.AllPapers {
		vecHits, err := s.vindex.Search(qInt8, topKPerPath, allow)
		if err != nil {
			semAvail = false
			degraded = fmt.Sprintf("向量检索失败，已退化为关键词检索: %v", err)
			return nil, semAvail, degraded, nil
		}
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

	// AllPapers path: over-fetch and enforce SQL visibility (deleted_at IS NULL
	// and ExcludePrivate), doubling fetchK if trashed/private entries consume
	// slots so topKPerPath visible hits are still returned. Always retain lastOut
	// so partial visible hits are never discarded when the retry budget expires.
	fetchK := topKPerPath * 2
	var lastOut []paperRankHit
	for attempt := 0; attempt < 4; attempt++ {
		vecHits, err := s.vindex.Search(qInt8, fetchK, nil)
		if err != nil {
			semAvail = false
			degraded = fmt.Sprintf("向量检索失败，已退化为关键词检索: %v", err)
			return nil, semAvail, degraded, nil
		}
		if len(vecHits) == 0 {
			return lastOut, semAvail, degraded, nil
		}
		seqs := make([]int64, len(vecHits))
		for i, vh := range vecHits {
			seqs[i] = vh.ID
		}
		bySeq, err := s.lookupPapersBySeq(ctx, seqs, excludePrivate)
		if err != nil {
			return nil, false, "", err
		}
		out := make([]paperRankHit, 0, min(len(vecHits), topKPerPath))
		for _, vh := range vecHits {
			if info, ok := bySeq[vh.ID]; ok {
				out = append(out, paperRankHit{
					paperID: info.ID,
					addedAt: info.AddedAt,
					score:   vh.Score,
				})
				if len(out) >= topKPerPath {
					return out, semAvail, degraded, nil
				}
			}
		}
		lastOut = out
		if len(vecHits) < fetchK {
			return out, semAvail, degraded, nil
		}
		fetchK *= 2
	}
	return lastOut, semAvail, degraded, nil
}

type l1LegResult struct {
	exactIdentIDs []string
	metaHits      []paperRankHit
	bodyANDHits   []paperRankHit
	bodyNEARHits  []paperRankHit
	vecHits       []paperRankHit
	semAvail      bool
	degraded      string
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
				identHits, res.exactIdentIDs, metaErr = s.searchPaperIdentifiers(ctx, pq.IdentifierTerms, candidates, excludePrivate, topKPerPath)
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

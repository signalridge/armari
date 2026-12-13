package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/ident"
)

// Context returns local reference text (refs.raw) and cached citation contexts/intents
// for a visible paper (optionally narrowed to PeerPaperID) via indexed SQL lookups.
// Never accesses network.
func (s *Service) Context(ctx context.Context, opts ContextOptions) (ContextResult, error) {
	if s.db == nil || s.db.Reader() == nil {
		return ContextResult{}, fmt.Errorf("%w: graph database is not configured", ErrInvalidInput)
	}
	dir, err := NormalizeDirection(opts.Direction)
	if err != nil {
		return ContextResult{}, err
	}
	limit := opts.Limit
	if limit == 0 {
		limit = DefaultContextLimit
	}
	if limit < 1 || limit > MaxContextLimit {
		return ContextResult{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidInput, MaxContextLimit)
	}

	tx, err := s.db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ContextResult{}, fmt.Errorf("graph: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var privIdents privateIdentSet
	if !opts.AllowPrivate {
		privIdents, err = loadPrivateIdentsTx(ctx, tx)
		if err != nil {
			return ContextResult{}, err
		}
	}

	paperID := strings.TrimSpace(opts.PaperID)
	toHydrate := []string{paperID}
	peerID := strings.TrimSpace(opts.PeerPaperID)
	if peerID != "" && peerID != paperID {
		toHydrate = append(toHydrate, peerID)
	}
	libMap, err := hydrateLibraryNodesTx(ctx, tx, toHydrate, opts.AllowPrivate)
	if err != nil {
		return ContextResult{}, err
	}
	targetNode, ok := libMap[paperID]
	if !ok {
		return ContextResult{}, fmt.Errorf("%w: paper %q", ErrNotFound, paperID)
	}
	var peerNodeID string
	if peerID != "" {
		pn, ok := libMap[peerID]
		if !ok {
			return ContextResult{}, fmt.Errorf("%w: peer paper %q", ErrNotFound, peerID)
		}
		peerNodeID = pn.ID
	}

	inc, err := collectIncidentTx(ctx, tx, targetNode, dir, true, true, opts.AllowPrivate, privIdents)
	if err != nil {
		return ContextResult{}, err
	}

	var items []CitationContext
	for k, e := range inc.edges {
		var relDir string
		if k.citing == targetNode.ID {
			if peerNodeID != "" && k.cited != peerNodeID {
				continue
			}
			relDir = DirectionOutgoing
		} else if k.cited == targetNode.ID {
			if peerNodeID != "" && k.citing != peerNodeID {
				continue
			}
			relDir = DirectionIncoming
		} else {
			continue
		}
		citingNode := inc.nodes[e.CitingID]
		citedNode := inc.nodes[e.CitedID]
		if citingNode == nil || citedNode == nil {
			continue
		}
		items = append(items, CitationContext{
			CitingNodeID:  e.CitingID,
			CitedNodeID:   e.CitedID,
			CitingPaperID: citingNode.PaperID,
			CitedPaperID:  citedNode.PaperID,
			CitingTitle:   citingNode.Title,
			CitedTitle:    citedNode.Title,
			Direction:     relDir,
			Sources:       append([]string(nil), e.Sources...),
			Contexts:      append([]string(nil), e.Contexts...),
			Intents:       append([]string(nil), e.Intents...),
			IsInfluential: e.IsInfluential,
			RawRef:        e.RawRef,
		})
	}

	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.IsInfluential != b.IsInfluential {
			return a.IsInfluential
		}
		hasCtxA := len(a.Contexts) > 0
		hasCtxB := len(b.Contexts) > 0
		if hasCtxA != hasCtxB {
			return hasCtxA
		}
		if a.CitingNodeID != b.CitingNodeID {
			return a.CitingNodeID < b.CitingNodeID
		}
		return a.CitedNodeID < b.CitedNodeID
	})
	if len(items) > limit {
		items = items[:limit]
	}
	if items == nil {
		items = []CitationContext{}
	}

	scope := ScopeLocalLibrary
	if inc.usedCacheData {
		scope = ScopeLocalCache
	}
	return ContextResult{
		PaperID: paperID,
		Items:   items,
		Scope:   scope,
	}, nil
}

// GetExpansionCache looks up a cached expansion record in graph_expansions.
func (s *Service) GetExpansionCache(ctx context.Context, seedKey, provider, direction string) (ExpansionRecord, bool, error) {
	if s.db == nil || s.db.Reader() == nil {
		return ExpansionRecord{}, false, nil
	}
	var rec ExpansionRecord
	err := s.db.Reader().QueryRowContext(ctx, `
		SELECT seed_key, provider, direction, fetched_at, node_count, edge_count, last_error
		FROM graph_expansions
		WHERE seed_key = ? AND provider = ? AND direction = ?
	`, seedKey, provider, direction).Scan(
		&rec.SeedKey, &rec.Provider, &rec.Direction,
		&rec.FetchedAt, &rec.NodeCount, &rec.EdgeCount, &rec.LastError,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ExpansionRecord{}, false, nil
	}
	if err != nil {
		return ExpansionRecord{}, false, fmt.Errorf("graph: query expansion cache: %w", err)
	}
	return rec, true, nil
}

// IsFreshExpansion reports whether (seedKey, provider, direction) has a fresh,
// error-free cached expansion within CacheTTL. A fresh "both" record also satisfies
// "references" or "citations" queries.
func (s *Service) IsFreshExpansion(ctx context.Context, seedKey, provider, direction string) (bool, error) {
	if seedKey == "" || provider == "" {
		return false, nil
	}
	cutoff := s.now().Add(-s.cacheTTL).UnixMilli()
	checkDirs := []string{direction}
	if direction != DirectionBoth {
		checkDirs = append(checkDirs, DirectionBoth)
	}
	for _, d := range checkDirs {
		rec, ok, err := s.GetExpansionCache(ctx, seedKey, provider, d)
		if err != nil {
			return false, err
		}
		if ok && rec.LastError == "" && rec.FetchedAt >= cutoff {
			return true, nil
		}
	}
	return false, nil
}

// LoadSeedPaper loads a paper's sendable identifiers and privacy status from SQLite.
func (s *Service) LoadSeedPaper(ctx context.Context, paperID string) (SeedPaper, error) {
	if s.db == nil || s.db.Reader() == nil {
		return SeedPaper{}, fmt.Errorf("%w: graph database is not configured", ErrInvalidInput)
	}
	var (
		seed          SeedPaper
		rawDOI, arxiv string
		rawOA, rawS2  string
		privInt       int
	)
	err := s.db.Reader().QueryRowContext(ctx, `
		SELECT id, COALESCE(doi, ''), COALESCE(arxiv_id, ''), private,
		       COALESCE(json_extract(extra, '$.openalex_id'), ''), COALESCE(json_extract(extra, '$.s2_id'), '')
		FROM papers
		WHERE id = ? AND deleted_at IS NULL
	`, strings.TrimSpace(paperID)).Scan(&seed.PaperID, &rawDOI, &arxiv, &privInt, &rawOA, &rawS2)
	if errors.Is(err, sql.ErrNoRows) {
		return SeedPaper{}, fmt.Errorf("%w: paper %q", ErrNotFound, paperID)
	}
	if err != nil {
		return SeedPaper{}, fmt.Errorf("graph: load seed paper %q: %w", paperID, err)
	}
	seed.Private = privInt != 0
	if norm, ok := ident.NormalizeDOI(rawDOI); ok {
		seed.DOI = norm
	}
	if aid, _, ok := ident.NormalizeArXiv(arxiv); ok {
		seed.ArXivID = aid
	} else if seed.DOI != "" {
		seed.ArXivID = deriveArXivFromDOI(seed.DOI)
	}
	// Upstream IDs stored by scraping let a paper without DOI/arXiv still be a
	// seed; privacy is decided on the paper row above, never on these IDs.
	seed.OpenAlexID = normalizeOpenAlexID(rawOA)
	seed.S2ID = strings.TrimSpace(rawS2)
	return seed, nil
}

// ApplyExpansionTx normalizes identifiers and upserts fetched upstream graph
// nodes, edges, and expansion cache records inside tx.
func ApplyExpansionTx(ctx context.Context, tx *sql.Tx, prep PreparedExpansion) (nodesAdded int, edgesAdded int, err error) {
	nowMs := prep.FetchedAt
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	for _, n := range prep.Nodes {
		if strings.TrimSpace(n.ID) == "" {
			continue
		}
		normDOI, _ := ident.NormalizeDOI(n.DOI)
		normArXiv, _, _ := ident.NormalizeArXiv(n.ArXivID)
		if normArXiv == "" && normDOI != "" {
			normArXiv = deriveArXivFromDOI(normDOI)
		}

		var existed int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM graph_nodes WHERE id = ?`, n.ID).Scan(&existed); err != nil {
			return 0, 0, fmt.Errorf("graph: check cached node %s: %w", n.ID, err)
		}
		authorsJSON, err := json.Marshal(nonNilStrings(n.Authors))
		if err != nil {
			return 0, 0, fmt.Errorf("graph: marshal node authors: %w", err)
		}
		var yearVal sql.NullInt64
		if n.Year != nil && *n.Year > 0 {
			yearVal = sql.NullInt64{Int64: int64(*n.Year), Valid: true}
		}
		var citVal sql.NullInt64
		if n.CitationCount != nil {
			citVal = sql.NullInt64{Int64: int64(*n.CitationCount), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO graph_nodes (
				id, title, authors, year, venue, doi, arxiv_id, openalex_id, s2_id, url, citation_count, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				title          = CASE WHEN excluded.title <> '' THEN excluded.title ELSE graph_nodes.title END,
				authors        = CASE WHEN excluded.authors <> '[]' THEN excluded.authors ELSE graph_nodes.authors END,
				year           = COALESCE(excluded.year, graph_nodes.year),
				venue          = CASE WHEN excluded.venue <> '' THEN excluded.venue ELSE graph_nodes.venue END,
				doi            = COALESCE(excluded.doi, graph_nodes.doi),
				arxiv_id       = COALESCE(excluded.arxiv_id, graph_nodes.arxiv_id),
				openalex_id    = COALESCE(excluded.openalex_id, graph_nodes.openalex_id),
				s2_id          = COALESCE(excluded.s2_id, graph_nodes.s2_id),
				url            = CASE WHEN excluded.url <> '' THEN excluded.url ELSE graph_nodes.url END,
				citation_count = COALESCE(excluded.citation_count, graph_nodes.citation_count),
				updated_at     = excluded.updated_at
		`, n.ID, n.Title, string(authorsJSON), yearVal, n.Venue,
			nullIfEmpty(normDOI), nullIfEmpty(normArXiv), nullIfEmpty(normalizeOpenAlexID(n.OpenAlexID)), nullIfEmpty(n.S2ID),
			n.URL, citVal, nowMs); err != nil {
			return 0, 0, fmt.Errorf("graph: upsert cached node %s: %w", n.ID, err)
		}
		if existed == 0 {
			nodesAdded++
		}
	}

	for _, e := range prep.Edges {
		if strings.TrimSpace(e.CitingNodeID) == "" || strings.TrimSpace(e.CitedNodeID) == "" || e.CitingNodeID == e.CitedNodeID {
			continue
		}
		var (
			existingID      string
			existingCtxJSON string
			existingIntJSON string
			existingInflInt int
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, contexts, intents, is_influential
			FROM graph_edges
			WHERE citing_node_id = ? AND cited_node_id = ? AND source = ?
		`, e.CitingNodeID, e.CitedNodeID, e.Source).Scan(&existingID, &existingCtxJSON, &existingIntJSON, &existingInflInt)

		if errors.Is(err, sql.ErrNoRows) {
			uid, uerr := uuid.NewV7()
			if uerr != nil {
				return 0, 0, fmt.Errorf("graph: generate edge id: %w", uerr)
			}
			ctxJSON, mErr := json.Marshal(nonNilStrings(e.Contexts))
			if mErr != nil {
				return 0, 0, fmt.Errorf("graph: marshal edge contexts: %w", mErr)
			}
			intJSON, mErr := json.Marshal(nonNilStrings(e.Intents))
			if mErr != nil {
				return 0, 0, fmt.Errorf("graph: marshal edge intents: %w", mErr)
			}
			infl := 0
			if e.IsInfluential {
				infl = 1
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO graph_edges (id, citing_node_id, cited_node_id, source, contexts, intents, is_influential, fetched_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, uid.String(), e.CitingNodeID, e.CitedNodeID, e.Source, string(ctxJSON), string(intJSON), infl, nowMs); err != nil {
				return 0, 0, fmt.Errorf("graph: insert cached edge %s -> %s: %w", e.CitingNodeID, e.CitedNodeID, err)
			}
			edgesAdded++
			continue
		}
		if err != nil {
			return 0, 0, fmt.Errorf("graph: lookup cached edge: %w", err)
		}

		// Merge contexts/intents/is_influential without discarding prior data.
		var mergedCtx, mergedInt []string
		if err := json.Unmarshal([]byte(existingCtxJSON), &mergedCtx); err != nil {
			return 0, 0, fmt.Errorf("graph: decode existing edge %s contexts: %w", existingID, err)
		}
		if err := json.Unmarshal([]byte(existingIntJSON), &mergedInt); err != nil {
			return 0, 0, fmt.Errorf("graph: decode existing edge %s intents: %w", existingID, err)
		}
		for _, c := range e.Contexts {
			addUniqueStr(&mergedCtx, strings.TrimSpace(c))
		}
		for _, in := range e.Intents {
			addUniqueStr(&mergedInt, strings.TrimSpace(in))
		}
		infl := existingInflInt
		if e.IsInfluential {
			infl = 1
		}
		ctxJSON, mErr := json.Marshal(nonNilStrings(mergedCtx))
		if mErr != nil {
			return 0, 0, fmt.Errorf("graph: marshal merged edge contexts: %w", mErr)
		}
		intJSON, mErr := json.Marshal(nonNilStrings(mergedInt))
		if mErr != nil {
			return 0, 0, fmt.Errorf("graph: marshal merged edge intents: %w", mErr)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE graph_edges
			SET contexts = ?, intents = ?, is_influential = ?, fetched_at = ?
			WHERE id = ?
		`, string(ctxJSON), string(intJSON), infl, nowMs, existingID); err != nil {
			return 0, 0, fmt.Errorf("graph: update cached edge %s: %w", existingID, err)
		}
	}

	for _, rec := range prep.Records {
		fetchedAt := rec.FetchedAt
		if fetchedAt <= 0 {
			fetchedAt = nowMs
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO graph_expansions (seed_key, provider, direction, fetched_at, node_count, edge_count, last_error)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(seed_key, provider, direction) DO UPDATE SET
				fetched_at = excluded.fetched_at,
				node_count = excluded.node_count,
				edge_count = excluded.edge_count,
				last_error = excluded.last_error
		`, rec.SeedKey, rec.Provider, rec.Direction, fetchedAt, rec.NodeCount, rec.EdgeCount, rec.LastError); err != nil {
			return 0, 0, fmt.Errorf("graph: upsert expansion record (%s, %s, %s): %w", rec.SeedKey, rec.Provider, rec.Direction, err)
		}
	}

	return nodesAdded, edgesAdded, nil
}

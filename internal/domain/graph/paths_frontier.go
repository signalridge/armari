package graph

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
)

type pathFrontierExpander struct {
	tx              *sql.Tx
	allowPrivate    bool
	includeExternal bool
	privIdents      privateIdentSet
	hasCachedEdges  bool

	paperVisible  map[string]bool
	paperIdents   map[string][2]string // pid -> [normDOI, normArXiv]
	paperCacheIDs map[string][]string
	cacheToCanon  map[string]string // graph_nodes.id -> canonical ID ("" if hidden/excluded)
}

func newPathFrontierExpander(tx *sql.Tx, allowPrivate, includeExternal bool, privIdents privateIdentSet, hasCachedEdges bool) *pathFrontierExpander {
	return &pathFrontierExpander{
		tx:              tx,
		allowPrivate:    allowPrivate,
		includeExternal: includeExternal,
		privIdents:      privIdents,
		hasCachedEdges:  hasCachedEdges,
		paperVisible:    make(map[string]bool, 64),
		paperIdents:     make(map[string][2]string, 64),
		paperCacheIDs:   make(map[string][]string, 64),
		cacheToCanon:    make(map[string]string, 64),
	}
}

func (e *pathFrontierExpander) ensureVisiblePapers(ctx context.Context, paperIDs []string) error {
	var missing []string
	seen := make(map[string]bool, len(paperIDs))
	for _, pid := range paperIDs {
		if pid == "" || seen[pid] {
			continue
		}
		seen[pid] = true
		if _, ok := e.paperVisible[pid]; !ok {
			missing = append(missing, pid)
			e.paperVisible[pid] = false
		}
	}
	if len(missing) == 0 {
		return nil
	}
	privClause := ""
	if !e.allowPrivate {
		privClause = " AND private = 0"
	}
	for start := 0; start < len(missing); start += sqlInBatchSize {
		batch := missing[start:min(start+sqlInBatchSize, len(missing))]
		ph, args := sqlPlaceholders(batch)
		rows, err := e.tx.QueryContext(ctx, `
			SELECT id, COALESCE(doi, ''), COALESCE(arxiv_id, '')
			FROM papers
			WHERE deleted_at IS NULL`+privClause+` AND id IN (`+ph+`)`, args...)
		if err != nil {
			return fmt.Errorf("graph: batch query visible papers for paths: %w", err)
		}
		for rows.Next() {
			var pid, rawDOI, rawArXiv string
			if err := rows.Scan(&pid, &rawDOI, &rawArXiv); err != nil {
				rows.Close()
				return fmt.Errorf("graph: scan visible paper for paths: %w", err)
			}
			normDOI, _ := ident.NormalizeDOI(rawDOI)
			normArXiv, _, hasArXiv := ident.NormalizeArXiv(rawArXiv)
			if !hasArXiv && normDOI != "" {
				normArXiv = deriveArXivFromDOI(normDOI)
			}
			e.paperVisible[pid] = true
			e.paperIdents[pid] = [2]string{normDOI, normArXiv}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("graph: iterate visible papers for paths: %w", err)
		}
		rows.Close()
	}
	return nil
}

func (e *pathFrontierExpander) ensureCacheToCanon(ctx context.Context, cacheIDs []string) error {
	var missing []string
	seen := make(map[string]bool, len(cacheIDs))
	for _, cid := range cacheIDs {
		if cid == "" || seen[cid] {
			continue
		}
		seen[cid] = true
		if _, ok := e.cacheToCanon[cid]; !ok {
			missing = append(missing, cid)
			e.cacheToCanon[cid] = ""
		}
	}
	if len(missing) == 0 {
		return nil
	}

	type rawCN struct {
		id    string
		doi   string
		arxiv string
	}
	var nodes []rawCN
	doiSet := make(map[string]bool)
	arxivSet := make(map[string]bool)

	for start := 0; start < len(missing); start += sqlInBatchSize {
		batch := missing[start:min(start+sqlInBatchSize, len(missing))]
		ph, args := sqlPlaceholders(batch)
		rows, err := e.tx.QueryContext(ctx, `
			SELECT id, COALESCE(doi, ''), COALESCE(arxiv_id, ''), COALESCE(openalex_id, ''), COALESCE(s2_id, '')
			FROM graph_nodes
			WHERE id IN (`+ph+`)`, args...)
		if err != nil {
			return fmt.Errorf("graph: batch query graph_nodes for paths: %w", err)
		}
		for rows.Next() {
			var cid, doi, arxiv, oaID, s2ID string
			if err := rows.Scan(&cid, &doi, &arxiv, &oaID, &s2ID); err != nil {
				rows.Close()
				return fmt.Errorf("graph: scan graph_node for paths: %w", err)
			}
			if !e.allowPrivate && e.privIdents.matchesNode(doi, arxiv, oaID, s2ID) {
				continue
			}
			if arxiv == "" && doi != "" {
				arxiv = deriveArXivFromDOI(doi)
			}
			nodes = append(nodes, rawCN{id: cid, doi: doi, arxiv: arxiv})
			if doi != "" {
				doiSet[doi] = true
			}
			if arxiv != "" {
				arxivSet[arxiv] = true
				doiSet["10.48550/arxiv."+arxiv] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("graph: iterate graph_nodes for paths: %w", err)
		}
		rows.Close()
	}
	if len(nodes) == 0 {
		return nil
	}

	type paperIdentRow struct {
		pid string
		doi string
	}
	doiMatches := make(map[string][]paperIdentRow)
	arxivMatches := make(map[string][]paperIdentRow)
	seenPaper := make(map[string]bool)
	privClause := ""
	if !e.allowPrivate {
		privClause = " AND private = 0"
	}

	recordPaperRow := func(pid, rawDOI, rawArXiv string) {
		if seenPaper[pid] {
			return
		}
		seenPaper[pid] = true
		normDOI, _ := ident.NormalizeDOI(rawDOI)
		normArXiv, _, hasArXiv := ident.NormalizeArXiv(rawArXiv)
		if !hasArXiv && normDOI != "" {
			normArXiv = deriveArXivFromDOI(normDOI)
		}
		e.paperVisible[pid] = true
		e.paperIdents[pid] = [2]string{normDOI, normArXiv}
		row := paperIdentRow{pid: pid, doi: normDOI}
		if normDOI != "" {
			doiMatches[normDOI] = append(doiMatches[normDOI], row)
		}
		if normArXiv != "" {
			arxivMatches[normArXiv] = append(arxivMatches[normArXiv], row)
		}
	}

	if len(doiSet) > 0 {
		dois := make([]string, 0, len(doiSet))
		for d := range doiSet {
			dois = append(dois, d)
		}
		for start := 0; start < len(dois); start += sqlInBatchSize {
			batch := dois[start:min(start+sqlInBatchSize, len(dois))]
			ph, args := sqlPlaceholders(batch)
			rows, err := e.tx.QueryContext(ctx, `
				SELECT id, COALESCE(doi, ''), COALESCE(arxiv_id, '')
				FROM papers
				WHERE deleted_at IS NULL`+privClause+` AND doi IN (`+ph+`)`, args...)
			if err != nil {
				return fmt.Errorf("graph: match cached nodes by doi: %w", err)
			}
			for rows.Next() {
				var pid, d, a string
				if err := rows.Scan(&pid, &d, &a); err != nil {
					rows.Close()
					return err
				}
				recordPaperRow(pid, d, a)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	}

	if len(arxivSet) > 0 {
		arxivs := make([]string, 0, len(arxivSet))
		for a := range arxivSet {
			arxivs = append(arxivs, a)
		}
		for start := 0; start < len(arxivs); start += sqlInBatchSize {
			batch := arxivs[start:min(start+sqlInBatchSize, len(arxivs))]
			ph, args := sqlPlaceholders(batch)
			rows, err := e.tx.QueryContext(ctx, `
				SELECT id, COALESCE(doi, ''), COALESCE(arxiv_id, '')
				FROM papers
				WHERE deleted_at IS NULL`+privClause+` AND arxiv_id IN (`+ph+`)`, args...)
			if err != nil {
				return fmt.Errorf("graph: match cached nodes by arxiv: %w", err)
			}
			for rows.Next() {
				var pid, d, a string
				if err := rows.Scan(&pid, &d, &a); err != nil {
					rows.Close()
					return err
				}
				recordPaperRow(pid, d, a)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	}

	for _, n := range nodes {
		matchedPID := ""
		ambiguous := false
		if n.doi != "" {
			ms := doiMatches[n.doi]
			if len(ms) == 1 {
				matchedPID = ms[0].pid
			} else if len(ms) > 1 {
				ambiguous = true
			}
		}
		if matchedPID == "" && !ambiguous && n.arxiv != "" {
			ms := arxivMatches[n.arxiv]
			if len(ms) == 1 {
				cDOI := ms[0].doi
				if n.doi == "" || ident.IsArXivDOI(n.doi) || cDOI == "" || ident.IsArXivDOI(cDOI) || n.doi == cDOI {
					matchedPID = ms[0].pid
				}
			}
		}
		if matchedPID != "" {
			e.cacheToCanon[n.id] = PaperNodeID(matchedPID)
		} else if e.includeExternal {
			e.cacheToCanon[n.id] = n.id
		}
	}
	return nil
}

func (e *pathFrontierExpander) ensurePaperCacheIDs(ctx context.Context, paperIDs []string) error {
	if !e.hasCachedEdges || len(paperIDs) == 0 {
		return nil
	}
	if err := e.ensureVisiblePapers(ctx, paperIDs); err != nil {
		return err
	}
	var missing []string
	doiSet := make(map[string]bool)
	arxivSet := make(map[string]bool)
	for _, pid := range paperIDs {
		if !e.paperVisible[pid] {
			continue
		}
		if _, ok := e.paperCacheIDs[pid]; ok {
			continue
		}
		e.paperCacheIDs[pid] = nil
		missing = append(missing, pid)
		idents := e.paperIdents[pid]
		if idents[0] != "" {
			doiSet[idents[0]] = true
		}
		if idents[1] != "" {
			arxivSet[idents[1]] = true
			doiSet["10.48550/arxiv."+idents[1]] = true
		}
	}
	if len(missing) == 0 || (len(doiSet) == 0 && len(arxivSet) == 0) {
		return nil
	}

	candSet := make(map[string]bool)
	if len(doiSet) > 0 {
		dois := make([]string, 0, len(doiSet))
		for d := range doiSet {
			dois = append(dois, d)
		}
		for start := 0; start < len(dois); start += sqlInBatchSize {
			batch := dois[start:min(start+sqlInBatchSize, len(dois))]
			ph, args := sqlPlaceholders(batch)
			rows, err := e.tx.QueryContext(ctx, `SELECT id FROM graph_nodes WHERE doi IN (`+ph+`)`, args...)
			if err != nil {
				return fmt.Errorf("graph: lookup cache IDs by doi: %w", err)
			}
			for rows.Next() {
				var cid string
				if err := rows.Scan(&cid); err != nil {
					rows.Close()
					return err
				}
				candSet[cid] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	}
	if len(arxivSet) > 0 {
		arxivs := make([]string, 0, len(arxivSet))
		for a := range arxivSet {
			arxivs = append(arxivs, a)
		}
		for start := 0; start < len(arxivs); start += sqlInBatchSize {
			batch := arxivs[start:min(start+sqlInBatchSize, len(arxivs))]
			ph, args := sqlPlaceholders(batch)
			rows, err := e.tx.QueryContext(ctx, `SELECT id FROM graph_nodes WHERE arxiv_id IN (`+ph+`)`, args...)
			if err != nil {
				return fmt.Errorf("graph: lookup cache IDs by arxiv: %w", err)
			}
			for rows.Next() {
				var cid string
				if err := rows.Scan(&cid); err != nil {
					rows.Close()
					return err
				}
				candSet[cid] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	}
	if len(candSet) == 0 {
		return nil
	}

	cands := make([]string, 0, len(candSet))
	for cid := range candSet {
		cands = append(cands, cid)
	}
	if err := e.ensureCacheToCanon(ctx, cands); err != nil {
		return err
	}
	for _, cid := range cands {
		canon := e.cacheToCanon[cid]
		if strings.HasPrefix(canon, "paper:") {
			pid := strings.TrimPrefix(canon, "paper:")
			e.paperCacheIDs[pid] = append(e.paperCacheIDs[pid], cid)
		}
	}
	return nil
}

func (e *pathFrontierExpander) expandFrontier(ctx context.Context, frontier []string, dir string) (map[string][]string, bool, error) {
	adjSet := make(map[string]map[string]bool, len(frontier))
	addAdj := func(u, v string) {
		if u == v {
			return
		}
		m := adjSet[u]
		if m == nil {
			m = make(map[string]bool)
			adjSet[u] = m
		}
		m[v] = true
	}

	var libPIDs []string
	cacheOwner := make(map[string]string)
	var frontierCacheIDs []string

	for _, nid := range frontier {
		if strings.HasPrefix(nid, "paper:") {
			libPIDs = append(libPIDs, strings.TrimPrefix(nid, "paper:"))
		} else {
			cacheOwner[nid] = nid
			frontierCacheIDs = append(frontierCacheIDs, nid)
		}
	}

	if len(libPIDs) > 0 {
		if err := e.ensurePaperCacheIDs(ctx, libPIDs); err != nil {
			return nil, false, err
		}
		for _, pid := range libPIDs {
			for _, cid := range e.paperCacheIDs[pid] {
				if _, exists := cacheOwner[cid]; !exists {
					cacheOwner[cid] = PaperNodeID(pid)
					frontierCacheIDs = append(frontierCacheIDs, cid)
				}
			}
		}

		// Local matched refs (indexed by refs_paper_ordinal and refs_matched_paper).
		type libPair struct {
			srcCanon string
			dstPID   string
		}
		var rawPairs []libPair
		var peerPIDs []string

		for start := 0; start < len(libPIDs); start += sqlInBatchSize {
			batch := libPIDs[start:min(start+sqlInBatchSize, len(libPIDs))]
			ph, args := sqlPlaceholders(batch)
			if dir == DirectionOutgoing || dir == DirectionBoth {
				rows, err := e.tx.QueryContext(ctx, `
					SELECT paper_id, matched_paper_id
					FROM refs
					WHERE paper_id IN (`+ph+`) AND matched_paper_id IS NOT NULL`, args...)
				if err != nil {
					return nil, false, fmt.Errorf("graph: path frontier outgoing refs: %w", err)
				}
				for rows.Next() {
					var p1, p2 string
					if err := rows.Scan(&p1, &p2); err != nil {
						rows.Close()
						return nil, false, err
					}
					if p1 != p2 {
						rawPairs = append(rawPairs, libPair{srcCanon: PaperNodeID(p1), dstPID: p2})
						peerPIDs = append(peerPIDs, p2)
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return nil, false, err
				}
				rows.Close()
			}
			if dir == DirectionIncoming || dir == DirectionBoth {
				rows, err := e.tx.QueryContext(ctx, `
					SELECT paper_id, matched_paper_id
					FROM refs
					WHERE matched_paper_id IN (`+ph+`)`, args...)
				if err != nil {
					return nil, false, fmt.Errorf("graph: path frontier incoming refs: %w", err)
				}
				for rows.Next() {
					var p1, p2 string
					if err := rows.Scan(&p1, &p2); err != nil {
						rows.Close()
						return nil, false, err
					}
					if p1 != p2 {
						rawPairs = append(rawPairs, libPair{srcCanon: PaperNodeID(p2), dstPID: p1})
						peerPIDs = append(peerPIDs, p1)
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return nil, false, err
				}
				rows.Close()
			}
		}

		if len(peerPIDs) > 0 {
			if err := e.ensureVisiblePapers(ctx, peerPIDs); err != nil {
				return nil, false, err
			}
			for _, pr := range rawPairs {
				if e.paperVisible[pr.dstPID] {
					addAdj(pr.srcCanon, PaperNodeID(pr.dstPID))
				}
			}
		}
	}

	usedCache := false
	if e.hasCachedEdges && len(frontierCacheIDs) > 0 {
		type cachePair struct {
			srcCanon string
			peerCID  string
		}
		var rawCachePairs []cachePair
		var peerCIDs []string

		for start := 0; start < len(frontierCacheIDs); start += sqlInBatchSize {
			batch := frontierCacheIDs[start:min(start+sqlInBatchSize, len(frontierCacheIDs))]
			ph, args := sqlPlaceholders(batch)
			if dir == DirectionOutgoing || dir == DirectionBoth {
				rows, err := e.tx.QueryContext(ctx, `
					SELECT citing_node_id, cited_node_id
					FROM graph_edges
					WHERE citing_node_id IN (`+ph+`)`, args...)
				if err != nil {
					return nil, false, fmt.Errorf("graph: path frontier cached outgoing edges: %w", err)
				}
				for rows.Next() {
					var c1, c2 string
					if err := rows.Scan(&c1, &c2); err != nil {
						rows.Close()
						return nil, false, err
					}
					if owner, ok := cacheOwner[c1]; ok {
						rawCachePairs = append(rawCachePairs, cachePair{srcCanon: owner, peerCID: c2})
						peerCIDs = append(peerCIDs, c2)
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return nil, false, err
				}
				rows.Close()
			}
			if dir == DirectionIncoming || dir == DirectionBoth {
				rows, err := e.tx.QueryContext(ctx, `
					SELECT citing_node_id, cited_node_id
					FROM graph_edges
					WHERE cited_node_id IN (`+ph+`)`, args...)
				if err != nil {
					return nil, false, fmt.Errorf("graph: path frontier cached incoming edges: %w", err)
				}
				for rows.Next() {
					var c1, c2 string
					if err := rows.Scan(&c1, &c2); err != nil {
						rows.Close()
						return nil, false, err
					}
					if owner, ok := cacheOwner[c2]; ok {
						rawCachePairs = append(rawCachePairs, cachePair{srcCanon: owner, peerCID: c1})
						peerCIDs = append(peerCIDs, c1)
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return nil, false, err
				}
				rows.Close()
			}
		}

		if len(peerCIDs) > 0 {
			if err := e.ensureCacheToCanon(ctx, peerCIDs); err != nil {
				return nil, false, err
			}
			for _, pr := range rawCachePairs {
				peerCanon := e.cacheToCanon[pr.peerCID]
				if peerCanon != "" && peerCanon != pr.srcCanon {
					addAdj(pr.srcCanon, peerCanon)
					usedCache = true
				}
			}
		}
	}

	out := make(map[string][]string, len(adjSet))
	for u, vs := range adjSet {
		list := make([]string, 0, len(vs))
		for v := range vs {
			list = append(list, v)
		}
		sort.Strings(list)
		out[u] = list
	}
	return out, usedCache, nil
}

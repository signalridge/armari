package graph

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// Neighbors returns the 1-hop citation neighborhood of a seed paper or cached node,
// using strictly indexed queries (no full-table scans) enriched with local
// co-citation and bibliographic coupling counts. Never accesses network.
func (s *Service) Neighbors(ctx context.Context, opts NeighborsOptions) (NeighborsResult, error) {
	if s.db == nil || s.db.Reader() == nil {
		return NeighborsResult{}, fmt.Errorf("%w: graph database is not configured", ErrInvalidInput)
	}
	dir, err := NormalizeDirection(opts.Direction)
	if err != nil {
		return NeighborsResult{}, err
	}
	sortKey := strings.TrimSpace(opts.Sort)
	if sortKey == "" {
		sortKey = SortInfluential
	}
	switch sortKey {
	case SortInfluential, SortYearDesc, SortCitationsDesc, SortTitleAsc:
	default:
		return NeighborsResult{}, fmt.Errorf("%w: unsupported sort %q", ErrInvalidInput, sortKey)
	}

	tx, err := s.db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return NeighborsResult{}, fmt.Errorf("graph: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var privIdents privateIdentSet
	if !opts.AllowPrivate {
		privIdents, err = loadPrivateIdentsTx(ctx, tx)
		if err != nil {
			return NeighborsResult{}, err
		}
	}

	var seedNode *Node
	if pid := strings.TrimSpace(opts.SeedPaperID); pid != "" {
		m, err := hydrateLibraryNodesTx(ctx, tx, []string{pid}, opts.AllowPrivate)
		if err != nil {
			return NeighborsResult{}, err
		}
		n, ok := m[pid]
		if !ok {
			return NeighborsResult{}, fmt.Errorf("%w: paper %q", ErrNotFound, pid)
		}
		seedNode = n
	} else if nid := strings.TrimSpace(opts.SeedNodeID); nid != "" {
		if strings.HasPrefix(nid, "paper:") {
			pid := strings.TrimPrefix(nid, "paper:")
			m, err := hydrateLibraryNodesTx(ctx, tx, []string{pid}, opts.AllowPrivate)
			if err != nil {
				return NeighborsResult{}, err
			}
			n, ok := m[pid]
			if !ok {
				return NeighborsResult{}, fmt.Errorf("%w: node %q", ErrNotFound, nid)
			}
			seedNode = n
		} else {
			gm, err := hydrateGraphNodesTx(ctx, tx, []string{nid})
			if err != nil {
				return NeighborsResult{}, err
			}
			gn, ok := gm[nid]
			if !ok {
				return NeighborsResult{}, fmt.Errorf("%w: node %q", ErrNotFound, nid)
			}
			if !opts.AllowPrivate && privIdents.matchesNode(gn.DOI, gn.ArXivID, gn.OpenAlexID, gn.S2ID) {
				return NeighborsResult{}, fmt.Errorf("%w: node %q", ErrNotFound, nid)
			}
			if pid, matched, err := resolveExternalToVisiblePaperTx(ctx, tx, gn.DOI, gn.ArXivID, opts.AllowPrivate); err != nil {
				return NeighborsResult{}, err
			} else if matched {
				m, err := hydrateLibraryNodesTx(ctx, tx, []string{pid}, opts.AllowPrivate)
				if err != nil {
					return NeighborsResult{}, err
				}
				if n, ok := m[pid]; ok {
					enrichLibraryNodeFromCache(n, gn)
					seedNode = n
				}
			}
			if seedNode == nil {
				if !opts.IncludeExternal {
					return NeighborsResult{}, fmt.Errorf("%w: node %q", ErrNotFound, nid)
				}
				seedNode = rawGraphNodeToNode(gn)
			}
		}
	} else {
		return NeighborsResult{}, fmt.Errorf("%w: seedPaperId or seedNodeId is required", ErrInvalidInput)
	}

	// Query full 1-hop neighborhood (both directions) of seed so we know exact
	// seed incoming/outgoing sets for co-citation and bibliographic coupling,
	// while filtering the returned neighbor list by requested dir.
	inc, err := collectIncidentTx(ctx, tx, seedNode, DirectionBoth, opts.IncludeExternal, opts.IncludeUnmatchedRefs, opts.AllowPrivate, privIdents)
	if err != nil {
		return NeighborsResult{}, err
	}

	seedIncomingSet := make(map[string]bool)
	seedOutgoingSet := make(map[string]bool)
	for k := range inc.edges {
		if k.citing == seedNode.ID {
			seedOutgoingSet[k.cited] = true
		} else if k.cited == seedNode.ID {
			seedIncomingSet[k.citing] = true
		}
	}

	byNeighbor := make(map[string]*Neighbor)
	addNeighborEdge := func(nbrID, edgeDir string, e *loadedEdge) {
		item, exists := byNeighbor[nbrID]
		if !exists {
			item = &Neighbor{
				Node:          *inc.nodes[nbrID],
				Direction:     edgeDir,
				Sources:       append([]string(nil), e.Sources...),
				Contexts:      append([]string(nil), e.Contexts...),
				Intents:       append([]string(nil), e.Intents...),
				IsInfluential: e.IsInfluential,
				RefID:         e.RefID,
			}
			byNeighbor[nbrID] = item
			return
		}
		if item.Direction != edgeDir {
			item.Direction = "mutual"
		}
		for _, src := range e.Sources {
			addUniqueStr(&item.Sources, src)
		}
		sort.Strings(item.Sources)
		for _, c := range e.Contexts {
			addUniqueStr(&item.Contexts, c)
		}
		for _, in := range e.Intents {
			addUniqueStr(&item.Intents, in)
		}
		if e.IsInfluential {
			item.IsInfluential = true
		}
		if item.RefID == "" && e.RefID != "" {
			item.RefID = e.RefID
		}
	}

	for k, e := range inc.edges {
		if k.citing == seedNode.ID && (dir == DirectionBoth || dir == DirectionOutgoing) {
			addNeighborEdge(k.cited, DirectionOutgoing, e)
		}
		if k.cited == seedNode.ID && (dir == DirectionBoth || dir == DirectionIncoming) {
			addNeighborEdge(k.citing, DirectionIncoming, e)
		}
	}

	// Compute exact degrees, co-citation, and bibliographic coupling using
	// lightweight indexed queries scoped ONLY to the returned neighbors.
	if err := computeNeighborMetricsTx(ctx, tx, seedNode.ID, byNeighbor, seedIncomingSet, seedOutgoingSet, opts.IncludeExternal, opts.AllowPrivate, privIdents); err != nil {
		return NeighborsResult{}, err
	}

	items := make([]Neighbor, 0, len(byNeighbor))
	for _, it := range byNeighbor {
		items = append(items, *it)
	}
	sortNeighbors(items, sortKey)

	seedOut := *seedNode
	seedOut.InDegree = len(seedIncomingSet)
	seedOut.OutDegree = len(seedOutgoingSet)

	scope := ScopeLocalLibrary
	if inc.usedCacheData || opts.IncludeExternal {
		scope = ScopeLocalCache
	}
	return NeighborsResult{
		Seed:  seedOut,
		Items: items,
		Scope: scope,
	}, nil
}

// computeNeighborMetricsTx computes InDegree, OutDegree, CoCitationCount, and
// BibliographicCouplingCount for each returned neighbor using strictly indexed
// queries scoped to the neighbor set (no full-table scans).
func computeNeighborMetricsTx(
	ctx context.Context,
	tx *sql.Tx,
	seedNodeID string,
	byNeighbor map[string]*Neighbor,
	seedIncomingSet map[string]bool,
	seedOutgoingSet map[string]bool,
	includeExternal bool,
	allowPrivate bool,
	privIdents privateIdentSet,
) error {
	if len(byNeighbor) == 0 {
		return nil
	}

	nbrOutSets := make(map[string]map[string]bool, len(byNeighbor))
	nbrInSets := make(map[string]map[string]bool, len(byNeighbor))
	var libPaperIDs []string
	var extCacheIDs []string
	cacheToNbr := make(map[string]string)

	for nid, nb := range byNeighbor {
		nbrOutSets[nid] = make(map[string]bool)
		nbrInSets[nid] = make(map[string]bool)
		if nb.Node.InLibrary && nb.Node.PaperID != "" {
			libPaperIDs = append(libPaperIDs, nb.Node.PaperID)
			cids, err := findGraphNodeIDsForPaperTx(ctx, tx, nb.Node.DOI, nb.Node.ArXivID)
			if err != nil {
				return err
			}
			for _, cid := range cids {
				cacheToNbr[cid] = nid
				extCacheIDs = append(extCacheIDs, cid)
			}
		} else if !strings.HasPrefix(nid, "ref:") {
			cacheToNbr[nid] = nid
			extCacheIDs = append(extCacheIDs, nid)
		}
	}

	// Local matched refs for library neighbors (indexed by refs_paper_ordinal and refs_matched_paper).
	privMatchClause := ""
	privCiterClause := ""
	if !allowPrivate {
		privMatchClause = " AND m.private = 0"
		privCiterClause = " AND cp.private = 0"
	}
	for start := 0; start < len(libPaperIDs); start += sqlInBatchSize {
		batch := libPaperIDs[start:min(start+sqlInBatchSize, len(libPaperIDs))]
		ph, args := sqlPlaceholders(batch)
		// Outgoing matched refs of neighbors.
		rows, err := tx.QueryContext(ctx, `
			SELECT r.paper_id, r.matched_paper_id
			FROM refs r
			JOIN papers m ON m.id = r.matched_paper_id AND m.deleted_at IS NULL`+privMatchClause+`
			WHERE r.paper_id IN (`+ph+`) AND r.matched_paper_id IS NOT NULL
		`, args...)
		if err != nil {
			return fmt.Errorf("graph: neighbor outgoing refs metrics: %w", err)
		}
		for rows.Next() {
			var p, m string
			if err := rows.Scan(&p, &m); err != nil {
				rows.Close()
				return err
			}
			if p != m {
				nbrOutSets[PaperNodeID(p)][PaperNodeID(m)] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		// Incoming matched refs of neighbors.
		inRows, err := tx.QueryContext(ctx, `
			SELECT r.paper_id, r.matched_paper_id
			FROM refs r
			JOIN papers cp ON cp.id = r.paper_id AND cp.deleted_at IS NULL`+privCiterClause+`
			WHERE r.matched_paper_id IN (`+ph+`)
		`, args...)
		if err != nil {
			return fmt.Errorf("graph: neighbor incoming refs metrics: %w", err)
		}
		for inRows.Next() {
			var p, m string
			if err := inRows.Scan(&p, &m); err != nil {
				inRows.Close()
				return err
			}
			if p != m {
				nbrInSets[PaperNodeID(m)][PaperNodeID(p)] = true
			}
		}
		if err := inRows.Err(); err != nil {
			inRows.Close()
			return err
		}
		inRows.Close()
	}

	// Cached graph_edges for neighbors (indexed by graph_edges_citing and graph_edges_cited).
	if len(extCacheIDs) > 0 {
		type edgePair struct {
			nbrID       string
			peerCacheID string
			outgoing    bool
		}
		var pairs []edgePair
		peerIDsSet := make(map[string]bool)

		for start := 0; start < len(extCacheIDs); start += sqlInBatchSize {
			batch := extCacheIDs[start:min(start+sqlInBatchSize, len(extCacheIDs))]
			ph, args := sqlPlaceholders(batch)
			rows, err := tx.QueryContext(ctx, `SELECT citing_node_id, cited_node_id FROM graph_edges WHERE citing_node_id IN (`+ph+`)`, args...)
			if err != nil {
				return fmt.Errorf("graph: neighbor cached outgoing metrics: %w", err)
			}
			for rows.Next() {
				var c1, c2 string
				if err := rows.Scan(&c1, &c2); err != nil {
					rows.Close()
					return err
				}
				if nbrID, ok := cacheToNbr[c1]; ok {
					peerIDsSet[c2] = true
					pairs = append(pairs, edgePair{nbrID: nbrID, peerCacheID: c2, outgoing: true})
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()

			inRows, err := tx.QueryContext(ctx, `SELECT citing_node_id, cited_node_id FROM graph_edges WHERE cited_node_id IN (`+ph+`)`, args...)
			if err != nil {
				return fmt.Errorf("graph: neighbor cached incoming metrics: %w", err)
			}
			for inRows.Next() {
				var c1, c2 string
				if err := inRows.Scan(&c1, &c2); err != nil {
					inRows.Close()
					return err
				}
				if nbrID, ok := cacheToNbr[c2]; ok {
					peerIDsSet[c1] = true
					pairs = append(pairs, edgePair{nbrID: nbrID, peerCacheID: c1, outgoing: false})
				}
			}
			if err := inRows.Err(); err != nil {
				inRows.Close()
				return err
			}
			inRows.Close()
		}

		// Resolve peer cache IDs to canonical IDs (skipping private nodes when !allowPrivate).
		if len(peerIDsSet) > 0 {
			peerIDs := make([]string, 0, len(peerIDsSet))
			for id := range peerIDsSet {
				peerIDs = append(peerIDs, id)
			}
			peerCanon := make(map[string]string, len(peerIDs))
			for start := 0; start < len(peerIDs); start += sqlInBatchSize {
				batch := peerIDs[start:min(start+sqlInBatchSize, len(peerIDs))]
				ph, args := sqlPlaceholders(batch)
				rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(doi,''), COALESCE(arxiv_id,''), COALESCE(openalex_id,''), COALESCE(s2_id,'') FROM graph_nodes WHERE id IN (`+ph+`)`, args...)
				if err != nil {
					return fmt.Errorf("graph: resolve neighbor metric peers: %w", err)
				}
				for rows.Next() {
					var cid, doi, arxiv, oaID, s2ID string
					if err := rows.Scan(&cid, &doi, &arxiv, &oaID, &s2ID); err != nil {
						rows.Close()
						return err
					}
					if !allowPrivate && privIdents.matchesNode(doi, arxiv, oaID, s2ID) {
						continue
					}
					pid, matched, err := resolveExternalToVisiblePaperTx(ctx, tx, doi, arxiv, allowPrivate)
					if err != nil {
						rows.Close()
						return err
					}
					if matched {
						peerCanon[cid] = PaperNodeID(pid)
					} else if includeExternal {
						peerCanon[cid] = cid
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return err
				}
				rows.Close()
			}
			for _, p := range pairs {
				peerID, ok := peerCanon[p.peerCacheID]
				if !ok || peerID == p.nbrID {
					continue
				}
				if p.outgoing {
					nbrOutSets[p.nbrID][peerID] = true
				} else {
					nbrInSets[p.nbrID][peerID] = true
				}
			}
		}
	}

	for nid, nb := range byNeighbor {
		outSet := nbrOutSets[nid]
		inSet := nbrInSets[nid]
		nb.Node.OutDegree = len(outSet)
		nb.Node.InDegree = len(inSet)
		coCit := 0
		for citer := range inSet {
			if citer != seedNodeID && citer != nid && seedIncomingSet[citer] {
				coCit++
			}
		}
		bibCoup := 0
		for ref := range outSet {
			if ref != seedNodeID && ref != nid && seedOutgoingSet[ref] {
				bibCoup++
			}
		}
		nb.CoCitationCount = coCit
		nb.BibliographicCouplingCount = bibCoup
	}
	return nil
}

func sortNeighbors(items []Neighbor, sortKey string) {
	intPtrVal := func(p *int) int {
		if p == nil {
			return -1
		}
		return *p
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		switch sortKey {
		case SortYearDesc:
			ya, yb := intPtrVal(a.Node.Year), intPtrVal(b.Node.Year)
			if ya != yb {
				return ya > yb
			}
			ta, tb := strings.ToLower(a.Node.Title), strings.ToLower(b.Node.Title)
			if ta != tb {
				return ta < tb
			}
			return a.Node.ID < b.Node.ID
		case SortCitationsDesc:
			ca, cb := intPtrVal(a.Node.CitationCount), intPtrVal(b.Node.CitationCount)
			if ca != cb {
				return ca > cb
			}
			ya, yb := intPtrVal(a.Node.Year), intPtrVal(b.Node.Year)
			if ya != yb {
				return ya > yb
			}
			return a.Node.ID < b.Node.ID
		case SortTitleAsc:
			ta, tb := strings.ToLower(a.Node.Title), strings.ToLower(b.Node.Title)
			if ta != tb {
				return ta < tb
			}
			return a.Node.ID < b.Node.ID
		default: // SortInfluential
			if a.IsInfluential != b.IsInfluential {
				return a.IsInfluential
			}
			if a.Node.InLibrary != b.Node.InLibrary {
				return a.Node.InLibrary
			}
			scoreA := a.CoCitationCount + a.BibliographicCouplingCount
			scoreB := b.CoCitationCount + b.BibliographicCouplingCount
			if scoreA != scoreB {
				return scoreA > scoreB
			}
			ca, cb := intPtrVal(a.Node.CitationCount), intPtrVal(b.Node.CitationCount)
			if ca != cb {
				return ca > cb
			}
			ya, yb := intPtrVal(a.Node.Year), intPtrVal(b.Node.Year)
			if ya != yb {
				return ya > yb
			}
			return a.Node.ID < b.Node.ID
		}
	})
}

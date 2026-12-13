package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
)

type incidentScan struct {
	nodes         map[string]*Node
	edges         map[edgeKey]*loadedEdge
	usedCacheData bool
}

// collectIncidentTx performs strictly indexed SQL lookups around one node
// (library paper or cached external node) and hydrates only discovered neighbors.
func collectIncidentTx(
	ctx context.Context,
	tx *sql.Tx,
	seedNode *Node,
	dir string,
	includeExternal bool,
	includeUnmatchedRefs bool,
	allowPrivate bool,
	privIdents privateIdentSet,
) (*incidentScan, error) {
	res := &incidentScan{
		nodes: map[string]*Node{seedNode.ID: seedNode},
		edges: make(map[edgeKey]*loadedEdge),
	}

	var libPaperIDsToHydrate []string
	seenLibHydrate := map[string]bool{}
	if seedNode.InLibrary {
		seenLibHydrate[seedNode.PaperID] = true
	}
	queueLibHydrate := func(pid string) {
		if pid != "" && !seenLibHydrate[pid] {
			seenLibHydrate[pid] = true
			libPaperIDsToHydrate = append(libPaperIDsToHydrate, pid)
		}
	}

	// 1. Local refs (indexed by refs_paper_ordinal and refs_matched_paper).
	if seedNode.InLibrary {
		privMatchClause := ""
		if !allowPrivate {
			privMatchClause = " AND m.private = 0"
		}
		if dir == DirectionBoth || dir == DirectionOutgoing {
			rows, err := tx.QueryContext(ctx, `
				SELECT r.id, r.raw, COALESCE(r.title, ''), COALESCE(r.authors, ''), r.year, COALESCE(r.doi, ''),
				       CASE WHEN m.id IS NOT NULL AND m.deleted_at IS NULL`+privMatchClause+` THEN r.matched_paper_id ELSE NULL END,
				       CASE WHEN m.id IS NOT NULL AND m.deleted_at IS NULL AND m.private = 1 THEN 1 ELSE 0 END
				FROM refs r
				LEFT JOIN papers m ON m.id = r.matched_paper_id
				WHERE r.paper_id = ?
				ORDER BY r.ordinal ASC, r.id ASC
			`, seedNode.PaperID)
			if err != nil {
				return nil, fmt.Errorf("graph: query outgoing refs for %s: %w", seedNode.PaperID, err)
			}
			for rows.Next() {
				var (
					refID, raw, title, authors, rawDOI string
					yearNull                           sql.NullInt64
					matchedNull                        sql.NullString
					matchedPrivate                     int
				)
				if err := rows.Scan(&refID, &raw, &title, &authors, &yearNull, &rawDOI, &matchedNull, &matchedPrivate); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: scan outgoing ref: %w", err)
				}
				if matchedNull.Valid && matchedNull.String != "" {
					citedID := PaperNodeID(matchedNull.String)
					if citedID == seedNode.ID {
						continue
					}
					queueLibHydrate(matchedNull.String)
					mergeEdge(res.edges, seedNode.ID, citedID, SourceLocalRef, nil, nil, false, refID, raw)
				} else if includeUnmatchedRefs {
					// Never expose an edge pointing to a private library paper when !allowPrivate.
					if !allowPrivate && matchedPrivate != 0 {
						continue
					}
					normDOI, _ := ident.NormalizeDOI(rawDOI)
					if normDOI == "" && raw != "" {
						if dois := ident.FindDOIs(raw); len(dois) == 1 {
							normDOI = dois[0]
						}
					}
					normArXiv := deriveArXivFromDOI(normDOI)
					if normArXiv == "" && raw != "" {
						if arxs := ident.FindArXivIDs(raw); len(arxs) == 1 {
							normArXiv = arxs[0].ID
						}
					}
					if !allowPrivate && privIdents.matches(normDOI, normArXiv) {
						continue
					}
					extID := CanonicalExternalNodeID(normDOI, normArXiv, "", "", "ref:"+refID)
					if extID == seedNode.ID {
						continue
					}
					if _, exists := res.nodes[extID]; !exists {
						var yearPtr *int
						if yearNull.Valid && yearNull.Int64 > 0 {
							y := int(yearNull.Int64)
							yearPtr = &y
						}
						nodeTitle := strings.TrimSpace(title)
						if nodeTitle == "" {
							nodeTitle = strings.TrimSpace(raw)
						}
						var authorList []string
						if strings.TrimSpace(authors) != "" {
							for _, part := range strings.Split(authors, ";") {
								if t := strings.TrimSpace(part); t != "" {
									authorList = append(authorList, t)
								}
							}
						}
						res.nodes[extID] = &Node{
							ID:        extID,
							InLibrary: false,
							Title:     nodeTitle,
							Authors:   authorList,
							Year:      yearPtr,
							DOI:       normDOI,
							ArXivID:   normArXiv,
							Sources:   []string{SourceLocalRef},
						}
					}
					mergeEdge(res.edges, seedNode.ID, extID, SourceLocalRef, nil, nil, false, refID, raw)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graph: iterate outgoing refs: %w", err)
			}
			rows.Close()
		}

		if dir == DirectionBoth || dir == DirectionIncoming {
			privCiterClause := ""
			if !allowPrivate {
				privCiterClause = " AND cp.private = 0"
			}
			rows, err := tx.QueryContext(ctx, `
				SELECT r.id, r.paper_id, r.raw
				FROM refs r
				JOIN papers cp ON cp.id = r.paper_id AND cp.deleted_at IS NULL`+privCiterClause+`
				WHERE r.matched_paper_id = ?
				ORDER BY r.paper_id ASC, r.ordinal ASC, r.id ASC
			`, seedNode.PaperID)
			if err != nil {
				return nil, fmt.Errorf("graph: query incoming refs for %s: %w", seedNode.PaperID, err)
			}
			for rows.Next() {
				var refID, citingPaperID, raw string
				if err := rows.Scan(&refID, &citingPaperID, &raw); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: scan incoming ref: %w", err)
				}
				citingID := PaperNodeID(citingPaperID)
				if citingID == seedNode.ID {
					continue
				}
				queueLibHydrate(citingPaperID)
				mergeEdge(res.edges, citingID, seedNode.ID, SourceLocalRef, nil, nil, false, refID, raw)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graph: iterate incoming refs: %w", err)
			}
			rows.Close()
		}
	}

	// 2. Cached external edges (indexed by graph_edges_citing / graph_edges_cited).
	var seedCacheIDs []string
	if seedNode.InLibrary {
		var err error
		seedCacheIDs, err = findGraphNodeIDsForPaperTx(ctx, tx, seedNode.DOI, seedNode.ArXivID)
		if err != nil {
			return nil, err
		}
		if len(seedCacheIDs) > 0 {
			seedCachedNodes, err := hydrateGraphNodesTx(ctx, tx, seedCacheIDs)
			if err != nil {
				return nil, err
			}
			for _, gn := range seedCachedNodes {
				enrichLibraryNodeFromCache(seedNode, gn)
			}
		}
	} else {
		seedCacheIDs = []string{seedNode.ID}
	}

	if len(seedCacheIDs) > 0 {
		type rawCacheEdge struct {
			peerCacheID string
			outgoing    bool
			source      string
			contexts    []string
			intents     []string
			influential bool
		}
		var cacheEdges []rawCacheEdge
		peerCacheIDSet := make(map[string]bool)
		ph, args := sqlPlaceholders(seedCacheIDs)

		if dir == DirectionBoth || dir == DirectionOutgoing {
			rows, err := tx.QueryContext(ctx, `
				SELECT cited_node_id, source, contexts, intents, is_influential
				FROM graph_edges
				WHERE citing_node_id IN (`+ph+`)
				ORDER BY cited_node_id ASC, source ASC
			`, args...)
			if err != nil {
				return nil, fmt.Errorf("graph: query cached outgoing edges: %w", err)
			}
			for rows.Next() {
				var peerID, source, ctxJSON, intJSON string
				var infl int
				if err := rows.Scan(&peerID, &source, &ctxJSON, &intJSON, &infl); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: scan cached outgoing edge: %w", err)
				}
				var contexts, intents []string
				if err := json.Unmarshal([]byte(ctxJSON), &contexts); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: decode cached edge contexts: %w", err)
				}
				if err := json.Unmarshal([]byte(intJSON), &intents); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: decode cached edge intents: %w", err)
				}
				peerCacheIDSet[peerID] = true
				cacheEdges = append(cacheEdges, rawCacheEdge{
					peerCacheID: peerID,
					outgoing:    true,
					source:      source,
					contexts:    contexts,
					intents:     intents,
					influential: infl != 0,
				})
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graph: iterate cached outgoing edges: %w", err)
			}
			rows.Close()
		}

		if dir == DirectionBoth || dir == DirectionIncoming {
			rows, err := tx.QueryContext(ctx, `
				SELECT citing_node_id, source, contexts, intents, is_influential
				FROM graph_edges
				WHERE cited_node_id IN (`+ph+`)
				ORDER BY citing_node_id ASC, source ASC
			`, args...)
			if err != nil {
				return nil, fmt.Errorf("graph: query cached incoming edges: %w", err)
			}
			for rows.Next() {
				var peerID, source, ctxJSON, intJSON string
				var infl int
				if err := rows.Scan(&peerID, &source, &ctxJSON, &intJSON, &infl); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: scan cached incoming edge: %w", err)
				}
				var contexts, intents []string
				if err := json.Unmarshal([]byte(ctxJSON), &contexts); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: decode cached edge contexts: %w", err)
				}
				if err := json.Unmarshal([]byte(intJSON), &intents); err != nil {
					rows.Close()
					return nil, fmt.Errorf("graph: decode cached edge intents: %w", err)
				}
				peerCacheIDSet[peerID] = true
				cacheEdges = append(cacheEdges, rawCacheEdge{
					peerCacheID: peerID,
					outgoing:    false,
					source:      source,
					contexts:    contexts,
					intents:     intents,
					influential: infl != 0,
				})
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graph: iterate cached incoming edges: %w", err)
			}
			rows.Close()
		}

		if len(peerCacheIDSet) > 0 {
			peerIDs := make([]string, 0, len(peerCacheIDSet))
			for id := range peerCacheIDSet {
				peerIDs = append(peerIDs, id)
			}
			hydratedPeers, err := hydrateGraphNodesTx(ctx, tx, peerIDs)
			if err != nil {
				return nil, err
			}

			// Map each peer graph_node to either a visible library paper or external node.
			peerCanon := make(map[string]string, len(hydratedPeers))
			peerLibEnrich := make(map[string]rawGraphNode)
			for cid, gn := range hydratedPeers {
				if !allowPrivate && privIdents.matchesNode(gn.DOI, gn.ArXivID, gn.OpenAlexID, gn.S2ID) {
					continue
				}
				pid, matched, err := resolveExternalToVisiblePaperTx(ctx, tx, gn.DOI, gn.ArXivID, allowPrivate)
				if err != nil {
					return nil, err
				}
				if matched {
					canonID := PaperNodeID(pid)
					peerCanon[cid] = canonID
					queueLibHydrate(pid)
					peerLibEnrich[canonID] = gn
					continue
				}
				if !includeExternal {
					continue
				}
				peerCanon[cid] = gn.ID
				if existing, ok := res.nodes[gn.ID]; ok {
					mergeNodeMetadata(existing, gn.Title, gn.Authors, gn.Year, gn.Venue, gn.DOI, gn.ArXivID, gn.OpenAlexID, gn.S2ID, gn.URL, gn.CitationCount)
				} else {
					res.nodes[gn.ID] = rawGraphNodeToNode(gn)
				}
			}

			// Hydrate any newly discovered library peers before attaching edges.
			if len(libPaperIDsToHydrate) > 0 {
				libNodes, err := hydrateLibraryNodesTx(ctx, tx, libPaperIDsToHydrate, allowPrivate)
				if err != nil {
					return nil, err
				}
				for pid, n := range libNodes {
					if gn, ok := peerLibEnrich[n.ID]; ok {
						enrichLibraryNodeFromCache(n, gn)
					}
					res.nodes[n.ID] = n
					_ = pid
				}
				libPaperIDsToHydrate = nil
			}

			for _, ce := range cacheEdges {
				peerID, ok := peerCanon[ce.peerCacheID]
				if !ok || peerID == seedNode.ID {
					continue
				}
				if _, ok := res.nodes[peerID]; !ok {
					continue
				}
				if ce.outgoing {
					mergeEdge(res.edges, seedNode.ID, peerID, ce.source, ce.contexts, ce.intents, ce.influential, "", "")
				} else {
					mergeEdge(res.edges, peerID, seedNode.ID, ce.source, ce.contexts, ce.intents, ce.influential, "", "")
				}
				res.usedCacheData = true
				addUniqueStr(&res.nodes[seedNode.ID].Sources, ce.source)
				addUniqueStr(&res.nodes[peerID].Sources, ce.source)
			}
		}
	}

	// Hydrate any remaining library papers discovered via local refs.
	if len(libPaperIDsToHydrate) > 0 {
		libNodes, err := hydrateLibraryNodesTx(ctx, tx, libPaperIDsToHydrate, allowPrivate)
		if err != nil {
			return nil, err
		}
		for _, n := range libNodes {
			res.nodes[n.ID] = n
		}
	}

	return res, nil
}

// GetSubgraph builds a local citation subgraph from parsed references and cached
// external nodes/edges using targeted indexed SQL queries. Never accesses network.
func (s *Service) GetSubgraph(ctx context.Context, opts SubgraphOptions) (Subgraph, error) {
	if s.db == nil || s.db.Reader() == nil {
		return Subgraph{}, fmt.Errorf("%w: graph database is not configured", ErrInvalidInput)
	}
	dir, err := NormalizeDirection(opts.Direction)
	if err != nil {
		return Subgraph{}, err
	}
	depth := opts.Depth
	if depth == 0 {
		depth = DefaultSubgraphDepth
	}
	if depth < 0 || depth > MaxSubgraphDepth {
		return Subgraph{}, fmt.Errorf("%w: depth must be between 1 and %d", ErrInvalidInput, MaxSubgraphDepth)
	}
	maxNodes := opts.MaxNodes
	if maxNodes == 0 {
		maxNodes = DefaultSubgraphMaxNodes
	}
	if maxNodes < 1 || maxNodes > MaxSubgraphMaxNodes {
		return Subgraph{}, fmt.Errorf("%w: maxNodes must be between 1 and %d", ErrInvalidInput, MaxSubgraphMaxNodes)
	}

	tx, err := s.db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Subgraph{}, fmt.Errorf("graph: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var privIdents privateIdentSet
	if !opts.AllowPrivate {
		privIdents, err = loadPrivateIdentsTx(ctx, tx)
		if err != nil {
			return Subgraph{}, err
		}
	}

	selectedNodes := make(map[string]*Node)
	allEdges := make(map[edgeKey]*loadedEdge)
	var seedNodeIDs []string
	truncated := false
	usedCacheData := false

	seedPaperIDs := append([]string(nil), opts.SeedPaperIDs...)
	hasExplicitScope := len(seedPaperIDs) > 0
	if opts.CollectionID != "" {
		colID := strings.TrimSpace(opts.CollectionID)
		if colID == "" {
			return Subgraph{}, fmt.Errorf("%w: collectionId is required", ErrInvalidInput)
		}
		hasExplicitScope = true
		colSeeds, err := resolveCollectionSeedsTx(ctx, tx, colID, opts.Recursive, opts.AllowPrivate)
		if err != nil {
			return Subgraph{}, err
		}
		seedPaperIDs = append(seedPaperIDs, colSeeds...)
	}

	if hasExplicitScope && len(seedPaperIDs) == 0 {
		return Subgraph{
			SeedNodeIDs: []string{},
			Nodes:       []Node{},
			Edges:       []Edge{},
			Scope:       ScopeLocalLibrary,
		}, nil
	}

	if len(seedPaperIDs) > 0 {
		// Deduplicate and hydrate seed papers.
		var cleanSeeds []string
		seenSeeds := make(map[string]bool, len(seedPaperIDs))
		for _, pid := range seedPaperIDs {
			pid = strings.TrimSpace(pid)
			if pid != "" && !seenSeeds[pid] {
				seenSeeds[pid] = true
				cleanSeeds = append(cleanSeeds, pid)
			}
		}
		if len(cleanSeeds) == 0 {
			return Subgraph{}, fmt.Errorf("%w: no valid seed paper IDs", ErrInvalidInput)
		}
		seedMap, err := hydrateLibraryNodesTx(ctx, tx, cleanSeeds, opts.AllowPrivate)
		if err != nil {
			return Subgraph{}, err
		}
		var frontier []*Node
		for _, pid := range cleanSeeds {
			n, ok := seedMap[pid]
			if !ok {
				return Subgraph{}, fmt.Errorf("%w: paper %q", ErrNotFound, pid)
			}
			seedNodeIDs = append(seedNodeIDs, n.ID)
			if len(selectedNodes) >= maxNodes {
				truncated = true
				continue
			}
			selectedNodes[n.ID] = n
			frontier = append(frontier, n)
		}

		// Hop-by-hop indexed frontier expansion up to depth hops and maxNodes cap.
		// Each hop pools every frontier neighbour first and applies the cap with
		// stratifiedPick, so truncation is year-balanced instead of order-biased.
		seedSet := make(map[string]bool, len(seedNodeIDs))
		for _, id := range seedNodeIDs {
			seedSet[id] = true
		}
		type hopScan struct {
			cur *Node
			inc *incidentScan
		}
		for hop := 0; hop < depth && len(frontier) > 0; hop++ {
			var scans []hopScan
			cands := map[string]*Node{}
			directRefs := map[string]bool{}
			for _, cur := range frontier {
				inc, err := collectIncidentTx(ctx, tx, cur, dir, opts.IncludeExternal, opts.IncludeUnmatchedRefs, opts.AllowPrivate, privIdents)
				if err != nil {
					return Subgraph{}, err
				}
				if inc.usedCacheData {
					usedCacheData = true
				}
				scans = append(scans, hopScan{cur: cur, inc: inc})
				for id, nb := range inc.nodes {
					if id == cur.ID {
						continue
					}
					if _, exists := selectedNodes[id]; exists {
						continue
					}
					if _, dup := cands[id]; !dup {
						cands[id] = nb
					}
				}
				if hop == 0 && seedSet[cur.ID] {
					for k := range inc.edges {
						if k.citing == cur.ID {
							directRefs[k.cited] = true
						}
					}
				}
			}
			candList := make([]*Node, 0, len(cands))
			for _, nb := range cands {
				candList = append(candList, nb)
			}
			picked, dropped := stratifiedPick(candList, directRefs, maxNodes-len(selectedNodes))
			if dropped {
				truncated = true
			}
			var nextFrontier []*Node
			for _, nb := range picked {
				selectedNodes[nb.ID] = nb
				nextFrontier = append(nextFrontier, nb)
			}
			for _, sc := range scans {
				for _, e := range sc.inc.edges {
					if _, ok1 := selectedNodes[e.CitingID]; ok1 {
						if _, ok2 := selectedNodes[e.CitedID]; ok2 {
							for _, src := range e.Sources {
								mergeEdge(allEdges, e.CitingID, e.CitedID, src, e.Contexts, e.Intents, e.IsInfluential, e.RefID, e.RawRef)
							}
						}
					}
				}
			}
			frontier = nextFrontier
		}

		// Also collect edges between any pair of already-selected nodes at the outer ring.
		for _, n := range selectedNodes {
			if !n.InLibrary {
				continue
			}
			inc, err := collectIncidentTx(ctx, tx, n, DirectionOutgoing, opts.IncludeExternal, false, opts.AllowPrivate, privIdents)
			if err != nil {
				return Subgraph{}, err
			}
			if inc.usedCacheData {
				usedCacheData = true
			}
			for _, e := range inc.edges {
				if _, ok1 := selectedNodes[e.CitingID]; ok1 {
					if _, ok2 := selectedNodes[e.CitedID]; ok2 {
						for _, src := range e.Sources {
							mergeEdge(allEdges, e.CitingID, e.CitedID, src, e.Contexts, e.Intents, e.IsInfluential, e.RefID, e.RawRef)
						}
					}
				}
			}
		}
	} else {
		// Unseeded full local visible graph: select visible library papers first (bounded by maxNodes).
		// Never dump disconnected/orphaned graph_nodes (prevents private-paper cache leaks).
		privClause := ""
		if !opts.AllowPrivate {
			privClause = " AND private = 0"
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id FROM papers WHERE deleted_at IS NULL`+privClause+` ORDER BY id ASC LIMIT ?
		`, maxNodes+1)
		if err != nil {
			return Subgraph{}, fmt.Errorf("graph: list visible papers: %w", err)
		}
		var pids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return Subgraph{}, err
			}
			pids = append(pids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Subgraph{}, err
		}
		rows.Close()
		if len(pids) > maxNodes {
			truncated = true
			pids = pids[:maxNodes]
		}
		libMap, err := hydrateLibraryNodesTx(ctx, tx, pids, opts.AllowPrivate)
		if err != nil {
			return Subgraph{}, err
		}
		for _, pid := range pids {
			if n, ok := libMap[pid]; ok {
				selectedNodes[n.ID] = n
			}
		}
		// Collect edges among selected library papers (and directly connected external nodes if room remains).
		for _, pid := range pids {
			n, ok := libMap[pid]
			if !ok {
				continue
			}
			inc, err := collectIncidentTx(ctx, tx, n, DirectionBoth, opts.IncludeExternal, opts.IncludeUnmatchedRefs, opts.AllowPrivate, privIdents)
			if err != nil {
				return Subgraph{}, err
			}
			if inc.usedCacheData {
				usedCacheData = true
			}
			var extIDs []string
			for id, nd := range inc.nodes {
				if !nd.InLibrary {
					extIDs = append(extIDs, id)
				}
			}
			sort.Strings(extIDs)
			for _, eid := range extIDs {
				if _, exists := selectedNodes[eid]; !exists {
					if len(selectedNodes) >= maxNodes {
						truncated = true
						continue
					}
					selectedNodes[eid] = inc.nodes[eid]
				}
			}
			for _, e := range inc.edges {
				if _, ok1 := selectedNodes[e.CitingID]; ok1 {
					if _, ok2 := selectedNodes[e.CitedID]; ok2 {
						for _, src := range e.Sources {
							mergeEdge(allEdges, e.CitingID, e.CitedID, src, e.Contexts, e.Intents, e.IsInfluential, e.RefID, e.RawRef)
						}
					}
				}
			}
		}
	}

	inDeg := make(map[string]int, len(selectedNodes))
	outDeg := make(map[string]int, len(selectedNodes))
	edges := make([]Edge, 0, len(allEdges))
	for k, e := range allEdges {
		edges = append(edges, e.Edge)
		outDeg[k.citing]++
		inDeg[k.cited]++
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].CitingID != edges[j].CitingID {
			return edges[i].CitingID < edges[j].CitingID
		}
		return edges[i].CitedID < edges[j].CitedID
	})

	nodes := make([]Node, 0, len(selectedNodes))
	for id, nPtr := range selectedNodes {
		n := *nPtr
		n.InDegree = inDeg[id]
		n.OutDegree = outDeg[id]
		if len(n.Sources) > 1 {
			sort.Strings(n.Sources)
		}
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	if seedNodeIDs == nil {
		seedNodeIDs = []string{}
	}
	scope := ScopeLocalLibrary
	if usedCacheData || opts.IncludeExternal {
		scope = ScopeLocalCache
	}
	return Subgraph{
		SeedNodeIDs: seedNodeIDs,
		Nodes:       nodes,
		Edges:       edges,
		Scope:       scope,
		Truncated:   truncated,
	}, nil
}

func resolveCollectionSeedsTx(ctx context.Context, tx *sql.Tx, collectionID string, recursive bool, allowPrivate bool) ([]string, error) {
	cid := strings.TrimSpace(collectionID)
	if cid == "" {
		return nil, fmt.Errorf("%w: collectionId is required", ErrInvalidInput)
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM collections WHERE id = ?`, cid).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: collection %q", ErrNotFound, cid)
		}
		return nil, fmt.Errorf("graph: check collection %q: %w", cid, err)
	}

	privClause := ""
	if !allowPrivate {
		privClause = " AND p.private = 0"
	}

	var query string
	if recursive {
		query = `
			WITH RECURSIVE subcols(id) AS (
				SELECT id FROM collections WHERE id = ?
				UNION
				SELECT c.id FROM collections c JOIN subcols sc ON c.parent_id = sc.id
			)
			SELECT DISTINCT cp.paper_id
			FROM collection_papers cp
			JOIN subcols sc ON sc.id = cp.collection_id
			JOIN papers p ON p.id = cp.paper_id
			WHERE p.deleted_at IS NULL` + privClause + `
			ORDER BY cp.paper_id ASC
		`
	} else {
		query = `
			SELECT DISTINCT cp.paper_id
			FROM collection_papers cp
			JOIN papers p ON p.id = cp.paper_id
			WHERE cp.collection_id = ? AND p.deleted_at IS NULL` + privClause + `
			ORDER BY cp.paper_id ASC
		`
	}

	rows, err := tx.QueryContext(ctx, query, cid)
	if err != nil {
		return nil, fmt.Errorf("graph: query collection %q seeds: %w", cid, err)
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, fmt.Errorf("graph: scan collection seed: %w", err)
		}
		out = append(out, pid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("graph: iterate collection seeds: %w", err)
	}
	return out, nil
}

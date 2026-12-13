package graph

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// Paths finds shortest citation paths between two visible papers using
// indexed bidirectional frontier BFS in SQLite and hydrates full node/edge
// metadata ONLY for the winning paths. Private papers are excluded
// from intermediate hops when opts.AllowPrivate is false. Never accesses network.
func (s *Service) Paths(ctx context.Context, opts PathsOptions) (PathsResult, error) {
	if s.db == nil || s.db.Reader() == nil {
		return PathsResult{}, fmt.Errorf("%w: graph database is not configured", ErrInvalidInput)
	}
	maxHops := opts.MaxHops
	if maxHops == 0 {
		maxHops = DefaultMaxHops
	}
	if maxHops < 1 || maxHops > MaxHopsCap {
		return PathsResult{}, fmt.Errorf("%w: maxHops must be between 1 and %d", ErrInvalidInput, MaxHopsCap)
	}
	maxPaths := opts.MaxPaths
	if maxPaths == 0 {
		maxPaths = DefaultMaxPaths
	}
	if maxPaths < 1 || maxPaths > MaxPathsCap {
		return PathsResult{}, fmt.Errorf("%w: maxPaths must be between 1 and %d", ErrInvalidInput, MaxPathsCap)
	}

	tx, err := s.db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PathsResult{}, fmt.Errorf("graph: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	fromPID := strings.TrimSpace(opts.FromPaperID)
	toPID := strings.TrimSpace(opts.ToPaperID)
	fromNodeID := PaperNodeID(fromPID)
	toNodeID := PaperNodeID(toPID)

	var privIdents privateIdentSet
	if !opts.AllowPrivate {
		privIdents, err = loadPrivateIdentsTx(ctx, tx)
		if err != nil {
			return PathsResult{}, err
		}
	}

	var hasCachedEdgesInt int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM graph_edges)`).Scan(&hasCachedEdgesInt); err != nil {
		return PathsResult{}, fmt.Errorf("graph: check cached edges: %w", err)
	}

	exp := newPathFrontierExpander(tx, opts.AllowPrivate, opts.IncludeExternal, privIdents, hasCachedEdgesInt != 0)
	if err := exp.ensureVisiblePapers(ctx, []string{fromPID, toPID}); err != nil {
		return PathsResult{}, err
	}
	if !exp.paperVisible[fromPID] {
		return PathsResult{}, fmt.Errorf("%w: from paper %q", ErrNotFound, opts.FromPaperID)
	}
	if !exp.paperVisible[toPID] {
		return PathsResult{}, fmt.Errorf("%w: to paper %q", ErrNotFound, opts.ToPaperID)
	}

	if fromPID == toPID {
		libMap, err := hydrateLibraryNodesTx(ctx, tx, []string{fromPID}, opts.AllowPrivate)
		if err != nil {
			return PathsResult{}, err
		}
		n := *libMap[fromPID]
		scope := ScopeLocalLibrary
		if opts.IncludeExternal {
			scope = ScopeLocalCache
		}
		return PathsResult{
			FromNodeID: fromNodeID,
			ToNodeID:   toNodeID,
			Directed:   opts.Directed,
			MaxHops:    maxHops,
			Scope:      scope,
			Found:      true,
			Nodes:      []Node{n},
			Paths: []Path{{
				NodeIDs: []string{fromNodeID},
				Edges:   []Edge{},
				Length:  0,
			}},
		}, nil
	}

	// Bidirectional frontier BFS: always expands the smaller frontier so
	// search work stays O(b^(d/2)) via indexed SQLite lookups.
	fwdDir := DirectionOutgoing
	bwdDir := DirectionIncoming
	if !opts.Directed {
		fwdDir = DirectionBoth
		bwdDir = DirectionBoth
	}

	fwdDist := map[string]int{fromNodeID: 0}
	bwdDist := map[string]int{toNodeID: 0}
	fwdParents := make(map[string][]string)
	bwdChildren := make(map[string][]string)
	fwdFrontier := []string{fromNodeID}
	bwdFrontier := []string{toNodeID}
	fwdLevel, bwdLevel := 0, 0
	bestDist := maxHops + 1
	usedCacheData := false

	for fwdLevel+bwdLevel < maxHops && fwdLevel+bwdLevel < bestDist && len(fwdFrontier) > 0 && len(bwdFrontier) > 0 {
		if len(fwdFrontier) <= len(bwdFrontier) {
			adj, usedCache, err := exp.expandFrontier(ctx, fwdFrontier, fwdDir)
			if err != nil {
				return PathsResult{}, err
			}
			if usedCache {
				usedCacheData = true
			}
			nextLevel := fwdLevel + 1
			var nextFrontier []string
			for _, u := range fwdFrontier {
				for _, v := range adj[u] {
					if v == u {
						continue
					}
					if d, seen := fwdDist[v]; !seen {
						fwdDist[v] = nextLevel
						fwdParents[v] = append(fwdParents[v], u)
						nextFrontier = append(nextFrontier, v)
					} else if d == nextLevel {
						fwdParents[v] = append(fwdParents[v], u)
					}
					if bd, hit := bwdDist[v]; hit && nextLevel+bd < bestDist {
						bestDist = nextLevel + bd
					}
				}
			}
			fwdLevel = nextLevel
			fwdFrontier = nextFrontier
		} else {
			adj, usedCache, err := exp.expandFrontier(ctx, bwdFrontier, bwdDir)
			if err != nil {
				return PathsResult{}, err
			}
			if usedCache {
				usedCacheData = true
			}
			nextLevel := bwdLevel + 1
			var nextFrontier []string
			for _, v := range bwdFrontier {
				for _, u := range adj[v] {
					if u == v {
						continue
					}
					if d, seen := bwdDist[u]; !seen {
						bwdDist[u] = nextLevel
						bwdChildren[u] = append(bwdChildren[u], v)
						nextFrontier = append(nextFrontier, u)
					} else if d == nextLevel {
						bwdChildren[u] = append(bwdChildren[u], v)
					}
					if fd, hit := fwdDist[u]; hit && fd+nextLevel < bestDist {
						bestDist = fd + nextLevel
					}
				}
			}
			bwdLevel = nextLevel
			bwdFrontier = nextFrontier
		}
	}

	scope := ScopeLocalLibrary
	if usedCacheData || opts.IncludeExternal {
		scope = ScopeLocalCache
	}

	if bestDist > maxHops {
		return PathsResult{
			FromNodeID: fromNodeID,
			ToNodeID:   toNodeID,
			Directed:   opts.Directed,
			MaxHops:    maxHops,
			Scope:      scope,
			Found:      false,
			Nodes:      []Node{},
			Paths:      []Path{},
		}, nil
	}

	// Build exact layered shortest-path DAG from all meeting nodes where
	// fwdDist[m] + bwdDist[m] == bestDist.
	var meeting []string
	for m, fd := range fwdDist {
		if bd, ok := bwdDist[m]; ok && fd+bd == bestDist {
			meeting = append(meeting, m)
		}
	}

	dagNextSet := make(map[string]map[string]bool)
	addDagEdge := func(u, v string) {
		m := dagNextSet[u]
		if m == nil {
			m = make(map[string]bool)
			dagNextSet[u] = m
		}
		m[v] = true
	}

	seenBack := make(map[string]bool, len(meeting))
	backQ := make([]string, 0, len(meeting))
	for _, m := range meeting {
		seenBack[m] = true
		backQ = append(backQ, m)
	}
	for len(backQ) > 0 {
		cur := backQ[0]
		backQ = backQ[1:]
		for _, par := range fwdParents[cur] {
			addDagEdge(par, cur)
			if !seenBack[par] {
				seenBack[par] = true
				backQ = append(backQ, par)
			}
		}
	}

	seenFwd := make(map[string]bool, len(meeting))
	fwdQ := make([]string, 0, len(meeting))
	for _, m := range meeting {
		seenFwd[m] = true
		fwdQ = append(fwdQ, m)
	}
	for len(fwdQ) > 0 {
		cur := fwdQ[0]
		fwdQ = fwdQ[1:]
		for _, child := range bwdChildren[cur] {
			addDagEdge(cur, child)
			if !seenFwd[child] {
				seenFwd[child] = true
				fwdQ = append(fwdQ, child)
			}
		}
	}

	dagNext := make(map[string][]string, len(dagNextSet))
	for u, vs := range dagNextSet {
		list := make([]string, 0, len(vs))
		for v := range vs {
			list = append(list, v)
		}
		sort.Strings(list)
		dagNext[u] = list
	}

	// Reconstruct up to maxPaths deterministic shortest paths in lexicographical order.
	var rawPaths [][]string
	var dfs func(cur string, seq []string)
	dfs = func(cur string, seq []string) {
		if len(rawPaths) >= maxPaths {
			return
		}
		if cur == toNodeID {
			cp := append([]string(nil), seq...)
			rawPaths = append(rawPaths, cp)
			return
		}
		for _, nxt := range dagNext[cur] {
			if len(rawPaths) >= maxPaths {
				return
			}
			dfs(nxt, append(seq, nxt))
		}
	}
	dfs(fromNodeID, []string{fromNodeID})

	// Hydrate ONLY winning nodes and winning edges (<= maxPaths * maxHops)!
	usedNodeIDs := make(map[string]bool)
	var winLibPIDs, winExtIDs []string
	for _, seq := range rawPaths {
		for _, nid := range seq {
			if !usedNodeIDs[nid] {
				usedNodeIDs[nid] = true
				if strings.HasPrefix(nid, "paper:") {
					winLibPIDs = append(winLibPIDs, strings.TrimPrefix(nid, "paper:"))
				} else {
					winExtIDs = append(winExtIDs, nid)
				}
			}
		}
	}

	hydratedLib, err := hydrateLibraryNodesTx(ctx, tx, winLibPIDs, opts.AllowPrivate)
	if err != nil {
		return PathsResult{}, err
	}
	hydratedExt, err := hydrateGraphNodesTx(ctx, tx, winExtIDs)
	if err != nil {
		return PathsResult{}, err
	}

	winNodesMap := make(map[string]*Node, len(usedNodeIDs))
	for nid := range usedNodeIDs {
		if strings.HasPrefix(nid, "paper:") {
			pid := strings.TrimPrefix(nid, "paper:")
			if n, ok := hydratedLib[pid]; ok {
				winNodesMap[n.ID] = n
			}
		} else if gn, ok := hydratedExt[nid]; ok {
			winNodesMap[gn.ID] = rawGraphNodeToNode(gn)
		}
	}

	// Hydrate exact Edge details and local degrees only for winning nodes.
	winEdges := make(map[edgeKey]*loadedEdge)
	for _, n := range winNodesMap {
		inc, err := collectIncidentTx(ctx, tx, n, DirectionBoth, opts.IncludeExternal, false, opts.AllowPrivate, privIdents)
		if err != nil {
			return PathsResult{}, err
		}
		outDeg, inDeg := 0, 0
		for k, e := range inc.edges {
			if k.citing == n.ID {
				outDeg++
			}
			if k.cited == n.ID {
				inDeg++
			}
			if _, ok1 := winNodesMap[k.citing]; ok1 {
				if _, ok2 := winNodesMap[k.cited]; ok2 {
					for _, src := range e.Sources {
						mergeEdge(winEdges, k.citing, k.cited, src, e.Contexts, e.Intents, e.IsInfluential, e.RefID, e.RawRef)
					}
				}
			}
		}
		n.OutDegree = outDeg
		n.InDegree = inDeg
	}

	paths := make([]Path, 0, len(rawPaths))
	for _, seq := range rawPaths {
		pEdges := make([]Edge, 0, len(seq)-1)
		for i := 0; i+1 < len(seq); i++ {
			uID, vID := seq[i], seq[i+1]
			if e := winEdges[edgeKey{citing: uID, cited: vID}]; e != nil {
				pEdges = append(pEdges, e.Edge)
			} else if !opts.Directed {
				if rev := winEdges[edgeKey{citing: vID, cited: uID}]; rev != nil {
					pEdges = append(pEdges, rev.Edge)
				}
			}
		}
		paths = append(paths, Path{
			NodeIDs: seq,
			Edges:   pEdges,
			Length:  len(seq) - 1,
		})
	}

	nodes := make([]Node, 0, len(winNodesMap))
	for _, nPtr := range winNodesMap {
		nodes = append(nodes, *nPtr)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })

	return PathsResult{
		FromNodeID: fromNodeID,
		ToNodeID:   toNodeID,
		Directed:   opts.Directed,
		MaxHops:    maxHops,
		Scope:      scope,
		Found:      true,
		Nodes:      nodes,
		Paths:      paths,
	}, nil
}

package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// GraphBackend defines the citation graph read and expansion preflight
// operations required by graph.* handlers.
type GraphBackend interface {
	GetSubgraph(ctx context.Context, opts graph.SubgraphOptions) (graph.Subgraph, error)
	Neighbors(ctx context.Context, opts graph.NeighborsOptions) (graph.NeighborsResult, error)
	Paths(ctx context.Context, opts graph.PathsOptions) (graph.PathsResult, error)
	Context(ctx context.Context, opts graph.ContextOptions) (graph.ContextResult, error)
	CheckExpansionPreflight(ctx context.Context, req graph.ExpandRequest) (graph.PreflightResult, error)
}

// GraphDeps holds dependencies for graph.* operations.
type GraphDeps struct {
	CommonDeps
	Graph     GraphBackend
	Jobs      JobBackend
	Bus       *event.Bus
	ShortWait time.Duration
}

// GraphGetIn is the input for graph.get (reads local library + cached graph only).
type GraphGetIn struct {
	Seeds                []op.Selector `json:"seeds,omitzero" jsonschema:"Optional seed paper selectors; omit to read the visible local library graph"`
	Depth                int           `json:"depth,omitzero" jsonschema:"Traversal hop depth from seeds (default 1, max 3)"`
	Direction            string        `json:"direction,omitzero" jsonschema:"Citation direction: both, outgoing, or incoming"`
	IncludeExternal      *bool         `json:"includeExternal,omitzero" jsonschema:"Include cached external nodes from prior expansions (default true)"`
	IncludeUnmatchedRefs bool          `json:"includeUnmatchedRefs,omitzero" jsonschema:"Include unmatched local parsed references as external nodes"`
	MaxNodes             int           `json:"maxNodes,omitzero" jsonschema:"Maximum nodes returned (default 200, max 1000)"`
	Budget               op.Budget     `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// GraphGetOut is the output for graph.get.
type GraphGetOut struct {
	SeedNodeIDs []string       `json:"seedNodeIds"`
	Nodes       []graph.Node   `json:"nodes"`
	Edges       []graph.Edge   `json:"edges"`
	Scope       string         `json:"scope"`
	Truncated   bool           `json:"truncated,omitzero"`
	Warnings    []errs.Warning `json:"warnings,omitzero"`
}

// GraphNeighborsIn is the input for graph.neighbors (reads local library + cached graph only).
type GraphNeighborsIn struct {
	Selector             *op.Selector `json:"selector,omitzero" jsonschema:"Target visible library paper selector"`
	NodeID               string       `json:"nodeId,omitzero" jsonschema:"Alternative cached graph node ID (mutually exclusive with selector)"`
	Direction            string       `json:"direction,omitzero" jsonschema:"Citation direction: both, outgoing, or incoming"`
	IncludeExternal      *bool        `json:"includeExternal,omitzero" jsonschema:"Include cached external neighbor nodes (default true)"`
	IncludeUnmatchedRefs bool         `json:"includeUnmatchedRefs,omitzero" jsonschema:"Include unmatched local parsed references"`
	Sort                 string       `json:"sort,omitzero" jsonschema:"Sort order: influential (default), yearDesc, citationsDesc, titleAsc"`
	Page                 op.Page      `json:"page,omitzero" jsonschema:"Keyset pagination cursor and limit"`
	Budget               op.Budget    `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// GraphNeighborsOut is the paginated output for graph.neighbors.
type GraphNeighborsOut struct {
	Seed       graph.Node       `json:"seed"`
	Data       []graph.Neighbor `json:"data"`
	NextCursor string           `json:"nextCursor,omitzero"`
	Total      *int             `json:"total,omitzero"`
	Scope      string           `json:"scope"`
	Warnings   []errs.Warning   `json:"warnings,omitzero"`
}

// GraphPathsIn is the input for graph.paths (reads local library + cached graph only).
type GraphPathsIn struct {
	From            op.Selector `json:"from" jsonschema:"Source visible paper selector"`
	To              op.Selector `json:"to" jsonschema:"Destination visible paper selector"`
	MaxHops         int         `json:"maxHops,omitzero" jsonschema:"Maximum path length in edges (default 4, max 6)"`
	MaxPaths        int         `json:"maxPaths,omitzero" jsonschema:"Maximum shortest paths returned (default 5, max 20)"`
	Directed        *bool       `json:"directed,omitzero" jsonschema:"Follow directed citation edges citing->cited (default true)"`
	IncludeExternal *bool       `json:"includeExternal,omitzero" jsonschema:"Allow cached external nodes as intermediate hops (default true)"`
	Budget          op.Budget   `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// GraphPathsOut is the output for graph.paths.
type GraphPathsOut struct {
	FromNodeID string         `json:"fromNodeId"`
	ToNodeID   string         `json:"toNodeId"`
	Directed   bool           `json:"directed"`
	MaxHops    int            `json:"maxHops"`
	Scope      string         `json:"scope"`
	Found      bool           `json:"found"`
	Nodes      []graph.Node   `json:"nodes"`
	Paths      []graph.Path   `json:"paths"`
	Warnings   []errs.Warning `json:"warnings,omitzero"`
}

// GraphContextIn is the input for graph.context (reads local library + cached graph only).
type GraphContextIn struct {
	Selector  op.Selector  `json:"selector" jsonschema:"Target visible paper selector"`
	Peer      *op.Selector `json:"peer,omitzero" jsonschema:"Optional second visible paper to narrow citation context"`
	Direction string       `json:"direction,omitzero" jsonschema:"Citation direction: both, outgoing, or incoming"`
	Limit     int          `json:"limit,omitzero" jsonschema:"Maximum context items returned (default 50, max 200)"`
	Budget    op.Budget    `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// GraphContextOut is the output for graph.context.
type GraphContextOut struct {
	PaperID  string                  `json:"paperId"`
	Items    []graph.CitationContext `json:"items"`
	Scope    string                  `json:"scope"`
	Warnings []errs.Warning          `json:"warnings,omitzero"`
}

// GraphExpandIn is the input for graph.expand (1-hop approval-gated, budgeted external expansion).
type GraphExpandIn struct {
	RequestID   string        `json:"requestId,omitzero" jsonschema:"Optional caller idempotency request ID"`
	DryRun      bool          `json:"dryRun,omitzero" jsonschema:"Preview cache hits, approvals, and request budget without enqueueing network work"`
	Seeds       []op.Selector `json:"seeds" jsonschema:"Non-private visible seed paper selectors (1 to 20)"`
	Providers   []string      `json:"providers,omitzero" jsonschema:"Optional subset of approved providers (openalex, semanticscholar)"`
	Direction   string        `json:"direction,omitzero" jsonschema:"Expansion direction: both (default), references, or citations"`
	MaxRequests int           `json:"maxRequests,omitzero" jsonschema:"Maximum external HTTP requests for this expansion (default 4, max 50)"`
	MaxNodes    int           `json:"maxNodes,omitzero" jsonschema:"Maximum external nodes cached in this run (default 100, max 500)"`
	MaxEdges    int           `json:"maxEdges,omitzero" jsonschema:"Maximum external edges cached in this run (default 200, max 1000)"`
	Force       bool          `json:"force,omitzero" jsonschema:"Bypass local expansion cache TTL and re-fetch"`
}

// GetRequestID implements op requestIDProvider.
func (in GraphExpandIn) GetRequestID() string { return in.RequestID }

// SetRequestID implements op requestIDSetter.
func (in *GraphExpandIn) SetRequestID(id string) { in.RequestID = id }

// IsDryRun implements op dryRunProvider.
func (in GraphExpandIn) IsDryRun() bool { return in.DryRun }

// GraphExpandOut is the output for graph.expand.
type GraphExpandOut struct {
	JobIDs   []string          `json:"jobIds,omitzero"`
	PaperIDs []string          `json:"paperIds,omitzero"`
	CacheHit bool              `json:"cacheHit"`
	Warnings []errs.Warning    `json:"warnings,omitzero"`
	DryRun   bool              `json:"dryRun,omitzero"`
	Changes  []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterGraph registers graph.get, graph.neighbors, graph.paths, graph.context,
// and graph.expand on r (spec.md M-P-27, §11.2).
func RegisterGraph(r *op.Registry, deps GraphDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "graph.get",
		Description:    "Read a local citation subgraph from parsed references and cached external edges (never accesses network).",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_graph",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in GraphGetIn) (GraphGetOut, error) {
		return handleGraphGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "graph.neighbors",
		Description:    "List paginated 1-hop citation neighbors for a paper or cached node from local data only.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_graph_neighbors",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in GraphNeighborsIn) (GraphNeighborsOut, error) {
		return handleGraphNeighbors(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "graph.paths",
		Description:    "Find shortest citation paths between two visible papers within the local cached graph (never accesses network).",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "find_graph_paths",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in GraphPathsIn) (GraphPathsOut, error) {
		return handleGraphPaths(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "graph.context",
		Description:    "Read local references and cached citation contexts and intents for a visible paper (never accesses network).",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_graph_context",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in GraphContextIn) (GraphContextOut, error) {
		return handleGraphContext(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	return op.Register(r, op.Spec{
		Name:           "graph.expand",
		Description:    "Expand 1-hop cached citation edges for non-private seed papers via approved external providers within a budget.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "expand_graph",
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
		DryRun:         true,
		LongRunning:    true,
		ShortWait:      shortWait,
	}, func(ctx context.Context, caller op.Caller, in GraphExpandIn) (op.AsyncOutcome[GraphExpandOut], error) {
		return handleGraphExpand(ctx, deps, caller, in)
	})
}

func boolOrDefault(ptr *bool, def bool) bool {
	if ptr == nil {
		return def
	}
	return *ptr
}

func resolveGraphSeeds(ctx context.Context, db *store.DB, caller op.Caller, sels []op.Selector) ([]string, error) {
	if len(sels) == 0 {
		return nil, nil
	}
	if db == nil || db.Reader() == nil {
		return nil, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	return withReadTx(ctx, db.Reader(), func(tx *sql.Tx) ([]string, error) {
		ids := make([]string, 0, len(sels))
		seen := make(map[string]bool, len(sels))
		for _, sel := range sels {
			pid, err := resolveVisiblePaperSelectorInput(ctx, tx, sel, caller.CanSeePrivate(), false)
			if err != nil {
				return nil, err
			}
			if !seen[pid] {
				seen[pid] = true
				ids = append(ids, pid)
			}
		}
		return ids, nil
	})
}

func handleGraphGet(ctx context.Context, deps GraphDeps, caller op.Caller, in GraphGetIn) (GraphGetOut, error) {
	if deps.Graph == nil {
		return GraphGetOut{}, errs.New(errs.CodeUnavailable, "graph backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return GraphGetOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	seedIDs, err := resolveGraphSeeds(ctx, deps.DB, caller, in.Seeds)
	if err != nil {
		return GraphGetOut{}, err
	}

	sub, err := deps.Graph.GetSubgraph(ctx, graph.SubgraphOptions{
		SeedPaperIDs:         seedIDs,
		Depth:                in.Depth,
		Direction:            in.Direction,
		IncludeExternal:      boolOrDefault(in.IncludeExternal, true),
		IncludeUnmatchedRefs: in.IncludeUnmatchedRefs,
		MaxNodes:             in.MaxNodes,
		AllowPrivate:         caller.CanSeePrivate(),
	})
	if err != nil {
		return GraphGetOut{}, mapGraphErr(err)
	}

	out := GraphGetOut{
		SeedNodeIDs: sub.SeedNodeIDs,
		Nodes:       sub.Nodes,
		Edges:       sub.Edges,
		Scope:       sub.Scope,
		Truncated:   sub.Truncated,
	}
	if out.Truncated {
		out.Warnings = append(out.Warnings, errs.Warning{Code: errs.CodeCandidateCapReached})
	}
	if in.Budget.MaxBytes > 0 {
		packedNodes, _, truncated, err := op.PackWithinBudget(out.Nodes, in.Budget.MaxBytes, func(prefix []graph.Node, trunc bool) (any, error) {
			keep := make(map[string]bool, len(prefix))
			for _, n := range prefix {
				keep[n.ID] = true
			}
			filtEdges := make([]graph.Edge, 0, len(out.Edges))
			for _, e := range out.Edges {
				if keep[e.CitingID] && keep[e.CitedID] {
					filtEdges = append(filtEdges, e)
				}
			}
			res := GraphGetOut{
				SeedNodeIDs: out.SeedNodeIDs,
				Nodes:       prefix,
				Edges:       filtEdges,
				Scope:       out.Scope,
				Truncated:   out.Truncated || trunc,
				Warnings:    append([]errs.Warning(nil), out.Warnings...),
			}
			if trunc {
				res.Warnings = append(res.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
			}
			return res, nil
		})
		if err != nil {
			return GraphGetOut{}, err
		}
		keep := make(map[string]bool, len(packedNodes))
		for _, n := range packedNodes {
			keep[n.ID] = true
		}
		filtEdges := make([]graph.Edge, 0, len(out.Edges))
		for _, e := range out.Edges {
			if keep[e.CitingID] && keep[e.CitedID] {
				filtEdges = append(filtEdges, e)
			}
		}
		out.Nodes = packedNodes
		out.Edges = filtEdges
		if truncated {
			out.Truncated = true
			out.Warnings = append(out.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
		}
	}
	return out, nil
}

func handleGraphNeighbors(ctx context.Context, deps GraphDeps, caller op.Caller, in GraphNeighborsIn) (GraphNeighborsOut, error) {
	if deps.Graph == nil {
		return GraphNeighborsOut{}, errs.New(errs.CodeUnavailable, "graph backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return GraphNeighborsOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return GraphNeighborsOut{}, err
	}
	hasSel := in.Selector != nil
	hasNodeID := strings.TrimSpace(in.NodeID) != ""
	if hasSel == hasNodeID {
		return GraphNeighborsOut{}, errs.New(errs.CodeInvalidArgument, "exactly one of selector or nodeId is required")
	}

	var seedPaperID, seedNodeID string
	if hasSel {
		if deps.DB == nil || deps.DB.Reader() == nil {
			return GraphNeighborsOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
		}
		seedPaperID, err = withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (string, error) {
			return resolveVisiblePaperSelectorInput(ctx, tx, *in.Selector, caller.CanSeePrivate(), false)
		})
		if err != nil {
			return GraphNeighborsOut{}, err
		}
	} else {
		seedNodeID = strings.TrimSpace(in.NodeID)
	}

	includeExt := boolOrDefault(in.IncludeExternal, true)
	dir, err := graph.NormalizeDirection(in.Direction)
	if err != nil {
		return GraphNeighborsOut{}, mapGraphErr(err)
	}
	sortKey := strings.TrimSpace(in.Sort)
	if sortKey == "" {
		sortKey = graph.SortInfluential
	}

	fp, err := op.CanonicalHash(struct {
		LibraryID            string `json:"libraryId"`
		SeedPaperID          string `json:"seedPaperId"`
		SeedNodeID           string `json:"seedNodeId"`
		Direction            string `json:"direction"`
		IncludeExternal      bool   `json:"includeExternal"`
		IncludeUnmatchedRefs bool   `json:"includeUnmatchedRefs"`
		Sort                 string `json:"sort"`
		AllowPrivate         bool   `json:"allowPrivate"`
	}{
		LibraryID:            caller.LibraryID,
		SeedPaperID:          seedPaperID,
		SeedNodeID:           seedNodeID,
		Direction:            dir,
		IncludeExternal:      includeExt,
		IncludeUnmatchedRefs: in.IncludeUnmatchedRefs,
		Sort:                 sortKey,
		AllowPrivate:         caller.CanSeePrivate(),
	})
	if err != nil {
		return GraphNeighborsOut{}, errs.Wrap(errs.CodeInternal, "fingerprint graph neighbors", err)
	}

	var keyset *neighborKeyset
	if in.Page.Cursor != "" {
		cur, err := op.DecodeCursor(in.Page.Cursor, "graph.neighbors", fp, sortKey)
		if err != nil {
			return GraphNeighborsOut{}, err
		}
		ks, err := decodeNeighborKeyset(cur.Values, sortKey)
		if err != nil {
			return GraphNeighborsOut{}, err
		}
		keyset = &ks
	}

	res, err := deps.Graph.Neighbors(ctx, graph.NeighborsOptions{
		SeedPaperID:          seedPaperID,
		SeedNodeID:           seedNodeID,
		Direction:            dir,
		IncludeExternal:      includeExt,
		IncludeUnmatchedRefs: in.IncludeUnmatchedRefs,
		Sort:                 sortKey,
		AllowPrivate:         caller.CanSeePrivate(),
	})
	if err != nil {
		return GraphNeighborsOut{}, mapGraphErr(err)
	}

	total := len(res.Items)
	filtered := res.Items
	if keyset != nil {
		filtered = make([]graph.Neighbor, 0, len(res.Items))
		for _, nb := range res.Items {
			if neighborAfterKeyset(nb, *keyset, sortKey) {
				filtered = append(filtered, nb)
			}
		}
	}

	hasMore := len(filtered) > limit
	window := filtered
	if hasMore {
		window = filtered[:limit]
	}

	buildOut := func(prefix []graph.Neighbor, truncated bool) (GraphNeighborsOut, error) {
		if prefix == nil {
			prefix = []graph.Neighbor{}
		}
		t := total
		out := GraphNeighborsOut{
			Seed:  res.Seed,
			Data:  prefix,
			Total: &t,
			Scope: res.Scope,
		}
		if truncated {
			out.Warnings = append(out.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
		}
		if (hasMore || truncated) && len(prefix) > 0 {
			last := prefix[len(prefix)-1]
			nextCur, err := op.EncodeCursor(op.Cursor{
				Op:          "graph.neighbors",
				Fingerprint: fp,
				Sort:        sortKey,
				Values:      encodeNeighborKeyset(last, sortKey),
			})
			if err != nil {
				return GraphNeighborsOut{}, err
			}
			out.NextCursor = nextCur
		}
		return out, nil
	}

	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err := op.PackWithinBudget(window, in.Budget.MaxBytes, func(prefix []graph.Neighbor, trunc bool) (any, error) {
			return buildOut(prefix, trunc)
		})
		if err != nil {
			return GraphNeighborsOut{}, err
		}
		return buildOut(packed, truncated)
	}
	return buildOut(window, false)
}

type neighborKeyset struct {
	influential   int64
	inLibrary     int64
	couplingScore int64
	citations     int64
	year          int64
	titleLower    string
	nodeID        string
}

func intPtrOrNeg1(p *int) int64 {
	if p == nil {
		return -1
	}
	return int64(*p)
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func encodeNeighborKeyset(nb graph.Neighbor, sortKey string) []any {
	switch sortKey {
	case graph.SortYearDesc:
		return []any{intPtrOrNeg1(nb.Node.Year), strings.ToLower(nb.Node.Title), nb.Node.ID}
	case graph.SortCitationsDesc:
		return []any{intPtrOrNeg1(nb.Node.CitationCount), intPtrOrNeg1(nb.Node.Year), nb.Node.ID}
	case graph.SortTitleAsc:
		return []any{strings.ToLower(nb.Node.Title), nb.Node.ID}
	default: // SortInfluential
		return []any{
			boolToInt64(nb.IsInfluential),
			boolToInt64(nb.Node.InLibrary),
			int64(nb.CoCitationCount + nb.BibliographicCouplingCount),
			intPtrOrNeg1(nb.Node.CitationCount),
			intPtrOrNeg1(nb.Node.Year),
			nb.Node.ID,
		}
	}
}

func decodeNeighborKeyset(vals []any, sortKey string) (neighborKeyset, error) {
	var ks neighborKeyset
	switch sortKey {
	case graph.SortYearDesc:
		if len(vals) != 3 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor")
		}
		y, ok0 := asInt64(vals[0])
		tl, ok1 := vals[1].(string)
		id, ok2 := vals[2].(string)
		if !ok0 || !ok1 || !ok2 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor types")
		}
		ks.year, ks.titleLower, ks.nodeID = y, tl, id
	case graph.SortCitationsDesc:
		if len(vals) != 3 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor")
		}
		c, ok0 := asInt64(vals[0])
		y, ok1 := asInt64(vals[1])
		id, ok2 := vals[2].(string)
		if !ok0 || !ok1 || !ok2 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor types")
		}
		ks.citations, ks.year, ks.nodeID = c, y, id
	case graph.SortTitleAsc:
		if len(vals) != 2 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor")
		}
		tl, ok0 := vals[0].(string)
		id, ok1 := vals[1].(string)
		if !ok0 || !ok1 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor types")
		}
		ks.titleLower, ks.nodeID = tl, id
	default: // SortInfluential
		if len(vals) != 6 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor")
		}
		inf, ok0 := asInt64(vals[0])
		lib, ok1 := asInt64(vals[1])
		sc, ok2 := asInt64(vals[2])
		c, ok3 := asInt64(vals[3])
		y, ok4 := asInt64(vals[4])
		id, ok5 := vals[5].(string)
		if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			return ks, errs.New(errs.CodeInvalidArgument, "invalid graph neighbors keyset cursor types")
		}
		ks.influential, ks.inLibrary, ks.couplingScore, ks.citations, ks.year, ks.nodeID = inf, lib, sc, c, y, id
	}
	return ks, nil
}

// neighborAfterKeyset returns true iff nb strictly follows ks in sortKey order.
func neighborAfterKeyset(nb graph.Neighbor, ks neighborKeyset, sortKey string) bool {
	switch sortKey {
	case graph.SortYearDesc:
		y := intPtrOrNeg1(nb.Node.Year)
		if y != ks.year {
			return y < ks.year
		}
		tl := strings.ToLower(nb.Node.Title)
		if tl != ks.titleLower {
			return tl > ks.titleLower
		}
		return nb.Node.ID > ks.nodeID
	case graph.SortCitationsDesc:
		c := intPtrOrNeg1(nb.Node.CitationCount)
		if c != ks.citations {
			return c < ks.citations
		}
		y := intPtrOrNeg1(nb.Node.Year)
		if y != ks.year {
			return y < ks.year
		}
		return nb.Node.ID > ks.nodeID
	case graph.SortTitleAsc:
		tl := strings.ToLower(nb.Node.Title)
		if tl != ks.titleLower {
			return tl > ks.titleLower
		}
		return nb.Node.ID > ks.nodeID
	default: // SortInfluential
		inf := boolToInt64(nb.IsInfluential)
		if inf != ks.influential {
			return inf < ks.influential
		}
		lib := boolToInt64(nb.Node.InLibrary)
		if lib != ks.inLibrary {
			return lib < ks.inLibrary
		}
		sc := int64(nb.CoCitationCount + nb.BibliographicCouplingCount)
		if sc != ks.couplingScore {
			return sc < ks.couplingScore
		}
		c := intPtrOrNeg1(nb.Node.CitationCount)
		if c != ks.citations {
			return c < ks.citations
		}
		y := intPtrOrNeg1(nb.Node.Year)
		if y != ks.year {
			return y < ks.year
		}
		return nb.Node.ID > ks.nodeID
	}
}

func prunePathNodes(allNodes []graph.Node, paths []graph.Path) []graph.Node {
	keep := make(map[string]bool)
	for _, p := range paths {
		for _, id := range p.NodeIDs {
			keep[id] = true
		}
	}
	out := make([]graph.Node, 0, len(keep))
	for _, n := range allNodes {
		if keep[n.ID] {
			out = append(out, n)
		}
	}
	return out
}

func handleGraphPaths(ctx context.Context, deps GraphDeps, caller op.Caller, in GraphPathsIn) (GraphPathsOut, error) {
	if deps.Graph == nil {
		return GraphPathsOut{}, errs.New(errs.CodeUnavailable, "graph backend is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return GraphPathsOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return GraphPathsOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}

	var fromID, toID string
	if err := withReadTxVoid(ctx, deps.DB.Reader(), func(tx *sql.Tx) error {
		var rErr error
		fromID, rErr = resolveVisiblePaperSelectorInput(ctx, tx, in.From, caller.CanSeePrivate(), false)
		if rErr != nil {
			return rErr
		}
		toID, rErr = resolveVisiblePaperSelectorInput(ctx, tx, in.To, caller.CanSeePrivate(), false)
		return rErr
	}); err != nil {
		return GraphPathsOut{}, err
	}

	res, err := deps.Graph.Paths(ctx, graph.PathsOptions{
		FromPaperID:     fromID,
		ToPaperID:       toID,
		MaxHops:         in.MaxHops,
		MaxPaths:        in.MaxPaths,
		Directed:        boolOrDefault(in.Directed, true),
		IncludeExternal: boolOrDefault(in.IncludeExternal, true),
		AllowPrivate:    caller.CanSeePrivate(),
	})
	if err != nil {
		return GraphPathsOut{}, mapGraphErr(err)
	}

	out := GraphPathsOut{
		FromNodeID: res.FromNodeID,
		ToNodeID:   res.ToNodeID,
		Directed:   res.Directed,
		MaxHops:    res.MaxHops,
		Scope:      res.Scope,
		Found:      res.Found,
		Nodes:      res.Nodes,
		Paths:      res.Paths,
	}
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err := op.PackWithinBudget(out.Paths, in.Budget.MaxBytes, func(prefix []graph.Path, trunc bool) (any, error) {
			cp := out
			cp.Paths = prefix
			cp.Nodes = prunePathNodes(out.Nodes, prefix)
			if trunc {
				cp.Warnings = append(append([]errs.Warning(nil), out.Warnings...), errs.Warning{Code: errs.CodeTruncatedByBudget})
			}
			return cp, nil
		})
		if err != nil {
			return GraphPathsOut{}, err
		}
		out.Paths = packed
		out.Nodes = prunePathNodes(out.Nodes, packed)
		if truncated {
			out.Warnings = append(out.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
		}
	}
	return out, nil
}

func handleGraphContext(ctx context.Context, deps GraphDeps, caller op.Caller, in GraphContextIn) (GraphContextOut, error) {
	if deps.Graph == nil {
		return GraphContextOut{}, errs.New(errs.CodeUnavailable, "graph backend is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return GraphContextOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return GraphContextOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}

	var paperID, peerID string
	if err := withReadTxVoid(ctx, deps.DB.Reader(), func(tx *sql.Tx) error {
		var rErr error
		paperID, rErr = resolveVisiblePaperSelectorInput(ctx, tx, in.Selector, caller.CanSeePrivate(), false)
		if rErr != nil {
			return rErr
		}
		if in.Peer != nil {
			peerID, rErr = resolveVisiblePaperSelectorInput(ctx, tx, *in.Peer, caller.CanSeePrivate(), false)
			if rErr != nil {
				return rErr
			}
		}
		return nil
	}); err != nil {
		return GraphContextOut{}, err
	}

	res, err := deps.Graph.Context(ctx, graph.ContextOptions{
		PaperID:      paperID,
		PeerPaperID:  peerID,
		Direction:    in.Direction,
		Limit:        in.Limit,
		AllowPrivate: caller.CanSeePrivate(),
	})
	if err != nil {
		return GraphContextOut{}, mapGraphErr(err)
	}

	out := GraphContextOut{
		PaperID: res.PaperID,
		Items:   res.Items,
		Scope:   res.Scope,
	}
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err := op.PackWithinBudget(out.Items, in.Budget.MaxBytes, func(prefix []graph.CitationContext, trunc bool) (any, error) {
			cp := out
			cp.Items = prefix
			if trunc {
				cp.Warnings = append(append([]errs.Warning(nil), out.Warnings...), errs.Warning{Code: errs.CodeTruncatedByBudget})
			}
			return cp, nil
		})
		if err != nil {
			return GraphContextOut{}, err
		}
		out.Items = packed
		if truncated {
			out.Warnings = append(out.Warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
		}
	}
	return out, nil
}

type graphExpandReceipt struct {
	Jobs     []model.Job `json:"jobs,omitzero"`
	PaperIDs []string    `json:"paperIds,omitzero"`
	CacheHit bool        `json:"cacheHit,omitzero"`
}

func handleGraphExpand(ctx context.Context, deps GraphDeps, caller op.Caller, in GraphExpandIn) (op.AsyncOutcome[GraphExpandOut], error) {
	if deps.Graph == nil {
		return op.AsyncOutcome[GraphExpandOut]{}, errs.New(errs.CodeUnavailable, "graph expansion service is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return op.AsyncOutcome[GraphExpandOut]{}, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	if len(in.Seeds) == 0 {
		return op.AsyncOutcome[GraphExpandOut]{}, errs.New(errs.CodeInvalidArgument, "seeds is required")
	}

	seedIDs, err := resolveGraphSeeds(ctx, deps.DB, caller, in.Seeds)
	if err != nil {
		return op.AsyncOutcome[GraphExpandOut]{}, err
	}

	dir, err := graph.NormalizeExpandDirection(in.Direction)
	if err != nil {
		return op.AsyncOutcome[GraphExpandOut]{}, mapGraphErr(err)
	}
	budget, err := (graph.ExpandBudget{
		MaxRequests: in.MaxRequests,
		MaxNodes:    in.MaxNodes,
		MaxEdges:    in.MaxEdges,
	}).Normalize()
	if err != nil {
		return op.AsyncOutcome[GraphExpandOut]{}, mapGraphErr(err)
	}

	expandReq := graph.ExpandRequest{
		LibraryID: caller.LibraryID,
		SeedIDs:   seedIDs,
		Providers: in.Providers,
		Direction: dir,
		Budget:    budget,
		Force:     in.Force,
	}

	preflight, err := deps.Graph.CheckExpansionPreflight(ctx, expandReq)
	if err != nil {
		return op.AsyncOutcome[GraphExpandOut]{}, mapGraphPreflightErr(err, preflight)
	}

	if in.DryRun {
		changes := make([]op.DryRunChange, 0, len(preflight.Seeds))
		for _, s := range preflight.Seeds {
			detail := fmt.Sprintf("expand %s via %v (direction=%s, maxRequests=%d)", s.CanonicalSeedKey(), preflight.ApprovedProviders, dir, budget.MaxRequests)
			if preflight.AllCached {
				detail = fmt.Sprintf("cache hit for %s (0 network requests)", s.CanonicalSeedKey())
			} else if s.CanonicalSeedKey() == "" {
				detail = "skip: no DOI or arXiv identifier"
			}
			changes = append(changes, op.DryRunChange{
				Kind:   "expand",
				Target: s.PaperID,
				Detail: detail,
			})
		}
		return op.AsyncOutcome[GraphExpandOut]{
			Result: GraphExpandOut{
				PaperIDs: seedIDs,
				CacheHit: preflight.AllCached,
				DryRun:   true,
				Changes:  changes,
			},
		}, nil
	}

	if deps.DB == nil {
		return op.AsyncOutcome[GraphExpandOut]{}, errs.New(errs.CodeUnavailable, "writable database is not configured")
	}
	if !preflight.AllCached && deps.Jobs == nil {
		return op.AsyncOutcome[GraphExpandOut]{}, errs.New(errs.CodeUnavailable, "job backend is not configured")
	}

	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" {
		uid, uerr := uuid.NewV7()
		if uerr != nil {
			return op.AsyncOutcome[GraphExpandOut]{}, errs.Wrap(errs.CodeInternal, "generate requestId", uerr)
		}
		reqID = uid.String()
	}

	// Hash canonical caller intent (independent of runtime cache state) so M-I-18
	// idempotency replay and conflict detection work identically before and after cache population.
	inputHash, err := hashOpInput(struct {
		LibraryID   string
		SeedIDs     []string
		Providers   []string
		Direction   string
		MaxRequests int
		MaxNodes    int
		MaxEdges    int
		Force       bool
	}{caller.LibraryID, seedIDs, in.Providers, dir, budget.MaxRequests, budget.MaxNodes, budget.MaxEdges, in.Force})
	if err != nil {
		return op.AsyncOutcome[GraphExpandOut]{}, err
	}

	var replayed bool
	receipt, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "graph.expand", op.WriteMeta{RequestID: reqID}),
		inputHash,
		func(tx *sql.Tx) (graphExpandReceipt, error) {
			if preflight.AllCached && !in.Force {
				return graphExpandReceipt{
					PaperIDs: seedIDs,
					CacheHit: true,
				}, nil
			}
			targetSeeds := preflight.UncachedSeedIDs
			if len(targetSeeds) == 0 {
				targetSeeds = seedIDs
			}
			// Enqueue one River job per seed paper so every job carries a real PaperID
			// for private visibility filtering and per-paper cancellation.
			n := len(targetSeeds)
			jobs := make([]model.Job, 0, n)
			enqueuedPIDs := make([]string, 0, n)
			for i, pid := range targetSeeds {
				perReq := distributeBudget(budget.MaxRequests, n, i)
				if perReq <= 0 {
					break
				}
				perNodes := max(1, distributeBudget(budget.MaxNodes, n, i))
				perEdges := max(1, distributeBudget(budget.MaxEdges, n, i))
				payload, mErr := json.Marshal(pipeline.GraphExpandJobArgs{
					LibraryID:   caller.LibraryID,
					PaperID:     pid,
					Providers:   preflight.ApprovedProviders,
					Direction:   dir,
					MaxRequests: perReq,
					MaxNodes:    perNodes,
					MaxEdges:    perEdges,
					Force:       in.Force,
					RunTag:      reqID,
				})
				if mErr != nil {
					return graphExpandReceipt{}, errs.Wrap(errs.CodeInternal, "encode graph_expand payload", mErr)
				}
				j, enqErr := deps.Jobs.EnqueueJobTx(ctx, tx, EnqueueJobInput{
					Kind:      model.JobGraphExpand,
					PaperID:   pid,
					Payload:   payload,
					DedupeKey: sched.DedupeKey(model.JobGraphExpand, pid, "req", reqID),
					Priority:  5,
				})
				if enqErr != nil {
					return graphExpandReceipt{}, mapPipelineErr(enqErr)
				}
				jobs = append(jobs, j)
				enqueuedPIDs = append(enqueuedPIDs, pid)
			}
			return graphExpandReceipt{
				Jobs:     jobs,
				PaperIDs: enqueuedPIDs,
			}, nil
		},
		func(_ context.Context, r graphExpandReceipt, rep bool) (graphExpandReceipt, error) {
			replayed = rep
			return r, nil
		},
	)
	if err != nil {
		return op.AsyncOutcome[GraphExpandOut]{}, err
	}

	if receipt.CacheHit || len(receipt.Jobs) == 0 {
		return op.AsyncOutcome[GraphExpandOut]{
			Result: GraphExpandOut{
				PaperIDs: receipt.PaperIDs,
				CacheHit: receipt.CacheHit,
			},
		}, nil
	}

	jobIDs := make([]string, 0, len(receipt.Jobs))
	for _, j := range receipt.Jobs {
		jobIDs = append(jobIDs, j.ID)
		if !replayed {
			emitDomainEvent(deps.Bus, event.DomainJob, j.ID)
		}
	}

	return awaitJobShort(ctx, deps.Jobs, deps.Bus, deps.ShortWait, reqID, receipt.Jobs[len(receipt.Jobs)-1], func(doneJob model.Job) (GraphExpandOut, error) {
		if len(receipt.Jobs) == 1 {
			switch doneJob.Status {
			case model.JobFailed:
				return GraphExpandOut{}, errs.New(errs.CodeInternal, doneJob.Error)
			case model.JobCanceled:
				return GraphExpandOut{}, errs.New(errs.CodeCanceled, "graph expansion job canceled")
			case model.JobSkipped:
				return GraphExpandOut{}, errs.New(errs.CodePolicyDenied, "graph expansion job skipped: "+doneJob.Error)
			}
		}
		return GraphExpandOut{
			JobIDs:   jobIDs,
			PaperIDs: receipt.PaperIDs,
		}, nil
	})
}

func distributeBudget(total, count, index int) int {
	if count <= 0 || total <= 0 {
		return 0
	}
	base := total / count
	if index < total%count {
		base++
	}
	return base
}

func withReadTxVoid(ctx context.Context, reader *sql.DB, fn func(tx *sql.Tx) error) error {
	_, err := withReadTx(ctx, reader, func(tx *sql.Tx) (struct{}, error) {
		return struct{}{}, fn(tx)
	})
	return err
}

func mapGraphErr(err error) error {
	if err == nil {
		return nil
	}
	var rlErr *graph.RateLimitError
	if errors.As(err, &rlErr) {
		return errs.Wrap(errs.CodeRateLimited, rlErr.Error(), err).WithRetryable(true)
	}
	var qErr *graph.QuotaExceededError
	if errors.As(err, &qErr) {
		return errs.Wrap(errs.CodeRateLimited, qErr.Error(), err).WithRetryable(false)
	}
	switch {
	case errors.Is(err, graph.ErrNotFound):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, graph.ErrInvalidInput), errors.Is(err, graph.ErrNoIdentifier):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, graph.ErrPrivatePaper), errors.Is(err, graph.ErrApprovalRequired), errors.Is(err, graph.ErrOutboundDenied):
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}

func mapGraphPreflightErr(err error, preflight graph.PreflightResult) error {
	mapped := errs.FromError(mapGraphErr(err))
	if errors.Is(err, graph.ErrApprovalRequired) || len(preflight.UnapprovedProviders) > 0 {
		mapped = mapped.WithDetail("purpose", "graph")
		if len(preflight.UnapprovedProviders) > 0 {
			mapped = mapped.WithDetail("unapprovedProviders", preflight.UnapprovedProviders)
		}
		if len(preflight.UnapprovedOrigins) > 0 {
			mapped = mapped.WithDetail("unapprovedOrigins", preflight.UnapprovedOrigins)
		}
	}
	return mapped
}

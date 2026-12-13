package graph

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// PreflightResult summarizes pre-enqueue validation for 1-hop graph.expand.
type PreflightResult struct {
	Seeds               []SeedPaper
	UncachedSeedIDs     []string
	ApprovedProviders   []string
	UnapprovedProviders []string
	UnapprovedOrigins   map[string]string
	AllCached           bool
	NeedsNetwork        bool
	CacheHitCount       int
	EstimatedRequests   int
	SkippedNoIDCount    int
}

// ProviderNames returns the sorted list of configured external graph provider names.
func (s *Service) ProviderNames() []string {
	names := make([]string, 0, len(s.providers))
	for k := range s.providers {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (s *Service) resolveProviders(requested []string) ([]string, bool, error) {
	if len(requested) > 0 {
		seen := make(map[string]bool, len(requested))
		var out []string
		for _, raw := range requested {
			name, err := NormalizeProviderName(raw)
			if err != nil {
				return nil, true, err
			}
			if _, ok := s.providers[name]; !ok {
				return nil, true, fmt.Errorf("%w: graph provider %q is not configured", ErrInvalidInput, name)
			}
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
		return out, true, nil
	}
	names := s.ProviderNames()
	if len(names) == 0 {
		return nil, false, fmt.Errorf("%w: no external graph providers configured", ErrApprovalRequired)
	}
	return names, false, nil
}

// CheckExpansionPreflight validates seed papers, enforces private-paper rejection,
// filters approved providers (when providers are omitted), inspects local cache
// freshness, and verifies outbound approvals before enqueueing background work (M-P-27, M-C-20).
func (s *Service) CheckExpansionPreflight(ctx context.Context, req ExpandRequest) (PreflightResult, error) {
	if s.db == nil || s.db.Reader() == nil {
		return PreflightResult{}, fmt.Errorf("%w: graph service is not initialized", ErrInvalidInput)
	}
	if len(req.SeedIDs) == 0 {
		return PreflightResult{}, fmt.Errorf("%w: at least one seed paper is required", ErrInvalidInput)
	}
	if len(req.SeedIDs) > MaxExpandSeeds {
		return PreflightResult{}, fmt.Errorf("%w: at most %d seeds allowed per expansion", ErrInvalidInput, MaxExpandSeeds)
	}
	dir, err := NormalizeExpandDirection(req.Direction)
	if err != nil {
		return PreflightResult{}, err
	}
	budget, err := req.Budget.Normalize()
	if err != nil {
		return PreflightResult{}, err
	}
	provNames, explicitProvs, err := s.resolveProviders(req.Providers)
	if err != nil {
		return PreflightResult{}, err
	}

	res := PreflightResult{
		UnapprovedOrigins: make(map[string]string),
	}
	seenSeeds := make(map[string]bool, len(req.SeedIDs))
	var seedsWithID []SeedPaper
	for _, rawID := range req.SeedIDs {
		pid := strings.TrimSpace(rawID)
		if pid == "" || seenSeeds[pid] {
			continue
		}
		seenSeeds[pid] = true
		seed, err := s.LoadSeedPaper(ctx, pid)
		if err != nil {
			return PreflightResult{}, err
		}
		if seed.Private {
			return PreflightResult{}, fmt.Errorf("%w: paper %s", ErrPrivatePaper, seed.PaperID)
		}
		res.Seeds = append(res.Seeds, seed)
		if seed.CanonicalSeedKey() == "" {
			res.SkippedNoIDCount++
		} else {
			seedsWithID = append(seedsWithID, seed)
		}
	}
	if len(res.Seeds) == 0 {
		return PreflightResult{}, fmt.Errorf("%w: no valid seed paper IDs", ErrInvalidInput)
	}
	if len(seedsWithID) == 0 {
		return PreflightResult{}, fmt.Errorf("%w: none of the selected seeds have a DOI or arXiv ID", ErrNoIdentifier)
	}

	// Determine provider approval state up front so omitted providers evaluate
	// cache hits across approved providers only.
	var firstDenyErr error
	var approvedProvs []string
	for _, provName := range provNames {
		prov := s.providers[provName]
		if s.authorizer == nil {
			res.UnapprovedProviders = append(res.UnapprovedProviders, provName)
			res.UnapprovedOrigins[provName] = prov.BaseURL()
			if firstDenyErr == nil {
				firstDenyErr = fmt.Errorf("%w: no outbound authorizer configured", ErrApprovalRequired)
			}
			continue
		}
		if authErr := s.authorizer.Authorize(ctx, AuthRequest{
			LibraryID: req.LibraryID,
			PaperID:   seedsWithID[0].PaperID,
			Private:   false,
			Provider:  provName,
			TargetURL: prov.BaseURL(),
		}); authErr != nil {
			res.UnapprovedProviders = append(res.UnapprovedProviders, provName)
			res.UnapprovedOrigins[provName] = prov.BaseURL()
			if firstDenyErr == nil {
				firstDenyErr = authErr
			}
			continue
		}
		approvedProvs = append(approvedProvs, provName)
	}

	// Pick the effective provider set for cache inspection.
	evalProvs := approvedProvs
	if explicitProvs {
		evalProvs = provNames
	} else if len(approvedProvs) == 0 {
		// No providers are currently approved (e.g. offline mode); still allow
		// serving a pure cache hit if every configured provider is already fresh.
		evalProvs = provNames
	}

	totalPairs := 0
	providersNeedingNet := make(map[string]bool)
	for _, seed := range seedsWithID {
		seedKey := seed.CanonicalSeedKey()
		seedNeedsNet := false
		for _, provName := range evalProvs {
			totalPairs++
			if !req.Force {
				fresh, err := s.IsFreshExpansion(ctx, seedKey, provName, dir)
				if err != nil {
					return PreflightResult{}, err
				}
				if fresh {
					res.CacheHitCount++
					continue
				}
			}
			providersNeedingNet[provName] = true
			seedNeedsNet = true
		}
		if seedNeedsNet {
			res.UncachedSeedIDs = append(res.UncachedSeedIDs, seed.PaperID)
		}
	}

	if totalPairs > 0 && res.CacheHitCount == totalPairs {
		res.AllCached = true
		res.NeedsNetwork = false
		res.ApprovedProviders = evalProvs
		return res, nil
	}

	// Network expansion is required: enforce approval on every needed provider.
	res.NeedsNetwork = true
	res.ApprovedProviders = approvedProvs
	if explicitProvs {
		for _, unapp := range res.UnapprovedProviders {
			if providersNeedingNet[unapp] {
				return res, firstDenyErr
			}
		}
		res.ApprovedProviders = provNames
	} else if len(approvedProvs) == 0 {
		if firstDenyErr != nil {
			return res, firstDenyErr
		}
		return res, fmt.Errorf("%w: no approved graph providers", ErrApprovalRequired)
	}

	est := len(res.UncachedSeedIDs) * len(res.ApprovedProviders) * 2
	if est > budget.MaxRequests {
		est = budget.MaxRequests
	}
	res.EstimatedRequests = est
	return res, nil
}

// PrepareExpansion executes a budgeted, cached 1-hop external citation expansion
// without holding any SQLite write lock during HTTP I/O. The returned
// PreparedExpansion is committed inside a single fenced transaction via ApplyExpansionTx.
func (s *Service) PrepareExpansion(ctx context.Context, req ExpandRequest) (PreparedExpansion, error) {
	if s.db == nil || s.db.Reader() == nil {
		return PreparedExpansion{}, fmt.Errorf("%w: graph service is not initialized", ErrInvalidInput)
	}
	if len(req.SeedIDs) == 0 {
		return PreparedExpansion{}, fmt.Errorf("%w: at least one seed paper is required", ErrInvalidInput)
	}
	dir, err := NormalizeExpandDirection(req.Direction)
	if err != nil {
		return PreparedExpansion{}, err
	}
	budget, err := req.Budget.Normalize()
	if err != nil {
		return PreparedExpansion{}, err
	}
	provNames, explicitProvs, err := s.resolveProviders(req.Providers)
	if err != nil {
		return PreparedExpansion{}, err
	}

	nowMs := s.now().UnixMilli()
	prep := PreparedExpansion{
		FetchedAt: nowMs,
		Summary: ExpandSummary{
			SeedResults: make([]SeedExpandSummary, 0, len(req.SeedIDs)),
		},
	}

	nodeMap := make(map[string]CachedNode)
	edgeMap := make(map[string]CachedEdge)
	var records []ExpansionRecord

	requestsUsed := 0
	budgetExhausted := false
	consumeRequest := func() error {
		if requestsUsed >= budget.MaxRequests {
			budgetExhausted = true
			return ErrBudgetExhausted
		}
		requestsUsed++
		return nil
	}

	addNode := func(n CachedNode) (added bool, truncated bool) {
		if strings.TrimSpace(n.ID) == "" {
			return false, false
		}
		if existing, ok := nodeMap[n.ID]; ok {
			mergeCachedNode(&existing, n)
			nodeMap[n.ID] = existing
			return true, false
		}
		if len(nodeMap) >= budget.MaxNodes {
			budgetExhausted = true
			return false, true
		}
		nodeMap[n.ID] = n
		return true, false
	}

	addEdge := func(e CachedEdge) (added bool, truncated bool) {
		if strings.TrimSpace(e.CitingNodeID) == "" || strings.TrimSpace(e.CitedNodeID) == "" || e.CitingNodeID == e.CitedNodeID {
			return false, false
		}
		if _, ok := nodeMap[e.CitingNodeID]; !ok {
			return false, false
		}
		if _, ok := nodeMap[e.CitedNodeID]; !ok {
			return false, false
		}
		k := e.CitingNodeID + "\x00" + e.CitedNodeID + "\x00" + e.Source
		if existing, ok := edgeMap[k]; ok {
			for _, c := range e.Contexts {
				addUniqueStr(&existing.Contexts, c)
			}
			for _, in := range e.Intents {
				addUniqueStr(&existing.Intents, in)
			}
			if e.IsInfluential {
				existing.IsInfluential = true
			}
			edgeMap[k] = existing
			return true, false
		}
		if len(edgeMap) >= budget.MaxEdges {
			budgetExhausted = true
			return false, true
		}
		edgeMap[k] = e
		return true, false
	}

	allCacheHits := true
	anyAttempted := false

	for _, rawSeedID := range req.SeedIDs {
		if err := ctx.Err(); err != nil {
			prep.PartialErr = err
			break
		}
		pid := strings.TrimSpace(rawSeedID)
		if pid == "" {
			continue
		}
		// Load live paper row so a paper marked private after enqueue never sends a request.
		seed, loadErr := s.LoadSeedPaper(ctx, pid)
		if loadErr != nil {
			if errors.Is(loadErr, ErrNotFound) {
				prep.Summary.SeedResults = append(prep.Summary.SeedResults, SeedExpandSummary{
					PaperID:       pid,
					SkippedReason: "notFound",
				})
				continue
			}
			prep.PartialErr = loadErr
			break
		}
		if seed.Private {
			prep.Summary.SeedResults = append(prep.Summary.SeedResults, SeedExpandSummary{
				PaperID:       seed.PaperID,
				SkippedReason: "privatePaper",
			})
			prep.PartialErr = fmt.Errorf("%w: paper %s", ErrPrivatePaper, seed.PaperID)
			break
		}
		seedKey := seed.CanonicalSeedKey()
		if seedKey == "" {
			prep.Summary.SeedResults = append(prep.Summary.SeedResults, SeedExpandSummary{
				PaperID:       seed.PaperID,
				SkippedReason: "noIdentifier",
			})
			continue
		}

		seedRes := SeedExpandSummary{
			PaperID: seed.PaperID,
			SeedKey: seedKey,
		}
		seedAllCached := true
		seedNodesBefore := len(nodeMap)
		seedEdgesBefore := len(edgeMap)
		seedReqsBefore := requestsUsed
		var seedDenyErr error

		for _, provName := range provNames {
			if err := ctx.Err(); err != nil {
				prep.PartialErr = err
				break
			}
			if !req.Force {
				fresh, fErr := s.IsFreshExpansion(ctx, seedKey, provName, dir)
				if fErr != nil {
					prep.PartialErr = fErr
					break
				}
				if fresh {
					seedRes.ProvidersUsed = append(seedRes.ProvidersUsed, provName)
					continue
				}
			}

			prov := s.providers[provName]
			if prov == nil {
				continue
			}

			// Authorization, live privacy re-check, limiter, and request budget
			// are enforced inside providerHTTP.doGet before every HTTP request.
			fetchRes, fetchErr := prov.Fetch(ctx, ProviderFetchRequest{
				LibraryID: req.LibraryID,
				Seed:      seed,
				Direction: dir,
				Limit:     budget.PerDirectionLimit,
				Priority:  req.Priority,
				Consume:   consumeRequest,
			})

			if fetchErr != nil && fetchRes.RequestsUsed == 0 && len(fetchRes.Nodes) == 0 && len(fetchRes.Edges) == 0 {
				if errors.Is(fetchErr, ErrApprovalRequired) || errors.Is(fetchErr, ErrOutboundDenied) {
					seedDenyErr = fetchErr
					if explicitProvs {
						prep.PartialErr = fetchErr
						break
					}
					continue
				}
			}

			seedAllCached = false
			allCacheHits = false
			anyAttempted = true

			ingestedNodes := 0
			ingestedEdges := 0
			truncatedBatch := false
			for _, n := range fetchRes.Nodes {
				added, trunc := addNode(n)
				if added {
					ingestedNodes++
				}
				if trunc {
					truncatedBatch = true
				}
			}
			for _, e := range fetchRes.Edges {
				added, trunc := addEdge(e)
				if added {
					ingestedEdges++
				}
				if trunc {
					truncatedBatch = true
				}
			}
			if ingestedNodes > 0 || ingestedEdges > 0 || fetchErr == nil {
				seedRes.ProvidersUsed = append(seedRes.ProvidersUsed, provName)
			}

			// Never poison the 7-day cache watermark when node/edge budget truncated this batch.
			if fetchErr == nil {
				if truncatedBatch {
					budgetExhausted = true
					seedRes.BudgetExhausted = true
					break
				}
				records = append(records, ExpansionRecord{
					SeedKey:   seedKey,
					Provider:  provName,
					Direction: dir,
					FetchedAt: nowMs,
					NodeCount: ingestedNodes,
					EdgeCount: ingestedEdges,
				})
			} else if errors.Is(fetchErr, ErrBudgetExhausted) {
				budgetExhausted = true
				seedRes.BudgetExhausted = true
				break
			} else {
				prep.PartialErr = fetchErr
				break
			}
		}

		if len(seedRes.ProvidersUsed) == 0 && seedDenyErr != nil && prep.PartialErr == nil {
			prep.PartialErr = seedDenyErr
		}
		seedRes.CacheHit = seedAllCached && len(seedRes.ProvidersUsed) > 0
		seedRes.RequestsUsed = requestsUsed - seedReqsBefore
		seedRes.NodesFetched = len(nodeMap) - seedNodesBefore
		seedRes.EdgesFetched = len(edgeMap) - seedEdgesBefore
		prep.Summary.SeedResults = append(prep.Summary.SeedResults, seedRes)

		if prep.PartialErr != nil || budgetExhausted {
			break
		}
	}

	prep.Nodes = make([]CachedNode, 0, len(nodeMap))
	for _, n := range nodeMap {
		prep.Nodes = append(prep.Nodes, n)
	}
	sort.Slice(prep.Nodes, func(i, j int) bool { return prep.Nodes[i].ID < prep.Nodes[j].ID })

	prep.Edges = make([]CachedEdge, 0, len(edgeMap))
	for _, e := range edgeMap {
		prep.Edges = append(prep.Edges, e)
	}
	sort.Slice(prep.Edges, func(i, j int) bool {
		if prep.Edges[i].CitingNodeID != prep.Edges[j].CitingNodeID {
			return prep.Edges[i].CitingNodeID < prep.Edges[j].CitingNodeID
		}
		if prep.Edges[i].CitedNodeID != prep.Edges[j].CitedNodeID {
			return prep.Edges[i].CitedNodeID < prep.Edges[j].CitedNodeID
		}
		return prep.Edges[i].Source < prep.Edges[j].Source
	})
	prep.Records = records
	prep.Summary.CacheHit = allCacheHits && !anyAttempted && len(prep.Summary.SeedResults) > 0
	prep.Summary.RequestsUsed = requestsUsed
	prep.Summary.BudgetExhausted = budgetExhausted

	if prep.PartialErr != nil && len(prep.Nodes) == 0 && len(prep.Edges) == 0 {
		return prep, prep.PartialErr
	}
	return prep, nil
}

func mergeCachedNode(dst *CachedNode, src CachedNode) {
	if dst.Title == "" && src.Title != "" {
		dst.Title = src.Title
	}
	if len(dst.Authors) == 0 && len(src.Authors) > 0 {
		dst.Authors = src.Authors
	}
	if dst.Year == nil && src.Year != nil {
		dst.Year = src.Year
	}
	if dst.Venue == "" && src.Venue != "" {
		dst.Venue = src.Venue
	}
	if dst.DOI == "" && src.DOI != "" {
		dst.DOI = src.DOI
	}
	if dst.ArXivID == "" && src.ArXivID != "" {
		dst.ArXivID = src.ArXivID
	}
	if dst.OpenAlexID == "" && src.OpenAlexID != "" {
		dst.OpenAlexID = src.OpenAlexID
	}
	if dst.S2ID == "" && src.S2ID != "" {
		dst.S2ID = src.S2ID
	}
	if dst.URL == "" && src.URL != "" {
		dst.URL = src.URL
	}
	if dst.CitationCount == nil && src.CitationCount != nil {
		dst.CitationCount = src.CitationCount
	}
}

package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library/query"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
)

// Searcher executes two-stage paper-level search (L1 4-way parallel recall ->
// L2 parallel block BM25 + 5-way RRF), RIT-RAG sub-forest search, related-paper
// lookup, and structured outline/content/grep reading (Spec §5.3, §5.4).
type Searcher struct {
	db               *sql.DB
	bodyDB           *sql.DB
	l2Workers        int
	embedder         embed.Embedder
	reranker         Reranker
	rerankTopK       int
	modelID          string
	vindex           vindex.VectorIndex
	vsource          vindex.Source
	fileResolver     FileRefResolver
	snippetMaxRunes  int
	semanticStatusFn func(ctx context.Context, queryFailed bool) (bool, string)
}

// New constructs a Searcher backed by db and opts.
func New(db *sql.DB, opts Options) (*Searcher, error) {
	if db == nil {
		return nil, ErrNilDB
	}
	bodyDB := opts.BodyReadDB
	if bodyDB == nil {
		bodyDB = db
	}
	l2Workers := opts.L2Workers
	if l2Workers <= 0 {
		l2Workers = defaultL2Workers
	}
	idx := opts.VectorIndex
	if idx == nil {
		idx = vindex.NewFlat(0)
	}
	src := opts.VectorSource
	if src == nil {
		src = vindex.NewSQLSource(db)
	}
	resolver := opts.FileRefResolver
	if resolver == nil {
		resolver = NewDirFileRefResolver(opts.LibraryDir)
	}
	maxRunes := opts.SnippetMaxRunes
	if maxRunes <= 0 {
		maxRunes = defaultSnippetMaxRunes
	}

	return &Searcher{
		db:               db,
		bodyDB:           bodyDB,
		l2Workers:        l2Workers,
		embedder:         opts.Embedder,
		reranker:         opts.Reranker,
		rerankTopK:       clampRerankTopK(opts.RerankTopK),
		modelID:          opts.ModelID,
		vindex:           idx,
		vsource:          src,
		fileResolver:     resolver,
		snippetMaxRunes:  maxRunes,
		semanticStatusFn: opts.SemanticStatusFunc,
	}, nil
}

func clampRerankTopK(k int) int {
	if k <= 0 {
		return DefaultRerankTopK
	}
	if k > MaxRerankTopK {
		return MaxRerankTopK
	}
	return k
}

func (s *Searcher) initialSemanticStatus(ctx context.Context, disableSemantic, semanticEnabled bool) (bool, string) {
	if disableSemantic {
		return false, ""
	}
	// When per-library indexing.semantic_enabled=false, semantic search is
	// intentionally off and must NOT emit a degraded warning (Spec §5.4).
	if !semanticEnabled {
		return false, ""
	}
	if s.embedder == nil {
		if s.semanticStatusFn != nil {
			avail, reason := s.semanticStatusFn(ctx, false)
			if !avail && reason != "" {
				return false, reason
			}
		}
		return false, "embedding service not configured"
	}
	if s.semanticStatusFn != nil {
		return s.semanticStatusFn(ctx, false)
	}
	return true, ""
}

// SearchPapers executes two-stage paper-level search (mode="papers" or "forest").
func (s *Searcher) SearchPapers(ctx context.Context, req PaperSearchRequest) (*PaperSearchResult, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = SearchModePapers
	}
	if mode != SearchModePapers && mode != SearchModeForest {
		return nil, fmt.Errorf("%w: %q", ErrInvalidMode, req.Mode)
	}

	hasQuery := strings.TrimSpace(req.Query) != ""
	hasSearches := len(req.Searches) > 0
	if hasQuery && hasSearches {
		return nil, fmt.Errorf("%w: query and searches are mutually exclusive", ErrInvalidQuery)
	}
	if len(req.Searches) > MaxSubQueries {
		return nil, fmt.Errorf("%w: searches exceeds maximum of %d legs", ErrInvalidQuery, MaxSubQueries)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	semanticEnabled := s.isSemanticEnabled(ctx)
	semAvail, degraded := s.initialSemanticStatus(ctx, req.DisableSemantic, semanticEnabled)

	// Multi-query searches[<=4] path (Spec §5.3).
	if hasSearches {
		return s.searchPapersMulti(ctx, req, mode, limit, offset, semanticEnabled)
	}

	pq, err := parseAndSplitQuery(req.Query, req.Filter)
	if err != nil {
		return nil, err
	}

	if pq.Text.Empty() {
		if mode == SearchModeForest {
			return &PaperSearchResult{
				Hits:              []PaperHit{},
				Forest:            []ForestPaper{},
				Total:             0,
				SemanticAvailable: semAvail,
				DegradedReason:    degraded,
			}, nil
		}
		where, args, err := buildPaperWhere(pq.Filter, req.PaperIDs, req.ExcludePrivate)
		if err != nil {
			return nil, err
		}
		return s.searchPapersFilterOnly(ctx, where, args, limit, offset, req.ExcludePrivate, semAvail, degraded)
	}

	candidates, err := loadCandidates(ctx, s.db, pq.Filter, req.PaperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	if !candidates.AllPapers && len(candidates.Papers) == 0 {
		return emptySearchResult(mode, semAvail, degraded), nil
	}

	if pq.MatchExpr == "" && !pq.UseFTSSQL && pq.SemanticText == "" {
		return emptySearchResult(mode, semAvail, degraded), nil
	}

	// Stage 1 (L1): 4-way parallel recall (meta, body-AND, body-NEAR, vec).
	l1, err := s.runL1Parallel(
		ctx, pq, candidates, req.ExcludePrivate,
		req.DisableKeyword, req.DisableSemantic, semanticEnabled,
		req.AllowOrFallback, limit,
	)
	if err != nil {
		return nil, err
	}
	semAvail, degraded = l1.semAvail, l1.degraded

	// Collect deduplicated L1 candidate pool (~400 papers) and addedAt map.
	addedAtByPaper := make(map[string]int64, len(l1.metaHits)+len(l1.bodyANDHits)+len(l1.bodyNEARHits)+len(l1.vecHits))
	candidateIDs := collectUniquePaperIDs(addedAtByPaper, l1.metaHits, l1.bodyANDHits, l1.bodyNEARHits, l1.vecHits)
	if len(candidateIDs) == 0 {
		return emptySearchResult(mode, semAvail, degraded), nil
	}

	// Stage 2 (L2): 8-goroutine parallel text_z decompression + block BM25.
	l2, err := s.runL2Parallel(ctx, candidateIDs, pq.HighlightTerms, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}

	// 4-way weighted RRF fusion: meta, merged body, vec, and L2.
	// Omit lexical L2 from RRF ranking when DisableKeyword is true OR when all
	// L1 lexical legs (meta/body-AND/body-NEAR) returned zero hits — otherwise
	// incidental single-word/stopword matches inside vec-only candidates would
	// outrank true pure-semantic matches (while still keeping L2 docs for snippets).
	hasLexL1 := len(l1.metaHits) > 0 || len(l1.bodyANDHits) > 0 || len(l1.bodyNEARHits) > 0
	lists := []weightedPaperList{
		{weight: rrfWeightMeta, ids: hitPaperIDs(l1.metaHits)},
		{weight: rrfWeightBody, ids: mergeBodyRankHits(l1.bodyANDHits, l1.bodyNEARHits)},
		{weight: rrfWeightVec, ids: hitPaperIDs(l1.vecHits)},
	}
	if !req.DisableKeyword && hasLexL1 {
		lists = append(lists, weightedPaperList{weight: rrfWeightL2, ids: l2.rankedIDs})
	}
	// P1-4: when DisableKeyword is true (pure semantic mode), filter fused hits
	// only by the conjunctive negation sub-expression so semantic hits are not
	// dropped for omitting positive keyword terms; when keywords are enabled,
	// enforce the full boolean FTS AST so negated queries do not leak unrelated hits.
	var filterExpr ftsindex.Expr
	if pq.HasNegation && pq.FTSExpr != nil {
		if req.DisableKeyword {
			filterExpr = extractNegatedFTSExpr(pq.FTSExpr)
		} else {
			filterExpr = pq.FTSExpr
		}
	}
	return s.finalizePaperSearch(
		ctx, req, mode, limit, offset,
		pq.HighlightTerms, pq.SemanticText, filterExpr != nil, filterExpr,
		l1.exactIdentIDs,
		lists, addedAtByPaper, l2, paperIDSet(l1.vecHits),
		semAvail, degraded,
	)
}

func (s *Searcher) searchPapersMulti(
	ctx context.Context,
	req PaperSearchRequest,
	mode string,
	limit, offset int,
	semanticEnabled bool,
) (*PaperSearchResult, error) {
	// P2-15: compute initial semantic status uniformly (never falsely flag
	// SemanticAvailable=false on lex-only searches[] when semantic is ready).
	semAvail, degraded := s.initialSemanticStatus(ctx, req.DisableSemantic, semanticEnabled)

	type parsedLeg struct {
		idx     int
		legType string
		query   string
		pq      parsedQuery
	}
	parsedLegs := make([]parsedLeg, len(req.Searches))
	var vecLegIdxs []int
	for i, leg := range req.Searches {
		legType := strings.ToLower(strings.TrimSpace(leg.Type))
		legQuery := strings.TrimSpace(leg.Query)
		if legQuery == "" {
			return nil, fmt.Errorf("%w: search leg query must not be empty", ErrInvalidQuery)
		}
		pl := parsedLeg{idx: i, legType: legType, query: legQuery}
		switch legType {
		case SubQueryLex:
			pq, err := parseAndSplitQuery(legQuery, "")
			if err != nil {
				return nil, err
			}
			pl.pq = pq
		case SubQueryVec:
			vecLegIdxs = append(vecLegIdxs, i)
		default:
			return nil, fmt.Errorf("%w: unsupported search leg type %q (use lex or vec)", ErrInvalidQuery, leg.Type)
		}
		parsedLegs[i] = pl
	}

	var baseFilter query.Filter
	if strings.TrimSpace(req.Filter) != "" {
		fast, err := query.Parse(req.Filter)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidFilter, err)
		}
		ff, ft, err := query.Split(fast)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidFilter, err)
		}
		if !ft.Empty() {
			return nil, fmt.Errorf("%w: filter must contain only field predicates", ErrInvalidFilter)
		}
		baseFilter = ff
	}

	candidates, err := loadCandidates(ctx, s.db, baseFilter, req.PaperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	if !candidates.AllPapers && len(candidates.Papers) == 0 {
		return emptySearchResult(mode, semAvail, degraded), nil
	}

	type legOut struct {
		exactIdentIDs []string
		metaHits      []paperRankHit
		bodyANDHits   []paperRankHit
		bodyNEARHits  []paperRankHit
		vecHits       []paperRankHit
		ranVec        bool
		vecSemAvail   bool
		vecDegraded   string
		err           error
	}
	legOuts := make([]legOut, len(parsedLegs))

	// P1-12: execute lex legs concurrently with vec legs. Run the first vec leg
	// concurrently with all lex legs as a health probe; if it trips the embedder
	// circuit-breaker, remaining vec legs skip EmbedQuery immediately (zero
	// duplicate timeouts); otherwise remaining vec legs run concurrently.
	var (
		wg                sync.WaitGroup
		embedTripped      atomic.Bool
		embedTripMu       sync.Mutex
		embedTripDegraded string
	)
	recordEmbedTrip := func(reason string) {
		embedTripMu.Lock()
		if embedTripDegraded == "" {
			embedTripDegraded = reason
		}
		embedTripMu.Unlock()
		embedTripped.Store(true)
	}
	getEmbedTripReason := func() string {
		embedTripMu.Lock()
		defer embedTripMu.Unlock()
		return embedTripDegraded
	}

	runLexLeg := func(pl parsedLeg) {
		if req.DisableKeyword {
			return
		}
		legCands := candidates
		if !pl.pq.Filter.Empty() {
			var cerr error
			legCands, cerr = loadCandidates(ctx, s.db, mergeFilters(baseFilter, pl.pq.Filter), req.PaperIDs, req.ExcludePrivate)
			if cerr != nil {
				legOuts[pl.idx].err = cerr
				return
			}
			if !legCands.AllPapers && len(legCands.Papers) == 0 {
				return
			}
		}
		if pl.pq.Text.Empty() {
			if !pl.pq.Filter.Empty() {
				n := min(len(legCands.Papers), topKPerPath)
				filterHits := make([]paperRankHit, 0, n)
				for _, pc := range legCands.Papers[:n] {
					filterHits = append(filterHits, paperRankHit{paperID: pc.ID, addedAt: pc.AddedAt})
				}
				legOuts[pl.idx].metaHits = filterHits
			}
			return
		}
		l1, lerr := s.runL1Parallel(
			ctx, pl.pq, legCands, req.ExcludePrivate,
			false, true, false, req.AllowOrFallback, limit,
		)
		if lerr != nil {
			legOuts[pl.idx].err = lerr
			return
		}
		legOuts[pl.idx].exactIdentIDs = l1.exactIdentIDs
		legOuts[pl.idx].metaHits = l1.metaHits
		legOuts[pl.idx].bodyANDHits = l1.bodyANDHits
		legOuts[pl.idx].bodyNEARHits = l1.bodyNEARHits
	}

	runVecLeg := func(pl parsedLeg) {
		if embedTripped.Load() {
			legOuts[pl.idx] = legOut{
				ranVec:      true,
				vecSemAvail: false,
				vecDegraded: getEmbedTripReason(),
			}
			return
		}
		vecHits, legSemAvail, legDegraded, verr := s.searchPaperVec(
			ctx, pl.query, candidates, req.ExcludePrivate, req.DisableSemantic, semanticEnabled,
		)
		if verr != nil {
			legOuts[pl.idx].err = verr
			return
		}
		if !legSemAvail && legDegraded != "" && !req.DisableSemantic && semanticEnabled {
			recordEmbedTrip(legDegraded)
		}
		legOuts[pl.idx] = legOut{
			vecHits:     vecHits,
			ranVec:      true,
			vecSemAvail: legSemAvail,
			vecDegraded: legDegraded,
		}
	}

	// Launch all lex legs in parallel.
	for _, pl := range parsedLegs {
		if pl.legType == SubQueryLex {
			pl := pl
			wg.Add(1)
			go func() {
				defer wg.Done()
				runLexLeg(pl)
			}()
		}
	}
	// Launch vec legs in parallel with lex legs: probe vec[0] first, then fan out vec[1..].
	if len(vecLegIdxs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runVecLeg(parsedLegs[vecLegIdxs[0]])
			if len(vecLegIdxs) == 1 {
				return
			}
			if embedTripped.Load() || legOuts[vecLegIdxs[0]].err != nil {
				reason := getEmbedTripReason()
				for _, idx := range vecLegIdxs[1:] {
					legOuts[idx] = legOut{
						ranVec:      true,
						vecSemAvail: false,
						vecDegraded: reason,
					}
				}
				return
			}
			var vecWG sync.WaitGroup
			for _, idx := range vecLegIdxs[1:] {
				pl := parsedLegs[idx]
				vecWG.Add(1)
				go func() {
					defer vecWG.Done()
					runVecLeg(pl)
				}()
			}
			vecWG.Wait()
		}()
	}
	wg.Wait()

	for _, out := range legOuts {
		if out.err != nil {
			return nil, out.err
		}
	}

	var (
		lists          []weightedPaperList
		allTerms       []HighlightTerm
		semanticParts  []string
		exactIdentIDs  []string
		exactSeen      = make(map[string]struct{})
		addedAtByPaper = make(map[string]int64)
		poolSeen       = make(map[string]struct{})
		candidateIDs   []string
		vecHitSet      = make(map[string]bool)
		negExpr        ftsindex.Expr
		ranAnyVec      bool
		allVecSemAvail = true
		degradedList   []string
		degradedSeen   = make(map[string]struct{})
	)
	addDegraded := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		if _, dup := degradedSeen[r]; !dup {
			degradedSeen[r] = struct{}{}
			degradedList = append(degradedList, r)
		}
	}
	addPool := func(hits []paperRankHit) {
		for _, h := range hits {
			if _, ok := addedAtByPaper[h.paperID]; !ok {
				addedAtByPaper[h.paperID] = h.addedAt
			}
			if _, seen := poolSeen[h.paperID]; !seen {
				poolSeen[h.paperID] = struct{}{}
				candidateIDs = append(candidateIDs, h.paperID)
			}
		}
	}

	for i, pl := range parsedLegs {
		out := legOuts[i]
		switch pl.legType {
		case SubQueryLex:
			allTerms = append(allTerms, pl.pq.HighlightTerms...)
			if pl.pq.SemanticText != "" {
				semanticParts = append(semanticParts, pl.pq.SemanticText)
			}
			if pl.pq.HasNegation && pl.pq.FTSExpr != nil {
				if legNeg := extractNegatedFTSExpr(pl.pq.FTSExpr); legNeg != nil {
					if negExpr == nil {
						negExpr = legNeg
					} else {
						negExpr = ftsindex.AndExpr{Left: negExpr, Right: legNeg}
					}
				}
			}
			if req.DisableKeyword {
				continue
			}
			for _, id := range out.exactIdentIDs {
				if _, dup := exactSeen[id]; !dup {
					exactSeen[id] = struct{}{}
					exactIdentIDs = append(exactIdentIDs, id)
				}
			}
			addPool(out.metaHits)
			addPool(out.bodyANDHits)
			addPool(out.bodyNEARHits)
			if len(out.metaHits) > 0 {
				lists = append(lists, weightedPaperList{weight: rrfWeightMeta, ids: hitPaperIDs(out.metaHits)})
			}
			if bodyMerged := mergeBodyRankHits(out.bodyANDHits, out.bodyNEARHits); len(bodyMerged) > 0 {
				lists = append(lists, weightedPaperList{weight: rrfWeightBody, ids: bodyMerged})
			}
		case SubQueryVec:
			semanticParts = append(semanticParts, pl.query)
			if out.ranVec {
				ranAnyVec = true
				allVecSemAvail = allVecSemAvail && out.vecSemAvail
				addDegraded(out.vecDegraded)
			}
			for _, h := range out.vecHits {
				vecHitSet[h.paperID] = true
			}
			addPool(out.vecHits)
			if len(out.vecHits) > 0 {
				lists = append(lists, weightedPaperList{weight: rrfWeightVec, ids: hitPaperIDs(out.vecHits)})
			}
		}
	}

	// Minor 18: merge vec legs' semantic availability via AND and join unique degraded reasons.
	if ranAnyVec {
		semAvail = allVecSemAvail
		degraded = strings.Join(degradedList, "; ")
	}

	if len(candidateIDs) == 0 {
		return emptySearchResult(mode, semAvail, degraded), nil
	}

	// Cap multi-subquery L2 decompression pool to Top-400 via preliminary L1 RRF
	// (keeping exact identifier hits pinned) so 4 subqueries cannot decompress
	// up to 2,400 full papers on a single call.
	const maxMultiL2Candidates = topKPerPath * 2
	if len(candidateIDs) > maxMultiL2Candidates {
		preScores, _ := fuseWeightedPaperRRF(lists...)
		pinned := make(map[string]bool, len(exactIdentIDs))
		for _, id := range exactIdentIDs {
			pinned[id] = true
		}
		sort.Slice(candidateIDs, func(i, j int) bool {
			pi, pj := pinned[candidateIDs[i]], pinned[candidateIDs[j]]
			if pi != pj {
				return pi
			}
			si, sj := preScores[candidateIDs[i]], preScores[candidateIDs[j]]
			if si != sj {
				return si > sj
			}
			ai, aj := addedAtByPaper[candidateIDs[i]], addedAtByPaper[candidateIDs[j]]
			if ai != aj {
				return ai > aj
			}
			return candidateIDs[i] < candidateIDs[j]
		})
		candidateIDs = candidateIDs[:maxMultiL2Candidates]
	}

	hasLexL1 := false
	for _, out := range legOuts {
		if len(out.metaHits) > 0 || len(out.bodyANDHits) > 0 || len(out.bodyNEARHits) > 0 {
			hasLexL1 = true
			break
		}
	}

	l2, err := s.runL2Parallel(ctx, candidateIDs, allTerms, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	if !req.DisableKeyword && hasLexL1 && len(l2.rankedIDs) > 0 {
		lists = append(lists, weightedPaperList{weight: rrfWeightL2, ids: l2.rankedIDs})
	}

	return s.finalizePaperSearch(
		ctx, req, mode, limit, offset,
		allTerms, strings.Join(semanticParts, " "), negExpr != nil, negExpr,
		exactIdentIDs,
		lists, addedAtByPaper, l2, vecHitSet, semAvail, degraded,
	)
}

func paperIDSet(hits []paperRankHit) map[string]bool {
	if len(hits) == 0 {
		return nil
	}
	out := make(map[string]bool, len(hits))
	for _, h := range hits {
		out[h.paperID] = true
	}
	return out
}

// extractNegatedFTSExpr extracts only conjunctive negation predicates (e.g.
// -vision or NOT (...)) from a lex leg's FTS AST so cross-leg negation can be
// enforced on vec legs without rejecting vec hits that omit positive lex terms.
func extractNegatedFTSExpr(expr ftsindex.Expr) ftsindex.Expr {
	switch e := expr.(type) {
	case nil:
		return nil
	case ftsindex.NotExpr:
		return e
	case ftsindex.TermExpr:
		if e.Term.Negated {
			return e
		}
		return nil
	case ftsindex.AndExpr:
		l := extractNegatedFTSExpr(e.Left)
		r := extractNegatedFTSExpr(e.Right)
		if l == nil {
			return r
		}
		if r == nil {
			return l
		}
		return ftsindex.AndExpr{Left: l, Right: r}
	default:
		return nil
	}
}

func (s *Searcher) finalizePaperSearch(
	ctx context.Context,
	req PaperSearchRequest,
	mode string,
	limit, offset int,
	highlightTerms []HighlightTerm,
	semanticText string,
	hasNegation bool,
	ftsExpr ftsindex.Expr,
	exactIdentIDs []string,
	lists []weightedPaperList,
	addedAtByPaper map[string]int64,
	l2 *l2Result,
	vecHitSet map[string]bool,
	semAvail bool,
	degraded string,
) (*PaperSearchResult, error) {
	fusedScores, fusedOrder := fuseWeightedPaperRRF(lists...)
	if len(fusedOrder) == 0 && len(exactIdentIDs) == 0 {
		return emptySearchResult(mode, semAvail, degraded), nil
	}

	// Ensure exact identifier hits are present in fusedOrder for visibility filtering.
	exactSet := make(map[string]bool, len(exactIdentIDs))
	if len(exactIdentIDs) > 0 {
		inFused := make(map[string]bool, len(fusedOrder))
		for _, id := range fusedOrder {
			inFused[id] = true
		}
		for _, id := range exactIdentIDs {
			exactSet[id] = true
			if !inFused[id] {
				fusedOrder = append(fusedOrder, id)
				inFused[id] = true
			}
		}
	}

	// Enforce visibility and negation predicates cleanly across all fused legs.
	var allowed map[string]bool
	var err error
	if hasNegation && ftsExpr != nil {
		allowed, err = s.filterPaperIDsByCombinedFTSSQL(ctx, fusedOrder, ftsExpr, req.ExcludePrivate)
	} else {
		allowed, err = s.filterVisiblePaperIDs(ctx, fusedOrder, req.ExcludePrivate)
	}
	if err != nil {
		return nil, err
	}

	if mode == SearchModeForest {
		forest, total, err := s.buildForest(
			ctx, l2, fusedScores, addedAtByPaper, allowed,
			vecHitSet, req.DisableKeyword,
			highlightTerms, limit, offset, req.ExcludePrivate,
		)
		if err != nil {
			return nil, err
		}
		return &PaperSearchResult{
			Hits:              []PaperHit{},
			Forest:            forest,
			Total:             total,
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}

	type fusedPaper struct {
		paperID string
		score   float64
		addedAt int64
		pinned  bool
	}
	var maxRRF float64
	for _, pid := range fusedOrder {
		if allowed[pid] && fusedScores[pid] > maxRRF {
			maxRRF = fusedScores[pid]
		}
	}
	ranked := make([]fusedPaper, 0, len(fusedOrder))
	pinnedCount := 0
	for _, pid := range fusedOrder {
		if !allowed[pid] {
			continue
		}
		sc := fusedScores[pid]
		pinned := exactSet[pid]
		if pinned {
			// P1-3: exact identifier matches (citekey / DOI / arXiv) pin above RRF.
			sc = maxRRF + 1.0 + sc
			pinnedCount++
		}
		ranked = append(ranked, fusedPaper{
			paperID: pid,
			score:   sc,
			addedAt: addedAtByPaper[pid],
			pinned:  pinned,
		})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].pinned != ranked[j].pinned {
			return ranked[i].pinned
		}
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].addedAt != ranked[j].addedAt {
			return ranked[i].addedAt > ranked[j].addedAt
		}
		return ranked[i].paperID < ranked[j].paperID
	})

	// Optional cross-encoder rerank on top-K non-pinned fused papers using
	// ±1-line context window. Pure cross-encoder ordering is applied to top-K
	// without mixing scores with RRF (types.go Reranker contract).
	if s.reranker != nil && !req.DisableSemantic && semanticText != "" && len(ranked)-pinnedCount > 1 {
		rerankSlice := ranked[pinnedCount:]
		topK := clampRerankTopK(s.rerankTopK)
		if topK > len(rerankSlice) {
			topK = len(rerankSlice)
		}
		rerankIDs := make([]string, topK)
		for i := 0; i < topK; i++ {
			rerankIDs[i] = rerankSlice[i].paperID
		}
		metaTop, err := s.loadPaperDetails(ctx, rerankIDs, req.ExcludePrivate)
		if err != nil {
			return nil, err
		}
		skipRemote := false
		if loc, ok := s.reranker.(LocalityReporter); ok && !loc.IsLoopback() {
			for _, id := range rerankIDs {
				// MF-6: treat missing metadata (!ok, e.g. paper flipped private or
				// deleted between L2 and rerank) as unknown/non-public and skip remote
				// rerank rather than sending already-decompressed L2 body text off-box.
				if pm, ok := metaTop[id]; !ok || pm.private {
					skipRemote = true
					break
				}
			}
		}
		if !skipRemote {
			docs := make([]string, topK)
			for i, id := range rerankIDs {
				pm := metaTop[id]
				bestText := bestL2ContextWindow(l2, id, 1600)
				if bestText == "" {
					bestText = pm.abstract
				}
				docs[i] = embed.FormatChunkInput(pm.title, "", bestText)
			}
			rScores, rErr := s.reranker.Rerank(ctx, semanticText, docs)
			if rErr != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if degraded == "" {
					degraded = fmt.Sprintf("rerank 服务不可用，已回退为混合检索排序: %v", rErr)
				}
			} else if len(rScores) == topK {
				order := make([]int, topK)
				for i := range order {
					order[i] = i
				}
				sort.Slice(order, func(a, b int) bool {
					sa, sb := rScores[order[a]], rScores[order[b]]
					aBad := math.IsNaN(sa) || math.IsInf(sa, -1)
					bBad := math.IsNaN(sb) || math.IsInf(sb, -1)
					if aBad != bBad {
						return !aBad
					}
					if sa != sb {
						return sa > sb
					}
					return order[a] < order[b]
				})
				reordered := make([]fusedPaper, topK)
				for i, origIdx := range order {
					reordered[i] = rerankSlice[origIdx]
				}
				copy(rerankSlice[:topK], reordered)
			}
		}
	}

	total := len(ranked)
	if offset >= total {
		return &PaperSearchResult{
			Hits:              []PaperHit{},
			Total:             total,
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}
	end := min(offset+limit, total)
	page := ranked[offset:end]

	// P2-12: release decompressed full text for non-displayed candidates so GC
	// can reclaim memory before hydrating page metadata/layouts.
	if l2 != nil && len(l2.docsByPaper) > len(page) {
		keep := make(map[string]struct{}, len(page))
		for _, item := range page {
			keep[item.paperID] = struct{}{}
		}
		for pid, docs := range l2.docsByPaper {
			if _, ok := keep[pid]; !ok {
				for _, d := range docs {
					d.text = ""
				}
			}
		}
	}

	allowSemanticFallback := func(paperID string) bool {
		return req.DisableKeyword || vecHitSet[paperID]
	}

	pagePaperIDs := make([]string, len(page))
	pageDocSeqs := make([]int64, 0, len(page))
	for i, item := range page {
		pagePaperIDs[i] = item.paperID
		if !req.SkipContent && l2 != nil {
			allowFB := allowSemanticFallback(item.paperID)
			for _, d := range l2.docsByPaper[item.paperID] {
				if len(d.blocks) > 0 || (allowFB && len(d.text) > 0) {
					pageDocSeqs = append(pageDocSeqs, d.seq)
				}
			}
		}
	}

	metaMap, err := s.loadPaperDetails(ctx, pagePaperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	allAtts, err := s.loadAllPaperAttachments(ctx, pagePaperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}

	var (
		layoutsBySeq map[int64][]docjson.LayoutBlock
		notesByPaper map[string][]paperNoteRow
		annsByPaper  map[string][]paperAnnotationRow
	)
	if !req.SkipContent {
		layoutsBySeq, err = s.loadDecodedLayoutsBySeq(ctx, pageDocSeqs)
		if err != nil {
			return nil, err
		}
		notesByPaper, annsByPaper, err = s.loadNotesAndAnnotations(ctx, pagePaperIDs, req.ExcludePrivate)
		if err != nil {
			return nil, err
		}
	}

	hits := make([]PaperHit, 0, len(page))
	snippetDetails := make([][]SnippetDetail, 0, len(page))
	for _, item := range page {
		pm, ok := metaMap[item.paperID]
		if !ok {
			continue
		}
		attList := allAtts[item.paperID]
		attByID := make(map[string]model.Attachment, len(attList))
		summaries := make([]AttachmentSummary, 0, len(attList))
		for _, a := range attList {
			attByID[a.ID] = a
			summaries = append(summaries, AttachmentSummary{ID: a.ID, Role: a.Role})
		}

		var fileRef *model.FileRef
		mainAttID := ""
		if mainAtt, hasMain := findMainPDFAttachment(attList); hasMain {
			mainAttID = mainAtt.ID
			ref, err := s.fileResolver.ResolveFileRef(mainAtt)
			if err != nil {
				return nil, err
			}
			fileRef = &ref
		}

		var snippets []Snippet
		var details []SnippetDetail
		if !req.SkipContent {
			snippets, details, err = s.buildPageSnippetsForPaper(
				l2.docsByPaper[item.paperID],
				layoutsBySeq,
				notesByPaper[item.paperID],
				annsByPaper[item.paperID],
				attByID,
				mainAttID,
				pm.abstract,
				l2,
				highlightTerms,
				allowSemanticFallback(item.paperID),
			)
			if err != nil {
				return nil, err
			}
		}

		hits = append(hits, PaperHit{
			PaperID:       pm.id,
			CitationKey:   pm.citationKey,
			Title:         pm.title,
			Authors:       pm.authors,
			Year:          pm.year,
			Venue:         pm.venue,
			Retracted:     pm.retracted,
			CitationCount: pm.citationCount,
			File:          fileRef,
			Attachments:   summaries,
			Snippets:      snippets,
			Score:         item.score,
		})
		snippetDetails = append(snippetDetails, details)
	}

	return &PaperSearchResult{
		Hits:              hits,
		SnippetDetails:    snippetDetails,
		Total:             total,
		SemanticAvailable: semAvail,
		DegradedReason:    degraded,
	}, nil
}

func (s *Searcher) searchPapersFilterOnly(
	ctx context.Context,
	where string,
	args []any,
	limit, offset int,
	excludePrivate bool,
	semAvail bool,
	degraded string,
) (*PaperSearchResult, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM papers WHERE "+where+" ORDER BY added_at DESC, id ASC", args...)
	if err != nil {
		return nil, fmt.Errorf("search: query filtered page: %w", err)
	}
	defer rows.Close()
	var total int
	var paperIDs []string
	for rows.Next() {
		if total >= offset && len(paperIDs) < limit {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, fmt.Errorf("search: scan filtered page: %w", err)
			}
			paperIDs = append(paperIDs, id)
		}
		total++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate filtered page: %w", err)
	}

	metaMap, err := s.loadPaperDetails(ctx, paperIDs, excludePrivate)
	if err != nil {
		return nil, err
	}
	allAtts, err := s.loadAllPaperAttachments(ctx, paperIDs, excludePrivate)
	if err != nil {
		return nil, err
	}

	hits := make([]PaperHit, 0, len(paperIDs))
	for _, id := range paperIDs {
		pm, ok := metaMap[id]
		if !ok {
			continue
		}
		attList := allAtts[id]
		summaries := make([]AttachmentSummary, 0, len(attList))
		for _, a := range attList {
			summaries = append(summaries, AttachmentSummary{ID: a.ID, Role: a.Role})
		}
		var fileRef *model.FileRef
		if mainAtt, hasMain := findMainPDFAttachment(attList); hasMain {
			ref, err := s.fileResolver.ResolveFileRef(mainAtt)
			if err != nil {
				return nil, err
			}
			fileRef = &ref
		}
		hits = append(hits, PaperHit{
			PaperID:       pm.id,
			CitationKey:   pm.citationKey,
			Title:         pm.title,
			Authors:       pm.authors,
			Year:          pm.year,
			Venue:         pm.venue,
			Retracted:     pm.retracted,
			CitationCount: pm.citationCount,
			File:          fileRef,
			Attachments:   summaries,
			Score:         0,
		})
	}

	return &PaperSearchResult{
		Hits:              hits,
		Total:             total,
		SemanticAvailable: semAvail,
		DegradedReason:    degraded,
	}, nil
}

// FindRelated returns papers related to req.PaperID by paper-level vector
// similarity (paper_embeddings keyed by papers.seq) and in-library citation links.
func (s *Searcher) FindRelated(ctx context.Context, req RelatedRequest) (*RelatedResult, error) {
	if strings.TrimSpace(req.PaperID) == "" {
		return nil, ErrPaperNotFound
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}

	var deletedAt sql.NullInt64
	var isPrivate int
	err := s.db.QueryRowContext(ctx,
		`SELECT deleted_at, private FROM papers WHERE id = ?`, req.PaperID,
	).Scan(&deletedAt, &isPrivate)
	if errors.Is(err, sql.ErrNoRows) || deletedAt.Valid || (req.ExcludePrivate && isPrivate != 0) {
		return nil, ErrPaperNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("search: check source paper %s: %w", req.PaperID, err)
	}

	modelID, err := s.resolveModelID(ctx)
	if err != nil {
		return nil, err
	}

	type relatedAcc struct {
		paperID    string
		addedAt    int64
		vecScore   float64
		cites      bool
		citedBy    bool
		totalScore float64
	}
	accs := make(map[string]*relatedAcc)
	getAcc := func(paperID string, addedAt int64) *relatedAcc {
		a, ok := accs[paperID]
		if !ok {
			a = &relatedAcc{paperID: paperID, addedAt: addedAt}
			accs[paperID] = a
		}
		return a
	}

	semAvail := false
	degraded := ""
	semanticEnabled := s.isSemanticEnabled(ctx)

	// 1. Vector similarity using source paper's single vector in paper_embeddings.
	if !semanticEnabled {
		semAvail = false
		degraded = ""
	} else if modelID == "" {
		degraded = "未找到可用的 embedding 模型"
	} else {
		srcVec, err := s.paperEmbeddingVec(ctx, req.PaperID, modelID)
		if err != nil {
			degraded = fmt.Sprintf("读取源论文向量失败: %v", err)
		} else if len(srcVec) == 0 {
			degraded = "源论文尚未生成向量索引"
		} else {
			if err := s.syncVectorIndex(ctx, modelID); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				degraded = fmt.Sprintf("向量索引不可用: %v", err)
			} else {
				semAvail = true
				targetK := max(topKPerPath, limit+16)
				fetchK := targetK * 2
				var matched []struct {
					info  paperCandidate
					score float64
				}
				for attempt := 0; attempt < 4; attempt++ {
					vecHits, vErr := s.vindex.Search(srcVec, fetchK, nil)
					if vErr != nil {
						semAvail = false
						degraded = fmt.Sprintf("向量检索失败: %v", vErr)
						matched = nil
						break
					}
					if len(vecHits) == 0 {
						break
					}
					seqs := make([]int64, len(vecHits))
					for i, h := range vecHits {
						seqs[i] = h.ID
					}
					bySeq, lErr := s.lookupPapersBySeq(ctx, seqs, req.ExcludePrivate)
					if lErr != nil {
						return nil, lErr
					}
					cur := matched[:0]
					for _, h := range vecHits {
						info, ok := bySeq[h.ID]
						if !ok || info.ID == req.PaperID {
							continue
						}
						cur = append(cur, struct {
							info  paperCandidate
							score float64
						}{info: info, score: h.Score})
						if len(cur) >= targetK {
							break
						}
					}
					matched = cur
					if len(matched) >= targetK || len(vecHits) < fetchK {
						break
					}
					fetchK *= 2
				}
				for _, m := range matched {
					cos := m.score / (embed.QuantizeScale * embed.QuantizeScale)
					if cos < 0 {
						cos = 0
					}
					a := getAcc(m.info.ID, m.info.AddedAt)
					if cos > a.vecScore {
						a.vecScore = cos
					}
				}
			}
		}
	}

	// 2. In-library citation links (outgoing and incoming via refs.matched_paper_id).
	if err := s.loadCitationRelations(ctx, req.PaperID, req.ExcludePrivate, func(paperID string, addedAt int64, cites, citedBy bool) {
		a := getAcc(paperID, addedAt)
		if cites {
			a.cites = true
		}
		if citedBy {
			a.citedBy = true
		}
	}); err != nil {
		return nil, err
	}

	ranked := make([]*relatedAcc, 0, len(accs))
	for _, a := range accs {
		citBoost := 0.0
		if a.cites && a.citedBy {
			citBoost = 0.35
		} else if a.cites || a.citedBy {
			citBoost = 0.25
		}
		a.totalScore = a.vecScore + citBoost
		if a.totalScore > 0 {
			ranked = append(ranked, a)
		}
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].totalScore != ranked[j].totalScore {
			return ranked[i].totalScore > ranked[j].totalScore
		}
		if ranked[i].addedAt != ranked[j].addedAt {
			return ranked[i].addedAt > ranked[j].addedAt
		}
		return ranked[i].paperID < ranked[j].paperID
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}

	paperIDs := make([]string, len(ranked))
	for i, r := range ranked {
		paperIDs[i] = r.paperID
	}

	metaMap, err := s.loadPaperDetails(ctx, paperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	allAtts, err := s.loadAllPaperAttachments(ctx, paperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}

	hits := make([]RelatedPaper, 0, len(ranked))
	for _, r := range ranked {
		pm, ok := metaMap[r.paperID]
		if !ok {
			continue
		}
		var fileRef *model.FileRef
		if mainAtt, hasMain := findMainPDFAttachment(allAtts[r.paperID]); hasMain {
			ref, err := s.fileResolver.ResolveFileRef(mainAtt)
			if err != nil {
				return nil, err
			}
			fileRef = &ref
		}
		rel := ""
		switch {
		case r.cites && r.citedBy:
			rel = "both"
		case r.cites:
			rel = "cites"
		case r.citedBy:
			rel = "cited_by"
		}
		hits = append(hits, RelatedPaper{
			PaperID:          pm.id,
			CitationKey:      pm.citationKey,
			Title:            pm.title,
			Authors:          pm.authors,
			Year:             pm.year,
			Venue:            pm.venue,
			File:             fileRef,
			Score:            r.totalScore,
			VectorScore:      r.vecScore,
			CitationRelation: rel,
		})
	}

	return &RelatedResult{
		Hits:              hits,
		SemanticAvailable: semAvail,
		DegradedReason:    degraded,
	}, nil
}

func emptySearchResult(mode string, semAvail bool, degraded string) *PaperSearchResult {
	res := &PaperSearchResult{
		Hits:              []PaperHit{},
		Total:             0,
		SemanticAvailable: semAvail,
		DegradedReason:    degraded,
	}
	if mode == SearchModeForest {
		res.Forest = []ForestPaper{}
	}
	return res
}

func collectUniquePaperIDs(addedAtByPaper map[string]int64, lists ...[]paperRankHit) []string {
	var ids []string
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, h := range list {
			if _, ok := addedAtByPaper[h.paperID]; !ok {
				addedAtByPaper[h.paperID] = h.addedAt
			}
			if _, dup := seen[h.paperID]; !dup {
				seen[h.paperID] = struct{}{}
				ids = append(ids, h.paperID)
			}
		}
	}
	return ids
}

func hitPaperIDs(hits []paperRankHit) []string {
	if len(hits) == 0 {
		return nil
	}
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.paperID
	}
	return out
}

// bestL2ContextWindow returns the highest-scoring L2 block for paperID together
// with up to one neighboring block on either side (capped at maxChars) so
// cross-encoder rerankers receive full surrounding context (§3.1).
func bestL2ContextWindow(l2 *l2Result, paperID string, maxChars int) string {
	if l2 == nil {
		return ""
	}
	var bestDoc *scoredDoc
	var bestBlk scoredBlock
	found := false
	for _, d := range l2.docsByPaper[paperID] {
		for _, b := range d.blocks {
			if !found || b.score > bestBlk.score {
				bestDoc = d
				bestBlk = b
				found = true
			}
		}
	}
	if !found || bestDoc == nil {
		return ""
	}
	text := bestDoc.text
	if bestBlk.byteOff < 0 || bestBlk.byteOff+bestBlk.byteLen > len(text) {
		return ""
	}
	start := bestBlk.byteOff
	end := bestBlk.byteOff + bestBlk.byteLen
	// Expand one line backward if available.
	if start > 0 && text[start-1] == '\n' {
		prevEnd := start - 1
		prevStart := strings.LastIndexByte(text[:prevEnd], '\n') + 1
		if prevStart < prevEnd && (end-prevStart) <= maxChars {
			start = prevStart
		}
	}
	// Expand one line forward if available.
	if end < len(text) && text[end] == '\n' {
		nextStart := end + 1
		nextNL := strings.IndexByte(text[nextStart:], '\n')
		nextEnd := len(text)
		if nextNL >= 0 {
			nextEnd = nextStart + nextNL
		}
		if nextEnd > nextStart && (nextEnd-start) <= maxChars {
			end = nextEnd
		}
	}
	window := strings.TrimSpace(text[start:end])
	if maxChars > 0 {
		window = strings.TrimSpace(truncateRunes(window, maxChars))
	}
	return window
}

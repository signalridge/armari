package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
)

// Searcher executes hybrid paper search, passage search, and related-paper lookup (spec.md §9, §11.2).
type Searcher struct {
	db               *sql.DB
	embedder         embed.Embedder
	reranker         Reranker
	rerankTopK       int
	modelID          string
	vindex           vindex.VectorIndex
	vsource          vindex.Source
	fileResolver     FileRefResolver
	snippetMaxRunes  int
	semanticStatusFn func(ctx context.Context, queryFailed bool) (bool, string)

	cacheMu     sync.RWMutex
	loadCacheMu sync.Mutex
	chunkCache  chunkPaperCache
}

type chunkPaperCacheSig struct {
	chunkCount        int64
	maxChunkID        int64
	activePaperCount  int64
	activePaperSeqSum int64
	paperRevisionSum  int64
}

type chunkPaperCache struct {
	loaded     bool
	sig        chunkPaperCacheSig
	byPaperSeq map[int64][]int64
}

// New constructs a Searcher backed by db and opts.
func New(db *sql.DB, opts Options) (*Searcher, error) {
	if db == nil {
		return nil, ErrNilDB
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

// InvalidateCache clears the cached paper-to-chunk mapping so the next filtered
// retrieval reloads it from SQLite.
func (s *Searcher) InvalidateCache() {
	s.cacheMu.Lock()
	s.chunkCache = chunkPaperCache{}
	s.cacheMu.Unlock()
}

// SearchPapers runs paper-level hybrid search (spec.md §9.1, §9.2, §11.2).
func (s *Searcher) SearchPapers(ctx context.Context, req PaperSearchRequest) (*PaperSearchResult, error) {
	pq, err := parseAndSplitQuery(req.Query, "")
	if err != nil {
		return nil, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	semAvail, degraded := s.initialSemanticStatus(ctx, req.DisableSemantic)
	if pq.Text.Empty() {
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
		return &PaperSearchResult{
			Hits:              []PaperHit{},
			Total:             0,
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}

	// Text existed (e.g. standalone punctuation) with no indexable terms or FTS SQL predicate.
	if pq.MatchExpr == "" && !pq.UseFTSSQL && pq.SemanticText == "" {
		return &PaperSearchResult{
			Hits:              []PaperHit{},
			Total:             0,
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}

	// 1. Metadata path: direct citation-key / identifier match + paper_fts top 200.
	var metaHits []paperFTSHit
	if !req.DisableKeyword {
		var identHits []paperFTSHit
		if pq.BareTermOnly {
			var ierr error
			identHits, ierr = s.searchPaperIdentifiers(ctx, pq.IdentifierTerms, candidates, req.ExcludePrivate, topKPerPath)
			if ierr != nil {
				return nil, ierr
			}
		}
		var ftsHits []paperFTSHit
		if pq.MatchExpr != "" {
			ftsHits, err = s.searchPaperFTS(ctx, pq.MatchExpr, candidates, req.ExcludePrivate, topKPerPath)
			if err != nil {
				return nil, err
			}
		} else if pq.UseFTSSQL {
			ftsHits, err = s.searchPaperFTSSQL(ctx, pq.FTSExpr, candidates, req.ExcludePrivate, topKPerPath)
			if err != nil {
				return nil, err
			}
		}
		metaHits = mergePaperMetaHits(identHits, ftsHits, topKPerPath)
	}

	// 2. Body path: passage-level retrieval & fusion.
	passages, semAvail, degraded, err := s.retrievePassages(ctx, pq, candidates, req.ExcludePrivate, req.DisableKeyword, req.DisableSemantic)
	if err != nil {
		return nil, err
	}

	// Group fused passages by paper_id, preserving the authoritative post-fusion
	// (and post-rerank) ordinal order of passages rather than comparing mixed
	// score scales across reranked top-k and un-reranked RRF tail items.
	type bodyPaperGroup struct {
		paperID  string
		addedAt  int64
		bestRank int
		chunks   []fusedPassage
	}
	groupsByPaper := make(map[string]*bodyPaperGroup)
	for idx, p := range passages {
		g, ok := groupsByPaper[p.paperID]
		if !ok {
			g = &bodyPaperGroup{
				paperID:  p.paperID,
				addedAt:  p.addedAt,
				bestRank: idx,
			}
			groupsByPaper[p.paperID] = g
		}
		if len(g.chunks) < maxPaperSnippets {
			g.chunks = append(g.chunks, p)
		}
	}

	bodyRanked := make([]*bodyPaperGroup, 0, len(groupsByPaper))
	for _, g := range groupsByPaper {
		bodyRanked = append(bodyRanked, g)
	}
	sort.Slice(bodyRanked, func(i, j int) bool {
		return bodyRanked[i].bestRank < bodyRanked[j].bestRank
	})

	// 3. Fuse metadata path and body path using RRF 1/(60+rank).
	type paperScoreAcc struct {
		paperID string
		addedAt int64
		score   float64
		chunks  []fusedPassage
	}
	fusedMap := make(map[string]*paperScoreAcc, len(metaHits)+len(bodyRanked))

	for i, mh := range metaHits {
		rank := i + 1
		acc := &paperScoreAcc{
			paperID: mh.paperID,
			addedAt: mh.addedAt,
			score:   1.0 / (rrfK + float64(rank)),
		}
		fusedMap[mh.paperID] = acc
	}
	for i, bg := range bodyRanked {
		rank := i + 1
		contrib := 1.0 / (rrfK + float64(rank))
		acc, ok := fusedMap[bg.paperID]
		if !ok {
			acc = &paperScoreAcc{
				paperID: bg.paperID,
				addedAt: bg.addedAt,
			}
			fusedMap[bg.paperID] = acc
		}
		acc.score += contrib
		acc.chunks = bg.chunks
	}

	fused := make([]*paperScoreAcc, 0, len(fusedMap))
	for _, acc := range fusedMap {
		fused = append(fused, acc)
	}
	if len(fused) > 0 {
		candIDs := make([]string, len(fused))
		for i, acc := range fused {
			candIDs[i] = acc.paperID
		}
		var allowed map[string]bool
		var ferr error
		if pq.HasNegation && pq.FTSExpr != nil {
			allowed, ferr = s.filterPaperIDsByCombinedFTSSQL(ctx, candIDs, pq.FTSExpr, req.ExcludePrivate)
		} else {
			allowed, ferr = s.filterVisiblePaperIDs(ctx, candIDs, req.ExcludePrivate)
		}
		if ferr != nil {
			return nil, ferr
		}
		kept := fused[:0]
		for _, acc := range fused {
			if allowed[acc.paperID] {
				kept = append(kept, acc)
			}
		}
		fused = kept
	}
	sort.Slice(fused, func(i, j int) bool {
		if fused[i].score != fused[j].score {
			return fused[i].score > fused[j].score
		}
		if fused[i].addedAt != fused[j].addedAt {
			return fused[i].addedAt > fused[j].addedAt
		}
		return fused[i].paperID < fused[j].paperID
	})

	total := len(fused)
	if offset >= total {
		return &PaperSearchResult{
			Hits:              []PaperHit{},
			Total:             total,
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}
	end := min(offset+limit, total)
	page := fused[offset:end]

	paperIDs := make([]string, len(page))
	for i, item := range page {
		paperIDs[i] = item.paperID
	}

	metaMap, err := s.loadPaperDetails(ctx, paperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	mainAtts, err := s.loadMainPDFs(ctx, paperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}

	suppAttIDs := make([]string, 0)
	seenSupp := make(map[string]bool)
	for _, item := range page {
		mainAtt, hasMain := mainAtts[item.paperID]
		for _, ch := range item.chunks {
			if !ch.attachmentID.Valid || ch.attachmentID.String == "" {
				continue
			}
			attID := ch.attachmentID.String
			if hasMain && mainAtt.ID == attID {
				continue
			}
			if !seenSupp[attID] {
				seenSupp[attID] = true
				suppAttIDs = append(suppAttIDs, attID)
			}
		}
	}
	suppAtts, err := s.loadAttachmentsByID(ctx, suppAttIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}

	hits := make([]PaperHit, 0, len(page))
	snippetDetails := make([][]SnippetDetail, 0, len(page))
	for _, item := range page {
		pm, ok := metaMap[item.paperID]
		if !ok {
			continue
		}
		var fileRef *model.FileRef
		mainAtt, hasAtt := mainAtts[item.paperID]
		if hasAtt {
			ref, err := s.fileResolver.ResolveFileRef(mainAtt)
			if err != nil {
				return nil, err
			}
			fileRef = &ref
		}

		var snippets []Snippet
		var details []SnippetDetail
		if len(item.chunks) > 0 {
			snippets = make([]Snippet, 0, len(item.chunks))
			details = make([]SnippetDetail, 0, len(item.chunks))
			for _, ch := range item.chunks {
				snip := BuildSnippet(ch.text, pq.HighlightTerms, s.snippetMaxRunes)
				loc, err := buildChunkLocator(ch.chunkID, ch.attachmentID, ch.locatorSHA256, ch.pageStart, ch.rects, snip.Text)
				if err != nil {
					return nil, err
				}
				snip.Locator = loc
				snippets = append(snippets, snip)

				det := SnippetDetail{
					ChunkID: ch.chunkID,
					Kind:    ch.kind,
					Section: ch.sectionPath,
				}
				if ch.attachmentID.Valid && ch.attachmentID.String != "" && (!hasAtt || mainAtt.ID != ch.attachmentID.String) {
					if att, ok := suppAtts[ch.attachmentID.String]; ok {
						ref, err := s.fileResolver.ResolveFileRef(att)
						if err != nil {
							return nil, err
						}
						det.File = &ref
					}
				}
				details = append(details, det)
			}
		}

		hits = append(hits, PaperHit{
			PaperID:     pm.id,
			CitationKey: pm.citationKey,
			Title:       pm.title,
			Authors:     pm.authors,
			Year:        pm.year,
			Venue:       pm.venue,
			File:        fileRef,
			Snippets:    snippets,
			Score:       item.score,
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
	// Walk the ordered matches once for an exact total. Decode only IDs on
	// this page, including when an expensive predicate selects many papers.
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
	mainAtts, err := s.loadMainPDFs(ctx, paperIDs, excludePrivate)
	if err != nil {
		return nil, err
	}

	hits := make([]PaperHit, 0, len(paperIDs))
	for _, id := range paperIDs {
		pm, ok := metaMap[id]
		if !ok {
			continue
		}
		var fileRef *model.FileRef
		if att, hasAtt := mainAtts[id]; hasAtt {
			ref, err := s.fileResolver.ResolveFileRef(att)
			if err != nil {
				return nil, err
			}
			fileRef = &ref
		}
		hits = append(hits, PaperHit{
			PaperID:     pm.id,
			CitationKey: pm.citationKey,
			Title:       pm.title,
			Authors:     pm.authors,
			Year:        pm.year,
			Venue:       pm.venue,
			File:        fileRef,
			Score:       0,
		})
	}

	return &PaperSearchResult{
		Hits:              hits,
		Total:             total,
		SemanticAvailable: semAvail,
		DegradedReason:    degraded,
	}, nil
}

// SearchPassages runs passage-level hybrid search with optional max_tokens packing (spec.md §9.2, §11.2).
func (s *Searcher) SearchPassages(ctx context.Context, req PassageSearchRequest) (*PassageSearchResult, error) {
	pq, err := parseAndSplitQuery(req.Query, req.Filter)
	if err != nil {
		return nil, err
	}

	semAvail, degraded := s.initialSemanticStatus(ctx, req.DisableSemantic)

	if pq.Text.Empty() || (pq.MatchExpr == "" && !pq.UseFTSSQL && pq.SemanticText == "") {
		return &PassageSearchResult{
			Hits:              []model.PassageHit{},
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}

	candidates, err := loadCandidates(ctx, s.db, pq.Filter, req.PaperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	if !candidates.AllPapers && len(candidates.Papers) == 0 {
		return &PassageSearchResult{
			Hits:              []model.PassageHit{},
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}

	passages, semAvail, degraded, err := s.retrievePassages(ctx, pq, candidates, req.ExcludePrivate, req.DisableKeyword, req.DisableSemantic)
	if err != nil {
		return nil, err
	}

	limit := req.Limit
	if limit <= 0 && req.MaxTokens <= 0 {
		limit = defaultLimit
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= len(passages) {
		return &PassageSearchResult{
			Hits:              []model.PassageHit{},
			TotalCandidates:   len(passages),
			SemanticAvailable: semAvail,
			DegradedReason:    degraded,
		}, nil
	}

	// Collect attachments needed (chunk attachment_id if present, else paper main PDF).
	attIDs := make([]string, 0, len(passages)-offset)
	paperIDsForMain := make([]string, 0, len(passages)-offset)
	seenAtt := make(map[string]struct{})
	seenPaper := make(map[string]struct{})

	selected := make([]fusedPassage, 0, len(passages)-offset)
	usedTokens := 0
	truncated := false

	for _, p := range passages[offset:] {
		if limit > 0 && len(selected) >= limit {
			truncated = true
			break
		}
		tok := p.tokenCount
		if tok <= 0 {
			tok = estimateTokenCount(p.text)
		}
		if req.MaxTokens > 0 && len(selected) > 0 && usedTokens+tok > req.MaxTokens {
			truncated = true
			break
		}
		usedTokens += tok
		selected = append(selected, p)

		if p.attachmentID.Valid && p.attachmentID.String != "" {
			if _, ok := seenAtt[p.attachmentID.String]; !ok {
				seenAtt[p.attachmentID.String] = struct{}{}
				attIDs = append(attIDs, p.attachmentID.String)
			}
		} else {
			if _, ok := seenPaper[p.paperID]; !ok {
				seenPaper[p.paperID] = struct{}{}
				paperIDsForMain = append(paperIDsForMain, p.paperID)
			}
		}
	}

	attsByID, err := s.loadAttachmentsByID(ctx, attIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	mainAtts, err := s.loadMainPDFs(ctx, paperIDsForMain, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}

	hits := make([]model.PassageHit, 0, len(selected))
	for _, p := range selected {
		var fileRef *model.FileRef
		if p.attachmentID.Valid && p.attachmentID.String != "" {
			if att, ok := attsByID[p.attachmentID.String]; ok && att.ContentType == "application/pdf" {
				ref, err := s.fileResolver.ResolveFileRef(att)
				if err != nil {
					return nil, err
				}
				fileRef = &ref
			}
		} else if att, ok := mainAtts[p.paperID]; ok {
			ref, err := s.fileResolver.ResolveFileRef(att)
			if err != nil {
				return nil, err
			}
			fileRef = &ref
		}

		loc, err := buildChunkLocator(p.chunkID, p.attachmentID, p.locatorSHA256, p.pageStart, p.rects, p.text)
		if err != nil {
			return nil, err
		}

		hits = append(hits, model.PassageHit{
			ChunkID:    p.chunkID,
			PaperID:    p.paperID,
			Kind:       p.kind,
			Title:      p.paperTitle,
			Section:    p.sectionPath,
			Text:       p.text,
			Highlights: ComputeTextHighlights(p.text, pq.HighlightTerms),
			File:       fileRef,
			Locator:    loc,
			Score:      p.score,
		})
	}

	return &PassageSearchResult{
		Hits:              hits,
		TotalCandidates:   len(passages),
		TotalTokens:       usedTokens,
		Truncated:         truncated,
		SemanticAvailable: semAvail,
		DegradedReason:    degraded,
	}, nil
}

// FindRelated returns papers related to req.PaperID by chunk vector similarity
// and in-library citation links (refs.matched_paper_id) (spec.md §11.2).
func (s *Searcher) FindRelated(ctx context.Context, req RelatedRequest) (*RelatedResult, error) {
	if strings.TrimSpace(req.PaperID) == "" {
		return nil, ErrPaperNotFound
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}

	// Verify source paper exists and is visible.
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

	// 1. Vector similarity using source paper's centroid chunk embedding.
	if modelID == "" {
		degraded = "未找到可用的 embedding 模型"
	} else {
		centroid, sourceChunkCount, err := s.paperCentroid(ctx, req.PaperID, modelID)
		if err != nil {
			degraded = fmt.Sprintf("读取源论文向量失败: %v", err)
		} else if len(centroid) == 0 {
			degraded = "源论文尚未生成向量索引"
		} else {
			if err := s.syncVectorIndex(ctx, modelID); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				degraded = fmt.Sprintf("向量索引不可用: %v", err)
			} else {
				semAvail = true
				k := max(topKPerPath, limit*30+sourceChunkCount)
				allow, err := s.buildRelatedAllowBitmap(ctx, req.PaperID, req.ExcludePrivate)
				if err != nil {
					return nil, err
				}
				vecHits, err := s.vindex.Search(centroid, k, allow)
				if err != nil {
					semAvail = false
					degraded = fmt.Sprintf("向量检索失败: %v", err)
				} else if len(vecHits) > 0 {
					chunkPapers, err := s.lookupChunkPapers(ctx, vecHits, req.ExcludePrivate)
					if err != nil {
						return nil, err
					}
					for _, h := range vecHits {
						info, ok := chunkPapers[h.ID]
						if !ok || info.paperID == req.PaperID {
							continue
						}
						// Normalize int8 dot product back to approximate cosine similarity in [-1, 1].
						cos := h.Score / (embed.QuantizeScale * embed.QuantizeScale)
						if cos < 0 {
							cos = 0
						}
						a := getAcc(info.paperID, info.addedAt)
						if cos > a.vecScore {
							a.vecScore = cos
						}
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
	mainAtts, err := s.loadMainPDFs(ctx, paperIDs, req.ExcludePrivate)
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
		if att, hasAtt := mainAtts[r.paperID]; hasAtt {
			ref, err := s.fileResolver.ResolveFileRef(att)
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

func (s *Searcher) initialSemanticStatus(ctx context.Context, disableSemantic bool) (bool, string) {
	if disableSemantic {
		return false, "语义检索已禁用"
	}
	if s.semanticStatusFn != nil {
		if avail, reason := s.semanticStatusFn(ctx, false); !avail && reason != "" {
			return false, reason
		}
	}
	if s.embedder == nil {
		return false, "未配置 embedding 服务，已退化为关键词检索"
	}
	return true, ""
}

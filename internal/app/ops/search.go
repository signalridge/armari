package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/library/query"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// SearchBackend is the narrow interface required by search and structured reading operations.
type SearchBackend interface {
	SearchPapers(ctx context.Context, req search.PaperSearchRequest) (*search.PaperSearchResult, error)
	FindRelated(ctx context.Context, req search.RelatedRequest) (*search.RelatedResult, error)
	Outline(ctx context.Context, req search.OutlineRequest) (*search.OutlineResult, error)
	GetContent(ctx context.Context, req search.ContentRequest) (*search.ContentResult, error)
	Grep(ctx context.Context, req search.GrepRequest) (*search.GrepResult, error)
}

// SearchDeps holds dependencies for search and structured reading operations.
type SearchDeps struct {
	Searcher     SearchBackend
	PageRenderer pdftext.PageRenderer
	DB           *store.DB
	LibraryDir   string
	LibraryDirFn func(context.Context) string
	// IndexBuilding reports whether a re-embedding run for a new embedding model is in progress and how
	// far it is (percent). Nil means never building.
	IndexBuilding func(ctx context.Context) (building bool, percent int)
}

func (d SearchDeps) searchWarnings(ctx context.Context, semanticAvailable bool, reason string, truncated bool) []errs.Warning {
	return appendTruncated(d.semanticWarnings(ctx, semanticAvailable, reason), truncated)
}

// semanticWarnings converts searcher semantic status into M-I-20 warnings.
// When per-library settings['indexing.semantic_enabled'] == false and no runtime
// degradation reason was reported, no semanticUnavailable warning is emitted (Spec §5.4).
func (d SearchDeps) semanticWarnings(ctx context.Context, semanticAvailable bool, reason string) []errs.Warning {
	if !semanticAvailable && reason == "" && d.DB != nil && !pipeline.IsSemanticEnabled(ctx, d.DB.Reader()) {
		return nil
	}
	var out []errs.Warning
	if !semanticAvailable || reason != "" {
		if !semanticAvailable && d.IndexBuilding != nil {
			if building, pct := d.IndexBuilding(ctx); building {
				out = append(out, errs.Warning{Code: errs.CodeIndexBuilding, Details: map[string]any{"percent": pct}})
				return out
			}
		}
		w := errs.Warning{Code: errs.CodeSemanticUnavailable}
		if reason != "" {
			w.Details = map[string]any{"reason": reason}
		}
		out = append(out, w)
	}
	return out
}

func appendTruncated(w []errs.Warning, truncated bool) []errs.Warning {
	if truncated {
		w = append(w, errs.Warning{Code: errs.CodeTruncatedByBudget})
	}
	return w
}

func (d SearchDeps) libraryDir(ctx context.Context) string {
	if d.LibraryDirFn != nil {
		if dir := strings.TrimSpace(d.LibraryDirFn(ctx)); dir != "" {
			return dir
		}
	}
	return strings.TrimSpace(d.LibraryDir)
}

// SearchSubQueryIn is one leg of a multi-query search request (Spec §5.3).
type SearchSubQueryIn struct {
	Type  string `json:"type" jsonschema:"Leg type: lex or vec"`
	Query string `json:"query" jsonschema:"Query string for this leg"`
}

// AttachmentSummaryView summarizes one attachment belonging to a returned paper.
type AttachmentSummaryView struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

// SearchSnippetView is a highlighted search excerpt returned when the caller has armari:content.
type SearchSnippetView struct {
	HitID        string       `json:"hitId,omitzero"`
	AttachmentID string       `json:"attachmentId,omitzero"`
	SectionID    string       `json:"sectionId,omitzero"`
	Kind         string       `json:"kind,omitzero"`
	Section      string       `json:"section,omitzero"`
	Text         string       `json:"text"`
	Highlights   [][2]int     `json:"highlights,omitzero"`
	File         *FileRefView `json:"file,omitzero"`
	Locator      *LocatorView `json:"locator,omitzero"`
	OpenURL      string       `json:"openUrl,omitzero"`
}

// PaperSearchHitView is a paper-level search hit.
type PaperSearchHitView struct {
	PaperID       string                  `json:"paperId"`
	CitationKey   string                  `json:"citationKey,omitzero"`
	Title         string                  `json:"title"`
	Authors       []string                `json:"authors"`
	Year          *int                    `json:"year,omitzero"`
	Venue         string                  `json:"venue,omitzero"`
	Retracted     bool                    `json:"retracted,omitzero"`
	CitationCount *int                    `json:"citationCount,omitzero"`
	File          *FileRefView            `json:"file,omitzero"`
	Attachments   []AttachmentSummaryView `json:"attachments,omitzero"`
	Snippets      []SearchSnippetView     `json:"snippets,omitzero"`
	Score         float64                 `json:"score"`
	// MatchedTerms lists the query words this hit matched; set only for a match-any search.
	MatchedTerms []string `json:"matchedTerms,omitzero"`
}

// ForestNodeView is one node in a RIT-RAG cross-paper sub-forest (mode="forest").
type ForestNodeView struct {
	ID         string             `json:"id"`
	Title      string             `json:"title"`
	Level      int                `json:"level"`
	Parent     string             `json:"parent,omitzero"`
	Kind       string             `json:"kind"`
	Pages      [2]int             `json:"pages"` // 1-based inclusive
	PageLabels [2]string          `json:"pageLabels,omitzero"`
	Tokens     int                `json:"tokens"`
	Hash       string             `json:"hash"`
	Score      float64            `json:"score,omitzero"`
	DirectHit  bool               `json:"directHit,omitzero"`
	Snippet    *SearchSnippetView `json:"snippet,omitzero"`
}

// ForestPaperView groups matching and ancestor outline nodes for one paper in mode="forest".
type ForestPaperView struct {
	PaperID       string                  `json:"paperId"`
	CitationKey   string                  `json:"citationKey,omitzero"`
	Title         string                  `json:"title"`
	Authors       []string                `json:"authors"`
	Year          *int                    `json:"year,omitzero"`
	Venue         string                  `json:"venue,omitzero"`
	Retracted     bool                    `json:"retracted,omitzero"`
	CitationCount *int                    `json:"citationCount,omitzero"`
	AttachmentID  string                  `json:"attachmentId"`
	Attachments   []AttachmentSummaryView `json:"attachments,omitzero"`
	Score         float64                 `json:"score"`
	Nodes         []ForestNodeView        `json:"nodes"`
}

// PaperSearchIn is the input for paper.search.
type PaperSearchIn struct {
	Query           string             `json:"query,omitzero" jsonschema:"Search query string (mutually exclusive with searches)"`
	Searches        []SearchSubQueryIn `json:"searches,omitzero" jsonschema:"Up to 4 parallel search legs ({type: lex|vec, query}), mutually exclusive with query"`
	Mode            string             `json:"mode,omitzero" jsonschema:"Output mode: papers (default) or forest (RIT-RAG sub-forest; requires armari:content)"`
	Scope           op.Scope           `json:"scope,omitzero" jsonschema:"Optional paper scope filter"`
	SmartFilterID   string             `json:"smartFilterId,omitzero" jsonschema:"Optional saved smart filter ID whose ancestor hierarchy queries are intersected"`
	Semantic        *bool              `json:"semantic,omitzero" jsonschema:"Explicitly enable or disable semantic vector search"`
	DisableSemantic bool               `json:"disableSemantic,omitzero" jsonschema:"Disable vector semantic retrieval"`
	DisableKeyword  bool               `json:"disableKeyword,omitzero" jsonschema:"Disable FTS5 keyword retrieval"`
	MatchAny        bool               `json:"matchAny,omitzero" jsonschema:"Match any word of a plain multi-word query instead of all; other queries are unchanged"`
	Page            op.Page            `json:"page,omitzero" jsonschema:"Pagination controls (limit <= 50)"`
	Budget          op.Budget          `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// PaperSearchOut is the output for paper.search.
type PaperSearchOut struct {
	Data       []PaperSearchHitView `json:"data"`
	Forest     []ForestPaperView    `json:"forest,omitzero"`
	NextCursor string               `json:"nextCursor,omitzero"`
	Total      int                  `json:"total"`
	// Warnings carries semanticUnavailable, indexBuilding and truncatedByBudget (M-I-20).
	Warnings []errs.Warning `json:"warnings,omitzero"`
	// MatchAnyTerms is set when a plain multi-word query found nothing: the words a match-any rerun would use.
	MatchAnyTerms []string `json:"matchAnyTerms,omitzero"`
}

// PaperRelatedIn is the input for paper.related.
type PaperRelatedIn struct {
	Paper op.Selector `json:"paper" jsonschema:"Target paper selector"`
	Limit int         `json:"limit,omitzero" jsonschema:"Maximum related papers to return (default 10)"`
}

// RelatedPaperView represents one related paper hit.
type RelatedPaperView struct {
	PaperID          string       `json:"paperId"`
	CitationKey      string       `json:"citationKey,omitzero"`
	Title            string       `json:"title"`
	Authors          []string     `json:"authors"`
	Year             *int         `json:"year,omitzero"`
	Venue            string       `json:"venue,omitzero"`
	File             *FileRefView `json:"file,omitzero"`
	Score            float64      `json:"score"`
	VectorScore      float64      `json:"vectorScore,omitzero"`
	CitationRelation string       `json:"citationRelation,omitzero"`
}

// PaperRelatedOut is the output for paper.related.
type PaperRelatedOut struct {
	Data []RelatedPaperView `json:"data"`
	// Warnings carries semanticUnavailable and indexBuilding (M-I-20).
	Warnings []errs.Warning `json:"warnings,omitzero"`
}

// SearchSuggestIn is the input for search.suggest.
type SearchSuggestIn struct {
	Prefix string `json:"prefix" jsonschema:"Query prefix to autocomplete"`
	Limit  int    `json:"limit,omitzero" jsonschema:"Maximum number of suggestions (default 10)"`
}

// SearchSuggestionView represents one query suggestion.
type SearchSuggestionView struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Query string `json:"query"`
}

// SearchSuggestOut is the output for search.suggest.
type SearchSuggestOut struct {
	Items []SearchSuggestionView `json:"items"`
}

// RegisterSearch registers search and structured paper reading operations on r.
func RegisterSearch(r *op.Registry, deps SearchDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "paper.search",
		Description:    "Search papers with two-stage L1+L2 hybrid retrieval, highlighted excerpts, or cross-paper RIT-RAG sub-forest (mode=forest).",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "search_papers",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in PaperSearchIn) (PaperSearchOut, error) {
		return handlePaperSearch(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "paper.related",
		Description:    "Find papers related by paper-level vector similarity and citation links.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "find_related",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in PaperRelatedIn) (PaperRelatedOut, error) {
		return handlePaperRelated(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "search.suggest",
		Description:    "Autocomplete search prefixes across visible tags, collections, and papers.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in SearchSuggestIn) (SearchSuggestOut, error) {
		return handleSearchSuggest(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := registerPaperReadOps(r, deps); err != nil {
		return err
	}
	return registerPaperRenderOp(r, deps)
}

func handlePaperSearch(ctx context.Context, deps SearchDeps, caller op.Caller, in PaperSearchIn) (PaperSearchOut, error) {
	if deps.Searcher == nil {
		return PaperSearchOut{}, errs.New(errs.CodeUnavailable, "search backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = search.SearchModePapers
	}
	if mode != search.SearchModePapers && mode != search.SearchModeForest {
		return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported mode %q (use papers or forest)", in.Mode))
	}
	if mode == search.SearchModeForest && !caller.CanSeeContent() {
		return PaperSearchOut{}, errs.New(errs.CodeInsufficientScope, `mode="forest" requires scope "armari:content"`)
	}

	queryStr := strings.TrimSpace(in.Query)
	hasSearches := len(in.Searches) > 0
	if queryStr == "" && !hasSearches {
		return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, "query or searches is required; to list papers by filter without a query use paper.list (CLI: paper list --filter)")
	}
	if queryStr != "" && hasSearches {
		return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, "query and searches are mutually exclusive")
	}
	if len(in.Searches) > search.MaxSubQueries {
		return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("searches accepts at most %d legs", search.MaxSubQueries))
	}

	limit, err := in.Page.Normalize()
	if err != nil {
		return PaperSearchOut{}, err
	}

	disableSemantic := in.DisableSemantic
	if in.Semantic != nil {
		disableSemantic = !*in.Semantic
	}

	var anyTerms []string
	if queryStr != "" {
		queryStr, anyTerms = applyMatchAny(queryStr, in.MatchAny, in.DisableKeyword)
	}

	var subQueries []search.SubQuery
	if hasSearches {
		subQueries = make([]search.SubQuery, len(in.Searches))
		for i, sq := range in.Searches {
			t := strings.ToLower(strings.TrimSpace(sq.Type))
			q := strings.TrimSpace(sq.Query)
			if q == "" {
				return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("searches[%d].query is required", i))
			}
			if t != search.SubQueryLex && t != search.SubQueryVec {
				return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("searches[%d].type must be lex or vec", i))
			}
			subQueries[i] = search.SubQuery{Type: t, Query: q}
		}
	}

	var scopedIDs []string
	var extraQueries []string
	sfID := strings.TrimSpace(in.SmartFilterID)
	if sfID != "" {
		if deps.DB == nil || deps.DB.Reader() == nil {
			return PaperSearchOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
		}
		chain, err := library.ResolveSmartFilterChainQueriesTx(ctx, deps.DB.Reader(), sfID)
		if err != nil {
			return PaperSearchOut{}, mapDomainError(err)
		}
		extraQueries = chain
	}

	indexGen, err := readSearchIndexGen(ctx, deps.DB)
	if err != nil {
		return PaperSearchOut{}, err
	}

	fp, err := hashOpInput(struct {
		LibraryID          string
		Query              string
		Searches           []search.SubQuery
		Mode               string
		Scope              op.Scope
		SmartFilterID      string
		SmartFilterQueries []string
		DisableSemantic    bool
		DisableKeyword     bool
		ExcludePrivate     bool
		ExposePaths        bool
		CanSeeContent      bool
		PolicyRevision     uint64
		IndexGen           string
	}{
		caller.LibraryID,
		queryStr,
		subQueries,
		mode,
		in.Scope,
		sfID,
		extraQueries,
		disableSemantic,
		in.DisableKeyword,
		!caller.CanSeePrivate(),
		caller.CanExposePaths(),
		caller.CanSeeContent(),
		caller.PolicyRevision,
		indexGen,
	})
	if err != nil {
		return PaperSearchOut{}, err
	}

	offset, err := decodeOffsetCursor(in.Page.Cursor, "paper.search", fp, "relevance")
	if err != nil {
		return PaperSearchOut{}, err
	}
	var scopeFilter string
	if !in.Scope.IsZero() || len(extraQueries) > 0 {
		scopeKind, sErr := in.Scope.Validate(false)
		if sErr != nil {
			return PaperSearchOut{}, sErr
		}
		if scopeKind == op.ScopeEmpty {
			out := PaperSearchOut{Data: []PaperSearchHitView{}}
			if mode == search.SearchModeForest {
				out.Forest = []ForestPaperView{}
			}
			if err := checkEmptyBudget(out, in.Budget.MaxBytes); err != nil {
				return PaperSearchOut{}, err
			}
			return out, nil
		}
		// Fast path 1: explicit {all:true} without extra smart-filter queries needs
		// no ID expansion at all (avoids loading 156k IDs and hitting SQL var limits).
		// Fast path 2: pure metadata scope.filter without extra queries passes
		// directly into Searcher.Filter to avoid a duplicate DB pass + ID expansion.
		pushFilterDirect := false
		if len(extraQueries) == 0 {
			switch scopeKind {
			case op.ScopeAll:
				pushFilterDirect = true
			case op.ScopeFilter:
				ast, pErr := query.Parse(in.Scope.Filter)
				if pErr != nil {
					return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, pErr.Error())
				}
				_, ft, spErr := query.Split(ast)
				if spErr != nil {
					return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, spErr.Error())
				}
				if ft.Empty() {
					scopeFilter = in.Scope.Filter
					pushFilterDirect = true
				}
			}
		}
		if !pushFilterDirect {
			ids, empty, err := resolveVisibleScopePaperIDsWithQueries(ctx, deps.DB, caller, in.Scope, false, false, 0, extraQueries...)
			if err != nil {
				return PaperSearchOut{}, err
			}
			if empty {
				out := PaperSearchOut{Data: []PaperSearchHitView{}}
				if mode == search.SearchModeForest {
					out.Forest = []ForestPaperView{}
				}
				if err := checkEmptyBudget(out, in.Budget.MaxBytes); err != nil {
					return PaperSearchOut{}, err
				}
				return out, nil
			}
			scopedIDs = ids
		}
	}

	res, err := deps.Searcher.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           queryStr,
		Filter:          scopeFilter,
		Searches:        subQueries,
		Mode:            mode,
		PaperIDs:        scopedIDs,
		Limit:           limit + 1,
		Offset:          offset,
		ExcludePrivate:  !caller.CanSeePrivate(),
		DisableSemantic: disableSemantic,
		DisableKeyword:  in.DisableKeyword,
		SkipContent:     !caller.CanSeeContent(),
		AllowOrFallback: in.MatchAny,
	})
	if err != nil {
		if errors.Is(err, search.ErrInvalidFilter) || errors.Is(err, search.ErrInvalidQuery) || errors.Is(err, search.ErrInvalidMode) {
			return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, err.Error())
		}
		return PaperSearchOut{}, errs.Wrap(errs.CodeInternal, "search papers", err)
	}

	baseWarnings := deps.semanticWarnings(ctx, res.SemanticAvailable, res.DegradedReason)

	if mode == search.SearchModeForest {
		return packForestSearchOut(ctx, deps.DB, res, baseWarnings, caller, fp, offset, limit, in.Budget.MaxBytes)
	}

	filtered := res.Hits
	detailsSlice := res.SnippetDetails
	hasMore := len(filtered) > limit
	if hasMore {
		filtered = filtered[:limit]
		if len(detailsSlice) > limit {
			detailsSlice = detailsSlice[:limit]
		}
	}
	if !caller.CanSeePrivate() && deps.DB != nil && deps.DB.Reader() != nil && len(filtered) > 0 {
		ids := make([]string, len(filtered))
		for i, h := range filtered {
			ids[i] = h.PaperID
		}
		visible, err := loadVisiblePaperIDs(ctx, deps.DB, ids, true)
		if err != nil {
			return PaperSearchOut{}, err
		}
		kept := make([]search.PaperHit, 0, len(filtered))
		keptDetails := make([][]search.SnippetDetail, 0, len(filtered))
		for i, h := range filtered {
			if visible[h.PaperID] {
				kept = append(kept, h)
				if i < len(detailsSlice) {
					keptDetails = append(keptDetails, detailsSlice[i])
				} else {
					keptDetails = append(keptDetails, nil)
				}
			}
		}
		filtered = kept
		detailsSlice = keptDetails
	}

	items := make([]PaperSearchHitView, 0, len(filtered))
	for hitIdx, h := range filtered {
		authors := h.Authors
		if authors == nil {
			authors = []string{}
		}
		attSummaries := toAttachmentSummaries(h.Attachments)
		view := PaperSearchHitView{
			PaperID:       h.PaperID,
			CitationKey:   h.CitationKey,
			Title:         h.Title,
			Authors:       authors,
			Year:          h.Year,
			Venue:         h.Venue,
			Retracted:     h.Retracted,
			CitationCount: h.CitationCount,
			File:          sanitizeFileRefView(h.File, caller),
			Attachments:   attSummaries,
			Score:         h.Score,
		}
		if caller.CanSeeContent() && len(h.Snippets) > 0 {
			var hitDetails []search.SnippetDetail
			if hitIdx < len(detailsSlice) {
				hitDetails = detailsSlice[hitIdx]
			}
			snippets := make([]SearchSnippetView, 0, len(h.Snippets))
			for snIdx, sn := range h.Snippets {
				snView := SearchSnippetView{
					Text:       sn.Text,
					Highlights: sn.Highlights,
					Locator:    toLocatorView(sn.Locator),
					OpenURL:    buildOpenURL(caller, sn.Locator),
				}
				if snIdx < len(hitDetails) {
					det := hitDetails[snIdx]
					snView.AttachmentID = det.AttachmentID
					snView.SectionID = det.SectionID
					snView.Kind = det.Kind
					snView.Section = det.Section
					if det.AttachmentID != "" && det.SectionID != "" {
						snView.HitID = det.AttachmentID + ":" + det.SectionID
					} else if det.Kind != "" {
						snView.HitID = fmt.Sprintf("%s:%s:%d", h.PaperID, det.Kind, snIdx)
					}
					if det.File != nil {
						snView.File = sanitizeFileRefView(det.File, caller)
					}
				}
				snippets = append(snippets, snView)
			}
			view.Snippets = snippets
		}
		items = append(items, view)
	}

	total := res.Total

	if anyTerms != nil {
		matched := matchedPaperTerms(ctx, deps.Searcher, anyTerms, items, !caller.CanSeePrivate())
		for i := range items {
			items[i].MatchedTerms = matched[items[i].PaperID]
		}
	}

	var matchAnyTerms []string
	if queryStr != "" {
		matchAnyTerms = offerMatchAny(in.Query, in.MatchAny, in.DisableKeyword, len(items), offset, func(relaxed string) bool {
			probe, err := deps.Searcher.SearchPapers(ctx, search.PaperSearchRequest{
				Query: relaxed, Filter: scopeFilter, PaperIDs: scopedIDs, Limit: 1,
				ExcludePrivate: !caller.CanSeePrivate(), DisableSemantic: true, SkipContent: true,
			})
			return err == nil && len(probe.Hits) > 0
		})
	}

	var packed []PaperSearchHitView
	var truncated bool
	var nextCursor string
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err = op.PackWithinBudget(items, in.Budget.MaxBytes, func(prefix []PaperSearchHitView, trunc bool) (any, error) {
			hm := hasMore || trunc
			var cur string
			if hm {
				var cErr error
				cur, cErr = encodeOffsetCursor("paper.search", fp, "relevance", offset+len(prefix))
				if cErr != nil {
					return nil, cErr
				}
			}
			return PaperSearchOut{
				Data:          prefix,
				NextCursor:    cur,
				Total:         total,
				Warnings:      appendTruncated(slices.Clone(baseWarnings), trunc),
				MatchAnyTerms: matchAnyTerms,
			}, nil
		})
		if err != nil {
			// Minor 10: summary downgrade — strip paper snippets first before failing
			// with BudgetTooSmall when inline tables/excerpts blow a tight budget.
			stripped := stripPaperSnippets(items)
			packed, _, truncated, err = op.PackWithinBudget(stripped, in.Budget.MaxBytes, func(prefix []PaperSearchHitView, trunc bool) (any, error) {
				hm := hasMore || trunc
				var cur string
				if hm {
					var cErr error
					cur, cErr = encodeOffsetCursor("paper.search", fp, "relevance", offset+len(prefix))
					if cErr != nil {
						return nil, cErr
					}
				}
				return PaperSearchOut{
					Data:          prefix,
					NextCursor:    cur,
					Total:         total,
					Warnings:      appendTruncated(slices.Clone(baseWarnings), true),
					MatchAnyTerms: matchAnyTerms,
				}, nil
			})
			if err != nil {
				return PaperSearchOut{}, err
			}
			truncated = true
		}
		if truncated && len(packed) < len(items) {
			hasMore = true
		}
	} else {
		packed = items
	}

	if hasMore {
		nextCursor, err = encodeOffsetCursor("paper.search", fp, "relevance", offset+len(packed))
		if err != nil {
			return PaperSearchOut{}, err
		}
	}

	return PaperSearchOut{
		Data:          packed,
		NextCursor:    nextCursor,
		Total:         total,
		Warnings:      appendTruncated(baseWarnings, truncated),
		MatchAnyTerms: matchAnyTerms,
	}, nil
}

func packForestSearchOut(
	ctx context.Context,
	db *store.DB,
	res *search.PaperSearchResult,
	baseWarnings []errs.Warning,
	caller op.Caller,
	fp string,
	offset, limit, maxBytes int,
) (PaperSearchOut, error) {
	forestRaw := res.Forest
	hasMore := len(forestRaw) > limit
	if hasMore {
		forestRaw = forestRaw[:limit]
	}
	if !caller.CanSeePrivate() && db != nil && db.Reader() != nil && len(forestRaw) > 0 {
		ids := make([]string, len(forestRaw))
		for i, fpItem := range forestRaw {
			ids[i] = fpItem.PaperID
		}
		visible, err := loadVisiblePaperIDs(ctx, db, ids, true)
		if err != nil {
			return PaperSearchOut{}, err
		}
		kept := make([]search.ForestPaper, 0, len(forestRaw))
		for _, fpItem := range forestRaw {
			if visible[fpItem.PaperID] {
				kept = append(kept, fpItem)
			}
		}
		forestRaw = kept
	}

	views := make([]ForestPaperView, 0, len(forestRaw))
	for _, fpItem := range forestRaw {
		authors := fpItem.Authors
		if authors == nil {
			authors = []string{}
		}
		nodes := make([]ForestNodeView, 0, len(fpItem.Nodes))
		for _, nd := range fpItem.Nodes {
			nv := ForestNodeView{
				ID:         nd.ID,
				Title:      nd.Title,
				Level:      nd.Level,
				Parent:     nd.Parent,
				Kind:       nd.Kind,
				Pages:      [2]int{nd.Pages[0] + 1, nd.Pages[1] + 1},
				PageLabels: nd.PageLabels,
				Tokens:     nd.Tokens,
				Hash:       nd.Hash,
				Score:      nd.Score,
				DirectHit:  nd.DirectHit,
			}
			if nd.Snippet != nil {
				nv.Snippet = &SearchSnippetView{
					AttachmentID: fpItem.AttachmentID,
					SectionID:    nd.ID,
					Section:      nd.Title,
					Text:         nd.Snippet.Text,
					Highlights:   nd.Snippet.Highlights,
					Locator:      toLocatorView(nd.Snippet.Locator),
					OpenURL:      buildOpenURL(caller, nd.Snippet.Locator),
				}
			}
			nodes = append(nodes, nv)
		}
		views = append(views, ForestPaperView{
			PaperID:       fpItem.PaperID,
			CitationKey:   fpItem.CitationKey,
			Title:         fpItem.Title,
			Authors:       authors,
			Year:          fpItem.Year,
			Venue:         fpItem.Venue,
			Retracted:     fpItem.Retracted,
			CitationCount: fpItem.CitationCount,
			AttachmentID:  fpItem.AttachmentID,
			Attachments:   toAttachmentSummaries(fpItem.Attachments),
			Score:         fpItem.Score,
			Nodes:         nodes,
		})
	}

	packed := views
	truncated := false
	if maxBytes > 0 {
		var err error
		packed, _, truncated, err = op.PackWithinBudget(views, maxBytes, func(prefix []ForestPaperView, trunc bool) (any, error) {
			hm := hasMore || trunc
			var cur string
			if hm {
				var cErr error
				cur, cErr = encodeOffsetCursor("paper.search", fp, "relevance", offset+len(prefix))
				if cErr != nil {
					return nil, cErr
				}
			}
			return PaperSearchOut{
				Data:       []PaperSearchHitView{},
				Forest:     prefix,
				NextCursor: cur,
				Total:      res.Total,
				Warnings:   appendTruncated(slices.Clone(baseWarnings), trunc),
			}, nil
		})
		if err != nil {
			// Summary downgrade: strip node snippets first before failing or dropping papers (Spec §5.3).
			stripped := stripForestSnippets(views)
			packed, _, truncated, err = op.PackWithinBudget(stripped, maxBytes, func(prefix []ForestPaperView, trunc bool) (any, error) {
				hm := hasMore || trunc
				var cur string
				if hm {
					var cErr error
					cur, cErr = encodeOffsetCursor("paper.search", fp, "relevance", offset+len(prefix))
					if cErr != nil {
						return nil, cErr
					}
				}
				return PaperSearchOut{
					Data:       []PaperSearchHitView{},
					Forest:     prefix,
					NextCursor: cur,
					Total:      res.Total,
					Warnings:   appendTruncated(slices.Clone(baseWarnings), true),
				}, nil
			})
			if err != nil {
				return PaperSearchOut{}, err
			}
			truncated = true
		}
		if truncated && len(packed) < len(views) {
			hasMore = true
		}
	}

	var nextCursor string
	if hasMore {
		var err error
		nextCursor, err = encodeOffsetCursor("paper.search", fp, "relevance", offset+len(packed))
		if err != nil {
			return PaperSearchOut{}, err
		}
	}

	return PaperSearchOut{
		Data:       []PaperSearchHitView{},
		Forest:     packed,
		NextCursor: nextCursor,
		Total:      res.Total,
		Warnings:   appendTruncated(baseWarnings, truncated),
	}, nil
}

func stripPaperSnippets(in []PaperSearchHitView) []PaperSearchHitView {
	out := make([]PaperSearchHitView, len(in))
	for i, p := range in {
		cp := p
		cp.Snippets = nil
		out[i] = cp
	}
	return out
}

func stripForestSnippets(in []ForestPaperView) []ForestPaperView {
	out := make([]ForestPaperView, len(in))
	for i, p := range in {
		cp := p
		nodes := make([]ForestNodeView, len(p.Nodes))
		for j, n := range p.Nodes {
			n.Snippet = nil
			nodes[j] = n
		}
		cp.Nodes = nodes
		out[i] = cp
	}
	return out
}

func toAttachmentSummaries(in []search.AttachmentSummary) []AttachmentSummaryView {
	if len(in) == 0 {
		return nil
	}
	out := make([]AttachmentSummaryView, len(in))
	for i, a := range in {
		out[i] = AttachmentSummaryView{ID: a.ID, Role: a.Role}
	}
	return out
}

// applyMatchAny rewrites a plain multi-word query to its OR form when the caller asked for it and
// returns the words; any other query is returned unchanged with nil terms.
func applyMatchAny(queryStr string, matchAny, disableKeyword bool) (string, []string) {
	if !matchAny || disableKeyword {
		return queryStr, nil
	}
	if relaxed, terms, ok := search.MatchAnyQuery(queryStr); ok {
		return relaxed, terms
	}
	return queryStr, nil
}

// offerMatchAny returns the words a match-any rerun would use when a plain multi-word keyword
// query found nothing on its first page, so the UI can offer that rerun.
func offerMatchAny(rawQuery string, alreadyAny, disableKeyword bool, hits, offset int, hasHits func(relaxed string) bool) []string {
	if alreadyAny || disableKeyword || hits > 0 || offset > 0 {
		return nil
	}
	if relaxed, terms, ok := search.MatchAnyQuery(strings.TrimSpace(rawQuery)); ok && hasHits(relaxed) {
		return terms
	}
	return nil
}

// matchedPaperTerms asks the keyword index, once per term and scoped to the shown hits, which
// terms each paper matched.
func matchedPaperTerms(ctx context.Context, b SearchBackend, terms []string, hits []PaperSearchHitView, excludePrivate bool) map[string][]string {
	out := make(map[string][]string, len(hits))
	if len(hits) == 0 {
		return out
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.PaperID
	}
	for _, t := range terms {
		res, err := b.SearchPapers(ctx, search.PaperSearchRequest{
			Query:           t,
			PaperIDs:        ids,
			Limit:           len(ids),
			ExcludePrivate:  excludePrivate,
			DisableSemantic: true,
			SkipContent:     true,
		})
		if err != nil {
			continue
		}
		for _, h := range res.Hits {
			out[h.PaperID] = append(out[h.PaperID], t)
		}
	}
	return out
}

func handlePaperRelated(ctx context.Context, deps SearchDeps, caller op.Caller, in PaperRelatedIn) (PaperRelatedOut, error) {
	if deps.Searcher == nil {
		return PaperRelatedOut{}, errs.New(errs.CodeUnavailable, "search backend is not configured")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return PaperRelatedOut{}, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	res, err := deps.Searcher.FindRelated(ctx, search.RelatedRequest{
		PaperID:        paperID,
		Limit:          limit,
		ExcludePrivate: !caller.CanSeePrivate(),
	})
	if err != nil {
		return PaperRelatedOut{}, errs.Wrap(errs.CodeInternal, "find related papers", err)
	}
	items := make([]RelatedPaperView, 0, len(res.Hits))
	for _, h := range res.Hits {
		authors := h.Authors
		if authors == nil {
			authors = []string{}
		}
		items = append(items, RelatedPaperView{
			PaperID:          h.PaperID,
			CitationKey:      h.CitationKey,
			Title:            h.Title,
			Authors:          authors,
			Year:             h.Year,
			Venue:            h.Venue,
			File:             sanitizeFileRefView(h.File, caller),
			Score:            h.Score,
			VectorScore:      h.VectorScore,
			CitationRelation: h.CitationRelation,
		})
	}
	return PaperRelatedOut{
		Data:     items,
		Warnings: deps.searchWarnings(ctx, res.SemanticAvailable, res.DegradedReason, false),
	}, nil
}

func handleSearchSuggest(ctx context.Context, deps SearchDeps, caller op.Caller, in SearchSuggestIn) (SearchSuggestOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return SearchSuggestOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}
	p := strings.TrimSpace(in.Prefix)
	like := "%" + strings.ToLower(p) + "%"

	items, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) ([]SearchSuggestionView, error) {
		out := make([]SearchSuggestionView, 0, limit)
		tagSQL := `SELECT DISTINCT t.name FROM tags t`
		if !caller.CanSeePrivate() {
			tagSQL += ` JOIN paper_tags pt ON pt.tag_id = t.id JOIN papers p ON p.id = pt.paper_id WHERE p.deleted_at IS NULL AND p.private = 0 AND LOWER(t.name) LIKE ?`
		} else {
			tagSQL += ` WHERE LOWER(t.name) LIKE ?`
		}
		tagSQL += ` ORDER BY t.name ASC LIMIT ?`

		rows, err := tx.QueryContext(ctx, tagSQL, like, limit)
		if err != nil {
			return nil, fmt.Errorf("suggest tags: %w", err)
		}
		for rows.Next() && len(out) < limit {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan tag suggestion: %w", err)
			}
			out = append(out, SearchSuggestionView{
				Kind:  "tag",
				Label: name,
				Query: formatSuggestFieldQuery("tag", name),
			})
		}
		rows.Close()

		if len(out) < limit {
			colSQL := `SELECT DISTINCT c.name FROM collections c`
			if !caller.CanSeePrivate() {
				colSQL += ` JOIN collection_papers cp ON cp.collection_id = c.id JOIN papers p ON p.id = cp.paper_id WHERE p.deleted_at IS NULL AND p.private = 0 AND LOWER(c.name) LIKE ?`
			} else {
				colSQL += ` WHERE LOWER(c.name) LIKE ?`
			}
			colSQL += ` ORDER BY c.name ASC LIMIT ?`
			rows, err := tx.QueryContext(ctx, colSQL, like, limit-len(out))
			if err != nil {
				return nil, fmt.Errorf("suggest collections: %w", err)
			}
			for rows.Next() && len(out) < limit {
				var name string
				if err := rows.Scan(&name); err != nil {
					rows.Close()
					return nil, fmt.Errorf("scan collection suggestion: %w", err)
				}
				out = append(out, SearchSuggestionView{
					Kind:  "collection",
					Label: name,
					Query: formatSuggestFieldQuery("collection", name),
				})
			}
			rows.Close()
		}

		if len(out) < limit && p != "" {
			paperSQL := `SELECT title, COALESCE(citation_key, '') FROM papers WHERE deleted_at IS NULL`
			if !caller.CanSeePrivate() {
				paperSQL += ` AND private = 0`
			}
			paperSQL += ` AND (LOWER(title) LIKE ? OR LOWER(COALESCE(citation_key, '')) LIKE ?) ORDER BY added_at DESC LIMIT ?`
			rows, err := tx.QueryContext(ctx, paperSQL, like, like, limit-len(out))
			if err != nil {
				return nil, fmt.Errorf("suggest papers: %w", err)
			}
			for rows.Next() && len(out) < limit {
				var title, citeKey string
				if err := rows.Scan(&title, &citeKey); err != nil {
					rows.Close()
					return nil, fmt.Errorf("scan paper suggestion: %w", err)
				}
				q := title
				if citeKey != "" && strings.Contains(strings.ToLower(citeKey), strings.ToLower(p)) {
					q = citeKey
				}
				out = append(out, SearchSuggestionView{
					Kind:  "paper",
					Label: title,
					Query: q,
				})
			}
			rows.Close()
		}
		return out, nil
	})
	if err != nil {
		return SearchSuggestOut{}, err
	}
	return SearchSuggestOut{Items: items}, nil
}

func formatSuggestFieldQuery(field, value string) string {
	needsQuote := value == "" || strings.HasPrefix(value, ">") || strings.HasPrefix(value, "<") || strings.HasPrefix(value, "=")
	if !needsQuote {
		for _, r := range value {
			if r <= ' ' || r == '"' || r == '\\' || r == '(' || r == ')' || r == ':' {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return field + ":" + value
	}
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return field + `:"` + escaped + `"`
}

// loadVisiblePaperIDs returns which of paperIDs are active (and public when
// excludePrivate is set). Errors must fail the request: callers use the result to
// keep private papers away from remote callers.
func loadVisiblePaperIDs(ctx context.Context, db *store.DB, paperIDs []string, excludePrivate bool) (map[string]bool, error) {
	inClause, args := library.IDInClause("id", paperIDs)
	privClause := ""
	if excludePrivate {
		privClause = " AND private = 0"
	}
	rows, err := db.Reader().QueryContext(ctx, `SELECT id FROM papers WHERE `+inClause+` AND deleted_at IS NULL`+privClause, args...)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "check search result visibility", err)
	}
	defer rows.Close()
	visible := make(map[string]bool, len(paperIDs))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "check search result visibility", err)
		}
		visible[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "check search result visibility", err)
	}
	return visible, nil
}

func readSearchIndexGen(ctx context.Context, db *store.DB) (string, error) {
	if db == nil || db.Reader() == nil {
		return "", nil
	}
	gens := map[string]string{
		"paper_fts_gen":      "0",
		"paper_body_fts_gen": "0",
		"embeddings_gen":     "0",
	}
	rows, err := db.Reader().QueryContext(ctx,
		`SELECT key, value FROM meta WHERE key IN ('paper_fts_gen', 'paper_body_fts_gen', 'embeddings_gen')`,
	)
	if err != nil {
		return "", errs.Wrap(errs.CodeInternal, "read search index generations", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return "", errs.Wrap(errs.CodeInternal, "scan search index generation", err)
		}
		gens[k] = v
	}
	if err := rows.Err(); err != nil {
		return "", errs.Wrap(errs.CodeInternal, "iterate search index generations", err)
	}

	var activeModel string
	err = db.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1 LIMIT 1`).Scan(&activeModel)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", errs.Wrap(errs.CodeInternal, "read active embedding model", err)
	}
	semFlag := "0"
	if pipeline.IsSemanticEnabled(ctx, db.Reader()) {
		semFlag = "1"
	}
	return gens["paper_fts_gen"] + ":" + gens["paper_body_fts_gen"] + ":" + gens["embeddings_gen"] + ":" + activeModel + ":sem" + semFlag, nil
}

func checkEmptyBudget(out any, maxBytes int) error {
	if maxBytes <= 0 {
		return nil
	}
	_, _, _, err := op.PackWithinBudget([]struct{}{}, maxBytes, func(_ []struct{}, _ bool) (any, error) {
		return out, nil
	})
	return err
}

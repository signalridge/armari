package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// SearchBackend is the narrow interface required by search operations.
type SearchBackend interface {
	SearchPapers(ctx context.Context, req search.PaperSearchRequest) (*search.PaperSearchResult, error)
	SearchPassages(ctx context.Context, req search.PassageSearchRequest) (*search.PassageSearchResult, error)
	FindRelated(ctx context.Context, req search.RelatedRequest) (*search.RelatedResult, error)
}

// SearchDeps holds dependencies for search and fulltext operations.
type SearchDeps struct {
	Searcher     SearchBackend
	DB           *store.DB
	LibraryDir   string
	LibraryDirFn func(context.Context) string
	// IndexBuilding reports whether a re-embedding run for a new embedding model is in progress and how
	// far it is (percent). Nil means never building.
	IndexBuilding func(ctx context.Context) (building bool, percent int)
}

// searchWarnings turns the searcher's semantic status into the shared warnings (M-I-20): indexBuilding
// while a new embedding model is still being indexed, semanticUnavailable for any other keyword-only
// fallback or a skipped rerank stage (the detail carries the reason), and truncatedByBudget when the page was cut short.
func (d SearchDeps) searchWarnings(ctx context.Context, semanticAvailable bool, reason string, truncated bool) []errs.Warning {
	return appendTruncated(d.semanticWarnings(ctx, semanticAvailable, reason), truncated)
}

// semanticWarnings is searchWarnings without the truncation flag. Callers that pack a result under a
// budget compute it once and add the flag per attempt, so the index-progress query runs once per search.
func (d SearchDeps) semanticWarnings(ctx context.Context, semanticAvailable bool, reason string) []errs.Warning {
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

// SearchSnippetView is a highlighted search snippet returned when the caller has armari:content.
type SearchSnippetView struct {
	HitID      string       `json:"hitId,omitzero"`
	ChunkID    int64        `json:"chunkId,omitzero"`
	Kind       string       `json:"kind,omitzero"`
	Section    string       `json:"section,omitzero"`
	Text       string       `json:"text"`
	Highlights [][2]int     `json:"highlights,omitzero"`
	File       *FileRefView `json:"file,omitzero"`
	Locator    *LocatorView `json:"locator,omitzero"`
	OpenURL    string       `json:"openUrl,omitzero"`
}

// PaperSearchHitView is a paper-level search hit.
type PaperSearchHitView struct {
	PaperID     string              `json:"paperId"`
	CitationKey string              `json:"citationKey,omitzero"`
	Title       string              `json:"title"`
	Authors     []string            `json:"authors"`
	Year        *int                `json:"year,omitzero"`
	Venue       string              `json:"venue,omitzero"`
	File        *FileRefView        `json:"file,omitzero"`
	Snippets    []SearchSnippetView `json:"snippets,omitzero"`
	Score       float64             `json:"score"`
	// MatchedTerms lists the query words this hit matched; set only for a match-any search.
	MatchedTerms []string `json:"matchedTerms,omitzero"`
}

// PaperSearchIn is the input for paper.search.
type PaperSearchIn struct {
	Query           string    `json:"query" jsonschema:"Search query string"`
	Scope           op.Scope  `json:"scope,omitzero" jsonschema:"Optional paper scope filter"`
	SmartFilterID   string    `json:"smartFilterId,omitzero" jsonschema:"Optional saved smart filter ID whose ancestor hierarchy queries are intersected"`
	DisableSemantic bool      `json:"disableSemantic,omitzero" jsonschema:"Disable vector semantic retrieval"`
	DisableKeyword  bool      `json:"disableKeyword,omitzero" jsonschema:"Disable FTS5 keyword retrieval"`
	MatchAny        bool      `json:"matchAny,omitzero" jsonschema:"Match any word of a plain multi-word query instead of all; other queries are unchanged"`
	Page            op.Page   `json:"page,omitzero" jsonschema:"Pagination controls"`
	Budget          op.Budget `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// PaperSearchOut is the output for paper.search.
type PaperSearchOut struct {
	Data       []PaperSearchHitView `json:"data"`
	NextCursor string               `json:"nextCursor,omitzero"`
	Total      int                  `json:"total"`
	// Warnings carries semanticUnavailable, indexBuilding and truncatedByBudget (M-I-20).
	Warnings []errs.Warning `json:"warnings,omitzero"`
	// MatchAnyTerms is set when a plain multi-word query found nothing: the words a match-any rerun would use.
	MatchAnyTerms []string `json:"matchAnyTerms,omitzero"`
}

// PassageSearchIn is the input for passage.search.
type PassageSearchIn struct {
	Query           string    `json:"query" jsonschema:"Natural language or keyword query"`
	Scope           op.Scope  `json:"scope,omitzero" jsonschema:"Optional paper scope"`
	SmartFilterID   string    `json:"smartFilterId,omitzero" jsonschema:"Optional saved smart filter ID whose ancestor hierarchy queries are intersected"`
	MaxTokens       int       `json:"maxTokens,omitzero" jsonschema:"Optional token budget for combined passages"`
	DisableSemantic bool      `json:"disableSemantic,omitzero" jsonschema:"Disable vector semantic retrieval"`
	DisableKeyword  bool      `json:"disableKeyword,omitzero" jsonschema:"Disable FTS5 keyword retrieval"`
	MatchAny        bool      `json:"matchAny,omitzero" jsonschema:"Match any word of a plain multi-word query instead of all; other queries are unchanged"`
	Page            op.Page   `json:"page,omitzero" jsonschema:"Pagination controls"`
	Budget          op.Budget `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// PassageHitView is a passage-level search hit (spec.md §9.2, M-I-22).
type PassageHitView struct {
	HitID       string       `json:"hitId"`
	ChunkID     int64        `json:"chunkId"`
	Kind        string       `json:"kind,omitzero"`
	PaperID     string       `json:"paperId"`
	CitationKey string       `json:"citationKey,omitzero"`
	Title       string       `json:"title"`
	Section     string       `json:"section,omitzero"`
	Text        string       `json:"text"`
	Highlights  [][2]int     `json:"highlights,omitzero"`
	File        *FileRefView `json:"file,omitzero"`
	Locator     *LocatorView `json:"locator,omitzero"`
	OpenURL     string       `json:"openUrl,omitzero"`
	Score       float64      `json:"score"`
	// MatchedTerms lists the query words this passage contains; set only for a match-any search.
	MatchedTerms []string `json:"matchedTerms,omitzero"`
}

// PassageSearchOut is the output for passage.search.
type PassageSearchOut struct {
	Data            []PassageHitView `json:"data"`
	NextCursor      string           `json:"nextCursor,omitzero"`
	TotalCandidates int              `json:"totalCandidates"`
	TotalTokens     int              `json:"totalTokens"`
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

// FulltextGetIn is the input for fulltext.get.
type FulltextGetIn struct {
	Paper        op.Selector `json:"paper" jsonschema:"Paper selector"`
	AttachmentID string      `json:"attachmentId,omitzero" jsonschema:"Optional attachment ID; defaults to primary PDF"`
	Section      string      `json:"section,omitzero" jsonschema:"Section heading to read"`
	Pages        string      `json:"pages,omitzero" jsonschema:"1-based page number or range (e.g. '3' or '1-5')"`
	Page         op.Page     `json:"page,omitzero" jsonschema:"Pagination controls"`
	Budget       op.Budget   `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// FulltextSectionView represents one entry in the paper section TOC.
type FulltextSectionView struct {
	Section   string `json:"section"`
	PageStart int    `json:"pageStart"`
	PageEnd   int    `json:"pageEnd"`
}

// FulltextBlockView is one parsed fulltext chunk with locator.
type FulltextBlockView struct {
	Section   string       `json:"section,omitzero"`
	PageStart int          `json:"pageStart"`
	PageEnd   int          `json:"pageEnd"`
	Text      string       `json:"text"`
	Locator   *LocatorView `json:"locator,omitzero"`
	OpenURL   string       `json:"openUrl,omitzero"`
}

// FulltextGetOut is the output for fulltext.get.
type FulltextGetOut struct {
	PaperID     string                `json:"paperId"`
	Title       string                `json:"title"`
	File        *FileRefView          `json:"file,omitzero"`
	Sections    []FulltextSectionView `json:"sections"`
	Blocks      []FulltextBlockView   `json:"blocks,omitzero"`
	TotalBlocks int                   `json:"totalBlocks"`
	NextCursor  string                `json:"nextCursor,omitzero"`
	HasMore     bool                  `json:"hasMore,omitzero"`
	Truncated   bool                  `json:"truncated,omitzero"`
	// Warnings carries truncatedByBudget when the budget cut the sections or blocks (spec 11.3).
	Warnings []errs.Warning `json:"warnings,omitzero"`
}

// RegisterSearch registers search and fulltext operations on r.
func RegisterSearch(r *op.Registry, deps SearchDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "paper.search",
		Description:    "Search papers using hybrid full-text and semantic retrieval.",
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
		Name:           "passage.search",
		Description:    "Search full-text passages across papers with PDF locators.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "search_passages",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in PassageSearchIn) (PassageSearchOut, error) {
		return handlePassageSearch(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "paper.related",
		Description:    "Find papers related by vector similarity and citation links.",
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

	return op.Register(r, op.Spec{
		Name:           "fulltext.get",
		Description:    "Read paper section table of contents or full-text blocks by section or page range.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_fulltext",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in FulltextGetIn) (FulltextGetOut, error) {
		return handleFulltextGet(ctx, deps, caller, in)
	})
}

func handlePaperSearch(ctx context.Context, deps SearchDeps, caller op.Caller, in PaperSearchIn) (PaperSearchOut, error) {
	if deps.Searcher == nil {
		return PaperSearchOut{}, errs.New(errs.CodeUnavailable, "search backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	queryStr := strings.TrimSpace(in.Query)
	if queryStr == "" {
		return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, "query is required; to list papers by filter without a query use paper.list (CLI: paper list --filter)")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return PaperSearchOut{}, err
	}
	queryStr, anyTerms := applyMatchAny(queryStr, in.MatchAny, in.DisableKeyword)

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
		in.Scope,
		sfID,
		extraQueries,
		in.DisableSemantic,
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
	if !in.Scope.IsZero() || len(extraQueries) > 0 {
		ids, empty, err := resolveVisibleScopePaperIDsWithQueries(ctx, deps.DB, caller, in.Scope, false, false, 0, extraQueries...)
		if err != nil {
			return PaperSearchOut{}, err
		}
		if empty {
			out := PaperSearchOut{Data: []PaperSearchHitView{}}
			if err := checkEmptyBudget(out, in.Budget.MaxBytes); err != nil {
				return PaperSearchOut{}, err
			}
			return out, nil
		}
		scopedIDs = ids
	}

	res, err := deps.Searcher.SearchPapers(ctx, search.PaperSearchRequest{
		Query:           queryStr,
		PaperIDs:        scopedIDs,
		Limit:           limit + 1,
		Offset:          offset,
		ExcludePrivate:  !caller.CanSeePrivate(),
		DisableSemantic: in.DisableSemantic,
		DisableKeyword:  in.DisableKeyword,
	})
	if err != nil {
		if errors.Is(err, search.ErrInvalidFilter) {
			return PaperSearchOut{}, errs.New(errs.CodeInvalidArgument, err.Error())
		}
		return PaperSearchOut{}, errs.Wrap(errs.CodeInternal, "search papers", err)
	}

	filtered := res.Hits
	hasMore := len(filtered) > limit
	if hasMore {
		filtered = filtered[:limit]
	}
	if !caller.CanSeePrivate() && deps.DB != nil && deps.DB.Reader() != nil && len(filtered) > 0 {
		ids := make([]string, len(filtered))
		for i, h := range filtered {
			ids[i] = h.PaperID
		}
		if visible, ok := loadVisiblePaperIDs(ctx, deps.DB, ids, true); ok {
			kept := filtered[:0]
			for _, h := range filtered {
				if visible[h.PaperID] {
					kept = append(kept, h)
				}
			}
			filtered = kept
		}
	}

	items := make([]PaperSearchHitView, 0, len(filtered))
	for hitIdx, h := range filtered {
		authors := h.Authors
		if authors == nil {
			authors = []string{}
		}
		view := PaperSearchHitView{
			PaperID:     h.PaperID,
			CitationKey: h.CitationKey,
			Title:       h.Title,
			Authors:     authors,
			Year:        h.Year,
			Venue:       h.Venue,
			File:        sanitizeFileRefView(h.File, caller),
			Score:       h.Score,
		}
		if caller.CanSeeContent() && len(h.Snippets) > 0 {
			var hitDetails []search.SnippetDetail
			if hitIdx < len(res.SnippetDetails) {
				hitDetails = res.SnippetDetails[hitIdx]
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
					if det.ChunkID > 0 {
						snView.ChunkID = det.ChunkID
						snView.HitID = fmt.Sprintf("chunk:%d", det.ChunkID)
					}
					snView.Kind = det.Kind
					snView.Section = det.Section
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

	baseWarnings := deps.semanticWarnings(ctx, res.SemanticAvailable, res.DegradedReason)
	// Computed before packing so the suggestion counts toward budget.maxBytes.
	matchAnyTerms := offerMatchAny(in.Query, in.MatchAny, in.DisableKeyword, len(items), offset, func(relaxed string) bool {
		probe, err := deps.Searcher.SearchPapers(ctx, search.PaperSearchRequest{
			Query: relaxed, PaperIDs: scopedIDs, Limit: 1,
			ExcludePrivate: !caller.CanSeePrivate(), DisableSemantic: true,
		})
		return err == nil && len(probe.Hits) > 0
	})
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
				Data:       prefix,
				NextCursor: cur,
				Total:      total,
				Warnings:   appendTruncated(slices.Clone(baseWarnings), trunc),

				MatchAnyTerms: matchAnyTerms,
			}, nil
		})
		if err != nil {
			return PaperSearchOut{}, err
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

func handlePassageSearch(ctx context.Context, deps SearchDeps, caller op.Caller, in PassageSearchIn) (PassageSearchOut, error) {
	if deps.Searcher == nil {
		return PassageSearchOut{}, errs.New(errs.CodeUnavailable, "search backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return PassageSearchOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	queryStr := strings.TrimSpace(in.Query)
	if queryStr == "" {
		return PassageSearchOut{}, errs.New(errs.CodeInvalidArgument, "query is required")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return PassageSearchOut{}, err
	}
	queryStr, anyTerms := applyMatchAny(queryStr, in.MatchAny, in.DisableKeyword)

	var paperIDs []string
	var filterStr string
	var extraQueries []string
	sfID := strings.TrimSpace(in.SmartFilterID)
	if sfID != "" {
		if deps.DB == nil || deps.DB.Reader() == nil {
			return PassageSearchOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
		}
		chain, err := library.ResolveSmartFilterChainQueriesTx(ctx, deps.DB.Reader(), sfID)
		if err != nil {
			return PassageSearchOut{}, mapDomainError(err)
		}
		extraQueries = chain
	}

	indexGen, err := readSearchIndexGen(ctx, deps.DB)
	if err != nil {
		return PassageSearchOut{}, err
	}

	fp, err := hashOpInput(struct {
		LibraryID          string
		Query              string
		Scope              op.Scope
		SmartFilterID      string
		SmartFilterQueries []string
		MaxTokens          int
		DisableSemantic    bool
		DisableKeyword     bool
		ExcludePrivate     bool
		ExposePaths        bool
		PolicyRevision     uint64
		IndexGen           string
	}{
		caller.LibraryID,
		queryStr,
		in.Scope,
		sfID,
		extraQueries,
		in.MaxTokens,
		in.DisableSemantic,
		in.DisableKeyword,
		!caller.CanSeePrivate(),
		caller.CanExposePaths(),
		caller.PolicyRevision,
		indexGen,
	})
	if err != nil {
		return PassageSearchOut{}, err
	}

	offset, err := decodeOffsetCursor(in.Page.Cursor, "passage.search", fp, "relevance")
	if err != nil {
		return PassageSearchOut{}, err
	}
	if len(extraQueries) > 0 {
		ids, empty, err := resolveVisibleScopePaperIDsWithQueries(ctx, deps.DB, caller, in.Scope, false, false, 0, extraQueries...)
		if err != nil {
			return PassageSearchOut{}, err
		}
		if empty {
			out := PassageSearchOut{Data: []PassageHitView{}}
			if err := checkEmptyBudget(out, in.Budget.MaxBytes); err != nil {
				return PassageSearchOut{}, err
			}
			return out, nil
		}
		paperIDs = ids
	} else if !in.Scope.IsZero() {
		kind, err := in.Scope.Validate(false)
		if err != nil {
			return PassageSearchOut{}, err
		}
		switch kind {
		case op.ScopeEmpty:
			out := PassageSearchOut{Data: []PassageHitView{}}
			if err := checkEmptyBudget(out, in.Budget.MaxBytes); err != nil {
				return PassageSearchOut{}, err
			}
			return out, nil
		case op.ScopeAll:
		case op.ScopeFilter:
			filterStr = in.Scope.Filter
		default:
			ids, empty, err := resolveVisibleScopePaperIDs(ctx, deps.DB, caller, in.Scope, false, false, 0)
			if err != nil {
				return PassageSearchOut{}, err
			}
			if empty {
				out := PassageSearchOut{Data: []PassageHitView{}}
				if err := checkEmptyBudget(out, in.Budget.MaxBytes); err != nil {
					return PassageSearchOut{}, err
				}
				return out, nil
			}
			paperIDs = ids
		}
	}

	res, err := deps.Searcher.SearchPassages(ctx, search.PassageSearchRequest{
		Query:           queryStr,
		PaperIDs:        paperIDs,
		Filter:          filterStr,
		MaxTokens:       in.MaxTokens,
		Limit:           limit + 1,
		Offset:          offset,
		ExcludePrivate:  !caller.CanSeePrivate(),
		DisableSemantic: in.DisableSemantic,
		DisableKeyword:  in.DisableKeyword,
	})
	if err != nil {
		if errors.Is(err, search.ErrInvalidFilter) {
			return PassageSearchOut{}, errs.New(errs.CodeInvalidArgument, err.Error())
		}
		return PassageSearchOut{}, errs.Wrap(errs.CodeInternal, "search passages", err)
	}

	hits := res.Hits
	hasMore := len(hits) > limit || res.Truncated
	if len(hits) > limit {
		hits = hits[:limit]
	}

	citeKeys, visible, hasVis := loadVisiblePaperCitationKeys(ctx, deps.DB, hits, !caller.CanSeePrivate())
	items := make([]PassageHitView, 0, len(hits))
	for _, h := range hits {
		if hasVis && !visible[h.PaperID] {
			continue
		}
		items = append(items, PassageHitView{
			MatchedTerms: termsIn(anyTerms, h.Text),
			HitID:        fmt.Sprintf("chunk:%d", h.ChunkID),
			ChunkID:      h.ChunkID,
			Kind:         h.Kind,
			PaperID:      h.PaperID,
			CitationKey:  citeKeys[h.PaperID],
			Title:        h.Title,
			Section:      h.Section,
			Text:         h.Text,
			Highlights:   h.Highlights,
			File:         sanitizeFileRefView(h.File, caller),
			Locator:      toLocatorView(h.Locator),
			OpenURL:      buildOpenURL(caller, h.Locator),
			Score:        h.Score,
		})
	}

	baseWarnings := deps.semanticWarnings(ctx, res.SemanticAvailable, res.DegradedReason)
	// Computed before packing so the suggestion counts toward budget.maxBytes.
	matchAnyTerms := offerMatchAny(in.Query, in.MatchAny, in.DisableKeyword, len(items), offset, func(relaxed string) bool {
		probe, err := deps.Searcher.SearchPassages(ctx, search.PassageSearchRequest{
			Query: relaxed, PaperIDs: paperIDs, Filter: filterStr, MaxTokens: in.MaxTokens, Limit: 1,
			ExcludePrivate: !caller.CanSeePrivate(), DisableSemantic: true,
		})
		return err == nil && len(probe.Hits) > 0
	})
	var packed []PassageHitView
	truncated := res.Truncated
	if in.Budget.MaxBytes > 0 {
		var budgetTrunc bool
		packed, _, budgetTrunc, err = op.PackWithinBudget(items, in.Budget.MaxBytes, func(prefix []PassageHitView, trunc bool) (any, error) {
			hm := hasMore || trunc
			var cur string
			if hm {
				var cErr error
				cur, cErr = encodeOffsetCursor("passage.search", fp, "relevance", offset+len(prefix))
				if cErr != nil {
					return nil, cErr
				}
			}
			return PassageSearchOut{
				Data:            prefix,
				NextCursor:      cur,
				TotalCandidates: res.TotalCandidates,
				TotalTokens:     res.TotalTokens,
				Warnings:        appendTruncated(slices.Clone(baseWarnings), res.Truncated || trunc),
				MatchAnyTerms:   matchAnyTerms,
			}, nil
		})
		if err != nil {
			return PassageSearchOut{}, err
		}
		truncated = truncated || budgetTrunc
		if budgetTrunc && len(packed) < len(items) {
			hasMore = true
		}
	} else {
		packed = items
	}

	var nextCursor string
	if hasMore {
		nextCursor, err = encodeOffsetCursor("passage.search", fp, "relevance", offset+len(packed))
		if err != nil {
			return PassageSearchOut{}, err
		}
	}

	return PassageSearchOut{
		Data:            packed,
		NextCursor:      nextCursor,
		TotalCandidates: res.TotalCandidates,
		TotalTokens:     res.TotalTokens,
		Warnings:        appendTruncated(baseWarnings, truncated),
		MatchAnyTerms:   matchAnyTerms,
	}, nil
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
// query found nothing on its first page, so the UI can offer that rerun. The offer is made only
// when the OR rewrite would itself find something (hasHits probes it).
func offerMatchAny(rawQuery string, alreadyAny, disableKeyword bool, hits, offset int, hasHits func(relaxed string) bool) []string {
	if alreadyAny || disableKeyword || hits > 0 || offset > 0 {
		return nil
	}
	if relaxed, terms, ok := search.MatchAnyQuery(strings.TrimSpace(rawQuery)); ok && hasHits(relaxed) {
		return terms
	}
	return nil
}

// termsIn returns the terms that occur in text, ignoring case, in query order.
func termsIn(terms []string, text string) []string {
	var out []string
	lower := strings.ToLower(text)
	for _, t := range terms {
		if strings.Contains(lower, strings.ToLower(t)) {
			out = append(out, t)
		}
	}
	return out
}

// matchedPaperTerms asks the keyword index, once per term and scoped to the shown hits, which
// terms each paper matched (title, authors, abstract and full text all count).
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
				Query: "tag:" + name,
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
					Query: "collection:" + name,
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

func handleFulltextGet(ctx context.Context, deps SearchDeps, caller op.Caller, in FulltextGetIn) (FulltextGetOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return FulltextGetOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return FulltextGetOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return FulltextGetOut{}, err
	}

	section := strings.TrimSpace(in.Section)
	pages := strings.TrimSpace(in.Pages)
	pageStartFilter, pageEndFilter, hasPages, err := parsePagesRange1Based(pages)
	if err != nil {
		return FulltextGetOut{}, err
	}

	withBody := section != "" || hasPages || in.Page.Cursor != ""
	limit, err := in.Page.Normalize()
	if err != nil {
		return FulltextGetOut{}, err
	}

	fp, err := hashOpInput(struct {
		LibraryID      string
		PaperID        string
		AttachmentID   string
		Section        string
		Pages          string
		ExcludePrivate bool
		ExposePaths    bool
		PolicyRevision uint64
	}{
		caller.LibraryID,
		paperID,
		strings.TrimSpace(in.AttachmentID),
		section,
		pages,
		!caller.CanSeePrivate(),
		caller.CanExposePaths(),
		caller.PolicyRevision,
	})
	if err != nil {
		return FulltextGetOut{}, err
	}

	offset, err := decodeOffsetCursor(in.Page.Cursor, "fulltext.get", fp, "ordinal")
	if err != nil {
		return FulltextGetOut{}, err
	}

	type fulltextData struct {
		Title    string
		File     *model.FileRef
		Sections []FulltextSectionView
		Blocks   []FulltextBlockView
	}

	data, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (fulltextData, error) {
		var out fulltextData
		if err := tx.QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, paperID).Scan(&out.Title); err != nil {
			return out, fmt.Errorf("load paper title: %w", err)
		}
		atts, err := loadAttachmentsMap(ctx, tx, []string{paperID})
		if err != nil {
			return out, err
		}
		att := pickPDFAttachment(atts[paperID], strings.TrimSpace(in.AttachmentID))
		if att == nil {
			out.Sections = []FulltextSectionView{}
			return out, nil
		}

		libDir := deps.libraryDir(ctx)
		if libDir != "" || att.LinkMode == model.LinkLinked {
			if ref, refErr := files.BuildFileRef(*att, libDir); refErr == nil {
				out.File = &ref
			}
		} else {
			out.File = &model.FileRef{
				AttachmentID: att.ID,
				SHA256:       att.SHA256,
				LinkMode:     att.LinkMode,
				State:        att.State,
				Size:         att.Size,
				PageCount:    att.PageCount,
			}
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT c.section_path, c.page_start, c.page_end, c.text, c.rects,
			       COALESCE(NULLIF(pd.attachment_sha256, ''), ?)
			FROM chunks c
			JOIN parsed_docs pd ON pd.id = c.doc_id
			WHERE c.attachment_id = ? AND pd.is_current = 1
			  AND c.kind IN ('text','table','caption','equation')
			ORDER BY c.ordinal ASC, c.id ASC
		`, att.SHA256, att.ID)
		if err != nil {
			return out, fmt.Errorf("query fulltext chunks: %w", err)
		}
		defer rows.Close()

		secIdx := make(map[string]int)
		var sections []FulltextSectionView
		var blocks []FulltextBlockView

		for rows.Next() {
			var sec, text, docSHA string
			var ps, pe sql.NullInt64
			var rectsRaw sql.NullString
			if err := rows.Scan(&sec, &ps, &pe, &text, &rectsRaw, &docSHA); err != nil {
				return out, fmt.Errorf("scan fulltext chunk: %w", err)
			}
			pageStart1 := 1
			pageEnd1 := 1
			pageIdx0 := 0
			if ps.Valid {
				pageIdx0 = int(ps.Int64)
				pageStart1 = pageIdx0 + 1
				pageEnd1 = pageStart1
			}
			if pe.Valid {
				pageEnd1 = int(pe.Int64) + 1
			}

			if sec != "" {
				if idx, ok := secIdx[sec]; ok {
					if pageStart1 < sections[idx].PageStart {
						sections[idx].PageStart = pageStart1
					}
					if pageEnd1 > sections[idx].PageEnd {
						sections[idx].PageEnd = pageEnd1
					}
				} else {
					secIdx[sec] = len(sections)
					sections = append(sections, FulltextSectionView{
						Section:   sec,
						PageStart: pageStart1,
						PageEnd:   pageEnd1,
					})
				}
			}

			if !withBody {
				continue
			}
			if section != "" && !strings.EqualFold(strings.TrimSpace(sec), section) {
				continue
			}
			if hasPages && (pageEnd1 < pageStartFilter || pageStart1 > pageEndFilter) {
				continue
			}

			var rects []model.Rect
			if rectsRaw.Valid && strings.TrimSpace(rectsRaw.String) != "" {
				rects = parseChunkRectsForPage(rectsRaw.String, pageIdx0)
			}
			loc := &model.Locator{
				AttachmentID: att.ID,
				SHA256:       docSHA,
				PageIndex:    pageIdx0,
				Rects:        rects,
				Quote:        truncateRunes(strings.TrimSpace(text), 240),
			}
			blocks = append(blocks, FulltextBlockView{
				Section:   sec,
				PageStart: pageStart1,
				PageEnd:   pageEnd1,
				Text:      text,
				Locator:   toLocatorView(loc),
				OpenURL:   buildOpenURL(caller, loc),
			})
		}
		if err := rows.Err(); err != nil {
			return out, fmt.Errorf("iterate fulltext chunks: %w", err)
		}
		sort.SliceStable(sections, func(i, j int) bool {
			if sections[i].PageStart != sections[j].PageStart {
				return sections[i].PageStart < sections[j].PageStart
			}
			return i < j
		})
		out.Sections = sections
		out.Blocks = blocks
		return out, nil
	})
	if err != nil {
		return FulltextGetOut{}, err
	}

	sections := data.Sections
	if sections == nil {
		sections = []FulltextSectionView{}
	}
	fileView := sanitizeFileRefView(data.File, caller)
	totalBlocks := len(data.Blocks)

	if !withBody {
		var packedSecs []FulltextSectionView
		var truncSecs bool
		if in.Budget.MaxBytes > 0 {
			packedSecs, _, truncSecs, err = op.PackWithinBudget(sections, in.Budget.MaxBytes, func(prefix []FulltextSectionView, trunc bool) (any, error) {
				return FulltextGetOut{
					PaperID:     paperID,
					Title:       data.Title,
					File:        fileView,
					Sections:    prefix,
					TotalBlocks: 0,
					Truncated:   trunc,
					Warnings:    appendTruncated(nil, trunc),
				}, nil
			})
			if err != nil {
				return FulltextGetOut{}, err
			}
		} else {
			packedSecs = sections
		}
		return FulltextGetOut{
			PaperID:     paperID,
			Title:       data.Title,
			File:        fileView,
			Sections:    packedSecs,
			TotalBlocks: 0,
			Truncated:   truncSecs,
			Warnings:    appendTruncated(nil, truncSecs),
		}, nil
	}

	var window []FulltextBlockView
	if offset < totalBlocks {
		window = data.Blocks[offset:]
	}
	hasMore := len(window) > limit
	if hasMore {
		window = window[:limit]
	}

	var packed []FulltextBlockView
	var truncated bool
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err = op.PackWithinBudget(window, in.Budget.MaxBytes, func(prefix []FulltextBlockView, trunc bool) (any, error) {
			hm := hasMore || trunc
			var cur string
			if hm {
				var cErr error
				cur, cErr = encodeOffsetCursor("fulltext.get", fp, "ordinal", offset+len(prefix))
				if cErr != nil {
					return nil, cErr
				}
			}
			return FulltextGetOut{
				PaperID:     paperID,
				Title:       data.Title,
				File:        fileView,
				Sections:    sections,
				Blocks:      prefix,
				TotalBlocks: totalBlocks,
				NextCursor:  cur,
				HasMore:     hm,
				Truncated:   trunc,
				Warnings:    appendTruncated(nil, trunc),
			}, nil
		})
		if err != nil {
			return FulltextGetOut{}, err
		}
		if truncated && len(packed) < len(window) {
			hasMore = true
		}
	} else {
		packed = window
	}

	var nextCursor string
	if hasMore {
		nextCursor, err = encodeOffsetCursor("fulltext.get", fp, "ordinal", offset+len(packed))
		if err != nil {
			return FulltextGetOut{}, err
		}
	}

	return FulltextGetOut{
		PaperID:     paperID,
		Title:       data.Title,
		File:        fileView,
		Sections:    sections,
		Blocks:      packed,
		TotalBlocks: totalBlocks,
		NextCursor:  nextCursor,
		HasMore:     hasMore,
		Truncated:   truncated,
		Warnings:    appendTruncated(nil, truncated),
	}, nil
}

func pickPDFAttachment(atts []model.Attachment, attID string) *model.Attachment {
	if attID != "" {
		for i := range atts {
			if atts[i].ID == attID {
				return &atts[i]
			}
		}
		return nil
	}
	var fallback *model.Attachment
	for i := range atts {
		if atts[i].Role == "main" || strings.EqualFold(atts[i].ContentType, "application/pdf") {
			if atts[i].Role == "main" {
				return &atts[i]
			}
			if fallback == nil {
				fallback = &atts[i]
			}
		}
	}
	if fallback != nil {
		return fallback
	}
	if len(atts) > 0 {
		return &atts[0]
	}
	return nil
}

func parsePagesRange1Based(raw string) (start int, end int, ok bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0, false, nil
	}
	if strings.Contains(raw, "-") {
		parts := strings.SplitN(raw, "-", 2)
		s, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		e, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 != nil || err2 != nil || s < 1 || e < s {
			return 0, 0, false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid pages range %q", raw))
		}
		return s, e, true, nil
	}
	p, convErr := strconv.Atoi(raw)
	if convErr != nil || p < 1 {
		return 0, 0, false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid pages value %q", raw))
	}
	return p, p, true, nil
}

func parseChunkRectsForPage(raw string, pageIdx int) []model.Rect {
	var entries []struct {
		Page int        `json:"page"`
		Rect model.Rect `json:"rect"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err == nil && len(entries) > 0 {
		var rects []model.Rect
		for _, e := range entries {
			if e.Page == pageIdx {
				rects = append(rects, e.Rect)
			}
		}
		if len(rects) > 0 {
			return rects
		}
	}
	var direct []model.Rect
	if err := json.Unmarshal([]byte(raw), &direct); err == nil {
		return direct
	}
	return nil
}

func loadVisiblePaperIDs(ctx context.Context, db *store.DB, paperIDs []string, excludePrivate bool) (map[string]bool, bool) {
	if db == nil || db.Reader() == nil || len(paperIDs) == 0 {
		return nil, false
	}
	ph, args := library.InPlaceholders(paperIDs)
	privClause := ""
	if excludePrivate {
		privClause = " AND private = 0"
	}
	rows, err := db.Reader().QueryContext(ctx, `SELECT id FROM papers WHERE id IN (`+ph+`) AND deleted_at IS NULL`+privClause, args...)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	visible := make(map[string]bool, len(paperIDs))
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			visible[id] = true
		}
	}
	if rows.Err() != nil {
		return nil, false
	}
	return visible, true
}

func loadVisiblePaperCitationKeys(ctx context.Context, db *store.DB, hits []model.PassageHit, excludePrivate bool) (map[string]string, map[string]bool, bool) {
	out := make(map[string]string)
	if db == nil || db.Reader() == nil || len(hits) == 0 {
		return out, nil, false
	}
	seen := make(map[string]struct{}, len(hits))
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		if _, ok := seen[h.PaperID]; ok {
			continue
		}
		seen[h.PaperID] = struct{}{}
		ids = append(ids, h.PaperID)
	}
	ph, args := library.InPlaceholders(ids)
	privClause := ""
	if excludePrivate {
		privClause = " AND private = 0"
	}
	rows, err := db.Reader().QueryContext(ctx, `SELECT id, COALESCE(citation_key, '') FROM papers WHERE id IN (`+ph+`) AND deleted_at IS NULL`+privClause, args...)
	if err != nil {
		return out, nil, false
	}
	defer rows.Close()
	visible := make(map[string]bool, len(ids))
	for rows.Next() {
		var id, key string
		if rows.Scan(&id, &key) == nil {
			visible[id] = true
			if key != "" {
				out[id] = key
			}
		}
	}
	if rows.Err() != nil {
		return out, nil, false
	}
	return out, visible, true
}

func readSearchIndexGen(ctx context.Context, db *store.DB) (string, error) {
	if db == nil || db.Reader() == nil {
		return "", nil
	}
	gens := map[string]string{
		"paper_fts_gen":  "0",
		"chunk_fts_gen":  "0",
		"embeddings_gen": "0",
	}
	rows, err := db.Reader().QueryContext(ctx,
		`SELECT key, value FROM meta WHERE key IN ('paper_fts_gen', 'chunk_fts_gen', 'embeddings_gen')`,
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
	return gens["paper_fts_gen"] + ":" + gens["chunk_fts_gen"] + ":" + gens["embeddings_gen"] + ":" + activeModel, nil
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

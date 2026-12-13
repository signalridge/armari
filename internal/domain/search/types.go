package search

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
)

const (
	// rrfK is the constant k in RRF score 1 / (k + rank) (spec.md §9.2).
	rrfK = 60.0

	// topKPerPath is the number of top candidates taken from each retrieval path (spec.md §9.2).
	topKPerPath = 200

	// maxPaperSnippets is the maximum number of excerpts attached to a PaperHit (spec.md §9.2).
	maxPaperSnippets = 3

	// defaultSnippetMaxRunes is the target snippet window size in runes.
	defaultSnippetMaxRunes = 240

	// defaultLimit is used when Limit <= 0 and MaxTokens <= 0.
	defaultLimit = 20
)

var (
	// ErrNilDB indicates New was called with a nil *sql.DB.
	ErrNilDB = errors.New("search: database is nil")
	// ErrPaperNotFound indicates the target paper does not exist, is deleted, or is hidden.
	ErrPaperNotFound = errors.New("search: paper not found")
	// ErrInvalidFilter indicates an invalid standalone filter parameter.
	ErrInvalidFilter = errors.New("search: invalid filter")
	// ErrMissingLibraryDir indicates a managed attachment could not be resolved without a library directory.
	ErrMissingLibraryDir = errors.New("search: library directory is required for managed attachments")
)

// FileRefResolver resolves stored attachment metadata into a FileRef with an
// absolute path (spec.md §5.7). Implemented by internal/files.
type FileRefResolver interface {
	ResolveFileRef(att model.Attachment) (model.FileRef, error)
}

// DirFileRefResolver is a FileRefResolver backed by a local library directory.
// Managed attachments are joined with LibraryDir; linked attachments use their stored absolute path.
type DirFileRefResolver struct {
	LibraryDir string
}

// NewDirFileRefResolver creates a DirFileRefResolver rooted at libraryDir.
func NewDirFileRefResolver(libraryDir string) *DirFileRefResolver {
	return &DirFileRefResolver{LibraryDir: libraryDir}
}

// ResolveFileRef computes the absolute FileRef for att.
func (r *DirFileRefResolver) ResolveFileRef(att model.Attachment) (model.FileRef, error) {
	var absPath string
	switch att.LinkMode {
	case model.LinkManaged:
		if r.LibraryDir == "" {
			return model.FileRef{}, fmt.Errorf("%w: attachment %s", ErrMissingLibraryDir, att.ID)
		}
		joined := filepath.Join(r.LibraryDir, filepath.FromSlash(att.Path))
		p, err := filepath.Abs(joined)
		if err != nil {
			return model.FileRef{}, fmt.Errorf("search: resolve managed path %q: %w", joined, err)
		}
		absPath = p
	case model.LinkLinked:
		p, err := filepath.Abs(att.Path)
		if err != nil {
			return model.FileRef{}, fmt.Errorf("search: resolve linked path %q: %w", att.Path, err)
		}
		absPath = p
	default:
		return model.FileRef{}, fmt.Errorf("search: unknown link_mode %q on attachment %s", att.LinkMode, att.ID)
	}

	return model.FileRef{
		AttachmentID: att.ID,
		Path:         absPath,
		SHA256:       att.SHA256,
		LinkMode:     att.LinkMode,
		State:        att.State,
		Size:         att.Size,
		PageCount:    att.PageCount,
	}, nil
}

// LoadableVectorIndex is an optional interface implemented by vector indices
// (such as *vindex.Flat) that lazily load their snapshot from a vindex.Source.
type LoadableVectorIndex interface {
	vindex.VectorIndex
	EnsureLoaded(ctx context.Context, src vindex.Source, modelID string) error
}

const (
	// DefaultRerankTopK is the default number of top fused candidates passed to an optional reranker.
	DefaultRerankTopK = 10
	// MaxRerankTopK is the hard upper bound on candidates passed to the reranker.
	MaxRerankTopK = 30
)

// Reranker scores candidate passage texts against a search query.
// Implementations return one relevance score per input document in the same order.
// Cross-encoder relevance scores are never mixed with RRF fusion scores:
// reranking only reorders the top-K fused candidates after fusion.
type Reranker interface {
	Rerank(ctx context.Context, query string, documents []string) ([]float64, error)
}

// LocalityReporter is optionally implemented by rerankers that send passage text
// over the network. When IsLoopback reports false, Searcher skips reranking any
// candidate window containing a private paper (spec.md §13.3).
// In-process built-in rerankers do not need to implement LocalityReporter.
type LocalityReporter interface {
	IsLoopback() bool
}

// Options configures a Searcher.
type Options struct {
	// Embedder computes query vectors. If nil, semantic retrieval is disabled
	// and searches run in keyword-only mode with SemanticAvailable = false.
	Embedder embed.Embedder

	// Reranker optionally reorders top-K RRF-fused candidate passages before final
	// ranking (spec.md §9.2). Cross-encoder scores are never mixed with RRF fusion
	// scores. Nil disables reranking. Runtime reranker errors fail open to preserve
	// RRF results while setting DegradedReason; context cancellation propagates.
	Reranker Reranker

	// RerankTopK controls how many top fused candidates are passed to Reranker
	// (default DefaultRerankTopK = 10, hard cap MaxRerankTopK = 30).
	RerankTopK int

	// ModelID overrides the embedding model identifier used to query vindex
	// (useful for FindRelated when Embedder is nil).
	ModelID string

	// VectorIndex stores chunk embeddings. If nil, a new *vindex.Flat is created
	// and lazily loaded from VectorSource (or SQLite via vindex.NewSQLSource).
	VectorIndex vindex.VectorIndex

	// VectorSource supplies stored embeddings for initial load. Defaults to vindex.NewSQLSource(db).
	VectorSource vindex.Source

	// FileRefResolver converts attachment records into absolute FileRefs.
	// If nil and LibraryDir is set, NewDirFileRefResolver(LibraryDir) is used.
	FileRefResolver FileRefResolver

	// LibraryDir is used to construct a default DirFileRefResolver when FileRefResolver is nil.
	LibraryDir string

	// SnippetMaxRunes overrides the default snippet window length (240 runes).
	SnippetMaxRunes int

	// SemanticStatusFunc optionally supplies runtime semantic status and degradation
	// reasons (e.g. model reindex progress when switching models per spec.md §9.4).
	// When queryFailed is true, EmbedQuery or vindex search has just failed.
	SemanticStatusFunc func(ctx context.Context, queryFailed bool) (available bool, degradedReason string)
}

// PaperSearchRequest specifies parameters for paper-level search (spec.md §9.2, §11.2).
type PaperSearchRequest struct {
	Query          string
	PaperIDs       []string
	Limit          int
	Offset         int
	ExcludePrivate bool
	// DisableSemantic skips the vector retrieval path even if an Embedder is configured.
	DisableSemantic bool
	// DisableKeyword skips the FTS keyword retrieval path (useful for pure-semantic evaluation).
	DisableKeyword bool
}

// SnippetDetail carries per-snippet chunk identity, chunk kind/section, and supplementary attachment FileRef
// (spec.md §9.2, M-I-22) aligned by index with PaperHit.Snippets.
type SnippetDetail struct {
	ChunkID int64          `json:"chunk_id"`
	Kind    string         `json:"kind,omitempty"`
	Section string         `json:"section,omitempty"`
	File    *model.FileRef `json:"file,omitempty"`
}

// PaperHit is a paper-level search result (spec.md §9.2, MCP search_papers).
type PaperHit struct {
	PaperID     string         `json:"paper_id"`
	CitationKey string         `json:"citation_key,omitempty"`
	Title       string         `json:"title"`
	Authors     []string       `json:"authors"`
	Year        *int           `json:"year,omitempty"`
	Venue       string         `json:"venue,omitempty"`
	File        *model.FileRef `json:"file"` // nil when the paper has no PDF
	Snippets    []Snippet      `json:"snippets,omitempty"`
	Score       float64        `json:"score"`
}

// Snippet is a highlighted excerpt. Highlights are rune offsets into Text.
type Snippet struct {
	Text       string         `json:"text"`
	Highlights [][2]int       `json:"highlights,omitempty"`
	Locator    *model.Locator `json:"locator,omitempty"`
}

// PaperSearchResult holds paper-level search results and degradation status.
type PaperSearchResult struct {
	Hits              []PaperHit        `json:"hits"`
	SnippetDetails    [][]SnippetDetail `json:"snippet_details,omitempty"`
	Total             int               `json:"total"`
	SemanticAvailable bool              `json:"semantic_available"`
	DegradedReason    string            `json:"degraded_reason,omitempty"`
}

// PassageSearchRequest specifies parameters for passage-level search (spec.md §9.2, §11.2).
type PassageSearchRequest struct {
	Query           string
	PaperIDs        []string
	Filter          string
	MaxTokens       int
	Limit           int
	Offset          int
	ExcludePrivate  bool
	DisableSemantic bool
	DisableKeyword  bool
}

// PassageSearchResult holds passage-level search results, token budget info, and degradation status.
type PassageSearchResult struct {
	Hits              []model.PassageHit `json:"hits"`
	TotalCandidates   int                `json:"total_candidates"`
	TotalTokens       int                `json:"total_tokens"`
	Truncated         bool               `json:"truncated"`
	SemanticAvailable bool               `json:"semantic_available"`
	DegradedReason    string             `json:"degraded_reason,omitempty"`
}

// RelatedRequest specifies parameters for finding related papers (spec.md §11.2).
type RelatedRequest struct {
	PaperID        string
	Limit          int
	ExcludePrivate bool
}

// RelatedPaper is a paper related to the query paper by vector similarity and/or citations.
type RelatedPaper struct {
	PaperID          string         `json:"paper_id"`
	CitationKey      string         `json:"citation_key,omitempty"`
	Title            string         `json:"title"`
	Authors          []string       `json:"authors"`
	Year             *int           `json:"year,omitempty"`
	Venue            string         `json:"venue,omitempty"`
	File             *model.FileRef `json:"file"`
	Score            float64        `json:"score"`
	VectorScore      float64        `json:"vector_score,omitempty"`
	CitationRelation string         `json:"citation_relation,omitempty"` // "cites", "cited_by", "both", or ""
}

// RelatedResult holds related paper results and semantic availability info.
type RelatedResult struct {
	Hits              []RelatedPaper `json:"hits"`
	SemanticAvailable bool           `json:"semantic_available"`
	DegradedReason    string         `json:"degraded_reason,omitempty"`
}

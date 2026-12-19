package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
)

const (
	// rrfK is the constant k in RRF score w / (k + rank) (Spec §5.3).
	rrfK = 60.0

	// Calibrated RRF weights across the four unified paper-level legs:
	//   - meta (paper_fts weighted BM25)
	//   - body (merged best-rank across body-AND and body-NEAR, avoiding double-counting)
	//   - vec  (paper-level vector similarity)
	//   - L2   (block-level BM25 MaxP including title/abstract pseudo-blocks for unparsed papers)
	// Exact identifier hits (citekey/DOI/arXiv) are pinned above RRF results directly.
	rrfWeightMeta = 1.0
	rrfWeightBody = 0.5
	rrfWeightVec  = 0.7
	rrfWeightL2   = 1.35

	// qmd-style top-rank bonus rewarding #1 and top-3 consensus hits.
	rrfTop1Bonus = 0.05
	rrfTop3Bonus = 0.02

	// High-DF broad-term body-FTS skip guard (P1-2): only activates once the
	// library has at least minDocsForHighDFSkip parsed paper_docs so small
	// corpora / unit-test databases never skip body search.
	minDocsForHighDFSkip = 1000
	highDFSkipRatio      = 0.25

	// topKPerPath is the number of top candidates taken from each L1 retrieval path.
	topKPerPath = 200

	// defaultNearDistance is the FTS5 NEAR token window for the body-NEAR leg.
	defaultNearDistance = 150

	// defaultL2Workers is the default goroutine count for parallel L2 text_z decompression.
	defaultL2Workers = 8

	// maxPaperSnippets is the maximum number of excerpts attached to a PaperHit.
	maxPaperSnippets = 3

	// defaultSnippetMaxRunes is the target snippet window size in runes.
	defaultSnippetMaxRunes = 240

	// smallTableInlineMaxTokens is the maximum token count for inlining a full
	// Markdown table directly in a search snippet (Spec §5.3).
	smallTableInlineMaxTokens = 900

	// defaultLimit is used when Limit <= 0.
	defaultLimit = 20

	// forestTopNodes is the number of global top-scoring nodes retained before
	// computing ancestor closures in RIT-RAG mode="forest" (Spec §5.3).
	forestTopNodes = 30

	// forestSnippetTopPapers is the number of top forest papers that receive a
	// highlighted excerpt from their highest-scoring node.
	forestSnippetTopPapers = 10

	// SearchModePapers returns ranked papers with up to 3 highlighted excerpts.
	SearchModePapers = "papers"
	// SearchModeForest returns a RIT-RAG cross-paper sub-forest of matching outline nodes.
	SearchModeForest = "forest"

	// SubQueryLex routes a multi-query leg to FTS5 lexical paths.
	SubQueryLex = "lex"
	// SubQueryVec routes a multi-query leg to the paper-level vector index.
	SubQueryVec = "vec"

	// MaxSubQueries is the maximum number of legs allowed in PaperSearchRequest.Searches.
	MaxSubQueries = 4

	// MaxGrepPapers is the maximum number of papers scanned in one Grep call.
	MaxGrepPapers = 20
	// DefaultGrepLimit is the default match cap for Grep.
	DefaultGrepLimit = 50
	// MaxGrepLimit is the hard match cap for Grep.
	MaxGrepLimit = 200

	// DefaultReadMaxTokens is the default token budget per GetContent page.
	DefaultReadMaxTokens = 4000
	// MaxReadMaxTokens is the hard token cap per GetContent page.
	MaxReadMaxTokens = 32000
)

var (
	// ErrNilDB indicates New was called with a nil *sql.DB.
	ErrNilDB = errors.New("search: database is nil")
	// ErrPaperNotFound indicates the target paper does not exist, is deleted, or is hidden.
	ErrPaperNotFound = errors.New("search: paper not found")
	// ErrAttachmentNotFound indicates the target attachment does not exist on the paper.
	ErrAttachmentNotFound = errors.New("search: attachment not found")
	// ErrNotIndexed indicates the attachment has no ok paper_docs index row yet.
	ErrNotIndexed = errors.New("search: attachment is not indexed")
	// ErrNodeNotFound indicates the requested outline node id does not exist.
	ErrNodeNotFound = errors.New("search: outline node not found")
	// ErrTableNotFound indicates the requested outline table id does not exist.
	ErrTableNotFound = errors.New("search: table not found")
	// ErrInvalidFilter indicates an invalid standalone filter parameter.
	ErrInvalidFilter = errors.New("search: invalid filter")
	// ErrInvalidQuery indicates invalid query / searches / grep parameters.
	ErrInvalidQuery = errors.New("search: invalid query")
	// ErrInvalidMode indicates an unsupported PaperSearchRequest.Mode value.
	ErrInvalidMode = errors.New("search: invalid search mode")
	// ErrInvalidRange indicates a malformed or out-of-bounds 1-based page range.
	ErrInvalidRange = errors.New("search: invalid page range")
	// ErrMissingLibraryDir indicates a managed attachment could not be resolved without a library directory.
	ErrMissingLibraryDir = errors.New("search: library directory is required for managed attachments")
)

// FileRefResolver resolves stored attachment metadata into a FileRef with an
// absolute path (spec.md §5.7). Implemented by internal/domain/files.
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

// Reranker scores candidate paper texts against a search query.
// Implementations return one relevance score per input document in the same order.
// Cross-encoder relevance scores are never mixed with RRF fusion scores:
// reranking only reorders the top-K fused candidates after fusion.
type Reranker interface {
	Rerank(ctx context.Context, query string, documents []string) ([]float64, error)
}

// LocalityReporter is optionally implemented by rerankers that send text over
// the network. When IsLoopback reports false, Searcher skips reranking any
// candidate window containing a private paper (spec.md §13.3).
type LocalityReporter interface {
	IsLoopback() bool
}

// Options configures a Searcher.
type Options struct {
	// BodyReadDB optionally supplies a dedicated read *sql.DB (with larger SQLite
	// cache_size and ≥2 open connections) for parallel body-AND and body-NEAR FTS
	// queries. Defaults to the primary db when nil.
	BodyReadDB *sql.DB

	// L2Workers sets the goroutine count for parallel L2 text_z decompression
	// and block BM25 scoring. Defaults to 8.
	L2Workers int

	// Embedder computes query vectors. If nil, semantic retrieval is disabled.
	Embedder embed.Embedder

	// Reranker optionally reorders top-K RRF-fused candidate papers before final
	// pagination. Nil disables reranking.
	Reranker Reranker

	// RerankTopK controls how many top fused candidates are passed to Reranker
	// (default DefaultRerankTopK = 10, hard cap MaxRerankTopK = 30).
	RerankTopK int

	// ModelID overrides the embedding model identifier used to query vindex
	// (useful for FindRelated when Embedder is nil).
	ModelID string

	// VectorIndex stores paper-level embeddings keyed by papers.seq. If nil, a
	// new *vindex.Flat is created and lazily loaded from VectorSource.
	VectorIndex vindex.VectorIndex

	// VectorSource supplies stored paper embeddings for initial load.
	// Defaults to vindex.NewSQLSource(db).
	VectorSource vindex.Source

	// FileRefResolver converts attachment records into absolute FileRefs.
	// If nil and LibraryDir is set, NewDirFileRefResolver(LibraryDir) is used.
	FileRefResolver FileRefResolver

	// LibraryDir is used to construct a default DirFileRefResolver when FileRefResolver is nil.
	LibraryDir string

	// SnippetMaxRunes overrides the default snippet window length (240 runes).
	SnippetMaxRunes int

	// SemanticStatusFunc optionally supplies runtime semantic status and degradation
	// reasons (e.g. model reindex progress when switching models).
	SemanticStatusFunc func(ctx context.Context, queryFailed bool) (available bool, degradedReason string)
}

// SubQuery is one leg of a multi-query search request (Spec §5.3).
type SubQuery struct {
	Type  string `json:"type"`  // "lex" or "vec"
	Query string `json:"query"` // text query for this leg
}

// PaperSearchRequest specifies parameters for two-stage paper search (Spec §5.3, §5.4).
type PaperSearchRequest struct {
	Query           string
	Searches        []SubQuery
	Mode            string // "" or "papers" (default), or "forest"
	PaperIDs        []string
	Limit           int
	Offset          int
	ExcludePrivate  bool
	DisableSemantic bool
	DisableKeyword  bool
	// SkipContent omits body/note/annotation snippets (used when caller lacks ScopeContent).
	SkipContent bool
	// AllowOrFallback allows an L1 OR fallback query when AND ∪ NEAR returns fewer than Limit hits.
	AllowOrFallback bool
}

// AttachmentSummary identifies one attachment belonging to a returned paper.
type AttachmentSummary struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

// SnippetDetail carries per-snippet attachment/section/kind metadata aligned by
// index with PaperHit.Snippets.
type SnippetDetail struct {
	AttachmentID string         `json:"attachment_id,omitempty"`
	SectionID    string         `json:"section_id,omitempty"`
	Kind         string         `json:"kind,omitempty"`
	Section      string         `json:"section,omitempty"`
	File         *model.FileRef `json:"file,omitempty"`
}

// PaperHit is a paper-level search result (Spec §5.3, §5.4).
type PaperHit struct {
	PaperID       string              `json:"paper_id"`
	CitationKey   string              `json:"citation_key,omitempty"`
	Title         string              `json:"title"`
	Authors       []string            `json:"authors"`
	Year          *int                `json:"year,omitempty"`
	Venue         string              `json:"venue,omitempty"`
	Retracted     bool                `json:"retracted,omitempty"`
	CitationCount *int                `json:"citation_count,omitempty"`
	File          *model.FileRef      `json:"file"` // nil when the paper has no main PDF
	Attachments   []AttachmentSummary `json:"attachments,omitempty"`
	Snippets      []Snippet           `json:"snippets,omitempty"`
	Score         float64             `json:"score"`
}

// Snippet is a highlighted excerpt. Highlights are rune offsets into Text.
type Snippet struct {
	Text       string         `json:"text"`
	Highlights [][2]int       `json:"highlights,omitempty"`
	Locator    *model.Locator `json:"locator,omitempty"`
}

// ForestNode is one node in a RIT-RAG cross-paper sub-forest (mode="forest").
type ForestNode struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Level      int       `json:"level"`
	Parent     string    `json:"parent,omitempty"`
	Kind       string    `json:"kind"`
	Pages      [2]int    `json:"pages"` // 0-based inclusive
	PageLabels [2]string `json:"page_labels,omitempty"`
	Tokens     int       `json:"tokens"`
	Hash       string    `json:"hash"`
	Score      float64   `json:"score,omitempty"`
	DirectHit  bool      `json:"direct_hit"`
	Snippet    *Snippet  `json:"snippet,omitempty"`
}

// ForestPaper groups matching and ancestor outline nodes for one paper in mode="forest".
type ForestPaper struct {
	PaperID       string              `json:"paper_id"`
	CitationKey   string              `json:"citation_key,omitempty"`
	Title         string              `json:"title"`
	Authors       []string            `json:"authors"`
	Year          *int                `json:"year,omitempty"`
	Venue         string              `json:"venue,omitempty"`
	Retracted     bool                `json:"retracted,omitempty"`
	CitationCount *int                `json:"citation_count,omitempty"`
	AttachmentID  string              `json:"attachment_id"`
	Attachments   []AttachmentSummary `json:"attachments,omitempty"`
	Score         float64             `json:"score"`
	Nodes         []ForestNode        `json:"nodes"`
}

// PaperSearchResult holds paper-level search results, optional RIT-RAG forest,
// and semantic degradation status.
type PaperSearchResult struct {
	Hits              []PaperHit        `json:"hits"`
	SnippetDetails    [][]SnippetDetail `json:"snippet_details,omitempty"`
	Forest            []ForestPaper     `json:"forest,omitempty"`
	Total             int               `json:"total"`
	SemanticAvailable bool              `json:"semantic_available"`
	DegradedReason    string            `json:"degraded_reason,omitempty"`
}

// RelatedRequest specifies parameters for finding related papers.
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

// OutlineRequest fetches uncompressed outline_json metadata for a paper's attachments.
type OutlineRequest struct {
	PaperID        string
	AttachmentID   string
	MaxDepth       int
	ExcludePrivate bool
}

// AttachmentOutline exposes the compact outline tree, tables, and page labels of one attachment.
type AttachmentOutline struct {
	AttachmentID    string                 `json:"attachment_id"`
	Role            string                 `json:"role"`
	SHA256          string                 `json:"sha256"`
	Parser          string                 `json:"parser,omitempty"`
	ParserVersion   string                 `json:"parser_version,omitempty"`
	Status          string                 `json:"status"`
	HasGarbledPages bool                   `json:"has_garbled_pages,omitempty"`
	PageCount       int                    `json:"page_count"`
	Pages           []docjson.OutlinePage  `json:"pages,omitempty"`
	Tables          []docjson.OutlineTable `json:"tables,omitempty"`
	Nodes           []docjson.OutlineNode  `json:"nodes,omitempty"`
}

// OutlineResult holds outlines for one paper.
type OutlineResult struct {
	PaperID     string              `json:"paper_id"`
	Title       string              `json:"title"`
	CitationKey string              `json:"citation_key,omitempty"`
	Attachments []AttachmentOutline `json:"attachments"`
}

// ContentRequest reads a specific section node, 1-based page range, or table from paper_docs.
type ContentRequest struct {
	PaperID        string
	AttachmentID   string
	NodeID         string
	Pages          string // 1-based page range spec, e.g. "3-5,8"
	TableID        string
	Format         string   // "markdown" (default) or "csv" (for TableID)
	MaxTokens      int      // default DefaultReadMaxTokens
	Cursor         int      // 0-based line cursor for pagination
	Known          []string // 8-hex hashes already held by caller (stateless dedupe)
	ExcludePrivate bool
}

// ContentResult returns lossless decompressed text or an unchanged marker when
// the target hash is present in ContentRequest.Known.
type ContentResult struct {
	PaperID         string         `json:"paper_id"`
	AttachmentID    string         `json:"attachment_id"`
	SHA256          string         `json:"sha256"`
	NodeID          string         `json:"node_id,omitempty"`
	TableID         string         `json:"table_id,omitempty"`
	Title           string         `json:"title,omitempty"`
	Hash            string         `json:"hash"`
	Unchanged       bool           `json:"unchanged,omitempty"`
	Text            string         `json:"text,omitempty"`
	Format          string         `json:"format,omitempty"`
	Tokens          int            `json:"tokens"`
	Truncated       bool           `json:"truncated,omitempty"`
	NextCursor      int            `json:"next_cursor,omitempty"`
	Pages           [2]int         `json:"pages"` // 0-based inclusive
	PageLabels      [2]string      `json:"page_labels,omitempty"`
	Locator         *model.Locator `json:"locator,omitempty"`
	HasGarbledPages bool           `json:"has_garbled_pages,omitempty"`
}

// GrepRequest runs linear-time Go RE2 pattern or literal search over 1..20 papers.
type GrepRequest struct {
	PaperIDs          []string
	Pattern           string
	Query             string
	CaseSensitive     bool
	IncludeReferences bool
	Limit             int
	ExcludePrivate    bool
}

// GrepMatch is one matching line from paper_docs.text_z with lazy layout locator.
type GrepMatch struct {
	PaperID       string         `json:"paper_id"`
	CitationKey   string         `json:"citation_key,omitempty"`
	Title         string         `json:"title"`
	AttachmentID  string         `json:"attachment_id"`
	SectionID     string         `json:"section_id,omitempty"`
	Section       string         `json:"section,omitempty"`
	Line          int            `json:"line"` // 1-based line number
	Text          string         `json:"text"`
	ContextBefore string         `json:"context_before,omitempty"`
	ContextAfter  string         `json:"context_after,omitempty"`
	Highlights    [][2]int       `json:"highlights,omitempty"`
	Locator       *model.Locator `json:"locator,omitempty"`
}

// GrepResult holds grep matches and scan statistics.
type GrepResult struct {
	Matches       []GrepMatch `json:"matches"`
	Truncated     bool        `json:"truncated"`
	ScannedPapers int         `json:"scanned_papers"`
}

package graph

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

// External citation graph provider identifiers.
const (
	ProviderOpenAlex        = "openalex"
	ProviderSemanticScholar = "semanticscholar"
)

// Edge source identifiers.
const (
	SourceLocalRef        = "local_ref"
	SourceOpenAlex        = ProviderOpenAlex
	SourceSemanticScholar = ProviderSemanticScholar
)

// Traversal and expansion directions.
const (
	DirectionBoth       = "both"
	DirectionOutgoing   = "outgoing"
	DirectionIncoming   = "incoming"
	DirectionReferences = "references"
	DirectionCitations  = "citations"
)

// Graph read scope labels indicating which local data sources contributed.
const (
	ScopeLocalLibrary = "local_library"
	ScopeLocalCache   = "local_cache"
)

// Neighbor sort keys.
const (
	SortInfluential   = "influential"
	SortYearDesc      = "yearDesc"
	SortCitationsDesc = "citationsDesc"
	SortTitleAsc      = "titleAsc"
)

// Default limits, caps, and cache TTL.
const (
	DefaultCacheTTL = 7 * 24 * time.Hour

	DefaultSubgraphDepth    = 1
	MaxSubgraphDepth        = 3
	DefaultSubgraphMaxNodes = 200
	MaxSubgraphMaxNodes     = 1000

	DefaultMaxHops  = 4
	MaxHopsCap      = 6
	DefaultMaxPaths = 5
	MaxPathsCap     = 20

	DefaultContextLimit = 50
	MaxContextLimit     = 200

	DefaultMaxRequests       = 4
	MaxRequestsCap           = 50
	DefaultMaxNodes          = 100
	MaxNodesCap              = 500
	DefaultMaxEdges          = 200
	MaxEdgesCap              = 1000
	DefaultPerDirectionLimit = 50
	MaxPerDirectionLimit     = 100
	MaxExpandSeeds           = 20
)

// Domain sentinel errors.
var (
	ErrNotFound         = errors.New("graph: not found")
	ErrInvalidInput     = errors.New("graph: invalid input")
	ErrPrivatePaper     = errors.New("graph: private paper cannot trigger external graph requests")
	ErrApprovalRequired = errors.New("graph: outbound approval required for graph provider")
	ErrOutboundDenied   = errors.New("graph: outbound request denied by privacy policy")
	ErrNoIdentifier     = errors.New("graph: paper has no sendable DOI or arXiv identifier")
	ErrBudgetExhausted  = errors.New("graph: expansion budget exhausted")
)

// RateLimitError reports an upstream HTTP 429 or active provider cooldown/pause.
type RateLimitError struct {
	Provider   string
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

// Error implements error.
func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("graph: provider %s rate limited: %s", e.Provider, e.Message)
	}
	return fmt.Sprintf("graph: provider %s rate limited (retry after %s)", e.Provider, e.RetryAfter.Round(time.Millisecond))
}

// QuotaExceededError reports that a provider's daily quota is exhausted and
// requires user attention (e.g. configuring an API key or waiting for daily reset, spec.md §6.2).
type QuotaExceededError struct {
	Provider string
	Message  string
	// RetryAfter is the provider's own reset signal (Retry-After), when it sent one.
	RetryAfter time.Duration
	// ResetAt is the absolute UTC time the budget resets, when known. Zero means
	// the provider gave no reset signal.
	ResetAt time.Time
}

// OpenAlexBudgetMessage is the stable English lead of OpenAlex's daily-budget
// error. The job UI matches it (and the trailing "resets at <RFC 3339>") to
// show a localized message with the reset time; keep both in sync with
// formatJobMessageLabel in src/i18n/i18n.ts.
const OpenAlexBudgetMessage = "OpenAlex daily request budget used up; add an API key or wait for the reset"

// Error implements error.
func (e *QuotaExceededError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("graph: provider %s quota exhausted: %s", e.Provider, e.Message)
	}
	return fmt.Sprintf("graph: provider %s daily quota exhausted", e.Provider)
}

// DB abstracts read and transactional SQLite access.
type DB interface {
	Reader() *sql.DB
	Writer() *sql.DB
	WithTx(ctx context.Context, fn func(*sql.Tx) error) error
}

// AuthRequest describes a single outbound graph expansion request to be checked
// against privacy policy, library network mode, private-paper rules, and
// device.db outbound approvals (M-P-27, M-C-20, M-C-17).
type AuthRequest struct {
	LibraryID string
	PaperID   string
	Private   bool
	Provider  string
	TargetURL string
}

// OutboundAuthorizer decides whether an outbound graph expansion request is
// currently permitted. Implementations must fail closed on missing approvals,
// offline/no_upstream modes, or private papers.
type OutboundAuthorizer interface {
	Authorize(ctx context.Context, req AuthRequest) error
}

// ProviderLimiter coordinates shared per-provider concurrency, polite spacing,
// 429 pause windows, and persisted quota reservations across expansion requests
// (M-A-14b, M-C-26).
type ProviderLimiter interface {
	Acquire(ctx context.Context, provider string, priority int) (release func(), err error)
	Pause(provider string, retryAfter time.Duration)
	ReserveQuota(ctx context.Context, provider string) error
	RecordRetryAfter(provider string, retryAfter time.Duration)
}

// Node represents a paper or cached external work in the local citation graph.
type Node struct {
	ID            string   `json:"id"`
	PaperID       string   `json:"paperId,omitzero"`
	InLibrary     bool     `json:"inLibrary"`
	CitationKey   string   `json:"citationKey,omitzero"`
	Title         string   `json:"title"`
	Authors       []string `json:"authors,omitzero"`
	Year          *int     `json:"year,omitzero"`
	Venue         string   `json:"venue,omitzero"`
	DOI           string   `json:"doi,omitzero"`
	ArXivID       string   `json:"arxivId,omitzero"`
	OpenAlexID    string   `json:"openalexId,omitzero"`
	S2ID          string   `json:"s2Id,omitzero"`
	URL           string   `json:"url,omitzero"`
	CitationCount *int     `json:"citationCount,omitzero"`
	InDegree      int      `json:"inDegree"`
	OutDegree     int      `json:"outDegree"`
	Sources       []string `json:"sources,omitzero"`
}

// Edge represents a directed citation relationship (CitingID cites CitedID).
type Edge struct {
	CitingID      string   `json:"citingId"`
	CitedID       string   `json:"citedId"`
	Sources       []string `json:"sources"`
	Contexts      []string `json:"contexts,omitzero"`
	Intents       []string `json:"intents,omitzero"`
	IsInfluential bool     `json:"isInfluential,omitzero"`
	RefID         string   `json:"refId,omitzero"`
}

// Neighbor represents a 1-hop neighbor of a seed node with direction, citation
// evidence, and local co-citation / bibliographic coupling scores.
type Neighbor struct {
	Node                       Node     `json:"node"`
	Direction                  string   `json:"direction"` // "outgoing", "incoming", or "mutual"
	Sources                    []string `json:"sources"`
	Contexts                   []string `json:"contexts,omitzero"`
	Intents                    []string `json:"intents,omitzero"`
	IsInfluential              bool     `json:"isInfluential,omitzero"`
	RefID                      string   `json:"refId,omitzero"`
	CoCitationCount            int      `json:"coCitationCount,omitzero"`
	BibliographicCouplingCount int      `json:"bibliographicCouplingCount,omitzero"`
}

// Path represents a single citation path between two nodes in the local graph.
type Path struct {
	NodeIDs []string `json:"nodeIds"`
	Edges   []Edge   `json:"edges"`
	Length  int      `json:"length"`
}

// CitationContext holds local reference text and cached citation context for a citation edge.
type CitationContext struct {
	CitingNodeID  string   `json:"citingNodeId"`
	CitedNodeID   string   `json:"citedNodeId"`
	CitingPaperID string   `json:"citingPaperId,omitzero"`
	CitedPaperID  string   `json:"citedPaperId,omitzero"`
	CitingTitle   string   `json:"citingTitle,omitzero"`
	CitedTitle    string   `json:"citedTitle,omitzero"`
	Direction     string   `json:"direction"` // "outgoing" or "incoming" relative to target paper
	Sources       []string `json:"sources"`
	Contexts      []string `json:"contexts,omitzero"`
	Intents       []string `json:"intents,omitzero"`
	IsInfluential bool     `json:"isInfluential,omitzero"`
	RawRef        string   `json:"rawRef,omitzero"`
}

// SubgraphOptions configures local subgraph retrieval (graph.get).
type SubgraphOptions struct {
	SeedPaperIDs         []string
	CollectionID         string
	Recursive            bool
	Depth                int
	Direction            string
	IncludeExternal      bool
	IncludeUnmatchedRefs bool
	MaxNodes             int
	AllowPrivate         bool
}

// Subgraph is the local citation graph projection returned by GetSubgraph.
type Subgraph struct {
	SeedNodeIDs []string `json:"seedNodeIds"`
	Nodes       []Node   `json:"nodes"`
	Edges       []Edge   `json:"edges"`
	Scope       string   `json:"scope"`
	Truncated   bool     `json:"truncated,omitzero"`
}

// NeighborsOptions configures 1-hop neighbor inspection (graph.neighbors).
type NeighborsOptions struct {
	SeedPaperID          string
	SeedNodeID           string
	Direction            string
	IncludeExternal      bool
	IncludeUnmatchedRefs bool
	Sort                 string
	AllowPrivate         bool
}

// NeighborsResult is the unpaginated local neighbor list for a seed node.
type NeighborsResult struct {
	Seed  Node       `json:"seed"`
	Items []Neighbor `json:"items"`
	Scope string     `json:"scope"`
}

// PathsOptions configures local shortest-path search (graph.paths).
type PathsOptions struct {
	FromPaperID     string
	ToPaperID       string
	MaxHops         int
	MaxPaths        int
	Directed        bool
	IncludeExternal bool
	AllowPrivate    bool
}

// PathsResult holds shortest paths found within the local cached graph.
type PathsResult struct {
	FromNodeID string `json:"fromNodeId"`
	ToNodeID   string `json:"toNodeId"`
	Directed   bool   `json:"directed"`
	MaxHops    int    `json:"maxHops"`
	Scope      string `json:"scope"`
	Found      bool   `json:"found"`
	Nodes      []Node `json:"nodes"`
	Paths      []Path `json:"paths"`
}

// ContextOptions configures local citation context retrieval (graph.context).
type ContextOptions struct {
	PaperID      string
	PeerPaperID  string
	Direction    string
	Limit        int
	AllowPrivate bool
}

// ContextResult holds local and cached citation contexts for a paper.
type ContextResult struct {
	PaperID string            `json:"paperId"`
	Items   []CitationContext `json:"items"`
	Scope   string            `json:"scope"`
}

// SeedPaper carries the minimal identifier and privacy metadata needed to
// expand a single non-private paper (never copied into cached upstream nodes).
type SeedPaper struct {
	PaperID    string
	DOI        string
	ArXivID    string
	OpenAlexID string
	S2ID       string
	Private    bool
}

// CanonicalSeedKey returns a deterministic cache key for a seed paper's
// sendable identifier (DOI preferred over arXiv ID). Returns empty when no
// sendable identifier exists.
func (s SeedPaper) CanonicalSeedKey() string {
	if s.DOI != "" {
		return "doi:" + s.DOI
	}
	if s.ArXivID != "" {
		return "arxiv:" + s.ArXivID
	}
	if s.OpenAlexID != "" {
		return "openalex:" + s.OpenAlexID
	}
	if s.S2ID != "" {
		return "s2:" + s.S2ID
	}
	return ""
}

// ExpandBudget bounds external requests, nodes, and edges for one 1-hop expansion run.
type ExpandBudget struct {
	MaxRequests       int `json:"maxRequests"`
	MaxNodes          int `json:"maxNodes"`
	MaxEdges          int `json:"maxEdges"`
	PerDirectionLimit int `json:"perDirectionLimit"`
}

// Normalize validates and applies safe defaults/caps to b.
func (b ExpandBudget) Normalize() (ExpandBudget, error) {
	if b.MaxRequests < 0 || b.MaxNodes < 0 || b.MaxEdges < 0 || b.PerDirectionLimit < 0 {
		return ExpandBudget{}, fmt.Errorf("%w: budget values must be non-negative", ErrInvalidInput)
	}
	if b.MaxRequests == 0 {
		b.MaxRequests = DefaultMaxRequests
	}
	if b.MaxRequests > MaxRequestsCap {
		return ExpandBudget{}, fmt.Errorf("%w: maxRequests %d exceeds cap %d", ErrInvalidInput, b.MaxRequests, MaxRequestsCap)
	}
	if b.MaxNodes == 0 {
		b.MaxNodes = DefaultMaxNodes
	}
	if b.MaxNodes > MaxNodesCap {
		return ExpandBudget{}, fmt.Errorf("%w: maxNodes %d exceeds cap %d", ErrInvalidInput, b.MaxNodes, MaxNodesCap)
	}
	if b.MaxEdges == 0 {
		b.MaxEdges = DefaultMaxEdges
	}
	if b.MaxEdges > MaxEdgesCap {
		return ExpandBudget{}, fmt.Errorf("%w: maxEdges %d exceeds cap %d", ErrInvalidInput, b.MaxEdges, MaxEdgesCap)
	}
	if b.PerDirectionLimit == 0 {
		b.PerDirectionLimit = DefaultPerDirectionLimit
	}
	if b.PerDirectionLimit > MaxPerDirectionLimit {
		b.PerDirectionLimit = MaxPerDirectionLimit
	}
	return b, nil
}

// ExpandRequest describes a cached 1-hop external expansion request.
type ExpandRequest struct {
	LibraryID string
	SeedIDs   []string
	Providers []string
	Direction string // "both", "citations", "references"
	Budget    ExpandBudget
	Force     bool
	Priority  int
}

// CachedNode is a normalized upstream external node to be upserted into graph_nodes.
type CachedNode struct {
	ID            string
	Title         string
	Authors       []string
	Year          *int
	Venue         string
	DOI           string
	ArXivID       string
	OpenAlexID    string
	S2ID          string
	URL           string
	CitationCount *int
}

// CachedEdge is a normalized directed edge to be upserted into graph_edges.
type CachedEdge struct {
	CitingNodeID  string
	CitedNodeID   string
	Source        string
	Contexts      []string
	Intents       []string
	IsInfluential bool
}

// ExpansionRecord tracks a completed provider expansion in graph_expansions.
type ExpansionRecord struct {
	SeedKey   string
	Provider  string
	Direction string
	FetchedAt int64
	NodeCount int
	EdgeCount int
	LastError string
}

// SeedExpandSummary reports the per-seed outcome of an expansion run.
type SeedExpandSummary struct {
	PaperID         string   `json:"paperId"`
	SeedKey         string   `json:"seedKey,omitzero"`
	CacheHit        bool     `json:"cacheHit,omitzero"`
	SkippedReason   string   `json:"skippedReason,omitzero"`
	ProvidersUsed   []string `json:"providersUsed,omitzero"`
	RequestsUsed    int      `json:"requestsUsed"`
	NodesFetched    int      `json:"nodesFetched"`
	EdgesFetched    int      `json:"edgesFetched"`
	BudgetExhausted bool     `json:"budgetExhausted,omitzero"`
}

// ExpandSummary aggregates the result of one expansion run.
type ExpandSummary struct {
	CacheHit        bool                `json:"cacheHit"`
	RequestsUsed    int                 `json:"requestsUsed"`
	NodesAdded      int                 `json:"nodesAdded"`
	EdgesAdded      int                 `json:"edgesAdded"`
	BudgetExhausted bool                `json:"budgetExhausted,omitzero"`
	SeedResults     []SeedExpandSummary `json:"seedResults"`
}

// PreparedExpansion holds network-fetched graph cache rows ready to be
// committed inside a single fenced SQLite transaction.
type PreparedExpansion struct {
	Nodes      []CachedNode
	Edges      []CachedEdge
	Records    []ExpansionRecord
	Summary    ExpandSummary
	FetchedAt  int64
	PartialErr error
}

// ProviderConfig configures an external citation graph provider.
type ProviderConfig struct {
	BaseURL    string
	APIKeyFunc func(ctx context.Context) string
	MailtoFunc func(ctx context.Context) string
	HTTPClient *http.Client
	Timeout    time.Duration
	Privacy    privacy.Checker
	Authorizer OutboundAuthorizer
	Limiter    ProviderLimiter
	Now        func() time.Time
}

// ServiceOptions configures Service.
type ServiceOptions struct {
	CacheTTL   time.Duration
	Now        func() time.Time
	Privacy    privacy.Checker
	Authorizer OutboundAuthorizer
	Limiter    ProviderLimiter
	Providers  map[string]Provider
}

// Provider fetches 1-hop references and/or citations for a single non-private
// seed paper using only its normalized identifiers.
type Provider interface {
	Name() string
	BaseURL() string
	Fetch(ctx context.Context, req ProviderFetchRequest) (ProviderFetchResult, error)
}

// ProviderFetchRequest carries inputs for one provider fetch call.
type ProviderFetchRequest struct {
	LibraryID string
	Seed      SeedPaper
	Direction string // "references", "citations", or "both"
	Limit     int
	Priority  int
	Consume   func() error // consumes 1 request from the run budget right before HTTP Do
}

// ProviderFetchResult carries normalized upstream nodes and edges returned by a provider.
type ProviderFetchResult struct {
	Nodes        []CachedNode
	Edges        []CachedEdge
	RequestsUsed int
}

// NormalizeDirection validates a read direction string ("both", "outgoing", or "incoming").
func NormalizeDirection(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", DirectionBoth:
		return DirectionBoth, nil
	case DirectionOutgoing:
		return DirectionOutgoing, nil
	case DirectionIncoming:
		return DirectionIncoming, nil
	default:
		return "", fmt.Errorf("%w: unsupported direction %q (want both, outgoing, or incoming)", ErrInvalidInput, raw)
	}
}

// NormalizeExpandDirection validates an expansion direction string ("both", "references", or "citations").
func NormalizeExpandDirection(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", DirectionBoth:
		return DirectionBoth, nil
	case DirectionReferences:
		return DirectionReferences, nil
	case DirectionCitations:
		return DirectionCitations, nil
	default:
		return "", fmt.Errorf("%w: unsupported expand direction %q (want both, references, or citations)", ErrInvalidInput, raw)
	}
}

// NormalizeProviderName validates a canonical expansion provider name ("openalex" or "semanticscholar").
func NormalizeProviderName(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ProviderOpenAlex:
		return ProviderOpenAlex, nil
	case ProviderSemanticScholar:
		return ProviderSemanticScholar, nil
	default:
		return "", fmt.Errorf("%w: unsupported graph provider %q (want openalex or semanticscholar)", ErrInvalidInput, raw)
	}
}

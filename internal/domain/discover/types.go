package discover

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

const (
	// DefaultProviderTimeout is the per-provider search timeout.
	DefaultProviderTimeout = 8 * time.Second
	// DefaultLimit is the default maximum number of results requested per provider.
	DefaultLimit = 10
	// MaxLimit caps the per-provider result count to keep searches responsive.
	MaxLimit = 50
)

// Query specifies parameters for searching external academic sources.
type Query struct {
	Keywords string `json:"keywords"`
	Author   string `json:"author,omitempty"`
	YearFrom *int   `json:"yearFrom,omitempty"`
	YearTo   *int   `json:"yearTo,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// Result is a deduplicated candidate paper returned from one or more
// online academic sources, ready for inspection or import into the library.
type Result struct {
	Type             string            `json:"type"`
	Title            string            `json:"title"`
	Abstract         string            `json:"abstract,omitempty"`
	Year             *int              `json:"year,omitempty"`
	Date             string            `json:"date,omitempty"`
	Venue            string            `json:"venue,omitempty"`
	VenueShort       string            `json:"venueShort,omitempty"`
	Volume           string            `json:"volume,omitempty"`
	Issue            string            `json:"issue,omitempty"`
	Pages            string            `json:"pages,omitempty"`
	Publisher        string            `json:"publisher,omitempty"`
	DOI              string            `json:"doi,omitempty"`
	ArXivID          string            `json:"arxivId,omitempty"`
	PMID             string            `json:"pmid,omitempty"`
	PMCID            string            `json:"pmcid,omitempty"`
	URL              string            `json:"url,omitempty"`
	Language         string            `json:"language,omitempty"`
	Creators         []model.Creator   `json:"creators,omitempty"`
	OpenAccessPDFURL string            `json:"openAccessPdfUrl,omitempty"`
	CanDownloadPDF   bool              `json:"canDownloadPdf"`
	Sources          []string          `json:"sources"`
	SourceURLs       map[string]string `json:"sourceUrls,omitempty"`
	FieldSources     map[string]string `json:"fieldSources,omitempty"`
	CitationCount    *int              `json:"citationCount,omitempty"`
	IsPreprint       bool              `json:"isPreprint,omitempty"`
	InLibrary        bool              `json:"inLibrary"`
	LibraryPaperID   string            `json:"libraryPaperId,omitempty"`
	MatchReason      string            `json:"matchReason,omitempty"`
	Extra            map[string]any    `json:"extra,omitempty"`
}

// Response aggregates deduplicated results and per-provider statuses.
type Response struct {
	Query     Query            `json:"query"`
	Results   []Result         `json:"results"`
	Providers []ProviderStatus `json:"providers"`
}

// ProviderStatus is an alias for the shared DiscoverProviderStatus model.
type ProviderStatus = model.DiscoverProviderStatus

// RateLimit is an alias for the shared DiscoverRateLimit model.
type RateLimit = model.DiscoverRateLimit

// Two-tier library match statuses for discover results.
const (
	LibraryMatchConfirmed = "confirmed"
	LibraryMatchSuspected = "suspected"
)

const (
	extraKeyLibraryMatch       = "library_match"
	extraKeyLibraryMatchStatus = "library_match_status"
)

// DiscoverLibraryMatch describes the two-tier library membership match for a
// discovered candidate paper ("confirmed" by DOI/arXiv vs "suspected" by title+year).
type DiscoverLibraryMatch struct {
	Status  string `json:"status"`
	PaperID string `json:"paperId,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// SetDiscoverLibraryMatch applies m onto r, keeping r.InLibrary true only for
// confirmed matches while recording suspected matches in r.Extra and metadata.
func SetDiscoverLibraryMatch(r *Result, m DiscoverLibraryMatch) {
	if r == nil {
		return
	}
	switch m.Status {
	case LibraryMatchConfirmed:
		r.InLibrary = true
		r.LibraryPaperID = m.PaperID
		r.MatchReason = m.Reason
	case LibraryMatchSuspected:
		r.InLibrary = false
		r.LibraryPaperID = m.PaperID
		r.MatchReason = m.Reason
	default:
		r.InLibrary = false
		r.LibraryPaperID = ""
		r.MatchReason = ""
		if r.Extra != nil {
			delete(r.Extra, extraKeyLibraryMatch)
			delete(r.Extra, extraKeyLibraryMatchStatus)
		}
		return
	}
	if r.Extra == nil {
		r.Extra = make(map[string]any)
	}
	r.Extra[extraKeyLibraryMatchStatus] = m.Status
	r.Extra[extraKeyLibraryMatch] = m
}

// Provider queries a single online academic data source.
type Provider interface {
	Name() string
	Search(ctx context.Context, q Query) ([]Result, error)
}

// LibraryMatchQuery describes a discovered paper to check against the local library.
type LibraryMatchQuery struct {
	DOI     string
	ArXivID string
	Title   string
	Year    *int
}

// LibraryMatch identifies a matching paper in the local library.
type LibraryMatch struct {
	PaperID string
	Reason  string // "doi", "arxiv", or "title"
	Status  string // LibraryMatchConfirmed or LibraryMatchSuspected
}

// LibraryMatcher reports whether a discovered paper already exists in the
// caller's local library. Implementations are injected by the caller so
// internal/discover stays decoupled from internal/library and internal/store.
type LibraryMatcher interface {
	MatchPaper(ctx context.Context, q LibraryMatchQuery) (LibraryMatch, bool, error)
}

// LibraryMatcherFunc adapts a function to LibraryMatcher.
type LibraryMatcherFunc func(ctx context.Context, q LibraryMatchQuery) (LibraryMatch, bool, error)

// MatchPaper calls f(ctx, q).
func (f LibraryMatcherFunc) MatchPaper(ctx context.Context, q LibraryMatchQuery) (LibraryMatch, bool, error) {
	if f == nil {
		return LibraryMatch{}, false, nil
	}
	return f(ctx, q)
}

// PrivacyEvent records an outgoing search query decision for auditing.
type PrivacyEvent struct {
	Source      string              `json:"source"`
	Kind        privacy.RequestKind `json:"kind"`
	Allowed     bool                `json:"allowed"`
	Reason      string              `json:"reason,omitempty"`
	Query       string              `json:"query"`
	TimestampMs int64               `json:"timestampMs"`
}

// PrivacyRecorder receives privacy decision records when configured.
type PrivacyRecorder interface {
	Record(event PrivacyEvent)
}

// PrivacyRecorderFunc adapts a function to PrivacyRecorder.
type PrivacyRecorderFunc func(event PrivacyEvent)

// Record calls f(event) when non-nil.
func (f PrivacyRecorderFunc) Record(event PrivacyEvent) {
	if f != nil {
		f(event)
	}
}

// SourceConfig configures a single discover provider's HTTP client, rate limits,
// privacy checker, and optional per-source credentials.
type SourceConfig struct {
	Enabled          bool
	BaseURL          string
	MinInterval      time.Duration
	DisableRateLimit bool
	Timeout          time.Duration
	HTTPClient       *http.Client
	Privacy          privacy.Checker
	Recorder         PrivacyRecorder

	// Optional Crossref contact email for polite pool; empty by default (not sent).
	CrossrefMailto string
	// Optional OpenAlex free API key; empty by default (not sent).
	OpenAlexAPIKey string
	// Optional Semantic Scholar API key; empty by default (not sent).
	SemanticScholarAPIKey string
	// Optional PubMed E-utilities API key; empty by default (not sent).
	PubMedAPIKey string

	// MCPBearer, when set, supplies an Authorization bearer token for every
	// request of an MCP-backed source (alphaXiv; Lacuna is anonymous).
	MCPBearer func(ctx context.Context) (string, error)
	// OnAuthRejected, when set, is called after the MCP server answered 401 to
	// the bearer token, so the owner can mark the stored credential unusable.
	OnAuthRejected func(ctx context.Context)
}

// AllSourcesConfig configures all ten built-in academic search providers.
type AllSourcesConfig struct {
	Privacy         privacy.Checker
	Recorder        PrivacyRecorder
	ProviderTimeout time.Duration
	ArXiv           SourceConfig
	Crossref        SourceConfig
	DBLP            SourceConfig
	OpenAlex        SourceConfig
	SemanticScholar SourceConfig
	EuropePMC       SourceConfig
	PubMed          SourceConfig
	OpenReview      SourceConfig
	Lacuna          SourceConfig
	AlphaXiv        SourceConfig
}

// Sentinel errors returned by discover providers and service validation.
var (
	ErrSourceDisabled = errors.New("discover: source is disabled")
	ErrInvalidQuery   = errors.New("discover: query requires keywords or author")
	ErrRateLimited    = errors.New("discover: source rate limited or quota exhausted")
	// ErrNeedsUser marks a credential failure the user has to fix (for example
	// an alphaXiv account that is not connected); a bearer provider wraps it.
	ErrNeedsUser = errors.New("discover: user action required")
)

// ProviderError describes a structured failure or rate-limit condition from a provider.
type ProviderError struct {
	Source     string
	Status     string // ProviderStatusError, ProviderStatusRateLimited, ProviderStatusDisabled
	Class      string // model.ErrTransient, model.ErrNeedsUser, model.ErrPermanent
	Code       int
	RetryAfter time.Duration
	RateLimit  *RateLimit
	Message    string
	Err        error
}

// Error implements error.
func (e *ProviderError) Error() string {
	if e.Message != "" && e.Code > 0 {
		return fmt.Sprintf("discover[%s] (%s, HTTP %d): %s", e.Source, e.Status, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("discover[%s] (%s): %s", e.Source, e.Status, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("discover[%s] (%s): %v", e.Source, e.Status, e.Err)
	}
	return fmt.Sprintf("discover[%s] (%s)", e.Source, e.Status)
}

// Unwrap returns the underlying error.
func (e *ProviderError) Unwrap() error {
	return e.Err
}

// DefaultAllSourcesConfig returns a default configuration for all ten
// academic sources per M-P-24 (spec.md §6.5):
// arXiv, OpenAlex, Crossref, and OpenReview are initially enabled;
// Semantic Scholar starts disabled until an API key is configured;
// DBLP is disabled by default (anti-bot HTML challenges);
// EuropePMC, PubMed, Lacuna Research, and alphaXiv are available but not pre-selected initially.
func DefaultAllSourcesConfig(checker privacy.Checker) AllSourcesConfig {
	return AllSourcesConfig{
		Privacy:         checker,
		ProviderTimeout: DefaultProviderTimeout,
		ArXiv: SourceConfig{
			Enabled:     true,
			MinInterval: 3 * time.Second,
		},
		Crossref: SourceConfig{
			Enabled:     true,
			MinInterval: 100 * time.Millisecond,
		},
		DBLP: SourceConfig{
			Enabled:     false,
			MinInterval: 1 * time.Second,
		},
		OpenAlex: SourceConfig{
			Enabled:     true,
			MinInterval: 150 * time.Millisecond,
		},
		SemanticScholar: SourceConfig{
			Enabled:     false,
			MinInterval: 1100 * time.Millisecond,
		},
		EuropePMC: SourceConfig{
			Enabled:     false,
			MinInterval: 200 * time.Millisecond,
		},
		PubMed: SourceConfig{
			Enabled:     false,
			MinInterval: 350 * time.Millisecond, // <= 3 req/sec without API key
		},
		OpenReview: SourceConfig{
			Enabled:     true,
			MinInterval: 400 * time.Millisecond,
		},
		Lacuna: SourceConfig{
			Enabled:     false,
			MinInterval: 1 * time.Second,
		},
		AlphaXiv: SourceConfig{
			Enabled:     false,
			MinInterval: 2 * time.Second,
		},
	}
}

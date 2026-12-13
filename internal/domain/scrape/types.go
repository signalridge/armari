// Package scrape queries metadata sources, cross-checks identifiers, and
// merges their answers into a Patch for library entries (spec.md §6.2).
package scrape

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

// QueryKind describes what data a Scraper sends to an external source (spec.md §6.2).
type QueryKind string

const (
	// QueryIdentifier sends only a paper identifier (DOI or arXiv ID).
	QueryIdentifier QueryKind = "identifier"
	// QueryTitle sends a guessed paper title.
	QueryTitle QueryKind = "title"
)

// Source names used in FieldSources and configuration.
const (
	SourceArXiv           = "arxiv"
	SourceCrossref        = "crossref"
	SourceDBLP            = "dblp"
	SourceOpenAlex        = "openalex"
	SourceSemanticScholar = "semanticscholar"
	SourceIdentify        = "identify"
	SourceUser            = "user"
)

// MetadataCandidate represents a candidate metadata patch returned by a single
// external source during interactive re-enrichment lookup.
type MetadataCandidate struct {
	Source           string          `json:"source"`
	QueryKind        string          `json:"queryKind"` // identifier | title
	Type             string          `json:"type,omitempty"`
	Title            string          `json:"title"`
	Abstract         string          `json:"abstract,omitempty"`
	Year             *int            `json:"year,omitempty"`
	Date             string          `json:"date,omitempty"`
	Venue            string          `json:"venue,omitempty"`
	VenueShort       string          `json:"venueShort,omitempty"`
	Volume           string          `json:"volume,omitempty"`
	Issue            string          `json:"issue,omitempty"`
	Pages            string          `json:"pages,omitempty"`
	Publisher        string          `json:"publisher,omitempty"`
	DOI              string          `json:"doi,omitempty"`
	ArXivID          string          `json:"arxivId,omitempty"`
	PMID             string          `json:"pmid,omitempty"`
	URL              string          `json:"url,omitempty"`
	Language         string          `json:"language,omitempty"`
	Creators         []model.Creator `json:"creators,omitempty"`
	OpenAccessPDFURL string          `json:"openAccessPdfUrl,omitempty"`
	Similarity       float64         `json:"similarity,omitempty"`
}

// Draft carries the clues and context used to query metadata sources.
type Draft struct {
	PaperID string
	Private bool
	HasPDF  bool
	DOI     string
	ArXivID string
	// PMID is the paper's PubMed identifier when it already has one; it lets
	// the fallback-only PubMed source query even after another source matched.
	PMID          string
	Title         string
	Authors       []string
	Year          int
	FirstPageText string
}

// Patch holds metadata fields produced by one or more scrapers, ready to be
// applied to a paper in the library (spec.md §6.2).
type Patch struct {
	Source              string                    `json:"source,omitempty"`
	Status              string                    `json:"status,omitempty"`
	Type                string                    `json:"type,omitempty"`
	Title               string                    `json:"title,omitempty"`
	Abstract            string                    `json:"abstract,omitempty"`
	Year                *int                      `json:"year,omitempty"`
	Date                string                    `json:"date,omitempty"`
	Venue               string                    `json:"venue,omitempty"`
	VenueShort          string                    `json:"venueShort,omitempty"`
	Volume              string                    `json:"volume,omitempty"`
	Issue               string                    `json:"issue,omitempty"`
	Pages               string                    `json:"pages,omitempty"`
	Publisher           string                    `json:"publisher,omitempty"`
	DOI                 string                    `json:"doi,omitempty"`
	ArXivID             string                    `json:"arxivId,omitempty"`
	ClearDOI            bool                      `json:"clearDoi,omitempty"`
	ClearArXivID        bool                      `json:"clearArxivId,omitempty"`
	ResetExternalFields bool                      `json:"resetExternalFields,omitempty"`
	PMID                string                    `json:"pmid,omitempty"`
	URL                 string                    `json:"url,omitempty"`
	Language            string                    `json:"language,omitempty"`
	Creators            []model.Creator           `json:"creators,omitempty"`
	OpenAccessPDFURL    string                    `json:"openAccessPdfUrl,omitempty"`
	OpenAccessEvidence  *model.OpenAccessEvidence `json:"openAccessEvidence,omitempty"`
	Extra               map[string]any            `json:"extra,omitempty"`
	FieldSources        map[string]string         `json:"fieldSources,omitempty"`
	NeedsReviewReason   string                    `json:"needsReviewReason,omitempty"`
	IsPreprint          bool                      `json:"isPreprint,omitempty"`
}

// Scraper queries a single metadata source (spec.md §6.2).
type Scraper interface {
	Name() string
	// Sends reports whether this scraper sends an identifier or a title.
	Sends() QueryKind
	Applies(d Draft) bool
	Scrape(ctx context.Context, d Draft) (Patch, error)
}

// CandidateScraper is an optional interface implemented by scrapers that can
// return multiple tied/conflicting candidate patches from a single query.
type CandidateScraper interface {
	Scraper
	ScrapeCandidates(ctx context.Context, d Draft) ([]Patch, error)
}

// PatchApplier applies a merged Patch to a library entry without scrape writing
// to SQLite directly.
type PatchApplier interface {
	ApplyPatch(ctx context.Context, paperID string, patch Patch) error
}

// Sentinel errors returned by scrapers.
var (
	ErrNotFound       = errors.New("scrape: no matching record found")
	ErrSourceDisabled = errors.New("scrape: source is disabled")
	ErrInvalidInput   = errors.New("scrape: insufficient or invalid query input")
)

// ScrapeError wraps a source failure with its spec.md §6.2 error class
// (transient, needs_user, or permanent).
type ScrapeError struct {
	Class      string
	Source     string
	Code       int
	RetryAfter time.Duration
	Message    string
	Err        error
}

// Error implements error.
func (e *ScrapeError) Error() string {
	if e.Source != "" && e.Code > 0 {
		return fmt.Sprintf("scrape[%s] (%s, HTTP %d): %s", e.Source, e.Class, e.Code, e.message())
	}
	if e.Source != "" {
		return fmt.Sprintf("scrape[%s] (%s): %s", e.Source, e.Class, e.message())
	}
	return fmt.Sprintf("scrape (%s): %s", e.Class, e.message())
}

func setPatchOA(p *Patch, rawURL, source, criterion string) {
	if p == nil || strings.TrimSpace(criterion) == "" {
		return
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return
	}
	pdfURL := u.String()
	ev := model.OpenAccessEvidence{
		URL:       pdfURL,
		Source:    source,
		Criterion: criterion,
	}
	p.OpenAccessPDFURL = pdfURL
	p.OpenAccessEvidence = &ev
	if p.Extra == nil {
		p.Extra = make(map[string]any)
	}
	p.Extra[model.ExtraKeyOpenAccessPDFURL] = pdfURL
	p.Extra[model.ExtraKeyOpenAccessEvidence] = ev
}

func (e *ScrapeError) message() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "unknown error"
}

// Unwrap returns the underlying error.
func (e *ScrapeError) Unwrap() error {
	return e.Err
}

// ErrorClass classifies err into model.ErrTransient, model.ErrNeedsUser, or
// model.ErrPermanent (spec.md §6.2).
func ErrorClass(err error) string {
	if err == nil {
		return ""
	}
	var se *ScrapeError
	if errors.As(err, &se) && se.Class != "" {
		return se.Class
	}
	var fe *FetchError
	if errors.As(err, &fe) && fe.Class != "" {
		return fe.Class
	}
	if errors.Is(err, privacy.ErrDenied) {
		return model.ErrNeedsUser
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrSourceDisabled) {
		return model.ErrPermanent
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return model.ErrTransient
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return model.ErrTransient
		}
		return model.ErrTransient
	}
	return model.ErrPermanent
}

// classifyHTTPStatus maps an HTTP response status code to a ScrapeError.
func classifyHTTPStatus(source string, resp *http.Response, bodySnippet string) *ScrapeError {
	code := resp.StatusCode
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	switch {
	case code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code == http.StatusTooEarly:
		return &ScrapeError{
			Class:      model.ErrTransient,
			Source:     source,
			Code:       code,
			RetryAfter: retryAfter,
			Message:    bodySnippet,
		}
	case code >= 500 && code <= 599:
		return &ScrapeError{
			Class:      model.ErrTransient,
			Source:     source,
			Code:       code,
			RetryAfter: retryAfter,
			Message:    bodySnippet,
		}
	case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusPaymentRequired:
		return &ScrapeError{
			Class:   model.ErrNeedsUser,
			Source:  source,
			Code:    code,
			Message: bodySnippet,
		}
	case code == http.StatusNotFound || code == http.StatusGone:
		return &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  source,
			Code:    code,
			Message: bodySnippet,
			Err:     ErrNotFound,
		}
	default:
		return &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  source,
			Code:    code,
			Message: bodySnippet,
		}
	}
}

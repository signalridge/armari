package subscription

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// Kind identifies the subscription source type (spec.md §6.5, M-P-11, M-S-05).
type Kind string

const (
	KindQuery Kind = "query"
	KindRSS   Kind = "rss"
)

// DefaultIntervalMinutes is the default refresh interval (24h).
const DefaultIntervalMinutes = 1440

var (
	ErrNotFound         = errors.New("subscription: not found")
	ErrInvalidInput     = errors.New("subscription: invalid input")
	ErrRevisionConflict = errors.New("subscription: revision conflict")
	ErrEntryNotFound    = errors.New("subscription: feed entry not found")
	ErrOutboundDenied   = errors.New("subscription: outbound request denied")
)

// AttemptErrorKind classifies refresh errors for schedule backoff without
// disturbing conditional-GET watermarks (last_fetched_at, etag, last_modified, last_cursor).
const (
	ErrorKindNone      = ""
	ErrorKindDenied    = "denied"
	ErrorKindPermanent = "permanent"
	ErrorKindTransient = "transient"
)

// Subscription represents a persisted row in subscriptions.
type Subscription struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Kind                Kind     `json:"kind"`
	Query               string   `json:"query,omitzero"`
	Sources             []string `json:"sources,omitzero"`
	FeedURL             string   `json:"feedUrl,omitzero"`
	Enabled             bool     `json:"enabled"`
	IntervalMinutes     int      `json:"intervalMinutes"`
	LastFetchedAt       *int64   `json:"lastFetchedAt,omitzero"`
	LastAttemptedAt     *int64   `json:"lastAttemptedAt,omitzero"`
	ETag                string   `json:"etag,omitzero"`
	LastModified        string   `json:"lastModified,omitzero"`
	LastCursor          string   `json:"lastCursor,omitzero"`
	LastError           string   `json:"lastError,omitzero"`
	ErrorKind           string   `json:"errorKind,omitzero"`
	ConsecutiveFailures int      `json:"consecutiveFailures,omitzero"`
	Revision            int64    `json:"revision"`
	UnreadCount         int      `json:"unreadCount"`
	CreatedAt           int64    `json:"createdAt"`
	UpdatedAt           int64    `json:"updatedAt"`
}

// FeedEntry represents a persisted row in feed_entries produced by either a
// saved query or an RSS/Atom feed.
type FeedEntry struct {
	ID             string   `json:"id"`
	SubscriptionID string   `json:"subscriptionId"`
	ExternalID     string   `json:"externalId"`
	Title          string   `json:"title"`
	Abstract       string   `json:"abstract,omitzero"`
	Authors        []string `json:"authors"`
	Year           *int     `json:"year,omitzero"`
	PublishedAt    *int64   `json:"publishedAt,omitzero"`
	Venue          string   `json:"venue,omitzero"`
	DOI            string   `json:"doi,omitzero"`
	ArXivID        string   `json:"arxivId,omitzero"`
	URL            string   `json:"url,omitzero"`
	PDFURL         string   `json:"pdfUrl,omitzero"`
	Source         string   `json:"source,omitzero"`
	ReadAt         *int64   `json:"readAt,omitzero"`
	PaperID        string   `json:"paperId,omitzero"`
	FetchedAt      int64    `json:"fetchedAt"`
}

// FeedEntryDraft is an unsaved entry produced by either a saved query or RSS/Atom parser.
type FeedEntryDraft struct {
	ExternalID  string
	Title       string
	Abstract    string
	Authors     []string
	Year        *int
	PublishedAt *int64
	Venue       string
	DOI         string
	ArXivID     string
	URL         string
	PDFURL      string
	Source      string
	RawJSON     string
}

// CreateInput defines parameters to create a subscription.
type CreateInput struct {
	ID              string
	Name            string
	Kind            Kind
	Query           string
	Sources         []string
	FeedURL         string
	Enabled         *bool
	IntervalMinutes int
}

// UpdateInput defines partial updates to a subscription.
type UpdateInput struct {
	Name             *string
	Query            *string
	Sources          *[]string
	FeedURL          *string
	Enabled          *bool
	IntervalMinutes  *int
	ExpectedRevision *int64
}

// QueryRunner executes a saved discovery query and returns entry drafts plus an
// optional updated cursor watermark.
type QueryRunner interface {
	RunQuery(ctx context.Context, sub Subscription) (entries []FeedEntryDraft, nextCursor string, err error)
}

// OutboundGate enforces outbound approval and shared rate limiting before
// contacting an external RSS/Atom host or source.
type OutboundGate interface {
	Authorize(ctx context.Context, sub Subscription, targetURL string) error
}

// RefreshSummary reports the outcome of refreshing one subscription.
type RefreshSummary struct {
	SubscriptionID string `json:"subscriptionId"`
	Fetched        int    `json:"fetched"`
	Inserted       int    `json:"inserted"`
	Updated        int    `json:"updated"`
	NotModified    bool   `json:"notModified,omitzero"`
	Error          string `json:"error,omitzero"`
}

// Options configures Store.
type Options struct {
	HTTPClient   *http.Client
	QueryRunner  QueryRunner
	OutboundGate OutboundGate
	Now          func() time.Time
}

// PaperAdder adds a feed entry into the library inside tx and returns the
// resulting paper ID.
type PaperAdder interface {
	AddFromFeedEntryTx(ctx context.Context, tx *sql.Tx, entry FeedEntry) (paperID string, created bool, err error)
}

// IsDue reports whether sub is enabled and ready for periodic refresh at nowMs
// according to its configured IntervalMinutes and failure/attempt watermark (M-P-11).
// Denied/permanent failures wait a full IntervalMinutes; transient failures apply
// exponential backoff capped at IntervalMinutes.
func IsDue(sub Subscription, nowMs int64) bool {
	if !sub.Enabled {
		return false
	}
	intervalMin := sub.IntervalMinutes
	if intervalMin <= 0 {
		intervalMin = DefaultIntervalMinutes
	}
	intervalMs := int64(intervalMin) * int64(time.Minute/time.Millisecond)

	if sub.LastAttemptedAt != nil && sub.LastError != "" {
		backoffMs := intervalMs
		if sub.ErrorKind != ErrorKindDenied && sub.ErrorKind != ErrorKindPermanent {
			step := sub.ConsecutiveFailures
			if step <= 0 {
				step = 1
			}
			if step > 6 {
				step = 6
			}
			base := int64(5 * time.Minute / time.Millisecond)
			if base > intervalMs {
				base = intervalMs
			}
			backoffMs = base << (step - 1)
			if backoffMs <= 0 || backoffMs > intervalMs {
				backoffMs = intervalMs
			}
		}
		return nowMs-*sub.LastAttemptedAt >= backoffMs
	}

	if sub.LastFetchedAt == nil {
		return true
	}
	return nowMs-*sub.LastFetchedAt >= intervalMs
}

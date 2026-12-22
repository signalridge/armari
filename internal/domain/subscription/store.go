package subscription

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/retryafter"
	"github.com/signalridge/armari/internal/platform/store"
)

const maxFeedBodyBytes = 8 * 1024 * 1024

// Store persists subscriptions and feed entries in SQLite and coordinates
// saved-query and RSS/Atom refreshes.
type Store struct {
	db          *store.DB
	httpClient  *http.Client
	queryRunner QueryRunner
	gate        OutboundGate
	now         func() time.Time
}

// New constructs a subscription Store backed by db.
func New(db *store.DB, opts Options) (*Store, error) {
	if db == nil {
		return nil, errors.New("subscription: db is required")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return &Store{
		db:          db,
		httpClient:  client,
		queryRunner: opts.QueryRunner,
		gate:        opts.OutboundGate,
		now:         nowFn,
	}, nil
}

// Create inserts a new subscription inside tx (if non-nil) or its own transaction.
func (s *Store) Create(ctx context.Context, in CreateInput) (Subscription, error) {
	var out Subscription
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		sub, err := s.CreateTx(ctx, tx, in)
		if err != nil {
			return err
		}
		out = sub
		return nil
	})
	return out, err
}

// CreateTx inserts a new subscription inside tx.
func (s *Store) CreateTx(ctx context.Context, tx *sql.Tx, in CreateInput) (Subscription, error) {
	if tx == nil {
		return Subscription{}, errors.New("subscription: nil tx")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Subscription{}, fmt.Errorf("%w: name is required", ErrInvalidInput)
	}
	if in.Kind != KindQuery && in.Kind != KindRSS {
		return Subscription{}, fmt.Errorf("%w: unsupported kind %q (want query or rss)", ErrInvalidInput, in.Kind)
	}
	query := strings.TrimSpace(in.Query)
	feedURL := strings.TrimSpace(in.FeedURL)
	if in.Kind == KindQuery && query == "" {
		return Subscription{}, fmt.Errorf("%w: query is required for kind=query", ErrInvalidInput)
	}
	if in.Kind == KindRSS {
		if err := validateHTTPURL(feedURL); err != nil {
			return Subscription{}, err
		}
	}
	interval := in.IntervalMinutes
	if interval <= 0 {
		interval = DefaultIntervalMinutes
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		u, err := uuid.NewV7()
		if err != nil {
			return Subscription{}, fmt.Errorf("subscription: generate id: %w", err)
		}
		id = u.String()
	}
	sources := cleanNonEmpty(in.Sources)
	sourcesJSON, err := json.Marshal(sources)
	if err != nil {
		return Subscription{}, fmt.Errorf("subscription: marshal sources: %w", err)
	}
	nowMs := s.now().UnixMilli()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO subscriptions (
			id, name, kind, query, sources, feed_url, enabled,
			interval_minutes, revision, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		id, name, string(in.Kind), query, string(sourcesJSON), feedURL,
		boolToInt(enabled), interval, nowMs, nowMs,
	); err != nil {
		return Subscription{}, fmt.Errorf("subscription: insert: %w", err)
	}

	return s.getInQuerier(ctx, tx, id)
}

// Get returns a subscription by ID with unread count.
func (s *Store) Get(ctx context.Context, id string) (Subscription, error) {
	return s.getInQuerier(ctx, s.db.Reader(), id)
}

// List returns all subscriptions ordered by created_at DESC, id DESC.
func (s *Store) List(ctx context.Context) ([]Subscription, error) {
	rows, err := s.db.Reader().QueryContext(ctx, `
		SELECT
			s.id, s.name, s.kind, s.query, s.sources, s.feed_url, s.enabled,
			s.interval_minutes, s.last_fetched_at, s.last_attempted_at, s.etag, s.last_modified,
			s.last_cursor, s.last_error, s.error_kind, s.consecutive_failures, s.revision,
			COALESCE((SELECT COUNT(*) FROM feed_entries fe WHERE fe.subscription_id = s.id AND fe.read_at IS NULL), 0),
			s.created_at, s.updated_at
		FROM subscriptions s
		ORDER BY s.created_at DESC, s.id DESC`)
	if err != nil {
		return nil, fmt.Errorf("subscription: list: %w", err)
	}
	defer rows.Close()

	out := make([]Subscription, 0)
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, fmt.Errorf("subscription: scan: %w", err)
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// UpdateTx updates mutable subscription fields inside tx with optional revision checking.
func (s *Store) UpdateTx(ctx context.Context, tx *sql.Tx, id string, in UpdateInput) (Subscription, error) {
	if tx == nil {
		return Subscription{}, errors.New("subscription: nil tx")
	}
	cur, err := s.getInQuerier(ctx, tx, id)
	if err != nil {
		return Subscription{}, err
	}
	if in.ExpectedRevision != nil && *in.ExpectedRevision != cur.Revision {
		return Subscription{}, fmt.Errorf("%w: expected %d, actual %d", ErrRevisionConflict, *in.ExpectedRevision, cur.Revision)
	}
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return Subscription{}, fmt.Errorf("%w: name must not be empty", ErrInvalidInput)
		}
		cur.Name = trimmed
	}
	queryChanged := false
	feedChanged := false
	if in.Query != nil {
		nextQ := strings.TrimSpace(*in.Query)
		if nextQ != cur.Query {
			cur.Query = nextQ
			queryChanged = true
		}
	}
	if in.Sources != nil {
		nextSources := cleanNonEmpty(*in.Sources)
		if !slices.Equal(nextSources, cur.Sources) {
			cur.Sources = nextSources
			queryChanged = true
		}
	}
	if in.FeedURL != nil {
		nextURL := strings.TrimSpace(*in.FeedURL)
		if nextURL != cur.FeedURL {
			cur.FeedURL = nextURL
			feedChanged = true
		}
	}
	if queryChanged {
		cur.LastCursor = ""
		cur.LastError = ""
		cur.ErrorKind = ErrorKindNone
		cur.LastAttemptedAt = nil
		cur.ConsecutiveFailures = 0
	}
	if feedChanged {
		cur.ETag = ""
		cur.LastModified = ""
		cur.LastError = ""
		cur.ErrorKind = ErrorKindNone
		cur.LastAttemptedAt = nil
		cur.ConsecutiveFailures = 0
	}
	if in.Enabled != nil {
		if *in.Enabled && !cur.Enabled {
			cur.LastError = ""
			cur.ErrorKind = ErrorKindNone
			cur.LastAttemptedAt = nil
			cur.ConsecutiveFailures = 0
		}
		cur.Enabled = *in.Enabled
	}
	if in.IntervalMinutes != nil {
		if *in.IntervalMinutes <= 0 {
			return Subscription{}, fmt.Errorf("%w: intervalMinutes must be > 0", ErrInvalidInput)
		}
		cur.IntervalMinutes = *in.IntervalMinutes
	}
	if cur.Kind == KindQuery && cur.Query == "" {
		return Subscription{}, fmt.Errorf("%w: query cannot be empty for kind=query", ErrInvalidInput)
	}
	if cur.Kind == KindRSS {
		if err := validateHTTPURL(cur.FeedURL); err != nil {
			return Subscription{}, err
		}
	}

	sourcesJSON, err := json.Marshal(cur.Sources)
	if err != nil {
		return Subscription{}, fmt.Errorf("subscription: marshal sources: %w", err)
	}
	nowMs := s.now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		UPDATE subscriptions
		SET name = ?, query = ?, sources = ?, feed_url = ?, enabled = ?, interval_minutes = ?,
		    last_cursor = ?, etag = ?, last_modified = ?, last_error = ?,
		    last_attempted_at = ?, error_kind = ?, consecutive_failures = ?, updated_at = ?
		WHERE id = ?`,
		cur.Name, cur.Query, string(sourcesJSON), cur.FeedURL, boolToInt(cur.Enabled),
		cur.IntervalMinutes, cur.LastCursor, cur.ETag, cur.LastModified, cur.LastError,
		nullInt64Ptr(cur.LastAttemptedAt), cur.ErrorKind, cur.ConsecutiveFailures, nowMs, id,
	); err != nil {
		return Subscription{}, fmt.Errorf("subscription: update: %w", err)
	}
	return s.getInQuerier(ctx, tx, id)
}

// DeleteTx removes a subscription (cascading its feed_entries) inside tx.
func (s *Store) DeleteTx(ctx context.Context, tx *sql.Tx, id string) error {
	if tx == nil {
		return errors.New("subscription: nil tx")
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM subscriptions WHERE id = ?`, strings.TrimSpace(id))
	if err != nil {
		return fmt.Errorf("subscription: delete: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// HTTPStatusError records a non-2xx HTTP status from an RSS/Atom feed fetch.
type HTTPStatusError struct {
	StatusCode int
	RetryAfter time.Duration
}

// Error implements error.
func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("subscription: feed HTTP %d", e.StatusCode)
}

// PreparedRefresh holds the fetched feed state ready to be committed inside tx.
type PreparedRefresh struct {
	Sub         Subscription
	NowMs       int64
	Drafts      []FeedEntryDraft
	NextETag    string
	NextLastMod string
	NextCursor  string
	NotModified bool
	FetchErr    error
}

// PrepareRefresh executes the outbound fetch/query for sub without opening a DB write tx.
func (s *Store) PrepareRefresh(ctx context.Context, sub Subscription) PreparedRefresh {
	prep := PreparedRefresh{
		Sub:         sub,
		NowMs:       s.now().UnixMilli(),
		NextETag:    sub.ETag,
		NextLastMod: sub.LastModified,
		NextCursor:  sub.LastCursor,
	}

	switch sub.Kind {
	case KindQuery:
		if s.queryRunner == nil {
			prep.FetchErr = errors.New("subscription: query runner is not configured")
		} else if s.gate == nil {
			prep.FetchErr = fmt.Errorf("%w: outbound gate is not configured", ErrOutboundDenied)
		} else {
			if err := s.gate.Authorize(ctx, sub, ""); err != nil {
				prep.FetchErr = err
			}
			if prep.FetchErr == nil {
				prep.Drafts, prep.NextCursor, prep.FetchErr = s.queryRunner.RunQuery(ctx, sub)
			}
		}
	case KindRSS:
		if s.gate == nil {
			prep.FetchErr = fmt.Errorf("%w: outbound gate is not configured", ErrOutboundDenied)
		} else if err := s.gate.Authorize(ctx, sub, sub.FeedURL); err != nil {
			prep.FetchErr = err
		} else {
			prep.Drafts, prep.NextETag, prep.NextLastMod, prep.NotModified, prep.FetchErr = s.fetchRSS(ctx, sub)
		}
	default:
		prep.FetchErr = fmt.Errorf("%w: unknown kind %q", ErrInvalidInput, sub.Kind)
	}
	return prep
}

// ApplyRefreshTx persists the prepared subscription refresh inside tx.
func ApplyRefreshTx(ctx context.Context, tx *sql.Tx, prep PreparedRefresh) (RefreshSummary, error) {
	if tx == nil {
		return RefreshSummary{SubscriptionID: prep.Sub.ID}, errors.New("subscription: nil tx")
	}
	sum := RefreshSummary{SubscriptionID: prep.Sub.ID}
	if prep.FetchErr != nil {
		sum.Error = prep.FetchErr.Error()
		errKind := classifyAttemptErrorKind(prep.FetchErr)
		if _, err := tx.ExecContext(ctx, `
			UPDATE subscriptions
			SET last_error = ?, error_kind = ?, last_attempted_at = ?,
			    consecutive_failures = consecutive_failures + 1, updated_at = ?
			WHERE id = ? AND revision = ?`,
			prep.FetchErr.Error(), errKind, prep.NowMs, prep.NowMs, prep.Sub.ID, prep.Sub.Revision,
		); err != nil {
			return sum, err
		}
		return sum, nil
	}

	sum.NotModified = prep.NotModified
	sum.Fetched = len(prep.Drafts)

	var curRev int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM subscriptions WHERE id = ?`, prep.Sub.ID).Scan(&curRev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sum, ErrNotFound
		}
		return sum, fmt.Errorf("subscription: check revision: %w", err)
	}
	if curRev != prep.Sub.Revision {
		return sum, fmt.Errorf("%w: subscription edited concurrently during refresh (expected %d, got %d)", ErrRevisionConflict, prep.Sub.Revision, curRev)
	}
	if !prep.NotModified {
		for _, d := range prep.Drafts {
			extID := strings.TrimSpace(d.ExternalID)
			if extID == "" {
				continue
			}
			var existingID string
			qErr := tx.QueryRowContext(ctx, `
				SELECT id FROM feed_entries WHERE subscription_id = ? AND external_id = ?`,
				prep.Sub.ID, extID,
			).Scan(&existingID)

			authorsJSON, _ := json.Marshal(cleanNonEmpty(d.Authors))
			rawJSON := strings.TrimSpace(d.RawJSON)
			if rawJSON == "" {
				rawJSON = "{}"
			}

			if errors.Is(qErr, sql.ErrNoRows) {
				uid, uErr := uuid.NewV7()
				if uErr != nil {
					return sum, uErr
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO feed_entries (
						id, subscription_id, external_id, title, abstract, authors,
						year, published_at, venue, doi, arxiv_id, url, pdf_url,
						source, raw_json, fetched_at
					) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					uid.String(), prep.Sub.ID, extID, d.Title, d.Abstract, string(authorsJSON),
					nullIntPtr(d.Year), nullInt64Ptr(d.PublishedAt), d.Venue, d.DOI, d.ArXivID,
					d.URL, d.PDFURL, d.Source, rawJSON, prep.NowMs,
				); err != nil {
					return sum, fmt.Errorf("subscription: insert feed entry: %w", err)
				}
				sum.Inserted++
				continue
			}
			if qErr != nil {
				return sum, fmt.Errorf("subscription: lookup existing entry: %w", qErr)
			}

			// Never overwrite read_at or paper_id when refreshing existing entries.
			if _, err := tx.ExecContext(ctx, `
				UPDATE feed_entries
				SET title = ?, abstract = ?, authors = ?, year = ?, published_at = ?,
				    venue = ?, doi = ?, arxiv_id = ?, url = ?, pdf_url = ?, source = ?,
				    raw_json = ?, fetched_at = ?
				WHERE id = ?`,
				d.Title, d.Abstract, string(authorsJSON), nullIntPtr(d.Year), nullInt64Ptr(d.PublishedAt),
				d.Venue, d.DOI, d.ArXivID, d.URL, d.PDFURL, d.Source, rawJSON, prep.NowMs, existingID,
			); err != nil {
				return sum, fmt.Errorf("subscription: update feed entry: %w", err)
			}
			sum.Updated++
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE subscriptions
		SET last_fetched_at = ?, last_attempted_at = ?, etag = ?, last_modified = ?, last_cursor = ?,
		    last_error = '', error_kind = '', consecutive_failures = 0, updated_at = ?
		WHERE id = ?`,
		prep.NowMs, prep.NowMs, prep.NextETag, prep.NextLastMod, prep.NextCursor, prep.NowMs, prep.Sub.ID,
	); err != nil {
		return sum, err
	}
	return sum, nil
}

func (s *Store) fetchRSS(ctx context.Context, sub Subscription) (drafts []FeedEntryDraft, etag string, lastMod string, notModified bool, err error) {
	reqCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:    privacy.KindScrapeTitle,
		Source:  "rss",
		Purpose: privacy.PurposeFeed,
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, sub.FeedURL, nil)
	if err != nil {
		return nil, sub.ETag, sub.LastModified, false, fmt.Errorf("%w: build request: %v", ErrInvalidInput, err)
	}
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9")
	req.Header.Set("User-Agent", "armari/0.1 (feed-reader)")
	if sub.ETag != "" {
		req.Header.Set("If-None-Match", sub.ETag)
	}
	if sub.LastModified != "" {
		req.Header.Set("If-Modified-Since", sub.LastModified)
	}

	client := *s.httpClient
	baseCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
		if err := s.gate.Authorize(nextReq.Context(), sub, nextReq.URL.String()); err != nil {
			return err
		}
		if baseCheckRedirect != nil {
			return baseCheckRedirect(nextReq, via)
		}
		if len(via) >= 10 {
			return errors.New("subscription: stopped after 10 redirects")
		}
		return nil
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, sub.ETag, sub.LastModified, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, firstNonEmpty(resp.Header.Get("ETag"), sub.ETag), firstNonEmpty(resp.Header.Get("Last-Modified"), sub.LastModified), true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter := retryafter.Parse(resp.Header.Get("Retry-After"), time.Now())
		return nil, sub.ETag, sub.LastModified, false, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			RetryAfter: retryAfter,
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBodyBytes+1))
	if err != nil {
		return nil, sub.ETag, sub.LastModified, false, fmt.Errorf("subscription: read feed body: %w", err)
	}
	if len(body) > maxFeedBodyBytes {
		return nil, sub.ETag, sub.LastModified, false, fmt.Errorf("%w: feed exceeds %d bytes", ErrInvalidInput, maxFeedBodyBytes)
	}

	entries, err := ParseFeed(body, sub.FeedURL)
	if err != nil {
		return nil, sub.ETag, sub.LastModified, false, err
	}
	newETag := firstNonEmpty(resp.Header.Get("ETag"), sub.ETag)
	newLastMod := firstNonEmpty(resp.Header.Get("Last-Modified"), sub.LastModified)
	return entries, newETag, newLastMod, false, nil
}

// GetEntry returns a single feed entry by ID.
func (s *Store) GetEntry(ctx context.Context, entryID string) (FeedEntry, error) {
	return getEntryInQuerier(ctx, s.db.Reader(), entryID)
}

// MarkEntriesReadTx sets or clears read_at on entries specified by ids or subscriptionID.
func (s *Store) MarkEntriesReadTx(ctx context.Context, tx *sql.Tx, ids []string, subscriptionID string, read bool) (int, error) {
	if tx == nil {
		return 0, errors.New("subscription: nil tx")
	}
	var readVal any
	if read {
		readVal = s.now().UnixMilli()
	}
	var res sql.Result
	var err error
	cleanIDs := cleanNonEmpty(ids)
	switch {
	case len(cleanIDs) > 0:
		ph := make([]string, len(cleanIDs))
		args := make([]any, 0, 1+len(cleanIDs))
		args = append(args, readVal)
		for i, id := range cleanIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		res, err = tx.ExecContext(ctx, `UPDATE feed_entries SET read_at = ? WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
	case strings.TrimSpace(subscriptionID) != "":
		res, err = tx.ExecContext(ctx, `UPDATE feed_entries SET read_at = ? WHERE subscription_id = ?`, readVal, strings.TrimSpace(subscriptionID))
	default:
		return 0, fmt.Errorf("%w: ids or subscriptionId is required", ErrInvalidInput)
	}
	if err != nil {
		return 0, fmt.Errorf("subscription: mark entries read: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// AddEntryToLibraryVisibleTx creates or links a library paper for entryID inside tx
// while respecting caller private/trash visibility. Hidden linked/matched paper IDs are never exposed.
func (s *Store) AddEntryToLibraryVisibleTx(ctx context.Context, tx *sql.Tx, entryID string, adder PaperAdder, includePrivate, includeTrash bool) (paperID string, alreadyInLibrary bool, err error) {
	if tx == nil {
		return "", false, errors.New("subscription: nil tx")
	}
	entry, err := getEntryInQuerier(ctx, tx, entryID)
	if err != nil {
		return "", false, err
	}
	isVisible := func(pid string) bool {
		var priv int
		var del sql.NullInt64
		if qErr := tx.QueryRowContext(ctx, `SELECT private, deleted_at FROM papers WHERE id = ?`, pid).Scan(&priv, &del); qErr != nil {
			return false
		}
		if priv != 0 && !includePrivate {
			return false
		}
		if del.Valid && !includeTrash {
			return false
		}
		return true
	}
	if entry.PaperID != "" {
		if !isVisible(entry.PaperID) {
			return "", false, nil
		}
		return entry.PaperID, true, nil
	}

	visClause := ` AND deleted_at IS NULL`
	if !includePrivate {
		visClause += ` AND private = 0`
	}

	// Check existing visible active paper by DOI or arXiv ID first.
	if normDOI, ok := ident.NormalizeDOI(entry.DOI); ok {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT id FROM papers WHERE doi = ?`+visClause+` LIMIT 1`, normDOI).Scan(&existing)
		if err == nil && existing != "" {
			if _, uErr := tx.ExecContext(ctx, `UPDATE feed_entries SET paper_id = ? WHERE id = ?`, existing, entry.ID); uErr != nil {
				return "", false, uErr
			}
			return existing, true, nil
		}
	}
	if normArXiv, _, ok := ident.NormalizeArXiv(entry.ArXivID); ok {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT id FROM papers WHERE arxiv_id = ?`+visClause+` LIMIT 1`, normArXiv).Scan(&existing)
		if err == nil && existing != "" {
			if _, uErr := tx.ExecContext(ctx, `UPDATE feed_entries SET paper_id = ? WHERE id = ?`, existing, entry.ID); uErr != nil {
				return "", false, uErr
			}
			return existing, true, nil
		}
	}

	if adder == nil {
		return "", false, errors.New("subscription: paper adder is required")
	}
	pid, _, err := adder.AddFromFeedEntryTx(ctx, tx, entry)
	if err != nil {
		return "", false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE feed_entries SET paper_id = ? WHERE id = ?`, pid, entry.ID); err != nil {
		return "", false, fmt.Errorf("subscription: link paper_id: %w", err)
	}
	return pid, false, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) getInQuerier(ctx context.Context, q rowQuerier, id string) (Subscription, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Subscription{}, fmt.Errorf("%w: subscription id is required", ErrInvalidInput)
	}
	row := q.QueryRowContext(ctx, `
		SELECT
			s.id, s.name, s.kind, s.query, s.sources, s.feed_url, s.enabled,
			s.interval_minutes, s.last_fetched_at, s.last_attempted_at, s.etag, s.last_modified,
			s.last_cursor, s.last_error, s.error_kind, s.consecutive_failures, s.revision,
			COALESCE((SELECT COUNT(*) FROM feed_entries fe WHERE fe.subscription_id = s.id AND fe.read_at IS NULL), 0),
			s.created_at, s.updated_at
		FROM subscriptions s
		WHERE s.id = ?`, id)
	sub, err := scanSubscription(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	if err != nil {
		return Subscription{}, fmt.Errorf("subscription: get %s: %w", id, err)
	}
	return sub, nil
}

func scanSubscription(s rowScanner) (Subscription, error) {
	var sub Subscription
	var kindStr, sourcesRaw string
	var enabledInt int
	var lastFetched, lastAttempted sql.NullInt64
	if err := s.Scan(
		&sub.ID, &sub.Name, &kindStr, &sub.Query, &sourcesRaw, &sub.FeedURL,
		&enabledInt, &sub.IntervalMinutes, &lastFetched, &lastAttempted, &sub.ETag, &sub.LastModified,
		&sub.LastCursor, &sub.LastError, &sub.ErrorKind, &sub.ConsecutiveFailures, &sub.Revision, &sub.UnreadCount,
		&sub.CreatedAt, &sub.UpdatedAt,
	); err != nil {
		return Subscription{}, err
	}
	sub.Kind = Kind(kindStr)
	sub.Enabled = enabledInt != 0
	if lastFetched.Valid {
		v := lastFetched.Int64
		sub.LastFetchedAt = &v
	}
	if lastAttempted.Valid {
		v := lastAttempted.Int64
		sub.LastAttemptedAt = &v
	}
	_ = json.Unmarshal([]byte(sourcesRaw), &sub.Sources)
	if sub.Sources == nil {
		sub.Sources = []string{}
	}
	return sub, nil
}

func classifyAttemptErrorKind(err error) string {
	if err == nil {
		return ErrorKindNone
	}
	if errors.Is(err, ErrOutboundDenied) {
		return ErrorKindDenied
	}
	if errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrNotFound) {
		return ErrorKindPermanent
	}
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
			return ErrorKindPermanent
		}
	}
	return ErrorKindTransient
}

func getEntryInQuerier(ctx context.Context, q rowQuerier, id string) (FeedEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return FeedEntry{}, fmt.Errorf("%w: entry id is required", ErrInvalidInput)
	}
	row := q.QueryRowContext(ctx, `
		SELECT
			id, subscription_id, external_id, title, abstract, authors,
			year, published_at, venue, doi, arxiv_id, url, pdf_url,
			source, read_at, paper_id, fetched_at
		FROM feed_entries
		WHERE id = ?`, id)
	var e FeedEntry
	var authorsRaw string
	var year, pubAt, readAt sql.NullInt64
	var paperID sql.NullString
	if err := row.Scan(
		&e.ID, &e.SubscriptionID, &e.ExternalID, &e.Title, &e.Abstract, &authorsRaw,
		&year, &pubAt, &e.Venue, &e.DOI, &e.ArXivID, &e.URL, &e.PDFURL,
		&e.Source, &readAt, &paperID, &e.FetchedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return FeedEntry{}, ErrEntryNotFound
		}
		return FeedEntry{}, fmt.Errorf("subscription: get entry %s: %w", id, err)
	}
	_ = json.Unmarshal([]byte(authorsRaw), &e.Authors)
	if e.Authors == nil {
		e.Authors = []string{}
	}
	if year.Valid {
		y := int(year.Int64)
		e.Year = &y
	}
	if pubAt.Valid {
		v := pubAt.Int64
		e.PublishedAt = &v
	}
	if readAt.Valid {
		v := readAt.Int64
		e.ReadAt = &v
	}
	e.PaperID = paperID.String
	return e, nil
}

func validateHTTPURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%w: feedUrl is required for kind=rss", ErrInvalidInput)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: invalid feedUrl: %v", ErrInvalidInput, err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: feedUrl scheme must be http or https", ErrInvalidInput)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: feedUrl missing host", ErrInvalidInput)
	}
	if u.User != nil {
		return fmt.Errorf("%w: feedUrl must not contain credentials", ErrInvalidInput)
	}
	return nil
}

func cleanNonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullIntPtr(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}

func nullInt64Ptr(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

package subscription_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

type fakeQueryRunner struct {
	entries    []subscription.FeedEntryDraft
	nextCursor string
	err        error
	calls      atomic.Int32
}

func (f *fakeQueryRunner) RunQuery(_ context.Context, _ subscription.Subscription) ([]subscription.FeedEntryDraft, string, error) {
	f.calls.Add(1)
	return f.entries, f.nextCursor, f.err
}

func refreshSubOneForTest(ctx context.Context, db *store.DB, st *subscription.Store, sub subscription.Subscription) (subscription.RefreshSummary, error) {
	prep := st.PrepareRefresh(ctx, sub)
	if prep.FetchErr != nil {
		sum := subscription.RefreshSummary{SubscriptionID: sub.ID, Error: prep.FetchErr.Error()}
		_ = db.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := subscription.ApplyRefreshTx(ctx, tx, prep)
			return err
		})
		return sum, prep.FetchErr
	}
	var sum subscription.RefreshSummary
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		sum, txErr = subscription.ApplyRefreshTx(ctx, tx, prep)
		return txErr
	})
	if err != nil {
		return subscription.RefreshSummary{SubscriptionID: sub.ID}, err
	}
	return sum, nil
}

func refreshSubForTest(ctx context.Context, db *store.DB, st *subscription.Store, id string) (subscription.RefreshSummary, error) {
	sub, err := st.Get(ctx, id)
	if err != nil {
		return subscription.RefreshSummary{}, err
	}
	return refreshSubOneForTest(ctx, db, st, sub)
}

func refreshAllSubsForTest(ctx context.Context, db *store.DB, st *subscription.Store, includeDisabled bool) ([]subscription.RefreshSummary, error) {
	subs, err := st.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]subscription.RefreshSummary, 0, len(subs))
	for _, sub := range subs {
		if !includeDisabled && !sub.Enabled {
			continue
		}
		res, rErr := refreshSubOneForTest(ctx, db, st, sub)
		if rErr != nil && res.Error == "" {
			res.Error = rErr.Error()
		}
		out = append(out, res)
	}
	return out, nil
}

type fakeGate struct {
	err   error
	calls atomic.Int32
}

func (g *fakeGate) Authorize(_ context.Context, _ subscription.Subscription, _ string) error {
	g.calls.Add(1)
	return g.err
}

type fakePaperAdder struct{}

func (fakePaperAdder) AddFromFeedEntryTx(ctx context.Context, tx *sql.Tx, entry subscription.FeedEntry) (string, bool, error) {
	id := "paper-from-" + entry.ID
	var seq int64
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM papers`).Scan(&seq)
	now := entry.FetchedAt
	if now == 0 {
		now = 1700000000000
	}
	var doiVal, arxivVal any
	if entry.DOI != "" {
		doiVal = entry.DOI
	}
	if entry.ArXivID != "" {
		arxivVal = entry.ArXivID
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, abstract, year, doi, arxiv_id, url, added_at, updated_at)
		VALUES (?, ?, 'ok', 'article', ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, seq, entry.Title, entry.Abstract, entry.Year, doiVal, arxivVal, entry.URL, now, now,
	); err != nil {
		return "", false, err
	}
	return id, true, nil
}

func TestSubscriptionQueryAndRSSRefreshDedupeAndReadState(t *testing.T) {
	ctx := context.Background()
	db := testkit.OpenDB(t)

	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-v1"`)
		w.Header().Set("Last-Modified", "Sat, 05 Dec 2026 10:00:00 GMT")
		w.Header().Set("Content-Type", "application/atom+xml")
		if n == 1 {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>cs.IR</title>
  <entry>
    <id>http://arxiv.org/abs/2401.12345v1</id>
    <title>Hybrid Retrieval Study</title>
    <summary>Abstract about hybrid retrieval.</summary>
    <published>2026-12-01T00:00:00Z</published>
    <author><name>Alice Smith</name></author>
    <link rel="alternate" href="https://arxiv.org/abs/2401.12345"/>
    <link type="application/pdf" href="https://arxiv.org/pdf/2401.12345.pdf"/>
  </entry>
</feed>`))
		}
	}))
	defer srv.Close()

	now := time.UnixMilli(1700000000000)
	qr := &fakeQueryRunner{
		entries: []subscription.FeedEntryDraft{
			{
				ExternalID: "openalex:W1",
				Title:      "Saved Query Paper One",
				DOI:        "10.1000/sub.1",
				Authors:    []string{"Bob Jones"},
				Source:     "openalex",
			},
		},
		nextCursor: "cur-1",
	}
	gate := &fakeGate{}
	st, err := subscription.New(db, subscription.Options{
		HTTPClient:   srv.Client(),
		QueryRunner:  qr,
		OutboundGate: gate,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("subscription.New: %v", err)
	}

	subQ, err := st.Create(ctx, subscription.CreateInput{
		Name:    "Retrieval Saved Query",
		Kind:    subscription.KindQuery,
		Query:   "hybrid retrieval",
		Sources: []string{"openalex"},
	})
	if err != nil {
		t.Fatalf("create query sub: %v", err)
	}
	subR, err := st.Create(ctx, subscription.CreateInput{
		Name:    "arXiv cs.IR",
		Kind:    subscription.KindRSS,
		FeedURL: srv.URL + "/atom",
	})
	if err != nil {
		t.Fatalf("create rss sub: %v", err)
	}

	// Refresh both.
	sums, err := refreshAllSubsForTest(ctx, db, st, false)
	if err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if len(sums) != 2 {
		t.Fatalf("expected 2 summaries, got %d", len(sums))
	}

	// Mark query entry as read, then refresh again with modified title:
	// dedupe must update title without clearing read_at!
	var entryID string
	if err := db.Reader().QueryRowContext(ctx, `SELECT id FROM feed_entries WHERE subscription_id = ?`, subQ.ID).Scan(&entryID); err != nil {
		t.Fatalf("query entry id: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		n, err := st.MarkEntriesReadTx(ctx, tx, []string{entryID}, "", true)
		if err != nil || n != 1 {
			t.Fatalf("MarkEntriesReadTx: n=%d err=%v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Hour)
	qr.entries[0].Title = "Saved Query Paper One (Revised)"
	qr.nextCursor = "cur-2"
	sumQ2, err := refreshSubForTest(ctx, db, st, subQ.ID)
	if err != nil {
		t.Fatalf("Refresh query 2: %v", err)
	}
	if sumQ2.Inserted != 0 || sumQ2.Updated != 1 {
		t.Fatalf("expected dedupe update=1 inserted=0, got %+v", sumQ2)
	}
	gotEntry, err := st.GetEntry(ctx, entryID)
	if err != nil {
		t.Fatal(err)
	}
	if gotEntry.ReadAt == nil || gotEntry.Title != "Saved Query Paper One (Revised)" {
		t.Fatalf("expected read_at preserved and title updated, got %+v", gotEntry)
	}

	// Second RSS refresh uses ETag and gets 304 Not Modified.
	sumR2, err := refreshSubForTest(ctx, db, st, subR.ID)
	if err != nil {
		t.Fatalf("Refresh rss 2: %v", err)
	}
	if !sumR2.NotModified {
		t.Fatalf("expected NotModified=true on 304, got %+v", sumR2)
	}

	// Add RSS entry to library.
	var rssEntryID string
	if err := db.Reader().QueryRowContext(ctx, `SELECT id FROM feed_entries WHERE subscription_id = ?`, subR.ID).Scan(&rssEntryID); err != nil {
		t.Fatal(err)
	}
	var addedPaperID string
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		pid, already, err := st.AddEntryToLibraryVisibleTx(ctx, tx, rssEntryID, fakePaperAdder{}, true, false)
		if err != nil {
			return err
		}
		if already || pid == "" {
			t.Fatalf("unexpected AddEntryToLibraryVisibleTx: pid=%q already=%v", pid, already)
		}
		addedPaperID = pid
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gotRSS, err := st.GetEntry(ctx, rssEntryID)
	if err != nil || gotRSS.PaperID != addedPaperID {
		t.Fatalf("expected linked paperID %q, got %+v (%v)", addedPaperID, gotRSS, err)
	}

	// OutboundGate blocks refresh before touching network.
	gate.err = errors.Join(subscription.ErrOutboundDenied, errors.New("offline"))
	if _, err := refreshSubForTest(ctx, db, st, subR.ID); !errors.Is(err, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied, got %v", err)
	}
	if reqCount.Load() != 2 {
		t.Fatalf("expected no HTTP call when gate denied (count=%d)", reqCount.Load())
	}

	// Revision conflict check on UpdateTx.
	var badRev int64 = 999
	newName := "Should Fail"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := st.UpdateTx(ctx, tx, subQ.ID, subscription.UpdateInput{
			Name:             &newName,
			ExpectedRevision: &badRev,
		})
		return err
	}); !errors.Is(err, subscription.ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}
}

func TestParseRSS20(t *testing.T) {
	rss := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Nature ML</title>
    <item>
      <guid>urn:doi:10.1038/s41586-021-03819-2</guid>
      <title>Highly accurate &lt;b&gt;protein&lt;/b&gt; structure</title>
      <link>https://doi.org/10.1038/s41586-021-03819-2</link>
      <description>AlphaFold abstract text</description>
      <author>John Jumper</author>
      <pubDate>Thu, 15 Jul 2021 00:00:00 GMT</pubDate>
    </item>
  </channel>
</rss>`)
	entries, err := subscription.ParseFeed(rss, "https://example.org/rss")
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	e := entries[0]
	if e.DOI != "10.1038/s41586-021-03819-2" || e.Title != "Highly accurate protein structure" || e.Year == nil || *e.Year != 2021 {
		t.Fatalf("unexpected parsed entry: %+v", e)
	}
}

func TestSubscriptionFailClosedNilGateRedirectAndWatermarkReset(t *testing.T) {
	ctx := context.Background()
	db := testkit.OpenDB(t)

	var redirHits atomic.Int32
	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer blockedSrv.Close()

	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, blockedSrv.URL+"/target", http.StatusFound)
			return
		}
		w.Header().Set("ETag", `"etag-initial"`)
		w.Header().Set("Last-Modified", "Sat, 05 Dec 2026 10:00:00 GMT")
		_, _ = w.Write([]byte(`<rss version="2.0"><channel><item><guid>1</guid><title>T1</title></item></channel></rss>`))
	}))
	defer rssSrv.Close()

	// Nil gate must fail closed before network I/O.
	nilSt, err := subscription.New(db, subscription.Options{HTTPClient: rssSrv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := nilSt.Create(ctx, subscription.CreateInput{
		Name:    "No Gate",
		Kind:    subscription.KindRSS,
		FeedURL: rssSrv.URL + "/feed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSubForTest(ctx, db, nilSt, sub.ID); !errors.Is(err, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied with nil gate, got %v", err)
	}

	// Redirect destination is checked by gate before hitting blocked host.
	urlCheckGate := &urlGate{denyPrefix: blockedSrv.URL}
	st, err := subscription.New(db, subscription.Options{
		HTTPClient:   rssSrv.Client(),
		OutboundGate: urlCheckGate,
	})
	if err != nil {
		t.Fatal(err)
	}
	redirSub, err := st.Create(ctx, subscription.CreateInput{
		Name:    "Redirect Feed",
		Kind:    subscription.KindRSS,
		FeedURL: rssSrv.URL + "/redir",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSubForTest(ctx, db, st, redirSub.ID); !errors.Is(err, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied on redirect, got %v", err)
	}
	if redirHits.Load() != 0 {
		t.Fatalf("expected 0 hits on blocked redirect target, got %d", redirHits.Load())
	}

	// Refresh valid RSS feed to populate ETag & Last-Modified, then change FeedURL and ensure reset.
	if _, err := refreshSubForTest(ctx, db, st, sub.ID); err != nil {
		t.Fatalf("refresh ok: %v", err)
	}
	got, _ := st.Get(ctx, sub.ID)
	if got.ETag == "" || got.LastModified == "" {
		t.Fatalf("expected ETag/LastModified populated, got %+v", got)
	}
	newURL := rssSrv.URL + "/feed-v2"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		updated, err := st.UpdateTx(ctx, tx, sub.ID, subscription.UpdateInput{FeedURL: &newURL})
		if err != nil {
			return err
		}
		if updated.ETag != "" || updated.LastModified != "" {
			t.Fatalf("expected ETag & LastModified reset on FeedURL change, got %+v", updated)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type urlGate struct {
	denyPrefix string
}

func (g *urlGate) Authorize(_ context.Context, _ subscription.Subscription, targetURL string) error {
	if g.denyPrefix != "" && len(targetURL) >= len(g.denyPrefix) && targetURL[:len(g.denyPrefix)] == g.denyPrefix {
		return errors.Join(subscription.ErrOutboundDenied, errors.New("blocked host"))
	}
	return nil
}

func TestSubscriptionIsDue(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UnixMilli()
	recent := now - int64(5*time.Minute/time.Millisecond)
	stale := now - int64(20*time.Minute/time.Millisecond)

	if !subscription.IsDue(subscription.Subscription{Enabled: true, IntervalMinutes: 15, LastFetchedAt: nil}, now) {
		t.Fatal("never-fetched enabled sub must be due")
	}
	if subscription.IsDue(subscription.Subscription{Enabled: false, IntervalMinutes: 15, LastFetchedAt: nil}, now) {
		t.Fatal("disabled sub must never be due")
	}
	if subscription.IsDue(subscription.Subscription{Enabled: true, IntervalMinutes: 15, LastFetchedAt: &recent}, now) {
		t.Fatal("sub fetched 5m ago with 15m interval must not be due")
	}
	if !subscription.IsDue(subscription.Subscription{Enabled: true, IntervalMinutes: 15, LastFetchedAt: &stale}, now) {
		t.Fatal("sub fetched 20m ago with 15m interval must be due")
	}
	// Denied/permanent failures wait a full interval from last_attempted_at; transient failures back off from 5m.
	oneMinAgo := now - int64(time.Minute/time.Millisecond)
	sixMinAgo := now - int64(6*time.Minute/time.Millisecond)
	if subscription.IsDue(subscription.Subscription{
		Enabled: true, IntervalMinutes: 1440, LastError: "outbound denied",
		ErrorKind: subscription.ErrorKindDenied, LastAttemptedAt: &sixMinAgo,
	}, now) {
		t.Fatal("denied 24h sub must not be retried after 6m")
	}
	if subscription.IsDue(subscription.Subscription{
		Enabled: true, IntervalMinutes: 1440, LastError: "HTTP 404",
		ErrorKind: subscription.ErrorKindPermanent, LastAttemptedAt: &sixMinAgo,
	}, now) {
		t.Fatal("permanent-error 24h sub must not be retried after 6m")
	}
	if subscription.IsDue(subscription.Subscription{
		Enabled: true, IntervalMinutes: 1440, LastError: "HTTP 502",
		ErrorKind: subscription.ErrorKindTransient, LastAttemptedAt: &oneMinAgo, ConsecutiveFailures: 1,
	}, now) {
		t.Fatal("transient-error sub must respect 5m minimum backoff")
	}
	if !subscription.IsDue(subscription.Subscription{
		Enabled: true, IntervalMinutes: 1440, LastError: "HTTP 502",
		ErrorKind: subscription.ErrorKindTransient, LastAttemptedAt: &sixMinAgo, ConsecutiveFailures: 1,
	}, now) {
		t.Fatal("transient-error sub with 1 failure should retry after 6m (>5m backoff)")
	}
}

var _ = store.ErrSchemaMismatch

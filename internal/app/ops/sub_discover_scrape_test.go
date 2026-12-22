package ops_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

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

type fakeQueryRunner struct {
	drafts []subscription.FeedEntryDraft
}

func (f fakeQueryRunner) RunQuery(_ context.Context, _ subscription.Subscription) ([]subscription.FeedEntryDraft, string, error) {
	return f.drafts, "cursor-q1", nil
}

type testLibraryPaperAdder struct {
	lib *library.Store
}

func (a testLibraryPaperAdder) AddFromFeedEntryTx(ctx context.Context, tx *sql.Tx, entry subscription.FeedEntry) (string, bool, error) {
	if normDOI, ok := ident.NormalizeDOI(entry.DOI); ok && normDOI != "" {
		var existing string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM papers WHERE deleted_at IS NULL AND doi = ? LIMIT 1`, normDOI).Scan(&existing); err == nil && existing != "" {
			return existing, false, nil
		}
	}
	if normArXiv, _, ok := ident.NormalizeArXiv(entry.ArXivID); ok && normArXiv != "" {
		var existing string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM papers WHERE deleted_at IS NULL AND arxiv_id = ? LIMIT 1`, normArXiv).Scan(&existing); err == nil && existing != "" {
			return existing, false, nil
		}
	}
	paperType := "article"
	normArXiv, _, _ := ident.NormalizeArXiv(entry.ArXivID)
	normDOI, _ := ident.NormalizeDOI(entry.DOI)
	if (normArXiv != "" || ident.IsPreprintDOI(normDOI)) && (strings.TrimSpace(entry.Venue) == "" || ident.IsPreprintVenue(entry.Venue)) {
		paperType = "preprint"
	}
	p := model.Paper{
		Status:   model.StatusOK,
		Type:     paperType,
		Title:    entry.Title,
		Abstract: entry.Abstract,
		Year:     entry.Year,
		Venue:    entry.Venue,
		DOI:      normDOI,
		ArXivID:  normArXiv,
		URL:      entry.URL,
	}
	if err := a.lib.CreatePaperTx(ctx, tx, &p); err != nil {
		return "", false, err
	}
	return p.ID, true, nil
}

func onlineOwnerCaller() op.Caller {
	c := localOwnerCaller()
	c.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline)
	return c
}

type allowingSubGate struct{}

func (allowingSubGate) Authorize(_ context.Context, _ subscription.Subscription, _ string) error {
	return nil
}

func TestSubscriptionAndFeedOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()

	var feedHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feedHits.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-v1"`)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Test Papers</title>
  <entry>
    <id>tag:test:1</id>
    <title>Feed Paper One</title>
    <summary>Neural search paper DOI: 10.1234/feed.001</summary>
    <author><name>Ada Lovelace</name></author>
    <link href="https://example.org/p1"/>
    <published>2025-01-15T00:00:00Z</published>
  </entry>
</feed>`))
	}))
	defer srv.Close()

	store, err := subscription.New(seeded.DB, subscription.Options{
		HTTPClient:   srv.Client(),
		OutboundGate: allowingSubGate{},
		QueryRunner: fakeQueryRunner{
			drafts: []subscription.FeedEntryDraft{
				{ExternalID: "q-1", Title: "Query Paper One", Authors: []string{"Alan Turing"}, Source: "arxiv", ArXivID: "2402.00001"},
			},
		},
	})
	if err != nil {
		t.Fatalf("subscription.New: %v", err)
	}

	bus := event.NewBus(event.Options{})
	_, jb := newTestSchedBackend(t, seeded.DB, true, testSchedWorkers{
		SubRefresh: func(ctx context.Context, job *river.Job[pipeline.SubscriptionRefreshJobArgs]) error {
			if job.Args.ID != "" {
				if _, rErr := refreshSubForTest(ctx, seeded.DB, store, job.Args.ID); rErr != nil {
					return sched.PermanentError(rErr)
				}
				return nil
			}
			if _, rErr := refreshAllSubsForTest(ctx, seeded.DB, store, job.Args.IncludeDisabled); rErr != nil {
				return sched.PermanentError(rErr)
			}
			return nil
		},
	})

	libStore, err := library.New(seeded.DB)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}
	reg := op.NewRegistry()
	if err := ops.RegisterSubscription(reg, ops.SubscriptionDeps{
		Subscriptions: store,
		Jobs:          jb,
		PaperAdder:    testLibraryPaperAdder{lib: libStore},
		DB:            seeded.DB,
		Bus:           bus,
		ShortWait:     30 * time.Second,
	}); err != nil {
		t.Fatalf("RegisterSubscription: %v", err)
	}

	owner := onlineOwnerCaller()

	// 1. Create RSS & query subscriptions (plus dryRun & replay).
	resDry, err := reg.Invoke(ctx, owner, "subscription.create", mustMarshal(t, ops.SubscriptionCreateIn{
		WriteMeta: op.WriteMeta{DryRun: true},
		Name:      "Atom Feed",
		Kind:      "rss",
		FeedURL:   srv.URL,
	}))
	if err != nil || !resDry.DryRun {
		t.Fatalf("subscription.create dryRun: res=%+v err=%v", resDry, err)
	}

	res1, err := reg.Invoke(ctx, owner, "subscription.create", mustMarshal(t, ops.SubscriptionCreateIn{
		WriteMeta: op.WriteMeta{RequestID: "sub-create-1"},
		Name:      "Atom Feed",
		Kind:      "rss",
		FeedURL:   srv.URL,
	}))
	if err != nil {
		t.Fatalf("subscription.create rss: %v", err)
	}
	var createdOut ops.SubscriptionWriteOut
	if err := json.Unmarshal(res1.JSON, &createdOut); err != nil {
		t.Fatalf("unmarshal SubscriptionWriteOut: %v", err)
	}
	rssSub := createdOut.Subscription

	// Replay returns identical subscription without inserting duplicate.
	resReplay, err := reg.Invoke(ctx, owner, "subscription.create", mustMarshal(t, ops.SubscriptionCreateIn{
		WriteMeta: op.WriteMeta{RequestID: "sub-create-1"},
		Name:      "Atom Feed",
		Kind:      "rss",
		FeedURL:   srv.URL,
	}))
	if err != nil {
		t.Fatalf("subscription.create replay: %v", err)
	}
	var replayOut ops.SubscriptionWriteOut
	if err := json.Unmarshal(resReplay.JSON, &replayOut); err != nil {
		t.Fatalf("unmarshal replay SubscriptionWriteOut: %v", err)
	}
	if replayOut.Subscription.ID != rssSub.ID {
		t.Fatalf("expected identical idempotent subscription ID, got %s vs %s", replayOut.Subscription.ID, rssSub.ID)
	}

	if _, err := reg.Invoke(ctx, owner, "subscription.create", mustMarshal(t, ops.SubscriptionCreateIn{
		WriteMeta: op.WriteMeta{RequestID: "sub-create-2"},
		Name:      "Query Watch",
		Kind:      "query",
		Query:     "transformers",
	})); err != nil {
		t.Fatalf("subscription.create query: %v", err)
	}

	// 1b. subscription.list returns created subscriptions.
	resSubList, err := reg.Invoke(ctx, owner, "subscription.list", mustMarshal(t, ops.SubscriptionListIn{}))
	if err != nil {
		t.Fatalf("subscription.list: %v", err)
	}
	var subListOut ops.SubscriptionListOut
	if err := json.Unmarshal(resSubList.JSON, &subListOut); err != nil || len(subListOut.Items) != 2 {
		t.Fatalf("expected 2 subscriptions in list, got %+v err=%v", subListOut, err)
	}

	// 2. Refresh all subscriptions via real queue job, then refresh RSS again to hit 304 Not Modified.
	resRef, err := reg.Invoke(ctx, owner, "subscription.refresh", mustMarshal(t, ops.SubscriptionRefreshIn{
		RequestID: "sub-ref-all-1",
	}))
	if err != nil {
		t.Fatalf("subscription.refresh all: %v", err)
	}
	var refOut ops.SubscriptionRefreshOut
	if err := json.Unmarshal(resRef.JSON, &refOut); err != nil {
		t.Fatalf("unmarshal SubscriptionRefreshOut: %v", err)
	}
	if refOut.JobID == "" {
		t.Fatalf("expected real jobId on completed subscription.refresh, got %+v", refOut)
	}
	if _, err := jb.GetJob(ctx, refOut.JobID, false, false); err != nil {
		t.Fatalf("expected subscription.refresh job %s in real pipeline queue: %v", refOut.JobID, err)
	}

	resRef2, err := reg.Invoke(ctx, owner, "subscription.refresh", mustMarshal(t, ops.SubscriptionRefreshIn{
		RequestID: "sub-ref-rss-2",
		ID:        rssSub.ID,
	}))
	if err != nil {
		t.Fatalf("subscription.refresh rss 304: %v", err)
	}
	var refOut2 ops.SubscriptionRefreshOut
	if err := json.Unmarshal(resRef2.JSON, &refOut2); err != nil {
		t.Fatalf("unmarshal SubscriptionRefreshOut 2: %v", err)
	}
	if refOut2.JobID == "" {
		t.Fatalf("expected real jobId on RSS refresh, got %+v", refOut2)
	}
	if hits := feedHits.Load(); hits != 2 {
		t.Fatalf("expected 2 HTTP hits (initial + ETag 304), got %d", hits)
	}

	// 3. List feed with limit=1 cursor pagination.
	resFeed1, err := reg.Invoke(ctx, owner, "feed.list", mustMarshal(t, ops.FeedListIn{
		UnreadOnly: true,
		Page:       op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("feed.list p1: %v", err)
	}
	var feed1 ops.FeedListOut
	if err := json.Unmarshal(resFeed1.JSON, &feed1); err != nil {
		t.Fatalf("unmarshal FeedListOut 1: %v", err)
	}
	if len(feed1.Data) != 1 || !(feed1.NextCursor != "") || feed1.NextCursor == "" {
		t.Fatalf("unexpected feed page 1: %+v", feed1)
	}

	resFeed2, err := reg.Invoke(ctx, owner, "feed.list", mustMarshal(t, ops.FeedListIn{
		UnreadOnly: true,
		Page:       op.Page{Limit: 1, Cursor: feed1.NextCursor},
	}))
	if err != nil {
		t.Fatalf("feed.list p2: %v", err)
	}
	var feed2 ops.FeedListOut
	if err := json.Unmarshal(resFeed2.JSON, &feed2); err != nil {
		t.Fatalf("unmarshal FeedListOut 2: %v", err)
	}
	if len(feed2.Data) != 1 || (feed2.NextCursor != "") {
		t.Fatalf("unexpected feed page 2: %+v", feed2)
	}

	// 4. feed.add imports entry to papers table.
	targetEntryID := feed1.Data[0].ID
	resAdd, err := reg.Invoke(ctx, owner, "feed.add", mustMarshal(t, ops.FeedAddIn{
		WriteMeta: op.WriteMeta{RequestID: "feed-add-1"},
		EntryID:   targetEntryID,
	}))
	if err != nil {
		t.Fatalf("feed.add: %v", err)
	}
	var addOut ops.FeedAddOut
	if err := json.Unmarshal(resAdd.JSON, &addOut); err != nil {
		t.Fatalf("unmarshal FeedAddOut: %v", err)
	}
	if addOut.PaperID == "" || addOut.AlreadyInLibrary {
		t.Fatalf("unexpected FeedAddOut: %+v", addOut)
	}

	// 5. feed.update marks entry read.
	if _, err := reg.Invoke(ctx, owner, "feed.update", mustMarshal(t, ops.FeedUpdateIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "feed-read-1"},
		IDs:            []string{targetEntryID},
		Read:           true,
	})); err != nil {
		t.Fatalf("feed.update: %v", err)
	}

	// 6. subscription.get, subscription.list, subscription.update, and subscription.delete.
	resGet, err := reg.Invoke(ctx, owner, "subscription.get", mustMarshal(t, ops.SubscriptionGetIn{ID: rssSub.ID}))
	if err != nil {
		t.Fatalf("subscription.get: %v", err)
	}
	var gotSub subscription.Subscription
	if err := json.Unmarshal(resGet.JSON, &gotSub); err != nil {
		t.Fatalf("unmarshal subscription.get: %v", err)
	}
	rev := gotSub.Revision
	resUpd, err := reg.Invoke(ctx, owner, "subscription.update", mustMarshal(t, ops.SubscriptionUpdateIn{
		WriteMeta: op.WriteMeta{RequestID: "sub-upd-1", ExpectedRevision: &rev},
		ID:        rssSub.ID,
		Name:      op.PatchValue("Renamed Feed"),
	}))
	if err != nil {
		t.Fatalf("subscription.update: %v", err)
	}
	var updOut ops.SubscriptionWriteOut
	if err := json.Unmarshal(resUpd.JSON, &updOut); err != nil {
		t.Fatalf("unmarshal update: %v", err)
	}
	if updOut.Subscription.Name != "Renamed Feed" || updOut.Subscription.Revision != rev+1 {
		t.Fatalf("unexpected subscription update: %+v", updOut.Subscription)
	}

	if _, err := reg.Invoke(ctx, owner, "subscription.delete", mustMarshal(t, ops.SubscriptionDeleteIn{
		WriteMeta: op.WriteMeta{RequestID: "sub-del-1"},
		ID:        rssSub.ID,
	})); err != nil {
		t.Fatalf("subscription.delete: %v", err)
	}
}

type fakeDiscoverBackend struct {
	results []discover.Result
}

func (f fakeDiscoverBackend) ListSources() []ops.DiscoverSourceInfo {
	return []ops.DiscoverSourceInfo{
		{Name: model.DiscoverSourceArXiv, Enabled: true, Description: "arXiv fake"},
	}
}

func (f fakeDiscoverBackend) Search(_ context.Context, _ discover.Query, _ []string) (discover.Response, error) {
	return discover.Response{
		Results:   f.results,
		Providers: []model.DiscoverProviderStatus{{Source: model.DiscoverSourceArXiv, Status: "ok", Count: len(f.results)}},
	}, nil
}

func TestDiscoverOpsAndLRUCacheExpiry(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()

	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	now := time.Unix(1_700_000_000, 0)
	cache := ops.NewDiscoverCache(1024, 15*time.Minute, func() time.Time { return now })

	reg := op.NewRegistry()
	if err := ops.RegisterDiscover(reg, ops.DiscoverDeps{
		Discover: fakeDiscoverBackend{
			results: []discover.Result{
				{Title: pubPaper.Title, DOI: pubPaper.DOI, Sources: []string{model.DiscoverSourceArXiv}},
				{Title: privPaper.Title, DOI: privPaper.DOI, Sources: []string{model.DiscoverSourceArXiv}},
				{Title: "Novel Unowned Paper", DOI: "10.5555/novel", Sources: []string{model.DiscoverSourceArXiv}},
			},
		},
		DB:    seeded.DB,
		Cache: cache,
	}); err != nil {
		t.Fatalf("RegisterDiscover: %v", err)
	}

	owner := onlineOwnerCaller()
	remote := remoteReadCaller()
	remote.Scopes = op.NewScopes(op.ScopeRead, op.ScopeOnline)

	// 1. discover.list
	resList, err := reg.Invoke(ctx, remote, "discover.list", mustMarshal(t, ops.DiscoverListIn{}))
	if err != nil {
		t.Fatalf("discover.list: %v", err)
	}
	var listOut ops.DiscoverListOut
	if err := json.Unmarshal(resList.JSON, &listOut); err != nil {
		t.Fatalf("unmarshal DiscoverListOut: %v", err)
	}
	if len(listOut.Items) != 1 {
		t.Fatalf("expected 1 discover source, got %+v", listOut.Items)
	}

	// 2. Remote caller does not see private paper flagged as inLibrary=true.
	resSearch1, err := reg.Invoke(ctx, remote, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "synthetic",
		Page:     op.Page{Limit: 2},
	}))
	if err != nil {
		t.Fatalf("discover.search p1: %v", err)
	}
	var ds1 ops.DiscoverSearchOut
	if err := json.Unmarshal(resSearch1.JSON, &ds1); err != nil {
		t.Fatalf("unmarshal DiscoverSearchOut 1: %v", err)
	}
	if len(ds1.Data) != 2 || !(ds1.NextCursor != "") || ds1.NextCursor == "" {
		t.Fatalf("unexpected remote discover p1: %+v", ds1)
	}
	if !ds1.Data[0].InLibrary {
		t.Fatalf("expected public paper marked inLibrary=true")
	}
	if ds1.Data[1].InLibrary {
		t.Fatalf("remote caller must NOT see private paper as inLibrary=true")
	}

	// Page 2 via cursor returns 3rd item.
	resSearch2, err := reg.Invoke(ctx, remote, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "synthetic",
		Page:     op.Page{Limit: 2, Cursor: ds1.NextCursor},
	}))
	if err != nil {
		t.Fatalf("discover.search p2: %v", err)
	}
	var ds2 ops.DiscoverSearchOut
	if err := json.Unmarshal(resSearch2.JSON, &ds2); err != nil {
		t.Fatalf("unmarshal DiscoverSearchOut 2: %v", err)
	}
	if len(ds2.Data) != 1 || (ds2.NextCursor != "") {
		t.Fatalf("unexpected discover p2: %+v", ds2)
	}

	// 3. Advance clock past 15m TTL -> cursor expired (M-I-15).
	now = now.Add(16 * time.Minute)
	if _, err := reg.Invoke(ctx, owner, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "synthetic",
		Page:     op.Page{Limit: 2, Cursor: ds1.NextCursor},
	})); !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) && !errors.Is(err, errs.New(errs.CodeCursorExpired, "")) {
		t.Fatalf("expected cursor error for wrong caller or expired cursor, got %v", err)
	}
	// Same caller after TTL gets CodeCursorExpired.
	if _, err := reg.Invoke(ctx, remote, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "synthetic",
		Page:     op.Page{Limit: 2, Cursor: ds1.NextCursor},
	})); !errors.Is(err, errs.New(errs.CodeCursorExpired, "")) {
		t.Fatalf("expected CodeCursorExpired after TTL, got %v", err)
	}
}

func TestDiscoverCursorInvalidatedOnLibraryIDAndPolicyRevision(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()

	now := time.Unix(1_700_000_000, 0)
	cache := ops.NewDiscoverCache(1024, 15*time.Minute, func() time.Time { return now })

	reg := op.NewRegistry()
	if err := ops.RegisterDiscover(reg, ops.DiscoverDeps{
		Discover: fakeDiscoverBackend{
			results: []discover.Result{
				{Title: "Paper A", DOI: "10.5555/a", Sources: []string{model.DiscoverSourceArXiv}},
				{Title: "Paper B", DOI: "10.5555/b", Sources: []string{model.DiscoverSourceArXiv}},
			},
		},
		DB:    seeded.DB,
		Cache: cache,
	}); err != nil {
		t.Fatalf("RegisterDiscover: %v", err)
	}

	caller := remoteReadCaller()
	caller.LibraryID = "lib-a"
	caller.PolicyRevision = 1
	caller.Scopes = op.NewScopes(op.ScopeRead, op.ScopeOnline)

	res1, err := reg.Invoke(ctx, caller, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "synthetic",
		Page:     op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("discover.search p1: %v", err)
	}
	var ds1 ops.DiscoverSearchOut
	if err := json.Unmarshal(res1.JSON, &ds1); err != nil || ds1.NextCursor == "" {
		t.Fatalf("expected nextCursor on page 1, got %+v err=%v", ds1, err)
	}

	otherLib := caller
	otherLib.LibraryID = "lib-b"
	if _, err := reg.Invoke(ctx, otherLib, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "synthetic",
		Page:     op.Page{Limit: 1, Cursor: ds1.NextCursor},
	})); !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected CodeStaleCursor on LibraryID change, got %v", err)
	}

	bumpedPolicy := caller
	bumpedPolicy.PolicyRevision = 2
	if _, err := reg.Invoke(ctx, bumpedPolicy, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "synthetic",
		Page:     op.Page{Limit: 1, Cursor: ds1.NextCursor},
	})); !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected CodeStaleCursor on PolicyRevision bump, got %v", err)
	}
}

type fakeScraper struct{}

func (fakeScraper) Name() string            { return scrape.SourceCrossref }
func (fakeScraper) Sends() scrape.QueryKind { return scrape.QueryIdentifier }
func (fakeScraper) Applies(d scrape.Draft) bool {
	return d.DOI != "" || d.Title != ""
}
func (fakeScraper) Scrape(_ context.Context, d scrape.Draft) (scrape.Patch, error) {
	yr := 2024
	return scrape.Patch{
		Source: scrape.SourceCrossref,
		Title:  "Scraped: " + d.Title,
		Venue:  "NeurIPS",
		Year:   &yr,
	}, nil
}

type denyingSiteGate struct {
	denyHost string
}

func (g denyingSiteGate) AuthorizeSite(_ context.Context, rawURL string, _ bool) error {
	if g.denyHost != "" {
		return errs.New(errs.CodeConfirmationRequired, "site host requires user approval: "+g.denyHost)
	}
	return nil
}

func TestScrapeOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	pubPaper := seeded.Papers[0].Paper

	var siteHits atomic.Int32
	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head>
			<meta name="citation_title" content="Attention Is All You Need"/>
			<meta name="citation_author" content="Vaswani, Ashish"/>
			<meta name="citation_doi" content="10.5555/3295222.3295349"/>
			<meta name="citation_publication_date" content="2017/12/06"/>
			<meta name="citation_journal_title" content="Advances in Neural Information Processing Systems"/>
		</head><body></body></html>`))
	}))
	defer siteSrv.Close()

	schedObj, jb := newTestSchedBackend(t, seeded.DB, false)
	reg := op.NewRegistry()
	if err := ops.RegisterScrape(reg, ops.ScrapeDeps{
		CommonDeps: ops.CommonDeps{
			DB:      seeded.DB,
			Queue:   testSchedJobEnqueuer{s: schedObj, jb: jb},
			Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
		},
		Scrapers:     []scrape.Scraper{fakeScraper{}},
		Papers:       seeded.Library,
		Jobs:         jb,
		OutboundGate: denyingSiteGate{},
		HTTPClient:   siteSrv.Client(),
		ShortWait:    10 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RegisterScrape: %v", err)
	}

	owner := onlineOwnerCaller()

	// 1. scrape.list & scrape.search
	resList, err := reg.Invoke(ctx, owner, "scrape.list", mustMarshal(t, ops.ScrapeListIn{}))
	if err != nil {
		t.Fatalf("scrape.list: %v", err)
	}
	var slOut ops.ScrapeListOut
	if err := json.Unmarshal(resList.JSON, &slOut); err != nil || len(slOut.Items) != 1 {
		t.Fatalf("unexpected scrape.list: %+v err=%v", slOut, err)
	}

	resSearch, err := reg.Invoke(ctx, owner, "scrape.search", mustMarshal(t, ops.ScrapeSearchIn{
		Paper: &op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("scrape.search: %v", err)
	}
	var ssOut ops.ScrapeSearchOut
	if err := json.Unmarshal(resSearch.JSON, &ssOut); err != nil || len(ssOut.Items) != 1 {
		t.Fatalf("unexpected scrape.search: %+v err=%v", ssOut, err)
	}

	// 2. scrape.site extracts HTML citation meta tags.
	resSite, err := reg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{
		URL: siteSrv.URL + "/paper",
	}))
	if err != nil {
		t.Fatalf("scrape.site: %v", err)
	}
	var siteOut ops.ScrapeSiteOut
	if err := json.Unmarshal(resSite.JSON, &siteOut); err != nil {
		t.Fatalf("unmarshal ScrapeSiteOut: %v", err)
	}
	if siteOut.Candidate.Title != "Attention Is All You Need" || siteOut.Candidate.DOI != "10.5555/3295222.3295349" || len(siteOut.Candidate.Creators) != 1 {
		t.Fatalf("unexpected scrape.site candidate: %+v", siteOut.Candidate)
	}

	// OutboundGate blocks before HTTP request fires.
	gatedReg := op.NewRegistry()
	if err := ops.RegisterScrape(gatedReg, ops.ScrapeDeps{
		CommonDeps: ops.CommonDeps{
			DB:      seeded.DB,
			Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
		},
		OutboundGate: denyingSiteGate{denyHost: "127.0.0.1"},
		HTTPClient:   siteSrv.Client(),
	}); err != nil {
		t.Fatalf("RegisterScrape gated: %v", err)
	}
	hitsBefore := siteHits.Load()
	if _, err := gatedReg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{
		URL: siteSrv.URL + "/blocked",
	})); !errors.Is(err, errs.New(errs.CodeConfirmationRequired, "")) {
		t.Fatalf("expected CodeConfirmationRequired from gate, got %v", err)
	}
	if siteHits.Load() != hitsBefore {
		t.Fatalf("gated request must make zero HTTP requests")
	}

	// 3. scrape.apply preserves field_sources=user locked field!
	if _, err := seeded.DB.Writer().ExecContext(ctx, `UPDATE papers SET field_sources = '{"title":"user"}' WHERE id = ?`, pubPaper.ID); err != nil {
		t.Fatalf("lock title field_source: %v", err)
	}
	resApply, err := reg.Invoke(ctx, owner, "scrape.apply", mustMarshal(t, ops.ScrapeApplyIn{
		WriteMeta: op.WriteMeta{RequestID: "scrape-apply-1"},
		Paper:     op.Selector{ID: pubPaper.ID},
		Source:    scrape.SourceCrossref,
		Title:     "Should Be Skipped Because User Locked",
		Venue:     "Updated Venue Name",
	}))
	if err != nil {
		t.Fatalf("scrape.apply: %v", err)
	}
	var appOut ops.ScrapeApplyOut
	if err := json.Unmarshal(resApply.JSON, &appOut); err != nil {
		t.Fatalf("unmarshal ScrapeApplyOut: %v", err)
	}
	if len(appOut.SkippedLocked) != 1 || appOut.SkippedLocked[0] != "title" || len(appOut.AppliedFields) != 1 || appOut.AppliedFields[0] != "venue" {
		t.Fatalf("expected title skipped and venue applied, got %+v", appOut)
	}

	// 4. scrape.run across scoped paper enqueues a real pipeline job.
	resRun, err := reg.Invoke(ctx, owner, "scrape.run", mustMarshal(t, ops.ScrapeRunIn{
		WriteMeta: op.WriteMeta{RequestID: "scrape-run-1"},
		Scope:     op.Scope{IDs: []string{pubPaper.ID}},
	}))
	if err != nil {
		t.Fatalf("scrape.run: %v", err)
	}
	if !resRun.Accepted {
		t.Fatalf("expected Accepted=true when queue has no active worker, got res=%+v", resRun)
	}
	var jobRef op.JobRef
	if err := json.Unmarshal(resRun.JSON, &jobRef); err != nil {
		t.Fatalf("unmarshal ScrapeRun JobRef: %v", err)
	}
	if jobRef.JobID == "" {
		t.Fatalf("expected real JobID in JobRef, got %+v", jobRef)
	}
	if _, err := jb.GetJob(ctx, jobRef.JobID, false, false); err != nil {
		t.Fatalf("expected scrape.run JobID %s in real queue: %v", jobRef.JobID, err)
	}
}

func TestDiscoverDefaultsAdapterAndFeedAddArXivPreprint(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	owner := onlineOwnerCaller()

	var arxivHits, dblpHits, s2Hits atomic.Int32
	arxivSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arxivHits.Add(1)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/2501.00001v1</id>
    <title>Discover Adapter Test Paper</title>
    <summary>Abstract</summary>
    <author><name>Ada Lovelace</name></author>
    <published>2025-01-01T00:00:00Z</published>
  </entry>
</feed>`))
	}))
	defer arxivSrv.Close()

	dblpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dblpHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"hits":{"hit":[{"info":{"title":"DBLP Result.","authors":{"author":[{"text":"Alan Turing"}]},"venue":"NeurIPS","year":"2024","ee":"https://doi.org/10.5555/dblp.1","url":"https://dblp.org/rec/1"}}]}}}`))
	}))
	defer dblpSrv.Close()

	s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total":1,"offset":0,"data":[{"paperId":"s2-1","title":"S2 Result","year":2024,"authors":[{"name":"Grace Hopper"}]}]}`))
	}))
	defer s2Srv.Close()

	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	if err != nil {
		t.Fatal(err)
	}

	priv := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	baseCfg := discover.DefaultAllSourcesConfig(priv)
	baseCfg.ArXiv.BaseURL = arxivSrv.URL
	baseCfg.ArXiv.DisableRateLimit = true
	baseCfg.DBLP.BaseURL = dblpSrv.URL
	baseCfg.DBLP.DisableRateLimit = true
	baseCfg.SemanticScholar.BaseURL = s2Srv.URL
	baseCfg.SemanticScholar.DisableRateLimit = true
	baseCfg.SemanticScholar.SemanticScholarAPIKey = "s2-key-configured"
	// Point unused default-on sources to offline unused servers/off so test focuses on arXiv/DBLP/S2.
	unusedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer unusedSrv.Close()
	baseCfg.OpenAlex.BaseURL = unusedSrv.URL
	baseCfg.OpenAlex.DisableRateLimit = true
	baseCfg.Crossref.BaseURL = unusedSrv.URL
	baseCfg.Crossref.DisableRateLimit = true
	baseCfg.OpenReview.BaseURL = unusedSrv.URL
	baseCfg.OpenReview.DisableRateLimit = true

	adapter := &ops.DiscoverServiceAdapter{
		ConfigFunc: func(_ context.Context) (discover.AllSourcesConfig, map[string]bool) {
			return baseCfg, cfgMgr.Snapshot().Config.Discover.Sources
		},
	}

	reg := op.NewRegistry()
	if err := ops.RegisterDiscover(reg, ops.DiscoverDeps{
		Discover: adapter,
		DB:       seeded.DB,
		Cache:    ops.NewDiscoverCache(1024, 15*time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. User unchecks Semantic Scholar even though API key is set -> setting persists in config.toml.
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"discover.sources.semanticscholar": false,
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("Apply discover.sources.semanticscholar=false: %v", err)
	}

	listRes, err := reg.Invoke(ctx, owner, "discover.list", mustMarshal(t, ops.DiscoverListIn{}))
	if err != nil {
		t.Fatal(err)
	}
	var listOut ops.DiscoverListOut
	_ = json.Unmarshal(listRes.JSON, &listOut)
	if len(listOut.Items) != 10 {
		t.Fatalf("expected 10 discover sources, got %d", len(listOut.Items))
	}
	byName := make(map[string]ops.DiscoverSourceInfo, 9)
	for _, it := range listOut.Items {
		byName[it.Name] = it
	}
	if !byName[model.DiscoverSourceSemanticScholar].DefaultEnabled || byName[model.DiscoverSourceSemanticScholar].Enabled {
		t.Fatalf("expected user uncheck to override S2 key default, got %+v", byName[model.DiscoverSourceSemanticScholar])
	}
	if byName[model.DiscoverSourceLacuna].Enabled || byName[model.DiscoverSourceLacuna].DefaultEnabled || byName[model.DiscoverSourceLacuna].EndpointOrigin == "" {
		t.Fatalf("expected Lacuna listed but not preselected, got %+v", byName[model.DiscoverSourceLacuna])
	}
	if byName[model.DiscoverSourceDBLP].Enabled || byName[model.DiscoverSourceDBLP].DisabledReason == "" {
		t.Fatalf("expected DBLP disabled with reason, got %+v", byName[model.DiscoverSourceDBLP])
	}

	// 2. Default discover.search runs arXiv (default-on) and skips unchecked S2 & DBLP.
	if _, err := reg.Invoke(ctx, owner, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "attention",
	})); err != nil {
		t.Fatalf("discover.search default: %v", err)
	}
	if arxivHits.Load() != 1 || s2Hits.Load() != 0 || dblpHits.Load() != 0 {
		t.Fatalf("unexpected source hits after user uncheck: arxiv=%d s2=%d dblp=%d", arxivHits.Load(), s2Hits.Load(), dblpHits.Load())
	}

	// 3. Explicit per-query selection of default-off DBLP must execute DBLP cleanly.
	if _, err := reg.Invoke(ctx, owner, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "attention",
		Sources:  []string{model.DiscoverSourceDBLP},
	})); err != nil {
		t.Fatalf("discover.search explicit dblp: %v", err)
	}
	if dblpHits.Load() != 1 {
		t.Fatalf("expected explicit [dblp] search to run DBLP, got hits=%d", dblpHits.Load())
	}

	// 4. M-P-11: feed.add for arXiv entry without formal venue creates a preprint paper.
	st, err := subscription.New(seeded.DB, subscription.Options{
		OutboundGate: allowingSubGate{},
		QueryRunner: fakeQueryRunner{
			drafts: []subscription.FeedEntryDraft{
				{ExternalID: "arxiv:2502.99999", Title: "ArXiv Watch Preprint", Authors: []string{"Grace Hopper"}, Source: "arxiv", ArXivID: "2502.99999"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	bus := event.NewBus(event.Options{})
	_, jb := newTestSchedBackend(t, seeded.DB, true, testSchedWorkers{
		SubRefresh: func(ctx context.Context, job *river.Job[pipeline.SubscriptionRefreshJobArgs]) error {
			if _, rErr := refreshSubForTest(ctx, seeded.DB, st, job.Args.ID); rErr != nil {
				return sched.PermanentError(rErr)
			}
			return nil
		},
	})
	libStore, err := library.New(seeded.DB)
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.RegisterSubscription(reg, ops.SubscriptionDeps{
		Subscriptions: st,
		PaperAdder:    testLibraryPaperAdder{lib: libStore},
		DB:            seeded.DB,
		Jobs:          jb,
		Bus:           bus,
	}); err != nil {
		t.Fatal(err)
	}
	qSub, err := st.Create(ctx, subscription.CreateInput{Name: "ArXiv Watch", Kind: subscription.KindQuery, Query: "llm"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSubForTest(ctx, seeded.DB, st, qSub.ID); err != nil {
		t.Fatal(err)
	}
	feedRes, err := reg.Invoke(ctx, owner, "feed.list", mustMarshal(t, ops.FeedListIn{SubscriptionID: qSub.ID}))
	if err != nil {
		t.Fatal(err)
	}
	var flOut ops.FeedListOut
	_ = json.Unmarshal(feedRes.JSON, &flOut)
	if len(flOut.Data) != 1 {
		t.Fatalf("expected 1 entry, got %+v", flOut.Data)
	}
	addRes, err := reg.Invoke(ctx, owner, "feed.add", mustMarshal(t, ops.FeedAddIn{
		WriteMeta: op.WriteMeta{RequestID: "feed-add-preprint-1"},
		EntryID:   flOut.Data[0].ID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	var addOut ops.FeedAddOut
	_ = json.Unmarshal(addRes.JSON, &addOut)
	addedPaper, err := libStore.GetPaper(ctx, addOut.PaperID)
	if err != nil {
		t.Fatal(err)
	}
	if addedPaper.Type != "preprint" {
		t.Fatalf("expected arXiv feed.add paper type='preprint', got %q", addedPaper.Type)
	}
}

func TestErrorCodesOfflinePolicyAndLiveConfigInvalidation(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	owner := onlineOwnerCaller()

	offlineAdapter := &ops.DiscoverServiceAdapter{
		ConfigFunc: func(_ context.Context) (discover.AllSourcesConfig, map[string]bool) {
			return discover.DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))), nil
		},
	}
	reg := op.NewRegistry()
	if err := ops.RegisterDiscover(reg, ops.DiscoverDeps{
		Discover: offlineAdapter,
		DB:       seeded.DB,
		Cache:    ops.NewDiscoverCache(1024, 15*time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	_, badSrcErr := reg.Invoke(ctx, owner, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "transformers",
		Sources:  []string{"not_a_valid_source"},
	}))
	if errs.FromError(badSrcErr).Code != errs.CodeInvalidArgument {
		t.Fatalf("unknown source returned code=%q (%v), want %q", errs.FromError(badSrcErr).Code, badSrcErr, errs.CodeInvalidArgument)
	}

	if _, offErr := reg.Invoke(ctx, owner, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
		Keywords: "transformers",
		Sources:  []string{model.DiscoverSourceArXiv},
	})); offErr == nil || errs.FromError(offErr).Code != errs.CodePolicyDenied {
		t.Fatalf("discover.search in ModeOffline returned err=%v, want CodePolicyDenied", offErr)
	}

	var gotAPIKey atomic.Value
	s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey.Store(r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total":0,"offset":0,"data":[]}`))
	}))
	defer s2Srv.Close()

	currentKey := ""
	liveAdapter := &ops.DiscoverServiceAdapter{
		ConfigFunc: func(_ context.Context) (discover.AllSourcesConfig, map[string]bool) {
			cfg := discover.DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)))
			cfg.SemanticScholar.BaseURL = s2Srv.URL
			cfg.SemanticScholar.DisableRateLimit = true
			cfg.SemanticScholar.SemanticScholarAPIKey = currentKey
			return cfg, nil
		},
	}
	_, _ = liveAdapter.Search(ctx, discover.Query{Keywords: "init", Limit: 1}, []string{model.DiscoverSourceSemanticScholar})
	currentKey = "s2-live-secret-key"
	_, _ = liveAdapter.Search(ctx, discover.Query{Keywords: "after-key", Limit: 1}, nil)
	if sentKey, _ := gotAPIKey.Load().(string); sentKey != "s2-live-secret-key" {
		t.Fatalf("DiscoverServiceAdapter sent stale x-api-key=%q, want %q", sentKey, "s2-live-secret-key")
	}
}

func TestConfigCaseUncheckWarningAndHeadlessEnvSecret(t *testing.T) {
	ctx := context.Background()

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	rawTOML := "config_version = 1\n\n[discover.sources]\narXiv = false\nbogus = false\n"
	if err := os.WriteFile(cfgPath, []byte(rawTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	snap := mgr.Snapshot()
	base := discover.DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)))
	eff, err := discover.ResolveEffectiveConfig(base, snap.Config.Discover.Sources, nil)
	if err != nil {
		t.Fatal(err)
	}
	if eff.ArXiv.Enabled {
		t.Fatalf("hand-edited [discover.sources] arXiv=false was ignored (warnings=%v)", snap.Warnings)
	}
	if len(snap.Warnings) == 0 {
		t.Fatalf("expected unknown [discover.sources] bogus=false warning, got none")
	}

	envBackend := secret.NewEnvBackend(func(k string) string {
		if k == "ARMARI_SECRET_SEMANTICSCHOLAR_API_KEY" {
			return "s2-headless-key"
		}
		return ""
	})
	secStore := secret.NewStore(envBackend)
	val, secErr := secStore.Get(ctx, secret.SlotSemanticScholarAPIKey)
	if secErr != nil || val != "s2-headless-key" {
		t.Fatalf("EnvBackend Get(%q) = (%q, %v), want (%q, nil)", secret.SlotSemanticScholarAPIKey, val, secErr, "s2-headless-key")
	}

	// Verify ops fail closed when required dependencies (Cache / PaperAdder) are omitted.
	seeded := testkit.VisibilityFixture(t)
	failReg := op.NewRegistry()
	if err := ops.RegisterDiscover(failReg, ops.DiscoverDeps{
		Discover: &ops.DiscoverServiceAdapter{
			ConfigFunc: func(_ context.Context) (discover.AllSourcesConfig, map[string]bool) {
				return discover.DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))), nil
			},
		},
		DB: seeded.DB,
	}); err != nil {
		t.Fatal(err)
	}
	stFail, err := subscription.New(seeded.DB, subscription.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.RegisterSubscription(failReg, ops.SubscriptionDeps{
		Subscriptions: stFail,
		DB:            seeded.DB,
	}); err != nil {
		t.Fatal(err)
	}
	owner := onlineOwnerCaller()
	if _, err := failReg.Invoke(ctx, owner, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{Keywords: "attention"})); errs.FromError(err).Code != errs.CodeUnavailable {
		t.Fatalf("discover.search with nil Cache returned %v, want CodeUnavailable", err)
	}
	if _, err := failReg.Invoke(ctx, owner, "feed.add", mustMarshal(t, ops.FeedAddIn{
		WriteMeta: op.WriteMeta{RequestID: "fail-closed-adder"},
		EntryID:   "entry-1",
	})); errs.FromError(err).Code != errs.CodeUnavailable {
		t.Fatalf("feed.add with nil PaperAdder returned %v, want CodeUnavailable", err)
	}
}
